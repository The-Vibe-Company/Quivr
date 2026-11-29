package content_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// rttBaseline adds a fixed round-trip delay to every Postgres statement of a
// hydration: the batch lookup and the post-read recheck.
type rttBaseline struct {
	*fixtureHydrationRepo
	rtt time.Duration
}

func (r rttBaseline) Hydrate(ctx context.Context, scope corpus.Scope, cs []content.Candidate) (map[int]content.Located, error) {
	if err := delay(ctx, r.rtt); err != nil {
		return nil, err
	}
	return r.fixtureHydrationRepo.Hydrate(ctx, scope, cs)
}

func (r rttBaseline) RecheckHydration(ctx context.Context, scope corpus.Scope, cs []content.Candidate) (map[int]bool, error) {
	if err := delay(ctx, r.rtt); err != nil {
		return nil, err
	}
	return r.fixtureHydrationRepo.RecheckHydration(ctx, scope, cs)
}

// rttBlobs adds a fixed first-byte delay to every canonical object GET, so a
// wave of concurrent reads costs one delay while sequential reads add up.
type rttBlobs struct {
	*fixtureBlobStore
	rtt time.Duration
}

func (s rttBlobs) Read(ctx context.Context, b content.Blob) ([]byte, error) {
	if err := delay(ctx, s.rtt); err != nil {
		return nil, err
	}
	return s.fixtureBlobStore.Read(ctx, b)
}

// delay waits d on a timer, or until ctx ends. Benchmarks run it on the wall
// clock; the test runs it on a synctest bubble's fake clock.
func delay(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// rttCorpus is a set of articles, one canonical blob each, whose passages are
// the candidates of a page.
type rttCorpus struct {
	blobs *fixtureBlobStore
	repo  *fixtureHydrationRepo
	pages [][]content.Candidate
}

// newRTTCorpus builds pages page-sized candidate lists over distinct articles
// of articleBytes each.
func newRTTCorpus(pages, pageSize, articleBytes int) rttCorpus {
	c := rttCorpus{
		blobs: &fixtureBlobStore{data: map[string][]byte{}},
		repo:  &fixtureHydrationRepo{located: map[string]content.Located{}, withdrawn: map[string]bool{}, deniedOrg: map[string]bool{}},
	}
	for p := range pages {
		var page []content.Candidate
		for d := range pageSize {
			n := p*pageSize + d
			text := bigBlobText(n, articleBytes, true)
			runes := []rune(text)
			start, end := 0, min(len(runes), 600)
			blob := content.Blob{Key: fmt.Sprintf("org/sha256/doc-%d", n), SHA256: content.Hash([]byte(text)), Size: int64(len(text))}
			c.blobs.data[blob.Key] = []byte(text)
			id := fmt.Sprintf("doc-%d-0", n)
			c.repo.located[id] = content.Located{
				Hydrated: content.Hydrated{RecordID: fmt.Sprintf("rec-%d", n), VersionID: fmt.Sprintf("ver-%d", n), TextSHA256: content.Hash([]byte(string(runes[start:end]))),
					Segment: content.Segment{ID: id, PartKey: "body", Start: start, End: end}},
				Blob: blob,
			}
			page = append(page, content.Candidate{SegmentID: id, GenerationID: "gen-1"})
		}
		c.pages = append(c.pages, page)
	}
	return c
}

// hydratePages hydrates every page at once, as concurrent searches, and
// reports how many candidates of each page came back.
func hydratePages(svc content.Service, scope corpus.Scope, pages [][]content.Candidate) ([]int, error) {
	got := make([]int, len(pages))
	errs := make([]error, len(pages))
	var wg sync.WaitGroup
	for i, page := range pages {
		wg.Go(func() {
			hydrated, err := svc.Hydrate(context.Background(), scope, page)
			got[i], errs[i] = len(hydrated), err
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return got, err
		}
	}
	return got, nil
}

// Cold hydration runs three stages in order, a batch lookup, one wave of
// concurrent canonical reads and a recheck, so its latency is the sum of one
// round trip of each however many documents a page holds and however many
// searches run at once. A warm page costs the lookup alone. On a fake clock
// CPU takes no time, so the elapsed time is exactly the round trips on the
// critical path: a read, lookup or recheck that waited for another, or a page
// that read its blobs in more than one wave, would add one.
func TestColdHydrationCostsOneRoundTripPerStage(t *testing.T) {
	const sqlRTT, storeRTT = 4 * time.Millisecond, 10 * time.Millisecond
	scope := corpus.Scope{Organization: "org", Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}
	for _, tc := range []struct {
		name               string
		searches, pageSize int
		shared, resident   bool
		want               time.Duration
		reads, rechecks    int64
	}{
		{name: "one document", searches: 1, pageSize: 1, want: 2*sqlRTT + storeRTT, reads: 1, rechecks: 1},
		{name: "20 documents", searches: 1, pageSize: 20, want: 2*sqlRTT + storeRTT, reads: 20, rechecks: 1},
		{name: "50 documents", searches: 1, pageSize: 50, want: 2*sqlRTT + storeRTT, reads: 50, rechecks: 1},
		{name: "4 concurrent searches of 10 documents", searches: 4, pageSize: 10, want: 2*sqlRTT + storeRTT, reads: 40, rechecks: 4},
		{name: "4 concurrent searches of the same 10 documents", searches: 4, pageSize: 10, shared: true, want: 2*sqlRTT + storeRTT, reads: 10, rechecks: 4},
		{name: "20 resident documents", searches: 1, pageSize: 20, resident: true, want: sqlRTT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				corp := newRTTCorpus(tc.searches, tc.pageSize, 4<<10)
				pages := corp.pages
				if tc.shared {
					pages = [][]content.Candidate{pages[0], pages[0], pages[0], pages[0]}
				}
				svc := content.Service{Baseline: rttBaseline{corp.repo, sqlRTT}, Blobs: rttBlobs{corp.blobs, storeRTT}, BlobCache: content.NewHydrationBlobCache(content.DefaultHydrationBlobCacheBytes)}
				if tc.resident {
					if _, err := hydratePages(svc, scope, pages); err != nil {
						t.Fatal(err)
					}
					corp.blobs.reads.Store(0)
					corp.repo.rechecks.Store(0)
				}
				start := time.Now()
				got, err := hydratePages(svc, scope, pages)
				elapsed := time.Since(start)
				if err != nil {
					t.Fatal(err)
				}
				for i, n := range got {
					if n != len(pages[i]) {
						t.Fatalf("search %d hydrated %d of %d candidates", i, n, len(pages[i]))
					}
				}
				if elapsed != tc.want {
					t.Errorf("hydration took %v, want %v", elapsed, tc.want)
				}
				if reads, rechecks := corp.blobs.reads.Load(), corp.repo.rechecks.Load(); reads != tc.reads || rechecks != tc.rechecks {
					t.Errorf("%d reads and %d rechecks, want %d and %d", reads, rechecks, tc.reads, tc.rechecks)
				}
			})
		})
	}
}

// BenchmarkHydrateColdRTT hydrates search pages whose blobs are all absent
// from the blob cache, with simulated Postgres and object-store round trips,
// so it measures the critical path of a cold hydration rather than its CPU:
// one lookup, one wave of concurrent reads, one recheck.
//
//	docs-20, docs-50   one search of 20 or 50 distinct cold documents
//	burst-4x10         four concurrent searches of 10 distinct cold documents
//	burst-4x10-shared  four concurrent searches of the same 10 cold documents
//	warm-20            the same 20 documents once resident (no reads, no recheck)
//
// Run with:
//
//	go test -run='^$' -bench=BenchmarkHydrateColdRTT -benchtime=30x -count=5 ./internal/content/
func BenchmarkHydrateColdRTT(b *testing.B) {
	const articleBytes = 16 << 10
	scope := corpus.Scope{Organization: "bench-org", Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}
	for _, rtt := range []struct{ sql, store time.Duration }{
		{4 * time.Millisecond, 5 * time.Millisecond},
		{4 * time.Millisecond, 10 * time.Millisecond},
		{4 * time.Millisecond, 15 * time.Millisecond},
	} {
		b.Run(fmt.Sprintf("sql-%dms/s3-%dms", rtt.sql.Milliseconds(), rtt.store.Milliseconds()), func(b *testing.B) {
			for _, sc := range []struct {
				name        string
				searches    int
				pageSize    int
				shared, hot bool
			}{
				{"docs-20", 1, 20, false, false},
				{"docs-50", 1, 50, false, false},
				{"burst-4x10", 4, 10, false, false},
				{"burst-4x10-shared", 4, 10, true, false},
				{"warm-20", 1, 20, false, true},
			} {
				b.Run(sc.name, func(b *testing.B) {
					corp := newRTTCorpus(sc.searches, sc.pageSize, articleBytes)
					repo := rttBaseline{corp.repo, rtt.sql}
					blobs := rttBlobs{corp.blobs, rtt.store}
					pages := corp.pages
					if sc.shared {
						pages = [][]content.Candidate{pages[0], pages[0], pages[0], pages[0]}
					}
					newService := func() content.Service {
						return content.Service{Baseline: repo, Blobs: blobs, BlobCache: content.NewHydrationBlobCache(content.DefaultHydrationBlobCacheBytes)}
					}
					run := func(svc content.Service) {
						if _, err := hydratePages(svc, scope, pages); err != nil {
							b.Error(err)
						}
					}
					warm := newService()
					if sc.hot {
						run(warm)
					}
					corp.blobs.reads.Store(0)
					corp.repo.lookups.Store(0)
					corp.repo.rechecks.Store(0)
					b.ReportAllocs()
					b.ResetTimer()
					for range b.N {
						svc := warm
						if !sc.hot {
							b.StopTimer()
							svc = newService()
							b.StartTimer()
						}
						run(svc)
					}
					b.StopTimer()
					n := float64(b.N)
					b.ReportMetric(float64(corp.repo.lookups.Load())/n, "lookups/op")
					b.ReportMetric(float64(corp.blobs.reads.Load())/n, "reads/op")
					b.ReportMetric(float64(corp.repo.rechecks.Load())/n, "rechecks/op")
				})
			}
		})
	}
}

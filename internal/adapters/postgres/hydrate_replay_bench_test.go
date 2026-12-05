package postgres_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

type hydrationReplayTimer struct {
	rtt                                   time.Duration
	exchanges, exports, lookups, rechecks atomic.Int64
	snapshot, query, acquire, recheck     atomic.Int64
	gets, bytes, blob, excerpt, cut       atomic.Int64
}

type hydrationReplayQuery struct {
	start time.Time
	dest  *atomic.Int64
}

type hydrationReplayQueryKey struct{}
type hydrationReplayAcquireKey struct{}

func (m *hydrationReplayTimer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	m.exchanges.Add(1)
	var dest *atomic.Int64
	switch {
	case strings.Contains(d.SQL, "hits AS MATERIALIZED"):
		m.lookups.Add(1)
		dest = &m.query
	case strings.Contains(d.SQL, "SELECT c.n,r.corpus_id"):
		m.rechecks.Add(1)
		dest = &m.recheck
	case strings.Contains(d.SQL, "SET TRANSACTION SNAPSHOT"), d.SQL == "ROLLBACK":
		dest = &m.snapshot
	case strings.HasPrefix(d.SQL, "BEGIN"), strings.Contains(d.SQL, "pg_export_snapshot()"):
		m.exports.Add(1)
		dest = &m.snapshot
	}
	return m.startExchange(ctx, dest)
}

func (*hydrationReplayTimer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if q := ctx.Value(hydrationReplayQueryKey{}).(hydrationReplayQuery); q.dest != nil {
		q.dest.Add(int64(time.Since(q.start)))
	}
}

func (m *hydrationReplayTimer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	m.exchanges.Add(1)
	m.exports.Add(1)
	return m.startExchange(ctx, &m.snapshot)
}

func (m *hydrationReplayTimer) startExchange(ctx context.Context, dest *atomic.Int64) context.Context {
	start := time.Now()
	if m.rtt > 0 {
		timer := time.NewTimer(m.rtt)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
		}
	}
	return context.WithValue(ctx, hydrationReplayQueryKey{}, hydrationReplayQuery{start, dest})
}
func (*hydrationReplayTimer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}
func (m *hydrationReplayTimer) TraceBatchEnd(ctx context.Context, conn *pgx.Conn, _ pgx.TraceBatchEndData) {
	m.TraceQueryEnd(ctx, conn, pgx.TraceQueryEndData{})
}

func (*hydrationReplayTimer) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	return context.WithValue(ctx, hydrationReplayAcquireKey{}, time.Now())
}
func (m *hydrationReplayTimer) TraceAcquireEnd(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireEndData) {
	m.acquire.Add(int64(time.Since(ctx.Value(hydrationReplayAcquireKey{}).(time.Time))))
}

func (*hydrationReplayTimer) OnStart(context.Context, sdktrace.ReadWriteSpan) {}
func (*hydrationReplayTimer) Shutdown(context.Context) error                  { return nil }
func (*hydrationReplayTimer) ForceFlush(context.Context) error                { return nil }
func (m *hydrationReplayTimer) OnEnd(span sdktrace.ReadOnlySpan) {
	if span.Name() != "content.hydrate.excerpts" {
		return
	}
	m.excerpt.Add(int64(span.EndTime().Sub(span.StartTime())))
	for _, attr := range span.Attributes() {
		if attr.Key == "quivr.excerpt.cut_ns" {
			m.cut.Add(attr.Value.AsInt64())
		}
	}
}

type hydrationReplayBlobs struct {
	content.Blobs
	url    string
	client *http.Client
	m      *hydrationReplayTimer
}

func (s hydrationReplayBlobs) Read(ctx context.Context, blob content.Blob) ([]byte, error) {
	start := time.Now()
	defer func() { s.m.blob.Add(int64(time.Since(start))) }()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url+"/"+blob.Key, nil)
	if err != nil {
		return nil, err
	}
	s.m.gets.Add(1)
	res, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, content.ErrArtifactMissing
	}
	if res.ContentLength != blob.Size {
		return nil, content.ErrArtifactCorrupt
	}
	data := make([]byte, blob.Size)
	n, err := io.ReadFull(content.VerifiedReader(res.Body, blob), data)
	s.m.bytes.Add(int64(n))
	return data, err
}

// BenchmarkHydrateMultiLegReplay replays two batches from four ranked legs
// with shared candidates, inline leads, and an enforced ACL. It uses real SQL
// with four pool connections available for sharding and a loopback canonical
// object server. Cold and warm refer to Quivr's blob cache. Dependency timing
// sums work across concurrent shards/reads, while p50/p95 are wall time.
// QUIVR_HYDRATION_REPLAY_RTT optionally adds a fixed delay to each traced SQL
// execution or batch, to distinguish savings on a remote connection from
// loopback CPU. Counts exclude connection setup and statement preparation.
func BenchmarkHydrateMultiLegReplay(b *testing.B) {
	var rtt time.Duration
	if raw := os.Getenv("QUIVR_HYDRATION_REPLAY_RTT"); raw != "" {
		var err error
		rtt, err = time.ParseDuration(raw)
		if err != nil || rtt < 0 {
			b.Fatalf("invalid QUIVR_HYDRATION_REPLAY_RTT %q", raw)
		}
	}
	ctx := visibility.WithPrincipals(b.Context(), []string{"reader"})
	pool := adapterPool(b, ctx)
	f := newLeadFixture(b, ctx, pool, 30)
	if _, err := pool.Exec(ctx, `UPDATE records SET record_acl=CASE WHEN id=$2
		THEN ARRAY['other'] ELSE ARRAY['reader'] END WHERE organization=$1`, f.org, f.records[0].id); err != nil {
		b.Fatal(err)
	}
	all := f.candidates(true)
	var waves [][]content.Candidate
	for _, start := range []int{0, 36} {
		seen := map[string]bool{}
		var wave []content.Candidate
		for leg := range 4 {
			offset := start + 9*leg
			for _, c := range all[offset : offset+10] {
				if !seen[c.SegmentID] {
					seen[c.SegmentID] = true
					wave = append(wave, c)
				}
			}
		}
		waves = append(waves, wave)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := f.objects.Read(r.Context(), content.Blob{Key: strings.TrimPrefix(r.URL.Path, "/")})
		if err != nil {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}))
	defer server.Close()
	server.Client().Transport.(*http.Transport).MaxIdleConnsPerHost = 16

	// A single PostgreSQL statement provides the parity reference (sharding
	// requires at least eight pool slots). The comparison is outside timing.
	cfg := pool.Config().Copy()
	cfg.MaxConns = 4
	single, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer single.Close()
	ref := content.Service{Baseline: postgres.ProjectionStore{Pool: single}, Blobs: f.objects}
	want := make([]map[int]content.Hydrated, len(waves))
	for i, cs := range waves {
		want[i], err = ref.Hydrate(ctx, f.scope, cs)
		if err != nil {
			b.Fatal(err)
		}
	}
	if len(want[0]) != len(waves[0])-len(f.records[0].segments) || len(want[1]) != len(waves[1]) {
		b.Fatal("fixture must exclude exactly one record by ACL")
	}

	for _, mode := range []string{"cold", "warm"} {
		b.Run(mode, func(b *testing.B) {
			metrics := &hydrationReplayTimer{rtt: rtt}
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(metrics))
			ctx, span := provider.Tracer("quivr").Start(ctx, "hydrate.replay")
			defer span.End()

			cfg := pool.Config().Copy()
			cfg.MaxConns = 16
			cfg.ConnConfig.Tracer = metrics
			observed, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				b.Fatal(err)
			}
			defer observed.Close()
			reader := content.Service{
				Baseline: postgres.ProjectionStore{Pool: observed},
				Blobs:    hydrationReplayBlobs{f.objects, server.URL, server.Client(), metrics},
			}
			const cacheBytes = 4 << 20
			reader.BlobCache = content.NewHydrationBlobCache(cacheBytes)
			run := func(check bool) {
				for i, cs := range waves {
					got, err := reader.Hydrate(ctx, f.scope, cs)
					if err != nil || len(got) != len(want[i]) || (check && !reflect.DeepEqual(got, want[i])) {
						b.Fatalf("wave %d: got %d candidates, want %d with exact hydration parity: %v", i, len(got), len(want[i]), err)
					}
				}
			}
			run(true)
			*metrics = hydrationReplayTimer{rtt: rtt}
			samples := make([]time.Duration, b.N)
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				if mode == "cold" {
					b.StopTimer()
					reader.BlobCache = content.NewHydrationBlobCache(cacheBytes)
					b.StartTimer()
				}
				start := time.Now()
				run(false)
				samples[i] = time.Since(start)
			}
			b.StopTimer()
			slices.Sort(samples)
			b.ReportMetric(float64(samples[(len(samples)+1)/2-1].Nanoseconds())/1000, "p50_us")
			b.ReportMetric(float64(samples[(95*len(samples)+99)/100-1].Nanoseconds())/1000, "p95_us")
			for _, m := range []struct {
				unit  string
				value *atomic.Int64
				scale float64
			}{
				{"pg_exchange/op", &metrics.exchanges, 1}, {"export_exchange/op", &metrics.exports, 1},
				{"lookup/op", &metrics.lookups, 1}, {"recheck/op", &metrics.rechecks, 1},
				{"pg_lookup_us/op", &metrics.query, 1000}, {"pg_snapshot_us/op", &metrics.snapshot, 1000},
				{"pool_acquire_us/op", &metrics.acquire, 1000}, {"recheck_us/op", &metrics.recheck, 1000},
				{"blob_get/op", &metrics.gets, 1}, {"blob_B/op", &metrics.bytes, 1}, {"blob_us/op", &metrics.blob, 1000},
				{"excerpt_us/op", &metrics.excerpt, 1000}, {"slice_us/op", &metrics.cut, 1000},
			} {
				b.ReportMetric(float64(m.value.Load())/float64(b.N)/m.scale, m.unit)
			}
		})
	}
}

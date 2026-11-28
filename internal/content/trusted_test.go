package content

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// storedVersions is a VersionReader over StoredVersions keyed by Version ID.
type storedVersions struct {
	byID         map[string]StoredVersion
	batchReads   atomic.Int32
	versionReads atomic.Int32
}

func (s *storedVersions) Version(_ context.Context, _, recordID, id string) (StoredVersion, error) {
	s.versionReads.Add(1)
	v, ok := s.byID[id]
	if !ok || v.RecordID != recordID {
		return StoredVersion{}, corpus.ErrNotFound
	}
	return v, nil
}

// CanonicalVersions omits absent Versions and leaves the non-canonical fields
// zero, as VersionStore does.
func (s *storedVersions) CanonicalVersions(_ context.Context, _ string, ids []string) ([]StoredVersion, error) {
	s.batchReads.Add(1)
	seen := map[string]bool{}
	var out []StoredVersion
	for _, id := range ids {
		v, ok := s.byID[id]
		if !ok || seen[id] {
			continue
		}
		seen[id] = true
		v.TextBlob, v.Availability, v.Processing, v.Diagnostics = Blob{}, Availability{}, Processing{}, nil
		out = append(out, v)
	}
	return out, nil
}

// plainVersions hides CanonicalVersions, as a VersionReader without batched
// reads does.
type plainVersions struct{ VersionReader }

// keyedBlobs counts reads by key and fails the keys it is told to.
type keyedBlobs struct {
	countingBlobs
	readKeys sync.Map
	fail     map[string]error
}

func (k *keyedBlobs) Read(ctx context.Context, b Blob) ([]byte, error) {
	n, _ := k.readKeys.LoadOrStore(b.Key, new(atomic.Int32))
	n.(*atomic.Int32).Add(1)
	if err := k.fail[b.Key]; err != nil {
		return nil, err
	}
	return k.countingBlobs.Read(ctx, b)
}

func (k *keyedBlobs) readsOf(b Blob) int32 {
	n, ok := k.readKeys.Load(b.Key)
	if !ok {
		return 0
	}
	return n.(*atomic.Int32).Load()
}

// putVersion publishes a Version's Manifest and normalized text objects.
func putVersion(t testing.TB, blobs Blobs, corpusID, id, text string) StoredVersion {
	t.Helper()
	ctx := context.Background()
	m := Manifest{Kind: "manifest", Parts: []Part{{Key: "body", Role: "body", Content: Text{Kind: "text", Text: text}}}}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := blobs.Put(ctx, "org", raw)
	if err != nil {
		t.Fatal(err)
	}
	normalized, err := blobs.Put(ctx, "org", []byte(NormalizedText(m)))
	if err != nil {
		t.Fatal(err)
	}
	accepted := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	return StoredVersion{RecordACL: []string{"group:readers"}, SourceMediaType: "text/markdown", RecordID: "record-" + id, ID: id, CorpusID: corpusID, AcceptedAt: &accepted,
		Steps: Steps{Accepted: &accepted, Materialized: &accepted}, ManifestBlob: manifest, TextBlob: normalized,
		Provenance: map[string]any{"source": id}, Extensions: Extensions{"example.tags": {SchemaVersion: "1", Data: map[string]any{"tags": "a"}}},
		Availability: Availability{State: "retrieval_ready", Current: true, Searchable: true}, Processing: Processing{State: "idle"}}
}

// TrustedVersionsContent reads many Versions' canonical content with one
// metadata read and one verified Manifest read each, skipping the normalized
// text object. It returns what TrustedVersion returns for each, except the
// fields it documents as unread, and omits whatever TrustedVersion would
// classify: missing, outside the Corpus, or a missing or corrupt Manifest.
func TestTrustedVersionsContentMatchesTrustedVersion(t *testing.T) {
	ctx := context.Background()
	blobs := &keyedBlobs{fail: map[string]error{}}
	versions := &storedVersions{byID: map[string]StoredVersion{}}
	var good []string
	for i := range 4 {
		id := "good-" + strconv.Itoa(i)
		versions.byID[id] = putVersion(t, blobs, "corpus", id, "text of "+id)
		good = append(good, id)
	}
	versions.byID["elsewhere"] = putVersion(t, blobs, "other-corpus", "elsewhere", "other text")
	missing := putVersion(t, blobs, "corpus", "missing", "missing text")
	blobs.fail[missing.ManifestBlob.Key] = ErrArtifactMissing
	versions.byID["missing"] = missing
	corrupt := putVersion(t, blobs, "corpus", "corrupt", "corrupt text")
	blobs.fail[corrupt.ManifestBlob.Key] = ErrArtifactCorrupt
	versions.byID["corrupt"] = corrupt
	undecodable := putVersion(t, blobs, "corpus", "undecodable", "undecodable text")
	undecodable.ManifestBlob, _ = blobs.Put(ctx, "org", []byte("not a manifest"))
	versions.byID["undecodable"] = undecodable
	svc := Service{Versions: versions, Blobs: blobs}

	ids := append([]string{"unknown", "elsewhere", "missing", "corrupt", "undecodable", good[0]}, good...)
	got, err := svc.TrustedVersionsContent(ctx, "org", "corpus", ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(good) || versions.batchReads.Load() != 1 || versions.versionReads.Load() != 0 {
		t.Fatalf("got %d Versions with %d batched and %d single reads, want %d with 1 and 0", len(got), versions.batchReads.Load(), versions.versionReads.Load(), len(good))
	}
	for _, id := range good {
		v := versions.byID[id]
		if blobs.readsOf(v.ManifestBlob) != 1 || blobs.readsOf(v.TextBlob) != 0 {
			t.Fatalf("%s: read its Manifest %d times and its text %d times, want 1 and 0", id, blobs.readsOf(v.ManifestBlob), blobs.readsOf(v.TextBlob))
		}
		want, err := svc.TrustedVersion(ctx, "org", "corpus", v.RecordID, id)
		if err != nil {
			t.Fatal(err)
		}
		want.Availability, want.Processing, want.Diagnostics, want.Relations = Availability{}, Processing{}, nil, nil
		if !reflect.DeepEqual(got[id], want) {
			t.Fatalf("%s:\n got %+v\nwant %+v", id, got[id], want)
		}
	}
	if blobs.readsOf(versions.byID["elsewhere"].ManifestBlob) != 0 {
		t.Fatal("read a Version outside the Corpus")
	}
	for _, id := range []string{"unknown", "elsewhere"} {
		if _, err := svc.TrustedVersion(ctx, "org", "corpus", "record-"+id, id); !errors.Is(err, corpus.ErrNotFound) {
			t.Fatalf("%s: TrustedVersion %v, want not found", id, err)
		}
	}

	// An unavailable object store fails the batch rather than hiding Versions.
	blobs.fail[versions.byID[good[2]].ManifestBlob.Key] = errors.New("object store unavailable")
	if _, err := svc.TrustedVersionsContent(ctx, "org", "corpus", good); err == nil {
		t.Fatal("transient read failure omitted a Version")
	}

	// Cancellation fails the batch rather than returning the Versions read so far.
	delete(blobs.fail, versions.byID[good[2]].ManifestBlob.Key)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if got, err := svc.TrustedVersionsContent(cancelled, "org", "corpus", good); !errors.Is(err, context.Canceled) || got != nil {
		t.Fatalf("cancelled batch returned %d Versions, %v", len(got), err)
	}

	// Without batched reads, or without IDs, nothing is read.
	before := versions.batchReads.Load()
	for _, tc := range []struct {
		svc Service
		ids []string
	}{{Service{Versions: plainVersions{versions}, Blobs: blobs}, good}, {svc, nil}} {
		got, err := tc.svc.TrustedVersionsContent(ctx, "org", "corpus", tc.ids)
		if err != nil || got == nil || len(got) != 0 {
			t.Fatalf("got %v, %v; want an empty result", got, err)
		}
	}
	if versions.batchReads.Load() != before {
		t.Fatal("read Versions it could not return")
	}
}

// gatedBlobs holds every read until released, recording the most in flight.
type gatedBlobs struct {
	Blobs
	release           chan struct{}
	inFlight, maxSeen atomic.Int32
	completed         atomic.Int32
}

func (g *gatedBlobs) Read(ctx context.Context, b Blob) ([]byte, error) {
	n := g.inFlight.Add(1)
	for seen := g.maxSeen.Load(); n > seen && !g.maxSeen.CompareAndSwap(seen, n); seen = g.maxSeen.Load() {
	}
	defer g.inFlight.Add(-1)
	select {
	case <-g.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	g.completed.Add(1)
	return g.Blobs.Read(ctx, b)
}

// Manifest reads run concurrently but bounded.
func TestTrustedVersionsContentBoundsConcurrentReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &countingBlobs{}
		versions := &storedVersions{byID: map[string]StoredVersion{}}
		ids := make([]string, 4*trustedVersionsReadConcurrency)
		for i := range ids {
			ids[i] = "v" + strconv.Itoa(i)
			versions.byID[ids[i]] = putVersion(t, store, "corpus", ids[i], "text "+ids[i])
		}
		blobs := &gatedBlobs{Blobs: store, release: make(chan struct{})}
		type result struct {
			n   int
			err error
		}
		done := make(chan result, 1)
		go func() {
			got, err := Service{Versions: versions, Blobs: blobs}.TrustedVersionsContent(t.Context(), "org", "corpus", ids)
			done <- result{len(got), err}
		}()
		synctest.Wait()
		if n := blobs.inFlight.Load(); n != trustedVersionsReadConcurrency {
			t.Fatalf("%d reads in flight, want %d", n, trustedVersionsReadConcurrency)
		}
		close(blobs.release)
		r := <-done
		if r.err != nil || r.n != len(ids) || blobs.maxSeen.Load() != trustedVersionsReadConcurrency || blobs.completed.Load() != int32(len(ids)) {
			t.Fatalf("got %d Versions (%v), at most %d reads in flight, %d completed", r.n, r.err, blobs.maxSeen.Load(), blobs.completed.Load())
		}
	})
}

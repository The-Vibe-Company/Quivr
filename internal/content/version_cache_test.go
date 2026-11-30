package content

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

func versionReadScope(org string) corpus.Scope {
	return corpus.Scope{Organization: org, Actions: []string{"content:read"}, Corpora: []string{"*"}}
}

// Version reads its immutable Manifest and text Blobs through BlobCache: a
// repeated read answers the same Version without reading either Blob again.
func TestVersionReadsBlobsThroughBlobCache(t *testing.T) {
	ctx := context.Background()
	blobs := &keyedBlobs{fail: map[string]error{}}
	stored := putVersion(t, blobs, "corpus", "v1", "cached text")
	versions := &storedVersions{byID: map[string]StoredVersion{"v1": stored}}
	svc := Service{Versions: versions, Blobs: blobs, BlobCache: NewHydrationBlobCache(DefaultHydrationBlobCacheBytes)}
	uncached := Service{Versions: versions, Blobs: &keyedBlobs{countingBlobs: countingBlobs{objects: blobs.objects}, fail: map[string]error{}}}

	want, err := uncached.Version(ctx, versionReadScope("org"), stored.RecordID, "v1")
	if err != nil {
		t.Fatal(err)
	}
	first, err := svc.Version(ctx, versionReadScope("org"), stored.RecordID, "v1")
	if err != nil {
		t.Fatal(err)
	}
	if blobs.readsOf(stored.ManifestBlob) != 1 || blobs.readsOf(stored.TextBlob) != 1 {
		t.Fatalf("cold read: manifest read %d times, text %d; want 1 each", blobs.readsOf(stored.ManifestBlob), blobs.readsOf(stored.TextBlob))
	}
	for range 3 {
		again, err := svc.Version(ctx, versionReadScope("org"), stored.RecordID, "v1")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(again, want) || !reflect.DeepEqual(first, want) {
			t.Fatalf("cached Version differs from an uncached read:\n got %+v\nwant %+v", again, want)
		}
	}
	if blobs.readsOf(stored.ManifestBlob) != 1 || blobs.readsOf(stored.TextBlob) != 1 {
		t.Fatalf("warm reads re-read Blobs: manifest %d, text %d; want 1 each", blobs.readsOf(stored.ManifestBlob), blobs.readsOf(stored.TextBlob))
	}
	if versions.versionReads.Load() != 5 {
		t.Fatalf("metadata read %d times, want once per Version read: the cache must never answer access or currentness", versions.versionReads.Load())
	}
	if got := svc.BlobCache.Stats().Entries; got != 2 {
		t.Fatalf("cache holds %d entries, want the Manifest and the text", got)
	}
}

// Without a BlobCache every Version read goes to Blob storage, as before.
func TestVersionWithoutBlobCacheReadsEveryTime(t *testing.T) {
	ctx := context.Background()
	blobs := &keyedBlobs{fail: map[string]error{}}
	stored := putVersion(t, blobs, "corpus", "v1", "text")
	svc := Service{Versions: &storedVersions{byID: map[string]StoredVersion{"v1": stored}}, Blobs: blobs}
	for range 2 {
		if _, err := svc.Version(ctx, versionReadScope("org"), stored.RecordID, "v1"); err != nil {
			t.Fatal(err)
		}
	}
	if blobs.readsOf(stored.ManifestBlob) != 2 || blobs.readsOf(stored.TextBlob) != 2 {
		t.Fatalf("manifest read %d times, text %d; want 2 each", blobs.readsOf(stored.ManifestBlob), blobs.readsOf(stored.TextBlob))
	}
}

// tamperingBlobs returns other bytes than recorded for one key, as a Blob
// store that does not verify its reads could.
type tamperingBlobs struct {
	countingBlobs
	key  string
	with []byte
}

func (b *tamperingBlobs) Read(ctx context.Context, blob Blob) ([]byte, error) {
	data, err := b.countingBlobs.Read(ctx, blob)
	if err == nil && blob.Key == b.key {
		return bytes.Clone(b.with), nil
	}
	return data, err
}

// Only bytes matching the recorded size and SHA-256 are admitted: tampered
// text fails the read and is never cached, so the next read goes to storage.
func TestVersionNeverCachesUnverifiedBlobs(t *testing.T) {
	ctx := context.Background()
	blobs := &tamperingBlobs{}
	stored := putVersion(t, blobs, "corpus", "v1", "genuine")
	blobs.key, blobs.with = stored.TextBlob.Key, []byte("forged!")
	svc := Service{Versions: &storedVersions{byID: map[string]StoredVersion{"v1": stored}}, Blobs: blobs, BlobCache: NewHydrationBlobCache(DefaultHydrationBlobCacheBytes)}
	for range 2 {
		if _, err := svc.Version(ctx, versionReadScope("org"), stored.RecordID, "v1"); err == nil || err.Error() != "canonical artifact mismatch" {
			t.Fatalf("got %v, want a canonical artifact mismatch", err)
		}
	}
	// The verified Manifest is read once; the forged text on every attempt.
	if blobs.reads != 3 {
		t.Fatalf("%d Blob reads, want 3: the forged text must not be cached", blobs.reads)
	}
	if got := svc.BlobCache.Stats().Entries; got != 1 {
		t.Fatalf("cache holds %d entries, want only the verified Manifest", got)
	}
}

// A cached Blob of one Organization never answers another's read, even under
// the same object key.
func TestVersionBlobCacheIsPerOrganization(t *testing.T) {
	ctx := context.Background()
	blobs := &keyedBlobs{fail: map[string]error{}}
	stored := putVersion(t, blobs, "corpus", "v1", "text")
	svc := Service{Versions: &storedVersions{byID: map[string]StoredVersion{"v1": stored}}, Blobs: blobs, BlobCache: NewHydrationBlobCache(DefaultHydrationBlobCacheBytes)}
	for _, org := range []string{"org", "other-org", "org"} {
		if _, err := svc.Version(ctx, versionReadScope(org), stored.RecordID, "v1"); err != nil {
			t.Fatal(err)
		}
	}
	if blobs.readsOf(stored.ManifestBlob) != 2 || blobs.readsOf(stored.TextBlob) != 2 {
		t.Fatalf("manifest read %d times, text %d; want once per Organization", blobs.readsOf(stored.ManifestBlob), blobs.readsOf(stored.TextBlob))
	}
}

// outageBlobs fails reads of one key while down is set.
type outageBlobs struct {
	keyedBlobs
	key  string
	down atomic.Bool
	err  error
}

func (b *outageBlobs) Read(ctx context.Context, blob Blob) ([]byte, error) {
	if blob.Key == b.key && b.down.Load() {
		b.readKeys.LoadOrStore(blob.Key, new(atomic.Int32))
		n, _ := b.readKeys.Load(blob.Key)
		n.(*atomic.Int32).Add(1)
		return nil, b.err
	}
	return b.keyedBlobs.Read(ctx, blob)
}

// A failed Blob read fails the Version and leaves nothing cached for it.
func TestVersionBlobReadFailureIsNotCached(t *testing.T) {
	ctx := context.Background()
	blobs := &outageBlobs{keyedBlobs: keyedBlobs{fail: map[string]error{}}, err: errors.New("blob storage unavailable")}
	stored := putVersion(t, blobs, "corpus", "v1", "text")
	blobs.key = stored.ManifestBlob.Key
	blobs.down.Store(true)
	svc := Service{Versions: &storedVersions{byID: map[string]StoredVersion{"v1": stored}}, Blobs: blobs, BlobCache: NewHydrationBlobCache(DefaultHydrationBlobCacheBytes)}
	if _, err := svc.Version(ctx, versionReadScope("org"), stored.RecordID, "v1"); !errors.Is(err, blobs.err) {
		t.Fatalf("got %v, want the Manifest read failure", err)
	}
	blobs.down.Store(false)
	if _, err := svc.Version(ctx, versionReadScope("org"), stored.RecordID, "v1"); err != nil {
		t.Fatalf("read after recovery: %v", err)
	}
	if blobs.readsOf(stored.ManifestBlob) != 2 {
		t.Fatalf("manifest read %d times, want 2: a failure must not be cached", blobs.readsOf(stored.ManifestBlob))
	}
}

// Concurrent cold reads of one Version share one read of each Blob.
func TestVersionConcurrentColdReadsShareBlobReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &keyedBlobs{fail: map[string]error{}}
		stored := putVersion(t, store, "corpus", "v1", "shared text")
		blobs := &gatedBlobs{Blobs: store, release: make(chan struct{})}
		svc := Service{Versions: &storedVersions{byID: map[string]StoredVersion{"v1": stored}}, Blobs: blobs, BlobCache: NewHydrationBlobCache(DefaultHydrationBlobCacheBytes)}
		const readers = 8
		errs := make(chan error, readers)
		var wg sync.WaitGroup
		for range readers {
			wg.Go(func() {
				_, err := svc.Version(t.Context(), versionReadScope("org"), stored.RecordID, "v1")
				errs <- err
			})
		}
		synctest.Wait()
		if n := blobs.inFlight.Load(); n != 2 {
			t.Fatalf("%d Blob reads in flight, want 2 shared ones", n)
		}
		close(blobs.release)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		if store.readsOf(stored.ManifestBlob) != 1 || store.readsOf(stored.TextBlob) != 1 {
			t.Fatalf("manifest read %d times, text %d; want 1 each", store.readsOf(stored.ManifestBlob), store.readsOf(stored.TextBlob))
		}
	})
}

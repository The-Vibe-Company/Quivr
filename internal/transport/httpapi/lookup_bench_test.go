package httpapi_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/transport/httpapi"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
)

// slowLookupStore adds one store round trip of latency to every Record and
// Version read and one object store round trip to every Blob read, as a
// remote database and object store would.
type slowLookupStore struct {
	*lookupStore
	latency, blobLatency time.Duration
}

func wait(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s slowLookupStore) Record(ctx context.Context, org, id string) (content.Record, error) {
	if err := wait(ctx, s.latency); err != nil {
		return content.Record{}, err
	}
	return s.lookupStore.Record(ctx, org, id)
}

func (s slowLookupStore) Version(ctx context.Context, org, recordID, id string) (content.StoredVersion, error) {
	if err := wait(ctx, s.latency); err != nil {
		return content.StoredVersion{}, err
	}
	return s.lookupStore.Version(ctx, org, recordID, id)
}

func (s slowLookupStore) Read(ctx context.Context, b content.Blob) ([]byte, error) {
	if err := wait(ctx, s.blobLatency); err != nil {
		return nil, err
	}
	return s.lookupStore.Read(ctx, b)
}

// slowBatchedLookupStore also reads many Records or Versions in one round
// trip, as the PostgreSQL adapter does.
type slowBatchedLookupStore struct{ slowLookupStore }

func (s slowBatchedLookupStore) RecordsByID(ctx context.Context, org string, ids []string) (map[string]content.Record, error) {
	if err := wait(ctx, s.latency); err != nil {
		return nil, err
	}
	out := map[string]content.Record{}
	for _, id := range ids {
		if r, err := s.lookupStore.Record(ctx, org, id); err == nil {
			out[id] = r
		}
	}
	return out, nil
}

func (s slowBatchedLookupStore) VersionsByID(ctx context.Context, org string, refs []content.VersionRef) (map[content.VersionRef]content.VersionRead, error) {
	if err := wait(ctx, s.latency); err != nil {
		return nil, err
	}
	out := map[content.VersionRef]content.VersionRead{}
	for _, ref := range refs {
		if v, err := s.lookupStore.Version(ctx, org, ref.RecordID, ref.ID); err == nil {
			out[ref] = content.VersionRead{Version: v}
		}
	}
	return out, nil
}

// BenchmarkLookupRecords50 reads one Explorer page (50 Records with their
// current Version) through POST /v0/records/lookup, with 2 ms per database
// read and 2 ms or 25 ms per object store read: per-entry single reads or
// batched reads, cold (no Blob cache) or warm (Blobs cached).
func BenchmarkLookupRecords50(b *testing.B) {
	_, store := lookupHandler(b)
	entries := make([]map[string]string, 0, 50)
	for i := range 50 {
		record, version := fmt.Sprintf("rec-b%d", i), fmt.Sprintf("ver-b%d", i)
		store.add(b, "corpus", record, version, fmt.Sprintf("text %d", i))
		entries = append(entries, map[string]string{"record_id": record, "version_id": version})
	}
	keys := map[string]corpus.Scope{"reader": {Organization: "org", Actions: []string{"content:read"}, Corpora: []string{"corpus"}}}
	body := map[string]any{"items": entries}
	for _, blob := range []time.Duration{2 * time.Millisecond, 25 * time.Millisecond} {
		slow := slowLookupStore{lookupStore: store, latency: 2 * time.Millisecond, blobLatency: blob}
		for _, tc := range []struct {
			name  string
			reads interface {
				content.RecordReader
				content.VersionReader
			}
			warm bool
		}{
			{"single", slow, false},
			{"batched", slowBatchedLookupStore{slow}, false},
			{"batched-warm", slowBatchedLookupStore{slow}, true},
		} {
			b.Run(fmt.Sprintf("blob=%s/%s", blob, tc.name), func(b *testing.B) {
				svc := content.Service{RecordStore: tc.reads, Versions: tc.reads, Blobs: slow}
				if tc.warm {
					svc.BlobCache = content.NewHydrationBlobCache(content.DefaultHydrationBlobCacheBytes)
				}
				handler, err := httpapi.New(nil, svc, retrieval.Service{}, uploads.Service{}, keys, catalogCursorKey)
				if err != nil {
					b.Fatal(err)
				}
				if tc.warm {
					lookupCall(b, handler, "POST", "/v0/records/lookup", "reader", body, "")
				}
				for b.Loop() {
					status, out := lookupCall(b, handler, "POST", "/v0/records/lookup", "reader", body, "")
					if status != http.StatusOK || len(out["items"].([]any)) != len(entries) {
						b.Fatalf("lookup: %d %v", status, out)
					}
				}
			})
		}
	}
}

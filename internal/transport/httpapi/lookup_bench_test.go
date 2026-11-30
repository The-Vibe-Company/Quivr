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

// slowLookupStore adds one store round trip of latency to every Record,
// Version and Blob read, as a remote database and object store would.
type slowLookupStore struct {
	*lookupStore
	latency time.Duration
}

func (s slowLookupStore) wait(ctx context.Context) error {
	t := time.NewTimer(s.latency)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s slowLookupStore) Record(ctx context.Context, org, id string) (content.Record, error) {
	if err := s.wait(ctx); err != nil {
		return content.Record{}, err
	}
	return s.lookupStore.Record(ctx, org, id)
}

func (s slowLookupStore) Version(ctx context.Context, org, recordID, id string) (content.StoredVersion, error) {
	if err := s.wait(ctx); err != nil {
		return content.StoredVersion{}, err
	}
	return s.lookupStore.Version(ctx, org, recordID, id)
}

func (s slowLookupStore) Read(ctx context.Context, b content.Blob) ([]byte, error) {
	if err := s.wait(ctx); err != nil {
		return nil, err
	}
	return s.lookupStore.Read(ctx, b)
}

// BenchmarkLookupRecords50 reads one Explorer page (50 Records with their
// current Version) through POST /v0/records/lookup with 2 ms per store read.
func BenchmarkLookupRecords50(b *testing.B) {
	_, store := lookupHandler(b)
	entries := make([]map[string]string, 0, 50)
	for i := range 50 {
		record, version := fmt.Sprintf("rec-b%d", i), fmt.Sprintf("ver-b%d", i)
		store.add(b, "corpus", record, version, fmt.Sprintf("text %d", i))
		entries = append(entries, map[string]string{"record_id": record, "version_id": version})
	}
	slow := slowLookupStore{lookupStore: store, latency: 2 * time.Millisecond}
	keys := map[string]corpus.Scope{"reader": {Organization: "org", Actions: []string{"content:read"}, Corpora: []string{"corpus"}}}
	handler, err := httpapi.New(nil, content.Service{RecordStore: slow, Versions: slow, Blobs: slow}, retrieval.Service{}, uploads.Service{}, keys, catalogCursorKey)
	if err != nil {
		b.Fatal(err)
	}
	body := map[string]any{"items": entries}
	for b.Loop() {
		status, out := lookupCall(b, handler, "POST", "/v0/records/lookup", "reader", body, "")
		if status != http.StatusOK || len(out["items"].([]any)) != len(entries) {
			b.Fatalf("lookup: %d %v", status, out)
		}
	}
}

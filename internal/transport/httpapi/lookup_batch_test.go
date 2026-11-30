package httpapi_test

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/transport/httpapi"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

// batchedLookupStore adds the batched reads of the PostgreSQL adapter to
// lookupStore: each omits absent and invisible Records or Versions. It counts
// its calls, and fails or panics on demand.
type batchedLookupStore struct {
	*lookupStore
	recordBatches, versionBatches, singleReads atomic.Int32
	recordErr, versionErr                      error
	panicRecords                               bool
	// failVersions fails the named Versions alone, as an undecodable row.
	failVersions map[string]error
}

func (s *batchedLookupStore) Record(ctx context.Context, org, id string) (content.Record, error) {
	s.singleReads.Add(1)
	return s.lookupStore.Record(ctx, org, id)
}

func (s *batchedLookupStore) Version(ctx context.Context, org, recordID, id string) (content.StoredVersion, error) {
	s.singleReads.Add(1)
	return s.lookupStore.Version(ctx, org, recordID, id)
}

func (s *batchedLookupStore) RecordsByID(ctx context.Context, org string, ids []string) (map[string]content.Record, error) {
	s.recordBatches.Add(1)
	if s.panicRecords {
		panic("record batch bug")
	}
	if s.recordErr != nil {
		return nil, s.recordErr
	}
	out := map[string]content.Record{}
	for _, id := range ids {
		if r, err := s.lookupStore.Record(ctx, org, id); err == nil {
			out[id] = r
		}
	}
	return out, nil
}

func (s *batchedLookupStore) VersionsByID(ctx context.Context, org string, refs []content.VersionRef) (map[content.VersionRef]content.VersionRead, error) {
	s.versionBatches.Add(1)
	if s.versionErr != nil {
		return nil, s.versionErr
	}
	out := map[content.VersionRef]content.VersionRead{}
	for _, ref := range refs {
		if v, err := s.lookupStore.Version(ctx, org, ref.RecordID, ref.ID); err == nil {
			out[ref] = content.VersionRead{Version: v, Err: s.failVersions[ref.ID]}
		}
	}
	return out, nil
}

func batchedLookupHandler(t testing.TB) (http.Handler, *batchedLookupStore) {
	t.Helper()
	_, store := lookupHandler(t)
	batched := &batchedLookupStore{lookupStore: store}
	keys := map[string]corpus.Scope{
		"reader":    {Organization: "org", Actions: []string{"content:read"}, Corpora: []string{"corpus"}},
		"delegated": {Organization: "org", VisibilityMode: visibility.Enforce, Actions: []string{"content:read"}, Corpora: []string{"corpus"}},
	}
	handler, err := httpapi.New(nil, content.Service{RecordStore: batched, Versions: batched, Blobs: store, BlobCache: content.NewHydrationBlobCache(content.DefaultHydrationBlobCacheBytes)}, retrieval.Service{}, uploads.Service{}, keys, catalogCursorKey)
	if err != nil {
		t.Fatal(err)
	}
	return handler, batched
}

var lookupMix = []map[string]string{
	{"record_id": "rec-1", "version_id": "ver-1"},
	{"record_id": "rec-2"},
	{"record_id": "missing", "version_id": "ver-1"},
	{"record_id": "rec-other", "version_id": "ver-other"},
	{"record_id": "rec-secret", "version_id": "ver-secret"},
	{"record_id": "rec-1", "version_id": "ver-2"},
	{"record_id": "rec-2", "version_id": "ver-2"},
	{"record_id": "rec-1", "version_id": "ver-1"},
}

// With a store that reads in batches, each entry still answers exactly what
// the single reads of an unbatched store answer, for every caller, while the
// whole lookup costs one Record and one Version batch and no single read.
func TestLookupRecordsBatchedMatchesSingleReads(t *testing.T) {
	reference, _ := lookupHandler(t)
	for _, tc := range []struct{ key, principals string }{{"reader", ""}, {"delegated", "group:a"}, {"delegated", "group:b"}} {
		t.Run(tc.key+" "+tc.principals, func(t *testing.T) {
			handler, store := batchedLookupHandler(t)
			status, body := lookupCall(t, handler, "POST", "/v0/records/lookup", tc.key, map[string]any{"items": lookupMix}, tc.principals)
			want, wantBody := lookupCall(t, reference, "POST", "/v0/records/lookup", tc.key, map[string]any{"items": lookupMix}, tc.principals)
			if status != http.StatusOK || want != http.StatusOK {
				t.Fatalf("lookup: %d %v, reference %d %v", status, body, want, wantBody)
			}
			if got := uncorrelatedItems(body); !reflect.DeepEqual(got, uncorrelatedItems(wantBody)) {
				t.Fatalf("batched lookup:\n got %v\nwant %v", got, uncorrelatedItems(wantBody))
			}
			if r, v, s := store.recordBatches.Load(), store.versionBatches.Load(), store.singleReads.Load(); r != 1 || v != 1 || s != 0 {
				t.Fatalf("%d Record batches, %d Version batches, %d single reads; want 1, 1, 0", r, v, s)
			}
		})
	}
}

func uncorrelatedItems(body map[string]any) []any {
	items := body["items"].([]any)
	out := make([]any, len(items))
	for i, item := range items {
		m := map[string]any{}
		for k, v := range item.(map[string]any) {
			if e, ok := v.(map[string]any); ok && k == "error" {
				v = uncorrelated(e)
			}
			m[k] = v
		}
		out[i] = m
	}
	return out
}

// A failed batch fails exactly the entries that depend on it: a Version
// outage leaves Record-only entries answered, and a panicking batch answers
// its entries content_unavailable instead of crashing the process.
func TestLookupRecordsBatchFailures(t *testing.T) {
	unavailable := map[string]any{"code": "content_unavailable", "message": "content unavailable", "retryable": true}
	t.Run("version outage", func(t *testing.T) {
		handler, store := batchedLookupHandler(t)
		store.versionErr = errors.New("database unavailable")
		reference, _ := lookupHandler(t)
		status, body := lookupCall(t, handler, "POST", "/v0/records/lookup", "reader", map[string]any{"items": lookupMix}, "")
		if status != http.StatusOK {
			t.Fatalf("lookup: %d %v", status, body)
		}
		for i, item := range uncorrelatedItems(body) {
			entry := lookupMix[i]
			_, record := lookupCall(t, reference, "GET", "/v0/records/"+entry["record_id"], "reader", nil, "")
			got := item.(map[string]any)
			_, hasVersion := entry["version_id"]
			switch {
			case record["code"] != nil:
				if !reflect.DeepEqual(got["error"], uncorrelated(record)) {
					t.Fatalf("entry %d: got %v, want the Record's refusal %v", i, got, record)
				}
			case hasVersion:
				if !reflect.DeepEqual(got["error"], unavailable) || got["record"] != nil {
					t.Fatalf("entry %d: got %v, want content_unavailable", i, got)
				}
			default:
				if !reflect.DeepEqual(got["record"], record) {
					t.Fatalf("entry %d: got %v, want its Record", i, got)
				}
			}
		}
	})
	t.Run("one undecodable version", func(t *testing.T) {
		handler, store := batchedLookupHandler(t)
		store.failVersions = map[string]error{"ver-2": errors.New("undecodable provenance")}
		reference, _ := lookupHandler(t)
		status, body := lookupCall(t, handler, "POST", "/v0/records/lookup", "reader", map[string]any{"items": lookupMix}, "")
		_, wantBody := lookupCall(t, reference, "POST", "/v0/records/lookup", "reader", map[string]any{"items": lookupMix}, "")
		if status != http.StatusOK {
			t.Fatalf("lookup: %d %v", status, body)
		}
		got, want := uncorrelatedItems(body), uncorrelatedItems(wantBody)
		for i, entry := range lookupMix {
			if entry["record_id"] == "rec-2" && entry["version_id"] == "ver-2" {
				if !reflect.DeepEqual(got[i].(map[string]any)["error"], unavailable) {
					t.Fatalf("entry %d: got %v, want content_unavailable", i, got[i])
				}
				continue
			}
			if !reflect.DeepEqual(got[i], want[i]) {
				t.Fatalf("entry %d:\n got %v\nwant %v", i, got[i], want[i])
			}
		}
	})
	t.Run("record batch panic", func(t *testing.T) {
		handler, store := batchedLookupHandler(t)
		store.panicRecords = true
		status, body := lookupCall(t, handler, "POST", "/v0/records/lookup", "reader", map[string]any{"items": lookupMix}, "")
		if status != http.StatusOK {
			t.Fatalf("lookup: %d %v", status, body)
		}
		for i, item := range uncorrelatedItems(body) {
			want := map[string]any{"index": float64(i), "error": unavailable}
			if !reflect.DeepEqual(item, want) {
				t.Fatalf("entry %d: got %v, want %v", i, item, want)
			}
		}
	})
}

// Repeated lookups of the same Versions read their immutable Blobs once.
func TestLookupRecordsReadsBlobsThroughBlobCache(t *testing.T) {
	_, store := lookupHandler(t)
	blobs := &countingLookupBlobs{lookupStore: store}
	keys := map[string]corpus.Scope{"reader": {Organization: "org", Actions: []string{"content:read"}, Corpora: []string{"corpus"}}}
	handler, err := httpapi.New(nil, content.Service{RecordStore: store, Versions: store, Blobs: blobs, BlobCache: content.NewHydrationBlobCache(content.DefaultHydrationBlobCacheBytes)}, retrieval.Service{}, uploads.Service{}, keys, catalogCursorKey)
	if err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"items": []map[string]string{{"record_id": "rec-1", "version_id": "ver-1"}, {"record_id": "rec-2", "version_id": "ver-2"}}}
	var first map[string]any
	for i := range 3 {
		status, out := lookupCall(t, handler, "POST", "/v0/records/lookup", "reader", body, "")
		if status != http.StatusOK {
			t.Fatalf("lookup: %d %v", status, out)
		}
		if i == 0 {
			first = out
		} else if !reflect.DeepEqual(out, first) {
			t.Fatalf("warm lookup differs:\n got %v\nwant %v", out, first)
		}
	}
	if n := blobs.reads.Load(); n != 4 {
		t.Fatalf("%d Blob reads over three lookups, want 4: one per Manifest and text Blob", n)
	}
}

type countingLookupBlobs struct {
	*lookupStore
	reads atomic.Int32
}

func (b *countingLookupBlobs) Read(ctx context.Context, blob content.Blob) ([]byte, error) {
	b.reads.Add(1)
	return b.lookupStore.Read(ctx, blob)
}

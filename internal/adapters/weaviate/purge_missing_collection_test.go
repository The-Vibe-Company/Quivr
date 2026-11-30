package weaviate_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/adapters/weaviate"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

const retiredCollection = "QuivrTextV4"

// schemaProbeStore fails every batch purge with purgeStatus and answers the
// class lookup with schemaStatus, recording which paths were requested.
type schemaProbeStore struct {
	purgeStatus  int
	schemaStatus int

	mu    sync.Mutex
	paths []string
}

func (p *schemaProbeStore) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	p.mu.Lock()
	p.paths = append(p.paths, req.Method+" "+req.URL.Path)
	p.mu.Unlock()
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json")
	switch {
	case req.Method == http.MethodDelete && req.URL.Path == "/v1/batch/objects":
		rec.WriteHeader(p.purgeStatus)
		_, _ = rec.WriteString(`{"error":[{"message":"validate: failed to get class: ` + retiredCollection + `"}]}`)
	case req.Method == http.MethodGet && req.URL.Path == "/v1/schema/"+retiredCollection:
		rec.WriteHeader(p.schemaStatus)
		if p.schemaStatus == http.StatusOK {
			_, _ = rec.WriteString(`{"class":"` + retiredCollection + `"}`)
		}
	default:
		rec.WriteHeader(http.StatusTeapot)
	}
	res := rec.Result()
	res.Request = req
	return res, nil
}

func (p *schemaProbeStore) probed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, path := range p.paths {
		if path == "GET /v1/schema/"+retiredCollection {
			return true
		}
	}
	return false
}

type legacyPurge struct {
	name string
	run  func(context.Context, *weaviate.Store) (retrieval.PurgeResult, error)
}

var legacyPurges = []legacyPurge{
	{"generation", func(ctx context.Context, s *weaviate.Store) (retrieval.PurgeResult, error) {
		return s.PurgeGeneration(ctx, retiredCollection, "org", "corpus", "generation")
	}},
	{"version", func(ctx context.Context, s *weaviate.Store) (retrieval.PurgeResult, error) {
		return s.PurgeVersion(ctx, retiredCollection, "org", "version")
	}},
}

func probeStore(provider *schemaProbeStore) *weaviate.Store {
	store := weaviate.New("http://index.example")
	store.Client.Transport = provider
	return store
}

// A deleted legacy class holds no objects, so a confirmed 404 on its schema
// completes the purge instead of retrying the failing batch forever.
func TestLegacyPurgeCompletesWhenCollectionConfirmedMissing(t *testing.T) {
	for _, purge := range legacyPurges {
		t.Run(purge.name, func(t *testing.T) {
			provider := &schemaProbeStore{purgeStatus: http.StatusUnprocessableEntity, schemaStatus: http.StatusNotFound}
			result, err := purge.run(context.Background(), probeStore(provider))
			if err != nil {
				t.Fatalf("purge of retired collection failed: %v", err)
			}
			if !result.Complete || result.Deleted != 0 || result.RemainingAtLeast != 0 {
				t.Fatalf("result %+v, want complete with nothing deleted or remaining", result)
			}
			if !provider.probed() {
				t.Fatalf("schema was not consulted: %v", provider.paths)
			}
		})
	}
}

// Only an authoritative 404 proves absence: an existing class or an
// unreadable schema keeps the original purge failure.
func TestLegacyPurgeKeepsFailureUnlessCollectionConfirmedMissing(t *testing.T) {
	cases := []struct {
		name         string
		purgeStatus  int
		schemaStatus int
		want         string
	}{
		{"class exists", http.StatusUnprocessableEntity, http.StatusOK, "HTTP 422"},
		{"schema unavailable", http.StatusInternalServerError, http.StatusInternalServerError, "HTTP 500"},
		{"schema forbidden", http.StatusUnprocessableEntity, http.StatusForbidden, "HTTP 422"},
	}
	for _, purge := range legacyPurges {
		for _, tc := range cases {
			t.Run(purge.name+"/"+tc.name, func(t *testing.T) {
				provider := &schemaProbeStore{purgeStatus: tc.purgeStatus, schemaStatus: tc.schemaStatus}
				result, err := purge.run(context.Background(), probeStore(provider))
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("error %v, want original purge failure containing %q", err, tc.want)
				}
				if result.Complete {
					t.Fatalf("result %+v reported complete", result)
				}
				if !provider.probed() {
					t.Fatalf("schema was not consulted: %v", provider.paths)
				}
			})
		}
	}
}

// A cancelled caller learns nothing about the class and must not probe it.
func TestLegacyPurgeDoesNotProbeAfterCancellation(t *testing.T) {
	for _, purge := range legacyPurges {
		t.Run(purge.name, func(t *testing.T) {
			provider := &schemaProbeStore{purgeStatus: http.StatusUnprocessableEntity, schemaStatus: http.StatusNotFound}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			result, err := purge.run(ctx, probeStore(provider))
			if err == nil || result.Complete {
				t.Fatalf("cancelled purge returned %+v, %v", result, err)
			}
			if provider.probed() {
				t.Fatalf("cancelled purge probed the schema: %v", provider.paths)
			}
		})
	}
}

// Invalid class names are rejected before any request and never completed.
func TestLegacyPurgeRejectsInvalidCollection(t *testing.T) {
	provider := &schemaProbeStore{purgeStatus: http.StatusUnprocessableEntity, schemaStatus: http.StatusNotFound}
	store := probeStore(provider)
	if result, err := store.PurgeGeneration(context.Background(), "bad/class", "org", "corpus", "generation"); err == nil || result.Complete {
		t.Fatalf("generation purge of invalid class returned %+v, %v", result, err)
	}
	if result, err := store.PurgeVersion(context.Background(), "bad/class", "org", "version"); err == nil || result.Complete {
		t.Fatalf("version purge of invalid class returned %+v, %v", result, err)
	}
	if len(provider.paths) != 0 {
		t.Fatalf("invalid class reached the provider: %v", provider.paths)
	}
}

type unreachableStore struct{ schemaProbeStore }

func (u *unreachableStore) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path == "/v1/batch/objects" {
		u.mu.Lock()
		u.paths = append(u.paths, req.Method+" "+req.URL.Path)
		u.mu.Unlock()
		return nil, errors.New("connection refused")
	}
	return u.schemaProbeStore.RoundTrip(req)
}

// A transport failure is not a provider verdict on the class: it is returned
// without a schema probe, even if the schema would answer 404.
func TestLegacyPurgeDoesNotProbeAfterTransportFailure(t *testing.T) {
	for _, purge := range legacyPurges {
		t.Run(purge.name, func(t *testing.T) {
			provider := &unreachableStore{schemaProbeStore{schemaStatus: http.StatusNotFound}}
			store := weaviate.New("http://index.example")
			store.Client.Transport = provider
			result, err := purge.run(context.Background(), store)
			if err == nil || result.Complete {
				t.Fatalf("unreachable purge returned %+v, %v", result, err)
			}
			if provider.probed() {
				t.Fatalf("transport failure probed the schema: %v", provider.paths)
			}
		})
	}
}

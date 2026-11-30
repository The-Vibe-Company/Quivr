package weaviate

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

type syntheticDoc struct {
	id           string
	segmentID    string
	organization string
	corpusID     string
	generationID string
	modality     string
	vector       []float32
}

// syntheticClusterServer serves both GraphQL semantic/lexical/hybrid searches
// (computing true cosine distances from stored vectors) and REST /v1/objects
// cursor reads over the same documents.
type syntheticClusterServer struct {
	mu           sync.Mutex
	byTenant     map[string][]syntheticDoc // key = tenant (for InitialCollection) or collection (legacy)
	cursorCalls  atomic.Int64
	searchCalls  atomic.Int64
	cursorHook   func(w http.ResponseWriter, r *http.Request) bool // optional: return true if hook handled response
	vectorName   string
	scoreFixed   string
	useNamedVecs bool
}

func newSyntheticClusterServer(t *testing.T, vectorName string) (*syntheticClusterServer, *Store) {
	t.Helper()
	srv := &syntheticClusterServer{
		byTenant:     make(map[string][]syntheticDoc),
		vectorName:   vectorName,
		scoreFixed:   "0.5",
		useNamedVecs: true,
	}
	ts := httptest.NewServer(http.HandlerFunc(srv.handle))
	t.Cleanup(ts.Close)
	store := New(ts.URL)
	return srv, store
}

func (s *syntheticClusterServer) setDocs(key string, docs []syntheticDoc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make([]syntheticDoc, len(docs))
	copy(cp, docs)
	s.byTenant[key] = cp
}

func (s *syntheticClusterServer) handle(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/objects":
		s.cursorCalls.Add(1)
		s.mu.Lock()
		hook := s.cursorHook
		s.mu.Unlock()
		if hook != nil && hook(w, r) {
			return
		}
		s.handleObjectsCursor(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/graphql":
		s.searchCalls.Add(1)
		s.handleGraphQL(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/schema/"):
		collection := strings.TrimPrefix(r.URL.Path, "/v1/schema/")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"class": collection,
			"vectorConfig": map[string]any{
				s.vectorName: map[string]any{
					"vectorIndexType":   "hnsw",
					"vectorIndexConfig": map[string]any{"distance": "cosine"},
				},
			},
		})
	default:
		http.NotFound(w, r)
	}
}

func (s *syntheticClusterServer) handleObjectsCursor(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	class := q.Get("class")
	tenant := q.Get("tenant")
	after := q.Get("after")
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 {
		limit = 256
	}
	key := tenant
	if key == "" {
		key = class
	}

	s.mu.Lock()
	docs := append([]syntheticDoc(nil), s.byTenant[key]...)
	s.mu.Unlock()

	start := 0
	if after != "" {
		start = len(docs)
		for i, d := range docs {
			if d.id == after {
				start = i + 1
				break
			}
		}
	}
	end := min(start+limit, len(docs))
	objs := make([]map[string]any, 0, max(0, end-start))
	for _, d := range docs[start:end] {
		props := map[string]any{
			"organization": d.organization,
			"corpusId":     d.corpusID,
			"generationId": d.generationID,
		}
		if d.modality != "" {
			props[modalityProperty] = d.modality
		}
		obj := map[string]any{
			"id":         d.id,
			"properties": props,
		}
		if len(d.vector) > 0 {
			if s.useNamedVecs {
				obj["vectors"] = map[string][]float32{s.vectorName: d.vector}
			} else {
				obj["vector"] = d.vector
			}
		}
		objs = append(objs, obj)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"objects": objs})
}

func (s *syntheticClusterServer) handleGraphQL(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Query string `json:"query"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad query", http.StatusBadRequest)
		return
	}
	// Extract collection name from "{Get{Collection("
	rest := strings.TrimPrefix(body.Query, "{Get{")
	paren := strings.IndexByte(rest, '(')
	if paren <= 0 {
		http.Error(w, "bad graphql", http.StatusBadRequest)
		return
	}
	collection := rest[:paren]

	// Extract optional tenant:"..."
	tenant := ""
	if idx := strings.Index(body.Query, `tenant:"`); idx >= 0 {
		sub := body.Query[idx+len(`tenant:"`):]
		if end := strings.IndexByte(sub, '"'); end >= 0 {
			tenant = sub[:end]
		}
	}

	// Extract optional vector:[...]
	var qVec []float32
	if idx := strings.Index(body.Query, "vector:["); idx >= 0 {
		sub := body.Query[idx+len("vector:["):]
		if end := strings.IndexByte(sub, ']'); end >= 0 {
			_ = json.Unmarshal([]byte("["+sub[:end]+"]"), &qVec)
		}
	}

	// Extract optional modality filter values (simple substring check for test).
	var wantModality string
	if idx := strings.Index(body.Query, `"modality"`); idx >= 0 {
		sub := body.Query[idx:]
		if vIdx := strings.Index(sub, `valueText:["`); vIdx >= 0 {
			modSub := sub[vIdx+len(`valueText:["`):]
			if end := strings.IndexByte(modSub, '"'); end >= 0 {
				wantModality = modSub[:end]
			}
		}
	}

	key := tenant
	if key == "" {
		key = collection
	}
	s.mu.Lock()
	docs := append([]syntheticDoc(nil), s.byTenant[key]...)
	s.mu.Unlock()

	qInv, qOK := inverseL2Norm(qVec)
	rows := make([]map[string]any, 0, len(docs))
	for _, d := range docs {
		if len(d.vector) == 0 {
			continue
		}
		if wantModality != "" && d.modality != wantModality {
			continue
		}
		dist := 0.5
		if qOK && len(qVec) == len(d.vector) {
			if dInv, ok := inverseL2Norm(d.vector); ok {
				cos := dotProduct(qVec, d.vector) * qInv * dInv
				dist = 1.0 - cos
			}
		}
		rows = append(rows, map[string]any{
			"segmentId":    d.segmentID,
			"generationId": d.generationID,
			"_additional": map[string]any{
				"distance": dist,
				"score":    s.scoreFixed,
			},
		})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"data": map[string]any{
			"Get": map[string]any{collection: rows},
		},
	})
}

func tenantRoute(corpusID, genID, space string, modalityProjected bool) retrieval.Route {
	return retrieval.Route{
		CorpusID: corpusID,
		Generation: content.Generation{
			ID:                genID,
			Collection:        InitialCollection,
			SpaceID:           space,
			ModalityProjected: modalityProjected,
			Spaces:            []content.GenerationSpace{{ID: space, Metric: "cosine"}},
		},
	}
}

func TestModalityCenteringSyntheticTwoCluster(t *testing.T) {
	const (
		org   = "example"
		space = "google/embeddinggemma-2@1"
	)
	srv, store := newSyntheticClusterServer(t, legacyVector)
	scope := corpus.Scope{Organization: org}

	textRoute := tenantRoute("corpus-text", "gen-text-1", space, true)
	photoRoute := tenantRoute("corpus-photo", "gen-photo-1", space, true)
	routes := []retrieval.Route{textRoute, photoRoute}

	// Synthetic 4D shared space with strong modality cones:
	//   dim 0 = text modality axis (+0.8), dim 3 = image modality axis (+0.8)
	//   dim 1 = topic A ("glacier"),       dim 2 = topic B ("finance")
	// Text corpus mean mu_text = (0.8, 0, 0, 0)
	// Photo corpus mean mu_photo = (0, 0, 0, 0.8)
	textTenant := tenantName(org, textRoute.CorpusID, textRoute.Generation.ID)
	photoTenant := tenantName(org, photoRoute.CorpusID, photoRoute.Generation.ID)
	srv.setDocs(textTenant, []syntheticDoc{
		{id: "00000000-0000-0000-0000-000000000001", segmentID: "text-irrel-1", generationID: textRoute.Generation.ID, modality: "text", vector: []float32{0.8, 0.0, 0.6, 0.0}},
		{id: "00000000-0000-0000-0000-000000000002", segmentID: "text-irrel-2", generationID: textRoute.Generation.ID, modality: "text", vector: []float32{0.8, 0.0, -0.6, 0.0}},
	})
	srv.setDocs(photoTenant, []syntheticDoc{
		{id: "00000000-0000-0000-0000-000000000011", segmentID: "photo-rel", generationID: photoRoute.Generation.ID, modality: "image", vector: []float32{0.0, 0.6, 0.0, 0.8}},
		{id: "00000000-0000-0000-0000-000000000012", segmentID: "photo-irrel", generationID: photoRoute.Generation.ID, modality: "image", vector: []float32{0.0, -0.6, 0.0, 0.8}},
	})

	// Text query for topic A ("glacier"), scaled by 2.0 to also verify q_hat normalization:
	// q_hat = (0.8, 0.6, 0, 0)
	// Raw cosines:
	//   text-irrel-1: 0.64, text-irrel-2: 0.64
	//   photo-rel:    0.36, photo-irrel: -0.36
	// Centered (beta=1.0):
	//   <q_hat, mu_text>  = 0.64 -> text-irrel-1/2 become 0.00
	//   <q_hat, mu_photo> = 0.00 -> photo-rel stays +0.36 (ranks #1!)
	query := retrieval.Request{Mode: "semantic", Vector: []float32{1.6, 1.2, 0, 0}}

	// Mode "off" (default): same-modality bias ranks irrelevant text ahead of relevant photo,
	// and issues zero cursor reads.
	rawOff, err := store.Search(context.Background(), routes, scope, query)
	if err != nil {
		t.Fatal(err)
	}
	if srv.cursorCalls.Load() != 0 {
		t.Fatalf("mode off issued %d cursor calls, want 0", srv.cursorCalls.Load())
	}
	if len(rawOff) != 4 || rawOff[0].SegmentID != "text-irrel-1" || rawOff[2].SegmentID != "photo-rel" {
		t.Fatalf("mode off ranking = %+v, want text-irrel-1 ahead of photo-rel", rawOff)
	}

	// Explicit mode "off" must be byte-identical to default.
	stopOff := store.SetModalityCentering(ModalityCenteringConfig{Mode: ModalityCenteringOff, Beta: 1.0, Sample: 4096})
	defer stopOff()
	explicitOff, err := store.Search(context.Background(), routes, scope, query)
	if err != nil {
		t.Fatal(err)
	}
	assertCandidatesEqual(t, explicitOff, rawOff)

	// Enable first_order centering.
	stop := store.SetModalityCentering(ModalityCenteringConfig{
		Mode:   ModalityCenteringFirstOrder,
		Beta:   1.0,
		Sample: 4096,
	})
	defer stop()

	// Cold query runs uncorrected immediately while triggering background sampling.
	cold, err := store.Search(context.Background(), routes, scope, query)
	if err != nil {
		t.Fatal(err)
	}
	assertCandidatesEqual(t, cold, rawOff)

	// Wait deterministically for background sampling to complete.
	store.modalityCenterer().wg.Wait()

	// Warm query applies s' = cos(q, d) - beta * <q_hat, mu_c>: relevant photo ranks first!
	centered, err := store.Search(context.Background(), routes, scope, query)
	if err != nil {
		t.Fatal(err)
	}
	if len(centered) != 4 {
		t.Fatalf("got %d candidates, want 4", len(centered))
	}
	if centered[0].SegmentID != "photo-rel" {
		t.Fatalf("first hit = %s (score %.4f), want photo-rel; all = %+v", centered[0].SegmentID, centered[0].Score, centered)
	}
	if math.Abs(centered[0].Score-0.36) > 1e-5 {
		t.Fatalf("photo-rel score = %.6f, want 0.36", centered[0].Score)
	}
	if math.Abs(centered[1].Score-0.0) > 1e-5 || math.Abs(centered[2].Score-0.0) > 1e-5 {
		t.Fatalf("irrelevant text scores = %.6f, %.6f; want 0.0", centered[1].Score, centered[2].Score)
	}
	if math.Abs(centered[3].Score-(-0.36)) > 1e-5 {
		t.Fatalf("photo-irrel score = %.6f, want -0.36", centered[3].Score)
	}

	// PendingVector path must produce the exact same centered result.
	pending, resolvePending := retrieval.NewPendingVector()
	resolvePending([]float32{1.6, 1.2, 0, 0}, nil)
	centeredPending, err := store.Search(context.Background(), routes, scope, retrieval.Request{Mode: "semantic", Pending: pending})
	if err != nil {
		t.Fatal(err)
	}
	assertCandidatesEqual(t, centeredPending, centered)

	// Verify beta scaling (beta = 0.5 reduces offset by half: text becomes 0.32, photo stays 0.36).
	stopBeta := store.SetModalityCentering(ModalityCenteringConfig{
		Mode:   ModalityCenteringFirstOrder,
		Beta:   0.5,
		Sample: 4096,
	})
	defer stopBeta()
	if _, err := store.Search(context.Background(), routes, scope, query); err != nil {
		t.Fatal(err)
	}
	store.modalityCenterer().wg.Wait()
	halfBeta, err := store.Search(context.Background(), routes, scope, query)
	if err != nil {
		t.Fatal(err)
	}
	if halfBeta[0].SegmentID != "photo-rel" || math.Abs(halfBeta[0].Score-0.36) > 1e-5 || math.Abs(halfBeta[1].Score-0.32) > 1e-5 {
		t.Fatalf("beta=0.5 results = %+v, want photo-rel=0.36, text=0.32", halfBeta)
	}
}

func TestModalityCenteringSingleCorpusByteIdentical(t *testing.T) {
	const (
		org   = "example"
		space = "google/embeddinggemma-2@1"
	)
	srv, store := newSyntheticClusterServer(t, legacyVector)
	scope := corpus.Scope{Organization: org}
	textRoute := tenantRoute("corpus-text", "gen-text-1", space, true)
	srv.setDocs(tenantName(org, textRoute.CorpusID, textRoute.Generation.ID), []syntheticDoc{
		{id: "00000000-0000-0000-0000-000000000001", segmentID: "doc-a", generationID: textRoute.Generation.ID, modality: "text", vector: []float32{0.8, 0.6, 0, 0}},
		{id: "00000000-0000-0000-0000-000000000002", segmentID: "doc-b", generationID: textRoute.Generation.ID, modality: "text", vector: []float32{0.8, 0, 0.6, 0}},
	})
	q := retrieval.Request{Mode: "semantic", Vector: []float32{0.8, 0.6, 0, 0}}

	baseline, err := store.Search(context.Background(), []retrieval.Route{textRoute}, scope, q)
	if err != nil {
		t.Fatal(err)
	}

	stop := store.SetModalityCentering(ModalityCenteringConfig{
		Mode:   ModalityCenteringFirstOrder,
		Beta:   1.0,
		Sample: 4096,
	})
	defer stop()

	withCentering, err := store.Search(context.Background(), []retrieval.Route{textRoute}, scope, q)
	if err != nil {
		t.Fatal(err)
	}
	assertCandidatesEqual(t, withCentering, baseline)
	if srv.cursorCalls.Load() != 0 {
		t.Fatalf("single-corpus search triggered %d cursor calls, want 0", srv.cursorCalls.Load())
	}

	// Same corpus appearing twice in routes is also not multi-corpus.
	sameCorpusTwice, err := store.Search(context.Background(), []retrieval.Route{textRoute, textRoute}, scope, q)
	if err != nil {
		t.Fatal(err)
	}
	assertCandidatesEqual(t, sameCorpusTwice, baseline)
	if srv.cursorCalls.Load() != 0 {
		t.Fatalf("duplicate single-corpus route triggered %d cursor calls, want 0", srv.cursorCalls.Load())
	}
}

func TestModalityCenteringRefreshesOnGenerationChange(t *testing.T) {
	const (
		org   = "example"
		space = "google/embeddinggemma-2@1"
	)
	srv, store := newSyntheticClusterServer(t, legacyVector)
	scope := corpus.Scope{Organization: org}
	stop := store.SetModalityCentering(ModalityCenteringConfig{
		Mode:   ModalityCenteringFirstOrder,
		Beta:   1.0,
		Sample: 4096,
	})
	defer stop()

	textGen1 := tenantRoute("corpus-text", "gen-text-1", space, false)
	photoGen1 := tenantRoute("corpus-photo", "gen-photo-1", space, false)
	srv.setDocs(tenantName(org, textGen1.CorpusID, textGen1.Generation.ID), []syntheticDoc{
		{id: "00000000-0000-0000-0000-000000000001", segmentID: "t1", generationID: textGen1.Generation.ID, vector: []float32{0.8, 0.0, 0.6, 0.0}},
	})
	srv.setDocs(tenantName(org, photoGen1.CorpusID, photoGen1.Generation.ID), []syntheticDoc{
		{id: "00000000-0000-0000-0000-000000000002", segmentID: "p1", generationID: photoGen1.Generation.ID, vector: []float32{0.0, 0.6, 0.0, 0.8}},
		{id: "00000000-0000-0000-0000-000000000012", segmentID: "p1-neg", generationID: photoGen1.Generation.ID, vector: []float32{0.0, -0.6, 0.0, 0.8}},
	})

	q := retrieval.Request{Mode: "semantic", Vector: []float32{0.8, 0.6, 0.0, 0.0}}

	// Warm gen-1.
	if _, err := store.Search(context.Background(), []retrieval.Route{textGen1, photoGen1}, scope, q); err != nil {
		t.Fatal(err)
	}
	c := store.modalityCenterer()
	c.wg.Wait()

	warm1, err := store.Search(context.Background(), []retrieval.Route{textGen1, photoGen1}, scope, q)
	if err != nil {
		t.Fatal(err)
	}
	if warm1[0].SegmentID != "p1" || math.Abs(warm1[0].Score-0.36) > 1e-5 {
		t.Fatalf("gen-1 warm = %+v, want p1=0.36", warm1)
	}

	// Generation rebuild: photo moves to gen-photo-2 with shifted centroid (0.8, 0, 0, 0.6).
	photoGen2 := tenantRoute("corpus-photo", "gen-photo-2", space, false)
	srv.setDocs(tenantName(org, photoGen2.CorpusID, photoGen2.Generation.ID), []syntheticDoc{
		{id: "00000000-0000-0000-0000-000000000003", segmentID: "p2", generationID: photoGen2.Generation.ID, vector: []float32{0.6, 0.8, 0.0, 0.0}},
	})
	// Raw cosine for p2 with q=(0.8, 0.6, 0, 0) is 0.48 + 0.48 = 0.96.
	// Raw cosine for t1 is 0.64.
	// Once gen-photo-2 centroid mu_p2 = (0.6, 0.8, 0, 0) is cached:
	//   <q, mu_p2> = 0.96 -> p2 centered score = 0.00
	//   <q, mu_t1> = 0.64 -> t1 centered score = 0.00
	// First search on gen-2 must run uncorrected (p2=0.96, t1=0.64) and NOT reuse gen-1's centroid.
	firstGen2, err := store.Search(context.Background(), []retrieval.Route{textGen1, photoGen2}, scope, q)
	if err != nil {
		t.Fatal(err)
	}
	if firstGen2[0].SegmentID != "p2" || math.Abs(firstGen2[0].Score-0.96) > 1e-5 || math.Abs(firstGen2[1].Score-0.64) > 1e-5 {
		t.Fatalf("first gen-2 query should run uncorrected, got %+v", firstGen2)
	}

	c.wg.Wait()

	// Cached gen-2 centroid now applies and stale gen-1 photo entry was evicted.
	warm2, err := store.Search(context.Background(), []retrieval.Route{textGen1, photoGen2}, scope, q)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(warm2[0].Score-0.0) > 1e-5 || math.Abs(warm2[1].Score-0.0) > 1e-5 {
		t.Fatalf("gen-2 warm scores = %+v, want both ~0.0 after refresh", warm2)
	}
	c.mu.RLock()
	oldKey := centroidKey{
		organization: org,
		corpusID:     photoGen1.CorpusID,
		generationID: photoGen1.Generation.ID,
		collection:   photoGen1.Generation.Collection,
		spaceID:      space,
		vectorName:   legacyVector,
	}
	_, stalePresent := c.entries[oldKey]
	c.mu.RUnlock()
	if stalePresent {
		t.Fatal("stale gen-1 centroid entry was not evicted on generation change")
	}
}

func TestModalityCenteringNeverBlocksAndRetriesWithFakeClock(t *testing.T) {
	const (
		org   = "example"
		space = "google/embeddinggemma-2@1"
	)
	srv, store := newSyntheticClusterServer(t, legacyVector)
	scope := corpus.Scope{Organization: org}

	textRoute := tenantRoute("corpus-text", "gen-text-1", space, false)
	otherRoute := tenantRoute("corpus-other", "gen-other-1", space, false)
	photoRoute := tenantRoute("corpus-photo", "gen-photo-1", space, false)
	textTenant := tenantName(org, textRoute.CorpusID, textRoute.Generation.ID)
	otherTenant := tenantName(org, otherRoute.CorpusID, otherRoute.Generation.ID)
	photoTenant := tenantName(org, photoRoute.CorpusID, photoRoute.Generation.ID)

	srv.setDocs(textTenant, []syntheticDoc{
		{id: "00000000-0000-0000-0000-000000000001", segmentID: "text-irrel", generationID: textRoute.Generation.ID, vector: []float32{0.8, 0.0, 0.6, 0.0}},
	})
	srv.setDocs(otherTenant, []syntheticDoc{
		{id: "00000000-0000-0000-0000-000000000002", segmentID: "other-1", generationID: otherRoute.Generation.ID, vector: []float32{0.0, 0.0, 0.0, 1.0}},
	})
	srv.setDocs(photoTenant, []syntheticDoc{
		{id: "00000000-0000-0000-0000-000000000003", segmentID: "photo-rel", generationID: photoRoute.Generation.ID, vector: []float32{0.0, 0.6, 0.0, 0.8}},
		{id: "00000000-0000-0000-0000-000000000004", segmentID: "photo-irrel", generationID: photoRoute.Generation.ID, vector: []float32{0.0, -0.6, 0.0, 0.8}},
	})

	stop := store.SetModalityCentering(ModalityCenteringConfig{
		Mode:   ModalityCenteringFirstOrder,
		Beta:   1.0,
		Sample: 4096,
	})
	defer stop()

	// Install deterministic fake clock (zero wall-clock waits).
	var clockMu sync.Mutex
	fakeNow := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	c := store.modalityCenterer()
	c.mu.Lock()
	c.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return fakeNow
	}
	c.mu.Unlock()

	q := retrieval.Request{Mode: "semantic", Vector: []float32{0.8, 0.6, 0.0, 0.0}}

	// Warm textRoute deterministically first so that on the subsequent
	// {textRoute, photoRoute} search, textRoute is ready while photoRoute is
	// blocked on a channel (proving both never-blocks and partial-readiness safety).
	if _, err := store.Search(context.Background(), []retrieval.Route{textRoute, otherRoute}, scope, q); err != nil {
		t.Fatal(err)
	}
	c.wg.Wait()

	photoStarted := make(chan struct{}, 4)
	releasePhoto := make(chan struct{})
	srv.mu.Lock()
	srv.cursorHook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Query().Get("tenant") == photoTenant {
			photoStarted <- struct{}{}
			select {
			case <-releasePhoto:
			case <-r.Context().Done():
				return true
			}
		}
		return false
	}
	srv.mu.Unlock()

	routes := []retrieval.Route{textRoute, photoRoute}

	// Search must return immediately with uncorrected raw scores while photo
	// sampling is blocked (never blocks, and never half-centers text alone).
	rows1, err := store.Search(context.Background(), routes, scope, q)
	if err != nil {
		t.Fatal(err)
	}
	if rows1[0].SegmentID != "text-irrel" || math.Abs(rows1[0].Score-0.64) > 1e-5 || math.Abs(rows1[1].Score-0.36) > 1e-5 {
		t.Fatalf("blocked sampler search = %+v, want uncorrected text-irrel=0.64, photo-rel=0.36", rows1)
	}

	// Wait for the background photo sampler to reach the channel gate.
	select {
	case <-photoStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("background photo sampler did not start")
	}

	// Second search while photo is still blocked must also stay uncorrected
	// and must not spawn a duplicate background sampler.
	rows2, err := store.Search(context.Background(), routes, scope, q)
	if err != nil {
		t.Fatal(err)
	}
	assertCandidatesEqual(t, rows2, rows1)
	select {
	case <-photoStarted:
		t.Fatal("duplicate photo sampler launched while one was already in flight")
	default:
	}

	// Release the blocked photo sampler and wait deterministically for completion.
	close(releasePhoto)
	c.wg.Wait()

	// Both centroids are now cached: search must rank photo-rel first!
	rows3, err := store.Search(context.Background(), routes, scope, q)
	if err != nil {
		t.Fatal(err)
	}
	if rows3[0].SegmentID != "photo-rel" || math.Abs(rows3[0].Score-0.36) > 1e-5 {
		t.Fatalf("after sampler finished: got %+v, want photo-rel=0.36 first", rows3)
	}

	// Test HTTP error retry backoff with fake clock on a fresh generation gen-photo-err.
	photoErrRoute := tenantRoute("corpus-photo", "gen-photo-err", space, false)
	photoErrTenant := tenantName(org, photoErrRoute.CorpusID, photoErrRoute.Generation.ID)
	srv.setDocs(photoErrTenant, []syntheticDoc{
		{id: "00000000-0000-0000-0000-000000000099", segmentID: "photo-rel-2", generationID: photoErrRoute.Generation.ID, vector: []float32{0.0, 0.6, 0.0, 0.8}},
		{id: "00000000-0000-0000-0000-000000000100", segmentID: "photo-irrel-2", generationID: photoErrRoute.Generation.ID, vector: []float32{0.0, -0.6, 0.0, 0.8}},
	})
	var errAttempts atomic.Int64
	shouldFail := atomic.Bool{}
	shouldFail.Store(true)
	srv.mu.Lock()
	srv.cursorHook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Query().Get("tenant") == photoErrTenant {
			errAttempts.Add(1)
			if shouldFail.Load() {
				http.Error(w, "temporary error", http.StatusInternalServerError)
				return true
			}
		}
		return false
	}
	srv.mu.Unlock()

	routesErr := []retrieval.Route{textRoute, photoErrRoute}
	if _, err := store.Search(context.Background(), routesErr, scope, q); err != nil {
		t.Fatal(err)
	}
	c.wg.Wait()
	if got := errAttempts.Load(); got != 1 {
		t.Fatalf("initial sample attempts = %d, want 1", got)
	}

	// Flip server healthy, but BEFORE retryBackoff elapses Search must NOT re-sample.
	shouldFail.Store(false)
	clockMu.Lock()
	fakeNow = fakeNow.Add(centroidRetryBackoff - time.Second)
	clockMu.Unlock()
	if _, err := store.Search(context.Background(), routesErr, scope, q); err != nil {
		t.Fatal(err)
	}
	c.wg.Wait()
	if got := errAttempts.Load(); got != 1 {
		t.Fatalf("sampled before backoff elapsed: attempts = %d, want 1", got)
	}

	// Advance fake clock past retryBackoff: next search triggers retry and warms cache.
	clockMu.Lock()
	fakeNow = fakeNow.Add(2 * time.Second)
	clockMu.Unlock()
	if _, err := store.Search(context.Background(), routesErr, scope, q); err != nil {
		t.Fatal(err)
	}
	c.wg.Wait()
	if got := errAttempts.Load(); got != 2 {
		t.Fatalf("retry after backoff: attempts = %d, want 2", got)
	}
	afterRetry, err := store.Search(context.Background(), routesErr, scope, q)
	if err != nil {
		t.Fatal(err)
	}
	if afterRetry[0].SegmentID != "photo-rel-2" {
		t.Fatalf("after retry: got %+v, want photo-rel-2 first", afterRetry)
	}
}

func TestModalityCenteringStopCancelsInFlightSampler(t *testing.T) {
	const (
		org   = "example"
		space = "google/embeddinggemma-2@1"
	)
	srv, store := newSyntheticClusterServer(t, legacyVector)
	scope := corpus.Scope{Organization: org}

	textRoute := tenantRoute("corpus-text", "gen-stop-1", space, false)
	photoRoute := tenantRoute("corpus-photo", "gen-stop-2", space, false)

	started := make(chan struct{}, 2)
	canceled := make(chan struct{}, 2)
	srv.mu.Lock()
	srv.cursorHook = func(w http.ResponseWriter, r *http.Request) bool {
		started <- struct{}{}
		<-r.Context().Done()
		canceled <- struct{}{}
		return true
	}
	srv.mu.Unlock()

	stop := store.SetModalityCentering(ModalityCenteringConfig{
		Mode:   ModalityCenteringFirstOrder,
		Beta:   1.0,
		Sample: 4096,
	})

	q := retrieval.Request{Mode: "semantic", Vector: []float32{0.8, 0.6, 0.0, 0.0}}
	if _, err := store.Search(context.Background(), []retrieval.Route{textRoute, photoRoute}, scope, q); err != nil {
		t.Fatal(err)
	}

	// Wait for at least one background sampler to enter the blocked HTTP call.
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("background sampler did not start")
	}

	// stop() must cancel the in-flight HTTP request and return cleanly.
	done := make(chan struct{})
	go func() {
		stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stop() hung waiting on blocked background sampler")
	}
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked sampler request context was not canceled by stop()")
	}
	if store.modalityCenterer() != nil {
		t.Fatal("centerer still registered after stop()")
	}
}

func TestModalityCenteringLeavesLexicalHybridAndNonCosineUntouched(t *testing.T) {
	const (
		org   = "example"
		space = "google/embeddinggemma-2@1"
	)
	srv, store := newSyntheticClusterServer(t, legacyVector)
	scope := corpus.Scope{Organization: org}

	textRoute := tenantRoute("corpus-text", "gen-text-1", space, false)
	photoRoute := tenantRoute("corpus-photo", "gen-photo-1", space, false)
	srv.setDocs(tenantName(org, textRoute.CorpusID, textRoute.Generation.ID), []syntheticDoc{
		{id: "00000000-0000-0000-0000-000000000001", segmentID: "text-1", generationID: textRoute.Generation.ID, vector: []float32{0.8, 0.0, 0.6, 0.0}},
	})
	srv.setDocs(tenantName(org, photoRoute.CorpusID, photoRoute.Generation.ID), []syntheticDoc{
		{id: "00000000-0000-0000-0000-000000000002", segmentID: "photo-1", generationID: photoRoute.Generation.ID, vector: []float32{0.0, 0.6, 0.0, 0.8}},
	})

	routes := []retrieval.Route{textRoute, photoRoute}
	qVec := []float32{0.8, 0.6, 0.0, 0.0}

	dotText := textRoute
	dotPhoto := photoRoute
	dotText.Generation.Spaces = []content.GenerationSpace{{ID: space, Metric: "dot"}}
	dotPhoto.Generation.Spaces = []content.GenerationSpace{{ID: space, Metric: "dot"}}

	cases := []struct {
		name   string
		routes []retrieval.Route
		q      retrieval.Request
	}{
		{"lexical", routes, retrieval.Request{Mode: "lexical", Query: "glacier"}},
		{"hybrid", routes, retrieval.Request{Mode: "hybrid", Query: "glacier", Vector: qVec}},
		{"rank_across_routes", routes, retrieval.Request{Mode: "semantic", Vector: qVec, RankAcrossRoutes: true}},
		{"different_spaces", []retrieval.Route{textRoute, tenantRoute("corpus-photo", "gen-photo-1", "other@1", false)}, retrieval.Request{Mode: "semantic", Vector: qVec}},
		{"dot_metric", []retrieval.Route{dotText, dotPhoto}, retrieval.Request{Mode: "semantic", Vector: qVec}},
	}

	baselines := make(map[string][]content.Candidate, len(cases))
	for _, tc := range cases {
		rows, err := store.Search(context.Background(), tc.routes, scope, tc.q)
		if err != nil {
			t.Fatalf("%s baseline: %v", tc.name, err)
		}
		baselines[tc.name] = rows
	}

	stop := store.SetModalityCentering(ModalityCenteringConfig{
		Mode:   ModalityCenteringFirstOrder,
		Beta:   1.0,
		Sample: 4096,
	})
	defer stop()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := store.Search(context.Background(), tc.routes, scope, tc.q)
			if err != nil {
				t.Fatal(err)
			}
			assertCandidatesEqual(t, rows, baselines[tc.name])
		})
	}
	if srv.cursorCalls.Load() != 0 {
		t.Fatalf("non-eligible modes triggered %d cursor calls, want 0", srv.cursorCalls.Load())
	}
}

func TestModalityCenteringCursorPaginationSampleCapAndModalityBuckets(t *testing.T) {
	const (
		org   = "example"
		space = "google/embeddinggemma-2@1"
	)
	srv, store := newSyntheticClusterServer(t, legacyVector)
	scope := corpus.Scope{Organization: org}

	// Corpus A has mixed text + image objects (plus vectorless item anchors)
	// spanning multiple cursor pages, capped by sample=4.
	mixedRoute := tenantRoute("corpus-mixed", "gen-mixed-1", space, true)
	otherRoute := tenantRoute("corpus-other", "gen-other-1", space, true)

	mixedTenant := tenantName(org, mixedRoute.CorpusID, mixedRoute.Generation.ID)
	otherTenant := tenantName(org, otherRoute.CorpusID, otherRoute.Generation.ID)

	srv.setDocs(mixedTenant, []syntheticDoc{
		// Vectorless item anchor must be skipped without consuming sample budget.
		{id: "00000000-0000-0000-0000-000000000001", segmentID: "anchor-1", generationID: mixedRoute.Generation.ID},
		{id: "00000000-0000-0000-0000-000000000002", segmentID: "m-text-1", generationID: mixedRoute.Generation.ID, modality: "text", vector: []float32{0.8, 0.0, 0.6, 0.0}},
		{id: "00000000-0000-0000-0000-000000000003", segmentID: "m-text-2", generationID: mixedRoute.Generation.ID, modality: "text", vector: []float32{0.8, 0.0, -0.6, 0.0}},
		{id: "00000000-0000-0000-0000-000000000004", segmentID: "m-img-1", generationID: mixedRoute.Generation.ID, modality: "image", vector: []float32{0.0, 0.6, 0.0, 0.8}},
		{id: "00000000-0000-0000-0000-000000000005", segmentID: "m-img-2", generationID: mixedRoute.Generation.ID, modality: "image", vector: []float32{0.0, -0.6, 0.0, 0.8}},
		// Beyond sample=4: must NOT be included in centroid!
		{id: "00000000-0000-0000-0000-000000000006", segmentID: "m-extra", generationID: mixedRoute.Generation.ID, modality: "image", vector: []float32{1.0, 0.0, 0.0, 0.0}},
	})
	srv.setDocs(otherTenant, []syntheticDoc{
		{id: "00000000-0000-0000-0000-000000000010", segmentID: "o-img-1", generationID: otherRoute.Generation.ID, modality: "image", vector: []float32{0.0, 0.6, 0.0, 0.8}},
	})

	stop := store.SetModalityCentering(ModalityCenteringConfig{
		Mode:   ModalityCenteringFirstOrder,
		Beta:   1.0,
		Sample: 4,
	})
	defer stop()

	q := retrieval.Request{Mode: "semantic", Vector: []float32{0.8, 0.6, 0.0, 0.0}}
	routes := []retrieval.Route{mixedRoute, otherRoute}
	if _, err := store.Search(context.Background(), routes, scope, q); err != nil {
		t.Fatal(err)
	}
	c := store.modalityCenterer()
	c.wg.Wait()

	// Inspect computed centroids for mixedRoute:
	// - overall: mean of 4 vectors = (0.4, 0, 0, 0.4)
	// - byModality["text"]:  (0.8, 0, 0, 0)
	// - byModality["image"]: (0, 0, 0, 0.8)  (m-extra was capped by sample=4!)
	key := centroidKey{
		organization: org,
		corpusID:     mixedRoute.CorpusID,
		generationID: mixedRoute.Generation.ID,
		collection:   mixedRoute.Generation.Collection,
		spaceID:      space,
		vectorName:   legacyVector,
	}
	c.mu.RLock()
	cc := c.entries[key].centroids
	c.mu.RUnlock()
	if cc == nil || cc.count != 4 {
		t.Fatalf("sampled count = %v, want 4", cc)
	}
	assertVecApprox(t, cc.overall, []float32{0.4, 0, 0, 0.4})
	assertVecApprox(t, cc.byModality["text"].mean, []float32{0.8, 0, 0, 0})
	assertVecApprox(t, cc.byModality["image"].mean, []float32{0, 0, 0, 0.8})

	// Modality-filtered query uses byModality["image"] (dot with q_hat=(0.8,0.6,0,0) is 0.0),
	// whereas overall dot would be 0.32.
	invNorm, _ := inverseL2Norm(q.Vector)
	dotImg, ok := cc.dot(q.Vector, invNorm, []string{"image"})
	if !ok || math.Abs(dotImg-0.0) > 1e-5 {
		t.Fatalf("image modality dot = %v (ok=%v), want 0.0", dotImg, ok)
	}
	dotTxt, ok := cc.dot(q.Vector, invNorm, []string{"text"})
	if !ok || math.Abs(dotTxt-0.64) > 1e-5 {
		t.Fatalf("text modality dot = %v (ok=%v), want 0.64", dotTxt, ok)
	}
	dotBoth, ok := cc.dot(q.Vector, invNorm, []string{"text", "image"})
	if !ok || math.Abs(dotBoth-0.32) > 1e-5 {
		t.Fatalf("text+image weighted dot = %v (ok=%v), want 0.32", dotBoth, ok)
	}
}

func TestModalityCenteringLegacyCollectionTenantIsolation(t *testing.T) {
	const (
		orgA  = "org-a"
		orgB  = "org-b"
		space = "google/embeddinggemma-2@1"
		coll  = "LegacyShared"
	)
	srv, store := newSyntheticClusterServer(t, legacyVector)
	// Legacy collection holds objects from org-a and org-b in the same class.
	srv.setDocs(coll, []syntheticDoc{
		// org-b poison vector in the same collection must NEVER leak into org-a's centroid!
		{id: "00000000-0000-0000-0000-000000000001", segmentID: "poison", organization: orgB, corpusID: "corpus-text", generationID: "gen-text", vector: []float32{0.0, 0.0, 0.0, 1.0}},
		{id: "00000000-0000-0000-0000-000000000002", segmentID: "text-a", organization: orgA, corpusID: "corpus-text", generationID: "gen-text", vector: []float32{1.0, 0.0, 0.0, 0.0}},
		{id: "00000000-0000-0000-0000-000000000003", segmentID: "photo-a", organization: orgA, corpusID: "corpus-photo", generationID: "gen-photo", vector: []float32{0.0, 0.0, 0.0, 1.0}},
	})

	routeText := retrieval.Route{CorpusID: "corpus-text", Generation: content.Generation{ID: "gen-text", Collection: coll, SpaceID: space}}
	cc, err := store.sampleRouteCentroids(context.Background(), centroidKey{
		organization: orgA,
		corpusID:     "corpus-text",
		generationID: "gen-text",
		collection:   coll,
		spaceID:      space,
		vectorName:   legacyVector,
	}, routeText, 100)
	if err != nil {
		t.Fatal(err)
	}
	if cc == nil || cc.count != 1 {
		t.Fatalf("legacy sampled count = %+v, want 1 (org-b excluded)", cc)
	}
	assertVecApprox(t, cc.overall, []float32{1, 0, 0, 0})
}

type fakeGRPCCursorClient struct {
	pb.WeaviateClient
	mu       sync.Mutex
	requests []*pb.SearchRequest
	pages    map[string][]*pb.SearchResult // key = after cursor
}

func (f *fakeGRPCCursorClient) Search(_ context.Context, req *pb.SearchRequest, _ ...grpc.CallOption) (*pb.SearchReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	return &pb.SearchReply{Results: f.pages[req.GetAfter()]}, nil
}

func encodeFP32(vec []float32) []byte {
	buf := make([]byte, 4*len(vec))
	for i, v := range vec {
		binary.LittleEndian.PutUint32(buf[4*i:], math.Float32bits(v))
	}
	return buf
}

func grpcObj(id, modality, vectorName string, vec []float32) *pb.SearchResult {
	props, _ := structpb.NewStruct(map[string]any{modalityProperty: modality})
	// Convert structpb to pb.Properties.
	fields := make(map[string]*pb.Value, len(props.Fields))
	for k, v := range props.Fields {
		fields[k] = &pb.Value{Kind: &pb.Value_TextValue{TextValue: v.GetStringValue()}}
	}
	return &pb.SearchResult{
		Metadata: &pb.MetadataResult{
			Id: id,
			Vectors: []*pb.Vectors{{
				Name:        vectorName,
				VectorBytes: encodeFP32(vec),
				Type:        pb.Vectors_VECTOR_TYPE_SINGLE_FP32,
			}},
		},
		Properties: &pb.PropertiesResult{
			NonRefProps: &pb.Properties{Fields: fields},
		},
	}
}

func TestModalityCenteringGRPCCursorPagination(t *testing.T) {
	const (
		org   = "example"
		space = "google/embeddinggemma-2@1"
	)
	store := New("http://127.0.0.1:1")
	route := tenantRoute("corpus-photo", "gen-photo-1", space, true)
	vecName := store.VectorName(route.Generation, space)

	id1 := "00000000-0000-0000-0000-000000000001"
	id2 := "00000000-0000-0000-0000-000000000002"
	id3 := "00000000-0000-0000-0000-000000000003"
	client := &fakeGRPCCursorClient{
		pages: map[string][]*pb.SearchResult{
			"": {
				grpcObj(id1, "image", vecName, []float32{0.0, 0.6, 0.0, 0.8}),
				// Vectorless item anchor on page 1 (so total sampled < 2, must advance cursor!)
				{Metadata: &pb.MetadataResult{Id: id2}},
			},
			id2: {
				grpcObj(id3, "image", vecName, []float32{0.0, -0.6, 0.0, 0.8}),
			},
		},
	}
	store.grpc = client

	key := centroidKey{
		organization: org,
		corpusID:     route.CorpusID,
		generationID: route.Generation.ID,
		collection:   route.Generation.Collection,
		spaceID:      space,
		vectorName:   vecName,
	}
	cc, err := store.sampleRouteCentroids(context.Background(), key, route, 2)
	if err != nil {
		t.Fatal(err)
	}
	if cc == nil || cc.count != 2 {
		t.Fatalf("gRPC sampled count = %+v, want 2", cc)
	}
	assertVecApprox(t, cc.overall, []float32{0, 0, 0, 0.8})
	assertVecApprox(t, cc.byModality["image"].mean, []float32{0, 0, 0, 0.8})

	if len(client.requests) != 2 {
		t.Fatalf("gRPC cursor requests = %d, want 2", len(client.requests))
	}
	if client.requests[0].GetAfter() != "" || client.requests[1].GetAfter() != id2 {
		t.Fatalf("gRPC cursor after progression = [%q, %q], want [\"\", %q]", client.requests[0].GetAfter(), client.requests[1].GetAfter(), id2)
	}
	wantTenant := tenantName(org, route.CorpusID, route.Generation.ID)
	if client.requests[0].GetTenant() != wantTenant {
		t.Fatalf("gRPC cursor tenant = %q, want %q", client.requests[0].GetTenant(), wantTenant)
	}
}

func TestModalityCenteringMixedCorpusNDCGGain(t *testing.T) {
	const (
		org   = "example"
		space = "google/embeddinggemma-2@1"
	)
	srv, store := newSyntheticClusterServer(t, legacyVector)
	scope := corpus.Scope{Organization: org}

	textRoute := tenantRoute("corpus-text", "gen-t", space, true)
	photoRoute := tenantRoute("corpus-photo", "gen-p", space, true)
	routes := []retrieval.Route{textRoute, photoRoute}

	// Build 10 orthogonal-topic clusters across dim 2..11, with strong modality
	// offset cones on dim 0 (text: +0.85) and dim 1 (photo: +0.85).
	const (
		dim    = 12
		topics = 10
		cone   = float32(0.85)
		topicW = float32(0.5267827) // sqrt(1 - 0.85^2)
	)
	textDocs := make([]syntheticDoc, 0, topics)
	photoDocs := make([]syntheticDoc, 0, topics)
	for topic := range topics {
		tv := make([]float32, dim)
		tv[0] = cone
		tv[2+topic] = topicW
		textDocs = append(textDocs, syntheticDoc{
			id:           fmt.Sprintf("00000000-0000-0000-0001-%012d", topic),
			segmentID:    fmt.Sprintf("text-%d", topic),
			generationID: textRoute.Generation.ID,
			modality:     "text",
			vector:       tv,
		})
		pv := make([]float32, dim)
		pv[1] = cone
		pv[2+topic] = topicW
		photoDocs = append(photoDocs, syntheticDoc{
			id:           fmt.Sprintf("00000000-0000-0000-0002-%012d", topic),
			segmentID:    fmt.Sprintf("photo-%d", topic),
			generationID: photoRoute.Generation.ID,
			modality:     "image",
			vector:       pv,
		})
	}
	srv.setDocs(tenantName(org, textRoute.CorpusID, textRoute.Generation.ID), textDocs)
	srv.setDocs(tenantName(org, photoRoute.CorpusID, photoRoute.Generation.ID), photoDocs)

	// Text queries seeking cross-modal photo targets (relevant = photo-<i>).
	ndcg := func() float64 {
		var total float64
		for topic := range topics {
			qv := make([]float32, dim)
			qv[0] = cone
			qv[2+topic] = topicW
			rows, err := store.Search(context.Background(), routes, scope, retrieval.Request{
				Mode:   "semantic",
				Vector: qv,
				K:      10,
			})
			if err != nil {
				t.Fatal(err)
			}
			wantID := fmt.Sprintf("photo-%d", topic)
			for rank, r := range rows {
				if r.SegmentID == wantID {
					total += 1.0 / math.Log2(float64(rank+2))
					break
				}
			}
		}
		return total / float64(topics)
	}

	offNDCG := ndcg()

	stop := store.SetModalityCentering(ModalityCenteringConfig{
		Mode:   ModalityCenteringFirstOrder,
		Beta:   1.0,
		Sample: 4096,
	})
	defer stop()

	// Warm centroids once, then measure.
	qWarm := make([]float32, dim)
	qWarm[0] = 1
	if _, err := store.Search(context.Background(), routes, scope, retrieval.Request{Mode: "semantic", Vector: qWarm, K: 10}); err != nil {
		t.Fatal(err)
	}
	store.modalityCenterer().wg.Wait()

	onNDCG := ndcg()
	gain := onNDCG - offNDCG
	if gain < 0.02 {
		t.Fatalf("mixed-corpus nDCG@10 gain = %.4f (off=%.4f, on=%.4f), want >= +0.02", gain, offNDCG, onNDCG)
	}
}

// BenchmarkModalityCenteringCachedApply measures the cached query-path cost of
// GR-CLIP first-order centering across 16 corpora in a 768-dim space
// (EmbeddingGemma 2 dimensions), confirming << 1 ms p95 overhead and 0 allocs.
func BenchmarkModalityCenteringCachedApply(b *testing.B) {
	const (
		org   = "example"
		space = "google/embeddinggemma-2@1"
		dim   = 768
	)
	store := New("http://127.0.0.1:1")
	stop := store.SetModalityCentering(ModalityCenteringConfig{
		Mode:   ModalityCenteringFirstOrder,
		Beta:   1.0,
		Sample: 4096,
	})
	defer stop()

	c := store.modalityCenterer()
	scope := corpus.Scope{Organization: org}
	routes := make([]retrieval.Route, maxTenantSearches)
	results := make([][]content.Candidate, maxTenantSearches)
	for i := range maxTenantSearches {
		routes[i] = tenantRoute(fmt.Sprintf("corpus-%d", i), fmt.Sprintf("gen-%d", i), space, true)
		mu := make([]float32, dim)
		mu[i%dim] = 0.7
		key := centroidKey{
			organization: org,
			corpusID:     routes[i].CorpusID,
			generationID: routes[i].Generation.ID,
			collection:   routes[i].Generation.Collection,
			spaceID:      space,
			vectorName:   store.VectorName(routes[i].Generation, space),
		}
		c.entries[key] = &centroidEntry{
			centroids: &corpusCentroids{overall: mu, count: 4096},
			ready:     true,
		}
		c.latest[key.slot()] = key

		rows := make([]content.Candidate, 50)
		for j := range rows {
			rows[j] = content.Candidate{
				SegmentID:    fmt.Sprintf("seg-%d-%d", i, j),
				GenerationID: routes[i].Generation.ID,
				Score:        0.8 - float64(j)*0.005,
			}
		}
		results[i] = rows
	}

	qVec := make([]float32, dim)
	for i := range qVec {
		qVec[i] = 1.0 / float32(dim)
	}
	q := retrieval.Request{Mode: "semantic", Vector: qVec}
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		c.apply(ctx, store, routes, scope, q, results)
	}
}

func assertCandidatesEqual(t *testing.T, got, want []content.Candidate) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d candidates %+v, want %d %+v", len(got), got, len(want), want)
	}
	for i := range got {
		if got[i].SegmentID != want[i].SegmentID ||
			got[i].GenerationID != want[i].GenerationID ||
			math.Float64bits(got[i].Score) != math.Float64bits(want[i].Score) {
			t.Fatalf("candidate[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func assertVecApprox(t *testing.T, got, want []float32) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("vector len = %d (%v), want %d (%v)", len(got), got, len(want), want)
	}
	for i := range got {
		if math.Abs(float64(got[i]-want[i])) > 1e-5 {
			t.Fatalf("vector[%d] = %f, want %f (full got=%v want=%v)", i, got[i], want[i], got, want)
		}
	}
}

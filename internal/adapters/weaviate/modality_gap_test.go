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
	"testing/synctest"
	"time"

	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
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
	mu                  sync.Mutex
	byTenant            map[string][]syntheticDoc // key = tenant (for InitialCollection) or collection (legacy)
	sampleDocs          map[string][]syntheticDoc // optional additional observations for centroid-only fixtures
	cursorCalls         atomic.Int64
	searchCalls         atomic.Int64
	filteredSampleCalls atomic.Int64
	cursorHook          func(w http.ResponseWriter, r *http.Request) bool // optional: return true if hook handled response
	vectorName          string
	scoreFixed          string
	useNamedVecs        bool
}

func newSyntheticClusterServer(vectorName string) (*syntheticClusterServer, *Store) {
	srv := &syntheticClusterServer{
		byTenant:     make(map[string][]syntheticDoc),
		sampleDocs:   make(map[string][]syntheticDoc),
		vectorName:   vectorName,
		scoreFixed:   "0.5",
		useNamedVecs: true,
	}
	return srv, newStore("http://weaviate.test", srv, nil)
}

func (s *syntheticClusterServer) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer r.Body.Close()
	}
	w := httptest.NewRecorder()
	s.handle(w, r)
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	return w.Result(), nil
}

func (s *syntheticClusterServer) setDocs(key string, docs []syntheticDoc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make([]syntheticDoc, len(docs))
	copy(cp, docs)
	s.byTenant[key] = cp
}

// setCluster keeps the scored hits small while supplying enough distinct
// sample objects from the same distribution to reach readiness.
func (s *syntheticClusterServer) setCluster(key string, docs []syntheticDoc) {
	s.setDocs(key, docs)
	s.mu.Lock()
	defer s.mu.Unlock()
	samples := make([]syntheticDoc, 64)
	for i := range samples {
		samples[i] = docs[i%len(docs)]
		samples[i].id = fmt.Sprintf("00000000-0000-0000-0001-%012d", i)
	}
	s.sampleDocs[key] = samples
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
		s.handleGraphQL(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/schema/"):
		collection := strings.TrimPrefix(r.URL.Path, "/v1/schema/")
		schema := map[string]any{"class": collection}
		if s.useNamedVecs {
			schema["vectorConfig"] = map[string]any{
				s.vectorName: map[string]any{
					"vectorIndexType":   "hnsw",
					"vectorIndexConfig": map[string]any{"distance": "cosine"},
				},
			}
		}
		_ = json.NewEncoder(w).Encode(schema)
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
	docs := s.sampleDocs[key]
	if docs == nil {
		docs = s.byTenant[key]
	}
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
	docs := s.byTenant[key]
	s.mu.Unlock()

	if strings.Contains(body.Query, "_additional{id ") {
		s.filteredSampleCalls.Add(1)
		s.handleFilteredSample(w, body.Query, collection, docs)
		return
	}
	s.searchCalls.Add(1)
	qInv, qOK := inverseL2Norm(qVec)
	rows := make([]map[string]any, 0, len(docs))
	for _, d := range docs {
		if len(d.vector) == 0 {
			continue
		}
		if tenant == "" && (!matchesSampleFilter(body.Query, "organization", d.organization) ||
			!matchesSampleFilter(body.Query, "corpusId", d.corpusID) ||
			!matchesSampleFilter(body.Query, "generationId", d.generationID)) {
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

func matchesSampleFilter(query, field, value string) bool {
	return strings.Contains(query, `{path:[`+strconv.Quote(field)+`],operator:Equal,valueText:`+strconv.Quote(value)+`}`)
}

func (s *syntheticClusterServer) handleFilteredSample(w http.ResponseWriter, query, collection string, docs []syntheticDoc) {
	// A filtered legacy sample must put the route predicate on the request
	// before any vector data is returned.
	var limit int
	_, page, _ := strings.Cut(query, "limit:")
	if _, err := fmt.Sscanf(page, "%d", &limit); err != nil {
		http.Error(w, "bad pagination", http.StatusBadRequest)
		return
	}
	_, bound, _ := strings.Cut(query, `{path:["id"],operator:GreaterThanEqual,valueText:"`)
	after, _, _ := strings.Cut(bound, `"`)
	rows := make([]map[string]any, 0, limit)
	for _, d := range docs {
		if !matchesSampleFilter(query, "organization", d.organization) ||
			!matchesSampleFilter(query, "corpusId", d.corpusID) ||
			!matchesSampleFilter(query, "generationId", d.generationID) {
			continue
		}
		if d.id < after {
			continue
		}
		additional := map[string]any{"id": d.id}
		if strings.Contains(query, "vectors{"+s.vectorName+"}") {
			additional["vectors"] = map[string][]float32{s.vectorName: d.vector}
		} else if !s.useNamedVecs {
			additional["vector"] = d.vector
		}
		rows = append(rows, map[string]any{
			"organization": d.organization, "corpusId": d.corpusID, "generationId": d.generationID,
			"modality": d.modality, "_additional": additional,
		})
		if len(rows) == limit {
			break
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Get": map[string]any{collection: rows}}})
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
	synctest.Test(t, func(t *testing.T) {
		const (
			org   = "example"
			space = "google/embeddinggemma-2@1"
		)
		srv, store := newSyntheticClusterServer(legacyVector)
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
		srv.setCluster(textTenant, []syntheticDoc{
			{id: "00000000-0000-0000-0000-000000000001", segmentID: "text-irrel-1", generationID: textRoute.Generation.ID, modality: "text", vector: []float32{0.8, 0.0, 0.6, 0.0}},
			{id: "00000000-0000-0000-0000-000000000002", segmentID: "text-irrel-2", generationID: textRoute.Generation.ID, modality: "text", vector: []float32{0.8, 0.0, -0.6, 0.0}},
		})
		srv.setCluster(photoTenant, []syntheticDoc{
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
		synctest.Wait()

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
		synctest.Wait()
		halfBeta, err := store.Search(context.Background(), routes, scope, query)
		if err != nil {
			t.Fatal(err)
		}
		if halfBeta[0].SegmentID != "photo-rel" || math.Abs(halfBeta[0].Score-0.36) > 1e-5 || math.Abs(halfBeta[1].Score-0.32) > 1e-5 {
			t.Fatalf("beta=0.5 results = %+v, want photo-rel=0.36, text=0.32", halfBeta)
		}
	})
}

func TestModalityCenteringSingleCorpusByteIdentical(t *testing.T) {
	const (
		org   = "example"
		space = "google/embeddinggemma-2@1"
	)
	srv, store := newSyntheticClusterServer(legacyVector)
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
	synctest.Test(t, func(t *testing.T) {
		const (
			org   = "example"
			space = "google/embeddinggemma-2@1"
		)
		srv, store := newSyntheticClusterServer(legacyVector)
		scope := corpus.Scope{Organization: org}
		stop := store.SetModalityCentering(ModalityCenteringConfig{
			Mode:   ModalityCenteringFirstOrder,
			Beta:   1.0,
			Sample: 4096,
		})
		defer stop()

		textGen1 := tenantRoute("corpus-text", "gen-text-1", space, false)
		photoGen1 := tenantRoute("corpus-photo", "gen-photo-1", space, false)
		srv.setCluster(tenantName(org, textGen1.CorpusID, textGen1.Generation.ID), []syntheticDoc{
			{id: "00000000-0000-0000-0000-000000000001", segmentID: "t1", generationID: textGen1.Generation.ID, vector: []float32{0.8, 0.0, 0.6, 0.0}},
		})
		srv.setCluster(tenantName(org, photoGen1.CorpusID, photoGen1.Generation.ID), []syntheticDoc{
			{id: "00000000-0000-0000-0000-000000000002", segmentID: "p1", generationID: photoGen1.Generation.ID, vector: []float32{0.0, 0.6, 0.0, 0.8}},
			{id: "00000000-0000-0000-0000-000000000012", segmentID: "p1-neg", generationID: photoGen1.Generation.ID, vector: []float32{0.0, -0.6, 0.0, 0.8}},
		})

		q := retrieval.Request{Mode: "semantic", Vector: []float32{0.8, 0.6, 0.0, 0.0}}

		// Warm gen-1.
		if _, err := store.Search(context.Background(), []retrieval.Route{textGen1, photoGen1}, scope, q); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()

		warm1, err := store.Search(context.Background(), []retrieval.Route{textGen1, photoGen1}, scope, q)
		if err != nil {
			t.Fatal(err)
		}
		if warm1[0].SegmentID != "p1" || math.Abs(warm1[0].Score-0.36) > 1e-5 {
			t.Fatalf("gen-1 warm = %+v, want p1=0.36", warm1)
		}

		<-time.After(time.Second)
		// Generation rebuild: photo moves to gen-photo-2 with a shifted centroid.
		photoGen2 := tenantRoute("corpus-photo", "gen-photo-2", space, false)
		srv.setCluster(tenantName(org, photoGen2.CorpusID, photoGen2.Generation.ID), []syntheticDoc{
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

		synctest.Wait()

		// Cached gen-2 centroid now applies while gen-1 stays usable.
		warm2, err := store.Search(context.Background(), []retrieval.Route{textGen1, photoGen2}, scope, q)
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(warm2[0].Score-0.0) > 1e-5 || math.Abs(warm2[1].Score-0.0) > 1e-5 {
			t.Fatalf("gen-2 warm scores = %+v, want both ~0.0 after refresh", warm2)
		}
		<-time.After(time.Second)
		afterRollover, err := store.Search(context.Background(), []retrieval.Route{textGen1, photoGen1}, scope, q)
		if err != nil {
			t.Fatal(err)
		}
		assertCandidatesEqual(t, afterRollover, warm1)

		// A third generation displaces gen-2 because the last query refreshed
		// gen-1's recency through the cache-hit path.
		<-time.After(time.Second)
		photoGen3 := tenantRoute("corpus-photo", "gen-photo-3", space, false)
		srv.setCluster(tenantName(org, photoGen3.CorpusID, photoGen3.Generation.ID), []syntheticDoc{
			{id: "00000000-0000-0000-0000-000000000004", segmentID: "p3", generationID: photoGen3.Generation.ID, vector: []float32{1, 0, 0, 0}},
		})
		if _, err := store.Search(context.Background(), []retrieval.Route{textGen1, photoGen3}, scope, q); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		calls := srv.cursorCalls.Load()
		stillWarm, err := store.Search(context.Background(), []retrieval.Route{textGen1, photoGen1}, scope, q)
		if err != nil {
			t.Fatal(err)
		}
		assertCandidatesEqual(t, stillWarm, warm1)
		synctest.Wait()
		if got := srv.cursorCalls.Load(); got != calls {
			t.Fatalf("recently hit generation was resampled: %d extra cursor requests", got-calls)
		}
		evicted, err := store.Search(context.Background(), []retrieval.Route{textGen1, photoGen2}, scope, q)
		if err != nil {
			t.Fatal(err)
		}
		assertCandidatesEqual(t, evicted, firstGen2)
	})
}

func TestModalityCenteringKeepsSharedSearchUntilEveryRouteIsReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const org, collection, space = "example", "LegacyShared", "google/embeddinggemma-2@1"
		srv, store := newSyntheticClusterServer(legacyVector)
		defer store.SetModalityCentering(ModalityCenteringConfig{Mode: ModalityCenteringFirstOrder, Beta: 1})()
		routes := []retrieval.Route{
			{CorpusID: "first", Generation: content.Generation{ID: "g1", Collection: collection, SpaceID: space}},
			{CorpusID: "second", Generation: content.Generation{ID: "g2", Collection: collection, SpaceID: space}},
		}
		var docs []syntheticDoc
		for i := range 64 {
			docs = append(docs, syntheticDoc{
				id: strconv.Itoa(i), segmentID: strconv.Itoa(i), organization: org,
				corpusID: "first", generationID: "g1", vector: []float32{1, 0},
			})
		}
		// 63 valid vectors plus a vectorless anchor must stay below readiness.
		for i := 64; i < 127; i++ {
			docs = append(docs, syntheticDoc{
				id: strconv.Itoa(i), segmentID: strconv.Itoa(i), organization: org,
				corpusID: "second", generationID: "g2", vector: []float32{0, 1},
			})
		}
		docs = append(docs, syntheticDoc{id: "127", organization: org, corpusID: "second", generationID: "g2"})
		srv.setDocs(collection, docs)
		query := retrieval.Request{Mode: "semantic", Vector: []float32{1, 0}, K: 1}
		search := func(wantRequests int64, wantScore float64) {
			t.Helper()
			before := srv.searchCalls.Load()
			hits, err := store.Search(context.Background(), routes, corpus.Scope{Organization: org}, query)
			if delta := srv.searchCalls.Load() - before; delta != wantRequests {
				t.Fatalf("search made %d requests, want %d", delta, wantRequests)
			}
			if err != nil || len(hits) != 1 || hits[0].Score != wantScore {
				t.Fatalf("search = %+v, %v, want one hit with score %g", hits, err, wantScore)
			}
			synctest.Wait()
		}
		search(1, 1) // Both routes are cold.
		const firstAttempts = 2
		if got := srv.filteredSampleCalls.Load(); got != firstAttempts {
			t.Fatalf("cold search made %d filtered samples, want %d", got, firstAttempts)
		}
		search(1, 1) // One route has 63 usable samples.
		<-time.After(30 * time.Second)
		search(1, 1) // Second attempt still has too few vectors.
		if got := srv.filteredSampleCalls.Load(); got != 3 {
			t.Fatalf("filtered sample attempts after first backoff = %d, want 3", got)
		}
		docs[127].vector = []float32{0, 1}
		docs[127].segmentID = "last"
		srv.setDocs(collection, docs)
		<-time.After(59 * time.Second)
		search(1, 1)
		if got := srv.filteredSampleCalls.Load(); got != 3 {
			t.Fatalf("retried before doubled backoff elapsed: %d filtered samples", got)
		}
		<-time.After(time.Second)
		search(1, 1) // Sampling starts, with this search still using shared ranking.
		search(2, 0)
	})
}

func TestModalityCenteringStopCancelsInFlightSampler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const org, space = "example", "google/embeddinggemma-2@1"
		srv, store := newSyntheticClusterServer(legacyVector)
		routes := []retrieval.Route{
			tenantRoute("text", "g1", space, false),
			tenantRoute("photo", "g2", space, false),
		}
		canceled := make(chan struct{}, len(routes))
		srv.cursorHook = func(w http.ResponseWriter, r *http.Request) bool {
			<-r.Context().Done()
			canceled <- struct{}{}
			return true
		}
		stop := store.SetModalityCentering(ModalityCenteringConfig{Mode: ModalityCenteringFirstOrder, Beta: 1})
		defer stop()

		search := func() {
			t.Helper()
			q := retrieval.Request{Mode: "semantic", Vector: []float32{1, 0}}
			if _, err := store.Search(context.Background(), routes, corpus.Scope{Organization: org}, q); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		search()
		search()
		if len(canceled) != 0 || srv.cursorCalls.Load() != int64(len(routes)) {
			t.Fatalf("samplers before stop: %d canceled, %d calls, want two blocked samplers", len(canceled), srv.cursorCalls.Load())
		}
		stop()
		if len(canceled) != len(routes) {
			t.Fatalf("stop canceled %d of %d blocked samplers", len(canceled), len(routes))
		}
		if store.modalityCenterer() != nil {
			t.Fatal("centerer still registered after stop")
		}
	})
}

func TestModalityCenteringLeavesLexicalHybridAndNonCosineUntouched(t *testing.T) {
	const (
		org   = "example"
		space = "google/embeddinggemma-2@1"
	)
	srv, store := newSyntheticClusterServer(legacyVector)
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
	const org, space = "example", "google/embeddinggemma-2@1"
	srv, store := newSyntheticClusterServer(legacyVector)
	route := tenantRoute("mixed", "g1", space, true)
	tenant := tenantName(org, route.CorpusID, route.Generation.ID)
	docs := []syntheticDoc{{id: "anchor"}} // Vectorless anchor consumes no sample budget.
	for i := range 64 {
		topic := float32(0.6)
		if i%2 != 0 {
			topic = -topic
		}
		docs = append(docs,
			syntheticDoc{id: fmt.Sprintf("text-%d", i), modality: "text", vector: []float32{0.8, 0, topic, 0}},
			syntheticDoc{id: fmt.Sprintf("image-%d", i), modality: "image", vector: []float32{0, topic, 0, 0.8}},
		)
	}
	docs = append(docs,
		syntheticDoc{id: "audio-1", modality: "audio", vector: []float32{0, 1, 0, 0}},
		syntheticDoc{id: "extra", modality: "image", vector: []float32{1, 0, 0, 0}},
	)
	srv.setDocs(tenant, docs)

	key := centroidKey{
		organization: org, corpusID: route.CorpusID, generationID: route.Generation.ID,
		collection: route.Generation.Collection, spaceID: space, vectorName: legacyVector,
	}
	cc, err := store.sampleRouteCentroids(context.Background(), key, route, 129)
	if err != nil || cc == nil || cc.count != 129 {
		t.Fatalf("sample = %+v, %v, want 129 vectors", cc, err)
	}
	assertVecApprox(t, cc.overall, []float32{0.8 * 64 / 129, 1.0 / 129, 0, 0.8 * 64 / 129})
	if got := srv.cursorCalls.Load(); got != 2 {
		t.Fatalf("cursor pages = %d, want 2 after a vectorless anchor", got)
	}

	q := []float32{0.8, 0.6, 0, 0}
	invNorm, _ := inverseL2Norm(q)
	for _, tc := range []struct {
		modalities []string
		dot        float64
		ready      bool
	}{
		{[]string{"image"}, 0, true},
		{[]string{"text"}, 0.64, true},
		{[]string{"text", "image"}, 0.32, true},
		{[]string{"audio"}, 0, false},
	} {
		dot, ready := cc.dot(q, invNorm, tc.modalities)
		if ready != tc.ready || math.Abs(dot-tc.dot) > 1e-5 {
			t.Errorf("dot for %v = %g, %t, want %g, %t", tc.modalities, dot, ready, tc.dot, tc.ready)
		}
	}
}

func TestModalityCenteringLegacyCollectionTenantIsolation(t *testing.T) {
	const orgA, orgB, space, collection = "org-a", "org-b", "google/embeddinggemma-2@1", "LegacyShared"
	route := retrieval.Route{CorpusID: "text", Generation: content.Generation{ID: "g1", Collection: collection, SpaceID: space}}
	key := centroidKey{
		organization: orgA, corpusID: route.CorpusID, generationID: route.Generation.ID,
		collection: collection, spaceID: space, vectorName: legacyVector,
	}
	for _, named := range []bool{true, false} {
		t.Run(fmt.Sprintf("named=%t", named), func(t *testing.T) {
			srv, store := newSyntheticClusterServer(legacyVector)
			srv.useNamedVecs = named
			srv.setDocs(collection, []syntheticDoc{
				{id: "1", organization: orgB, corpusID: "text", generationID: "g1", vector: []float32{0, 1}},
				{id: "2", organization: orgA, corpusID: "photo", generationID: "g1", vector: []float32{0, 1}},
				{id: "3", organization: orgA, corpusID: "text", generationID: "g2", vector: []float32{0, 1}},
				{id: "4", organization: orgA, corpusID: "text", generationID: "g1"},
				{id: "5", organization: orgA, corpusID: "text", generationID: "g1", vector: []float32{1, 0}},
				{id: "6", organization: orgA, corpusID: "text", generationID: "g1", vector: []float32{0, -1}},
			})
			cc, err := store.sampleRouteCentroids(context.Background(), key, route, 2)
			if srv.cursorCalls.Load() != 0 || srv.filteredSampleCalls.Load() != 2 {
				t.Fatalf("shared sampling issued %d cursors and %d filtered reads, want two filtered reads",
					srv.cursorCalls.Load(), srv.filteredSampleCalls.Load())
			}
			if err != nil || cc == nil || cc.count != 2 {
				t.Fatalf("shared sample = %+v, %v, want two distinct vectors from the matching route", cc, err)
			}
			assertVecApprox(t, cc.overall, []float32{0.5, -0.5})
		})
	}
}

type fakeGRPCCursorClient struct {
	pb.WeaviateClient
	mu            sync.Mutex
	requests      []*pb.SearchRequest
	pages         map[string][]*pb.SearchResult // key = after cursor
	filteredPages [][]*pb.SearchResult
}

func (f *fakeGRPCCursorClient) Search(_ context.Context, req *pb.SearchRequest, _ ...grpc.CallOption) (*pb.SearchReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	if f.filteredPages != nil {
		i := len(f.requests) - 1
		if i >= len(f.filteredPages) {
			return &pb.SearchReply{}, nil
		}
		return &pb.SearchReply{Results: f.filteredPages[i]}, nil
	}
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

func TestModalityCenteringGRPCLegacyFilterBeforePagination(t *testing.T) {
	const org, space, collection = "org-a", "google/embeddinggemma-2@1", "LegacyShared"
	store := New("http://weaviate.test")
	route := retrieval.Route{CorpusID: "photo", Generation: content.Generation{ID: "g1", Collection: collection, SpaceID: space}}
	params := map[string]string{"organization": org, "corpusId": "photo", "generationId": "g1"}
	row := func(id string, vector []float32) *pb.SearchResult {
		obj := grpcObj(id, "", legacyVector, vector)
		for name, value := range params {
			obj.Properties.NonRefProps.Fields[name] = &pb.Value{Kind: &pb.Value_TextValue{TextValue: value}}
		}
		return obj
	}
	first, second := row("2", []float32{1, 0}), row("3", []float32{0, 1})
	client := &fakeGRPCCursorClient{filteredPages: [][]*pb.SearchResult{
		{row("1", nil), first},
		{first, second}, // The inclusive UUID bound repeats the last object.
	}}
	store.grpc = client

	key := centroidKey{
		organization: org, corpusID: route.CorpusID, generationID: route.Generation.ID,
		collection: collection, spaceID: space, vectorName: legacyVector,
	}
	cc, err := store.sampleRouteCentroids(context.Background(), key, route, 2)
	if err != nil || cc == nil || cc.count != 2 {
		t.Fatalf("filtered gRPC sample = %+v, %v, want two distinct vectors", cc, err)
	}
	assertVecApprox(t, cc.overall, []float32{0.5, 0.5})
	if len(client.requests) != 2 {
		t.Fatalf("filtered requests = %d, want 2 pages", len(client.requests))
	}
	equals := func(field string) *pb.Filters {
		return &pb.Filters{
			Operator: pb.Filters_OPERATOR_EQUAL, Target: &pb.FilterTarget{Target: &pb.FilterTarget_Property{Property: field}},
			TestValue: &pb.Filters_ValueText{ValueText: params[field]},
		}
	}
	want := &pb.Filters{Operator: pb.Filters_OPERATOR_AND, Filters: []*pb.Filters{
		equals("organization"), equals("corpusId"), equals("generationId"),
	}}
	continued := &pb.Filters{Operator: pb.Filters_OPERATOR_AND, Filters: []*pb.Filters{want, {
		Operator:  pb.Filters_OPERATOR_GREATER_THAN_EQUAL,
		Target:    &pb.FilterTarget{Target: &pb.FilterTarget_Property{Property: "_id"}},
		TestValue: &pb.Filters_ValueText{ValueText: "2"},
	}}}
	for i, req := range client.requests {
		if req.GetAfter() != "" || req.GetOffset() != 0 || !proto.Equal(req.GetFilters(), []*pb.Filters{want, continued}[i]) {
			t.Errorf("page %d missing its route or UUID filter: %v", i, req)
		}
	}
}

func TestModalityCenteringMixedCorpusNDCGGain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			org   = "example"
			space = "google/embeddinggemma-2@1"
		)
		srv, store := newSyntheticClusterServer(legacyVector)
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
		srv.setCluster(tenantName(org, textRoute.CorpusID, textRoute.Generation.ID), textDocs)
		srv.setCluster(tenantName(org, photoRoute.CorpusID, photoRoute.Generation.ID), photoDocs)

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
		synctest.Wait()

		onNDCG := ndcg()
		gain := onNDCG - offNDCG
		if gain < 0.02 {
			t.Fatalf("mixed-corpus nDCG@10 gain = %.4f (off=%.4f, on=%.4f), want >= +0.02", gain, offNDCG, onNDCG)
		}
	})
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
		}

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

	var offsets [maxTenantSearches]float64
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if !c.offsets(ctx, store, routes, scope, q, offsets[:]) {
			b.Fatal("cached centroids unavailable")
		}
		applyCentroidOffsets(results, offsets[:])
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

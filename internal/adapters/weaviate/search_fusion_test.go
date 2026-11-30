package weaviate_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/weaviate"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// fusionHit is one object a fake collection returns: its distance for a
// vector query, its score for a keyword or hybrid one.
type fusionHit struct {
	segment  string
	distance float64
	score    string
}

// fusionStore answers each collection's search with fixed hits, as two
// independently indexed corpora would.
func fusionStore(t *testing.T, hits map[string][]fusionHit) *weaviate.Store {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/graphql" {
			http.NotFound(w, r)
			return
		}
		var body struct {
			Query string `json:"query"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			http.Error(w, "invalid query", http.StatusBadRequest)
			return
		}
		for collection, rows := range hits {
			if !strings.HasPrefix(body.Query, "{Get{"+collection+"(") {
				continue
			}
			objects := make([]map[string]any, len(rows))
			for i, row := range rows {
				objects[i] = map[string]any{
					"segmentId":    row.segment,
					"generationId": "gen-" + collection,
					"_additional":  map[string]any{"distance": row.distance, "score": row.score},
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Get": map[string]any{collection: objects}}})
			return
		}
		t.Errorf("query for an unknown collection: %s", body.Query)
		http.Error(w, "unknown collection", http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)
	return weaviate.New(server.URL)
}

func fusionRoute(collection, space string) retrieval.Route {
	return retrieval.Route{CorpusID: "corpus-" + collection, Generation: content.Generation{
		ID: "gen-" + collection, Collection: collection, SpaceID: space,
	}}
}

// A text corpus and an unrelated photo corpus searched together in one
// embedding space: a semantic search keeps each object's 1 - distance, so the
// photo corpus's best but poor match no longer ties the text corpus's strong
// one. Keyword and hybrid scores, and vectors of different spaces, are not
// comparable across corpora and keep the reciprocal-rank merge.
func TestSearchAcrossCorporaKeepsSemanticScoresOfOneSpace(t *testing.T) {
	const space = "example.text-embed@1"
	store := fusionStore(t, map[string][]fusionHit{
		"FusionText":   {{segment: "text-strong", distance: .15, score: "0.9"}, {segment: "text-fair", distance: .30, score: "0.4"}},
		"FusionPhotos": {{segment: "photo-noise", distance: .80, score: "0.7"}},
	})
	text, photos := fusionRoute("FusionText", space), fusionRoute("FusionPhotos", space)
	vector := []float32{1, 0, 0, 0}
	scope := corpus.Scope{Organization: "example"}
	if !store.UsesRouteRankFusion([]retrieval.Route{text, photos}) {
		t.Fatal("corpora in two collections must be searched one route at a time")
	}

	type want struct {
		segment string
		score   float64
	}
	rrf := []want{{"photo-noise", 1. / 61}, {"text-strong", 1. / 61}, {"text-fair", 1. / 62}}
	for _, tc := range []struct {
		name   string
		routes []retrieval.Route
		q      retrieval.Request
		want   []want
	}{
		{
			name:   "semantic in one space keeps raw scores",
			routes: []retrieval.Route{text, photos},
			q:      retrieval.Request{Mode: "semantic", Vector: vector},
			want:   []want{{"text-strong", .85}, {"text-fair", .70}, {"photo-noise", .20}},
		},
		{
			name:   "semantic in one named space keeps raw scores",
			routes: []retrieval.Route{fusionRoute("FusionText", "other@1"), fusionRoute("FusionPhotos", "other@2")},
			q:      retrieval.Request{Mode: "semantic", Vector: vector, Space: space},
			want:   []want{{"text-strong", .85}, {"text-fair", .70}, {"photo-noise", .20}},
		},
		{
			name:   "semantic truncates the merged list to K",
			routes: []retrieval.Route{photos, text},
			q:      retrieval.Request{Mode: "semantic", Vector: vector, K: 2},
			want:   []want{{"text-strong", .85}, {"text-fair", .70}},
		},
		{
			name:   "semantic across spaces merges ranks",
			routes: []retrieval.Route{text, fusionRoute("FusionPhotos", "example.image-embed@1")},
			q:      retrieval.Request{Mode: "semantic", Vector: vector},
			want:   rrf,
		},
		{
			name: "semantic across metrics merges ranks",
			routes: func() []retrieval.Route {
				a, b := text, photos
				a.Generation.Spaces = []content.GenerationSpace{{ID: space, Metric: "cosine"}}
				b.Generation.Spaces = []content.GenerationSpace{{ID: space, Metric: "dot"}}
				return []retrieval.Route{a, b}
			}(),
			q:    retrieval.Request{Mode: "semantic", Vector: vector},
			want: rrf,
		},
		{
			name: "semantic of a generation without metrics and a cosine one keeps raw scores",
			routes: func() []retrieval.Route {
				a := text
				a.Generation.Spaces = []content.GenerationSpace{{ID: space, Metric: "cosine"}}
				return []retrieval.Route{a, photos}
			}(),
			q:    retrieval.Request{Mode: "semantic", Vector: vector},
			want: []want{{"text-strong", .85}, {"text-fair", .70}, {"photo-noise", .20}},
		},
		{
			name: "semantic of a generation without metrics and a dot one merges ranks",
			routes: func() []retrieval.Route {
				b := photos
				b.Generation.Spaces = []content.GenerationSpace{{ID: space, Metric: "dot"}}
				return []retrieval.Route{text, b}
			}(),
			q:    retrieval.Request{Mode: "semantic", Vector: vector},
			want: rrf,
		},
		{
			name:   "semantic merged with keyword fallback keeps ranks",
			routes: []retrieval.Route{text, photos},
			q:      retrieval.Request{Mode: "semantic", Vector: vector, RankAcrossRoutes: true},
			want:   rrf,
		},
		{
			name:   "lexical merges ranks",
			routes: []retrieval.Route{text, photos},
			q:      retrieval.Request{Mode: "lexical", Query: "harbor"},
			want:   rrf,
		},
		{
			name:   "hybrid merges ranks",
			routes: []retrieval.Route{text, photos},
			q:      retrieval.Request{Mode: "hybrid", Query: "harbor", Vector: vector},
			want:   rrf,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := store.Search(context.Background(), tc.routes, scope, tc.q)
			if err != nil {
				t.Fatal(err)
			}
			got := make([]want, len(rows))
			for i, row := range rows {
				got[i] = want{row.SegmentID, row.Score}
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i].segment != tc.want[i].segment || math.Abs(got[i].score-tc.want[i].score) > 1e-9 {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// Every route of a search at the route cap is queried at once.
func TestSearchQueriesEveryRouteAtOnce(t *testing.T) {
	const routes = 16
	arrived := make(chan struct{}, routes)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		arrived <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		collection := strings.TrimPrefix(body.Query, "{Get{")
		collection = collection[:strings.IndexByte(collection, '(')]
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Get": map[string]any{collection: []any{}}}})
	}))
	defer server.Close()
	list := make([]retrieval.Route, routes)
	for i := range list {
		list[i] = fusionRoute(fmt.Sprintf("FusionCorpus%d", i), "example.text-embed@1")
	}
	// A smaller bound leaves a route that never starts: the search then ends
	// on its deadline instead of hanging the test.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := weaviate.New(server.URL).Search(ctx, list, corpus.Scope{Organization: "example"}, retrieval.Request{Mode: "semantic", Vector: []float32{1, 0}})
		done <- err
	}()
	for range routes {
		select {
		case <-arrived:
		case err := <-done:
			t.Fatalf("search ended before every route was queried: %v", err)
		}
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

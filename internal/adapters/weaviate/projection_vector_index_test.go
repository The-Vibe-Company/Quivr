package weaviate_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/adapters/weaviate"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

func TestVectorNamesFromV211(t *testing.T) {
	const space = "example.space@1"
	store := &weaviate.Store{LegacySpace: "builtin@1"}
	for _, tc := range []struct {
		generation string
		want       string
	}{
		{`{}`, "semantic_text_v1"},
		{`{"SpacesProjected":true}`, "s_532e3502a3ca703cfcfeeb75"},
		{`{"SpacesProjected":true,"spaces":[{"id":"example.space@1","index":{"quantization":"rq-8"}}]}`, "s_f3e618503db3ff7d92bfc45b"},
		{`{"SpacesProjected":true,"spaces":[{"id":"example.space@1","index":{"quantization":"rq-8","rescore_limit":64,"ef":256}}]}`, "s_12c2659a5265a18dc19f5fb0"},
		{`{"SpacesProjected":true,"spaces":[{"id":"example.space@1","index":{"quantization":"rq-1","rescore_limit":64}}]}`, "s_4a48d5b6f77fe9cf6891ed58"},
		{`{"SpacesProjected":true,"spaces":[{"id":"example.space@1","index":{"quantization":"none"}}]}`, "s_274df7db4395c5dfa509cc0f"},
	} {
		var g content.Generation
		if err := json.Unmarshal([]byte(tc.generation), &g); err != nil {
			t.Fatal(err)
		}
		if got := store.VectorName(g, space); got != tc.want {
			t.Errorf("VectorName for %s = %s, want %s", tc.generation, got, tc.want)
		}
	}
}

func TestNamedVectorDynamicEFSettings(t *testing.T) {
	const (
		collection = "DynamicEfTest"
		space      = "example.space@1"
	)
	type namedVector struct {
		VectorIndexType   string         `json:"vectorIndexType"`
		VectorIndexConfig map[string]any `json:"vectorIndexConfig"`
	}
	type schema struct {
		VectorConfig map[string]namedVector `json:"vectorConfig"`
	}
	var mu sync.Mutex
	class := schema{}
	writes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/schema/"+collection:
			_ = json.NewEncoder(w).Encode(class)
		case r.Method == http.MethodPut && r.URL.Path == "/v1/schema/"+collection:
			var next schema
			if err := json.NewDecoder(r.Body).Decode(&next); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			class = next
			writes++
		case r.Method == http.MethodPost && r.URL.Path == "/v1/graphql":
			_, _ = w.Write([]byte(`{"data":{"Get":{"DynamicEfTest":[]}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	for i, index := range []content.VectorIndex{
		{Quantization: content.QuantizationRQ8, RescoreLimit: -1, EF: -1, DynamicEFMin: 140, DynamicEFMax: 260, DynamicEFFactor: 5},
		{Quantization: content.QuantizationRQ8, RescoreLimit: -1, EF: -1, DynamicEFMin: 160, DynamicEFMax: 420, DynamicEFFactor: 3},
		{Quantization: content.QuantizationRQ8, RescoreLimit: -1, EF: -1},
	} {
		store := weaviate.New(server.URL)
		g := content.Generation{
			ID: "g1", Collection: collection, SpaceID: space, SpacesProjected: true,
			Spaces: []content.GenerationSpace{{ID: space, Index: &index}},
		}
		_, err := store.Search(context.Background(), []retrieval.Route{{CorpusID: "c1", Generation: g}},
			corpus.Scope{Organization: "org-1", Corpora: []string{"*"}},
			retrieval.Request{Mode: "semantic", Query: "query", Space: space, Vector: []float32{1, 0}})
		if err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		updated, gotWrites := class, writes
		mu.Unlock()
		if gotWrites != i+1 {
			t.Fatalf("schema writes = %d, want %d for %+v", gotWrites, i+1, index)
		}
		name := store.VectorName(g, space)
		cfg := updated.VectorConfig[name].VectorIndexConfig
		if len(updated.VectorConfig) != 1 || cfg == nil {
			t.Fatalf("schema vector config = %+v, want only %s", updated.VectorConfig, name)
		}
		rq, _ := cfg["rq"].(map[string]any)
		if got := rq["rescoreLimit"]; got != float64(-1) {
			t.Errorf("schema rq.rescoreLimit = %v, want -1", got)
		}
		for key, want := range map[string]int{
			"ef": index.EF, "dynamicEfMin": index.DynamicEFMin,
			"dynamicEfMax": index.DynamicEFMax, "dynamicEfFactor": index.DynamicEFFactor,
		} {
			got, present := cfg[key]
			if (want == 0 && present) || (want != 0 && got != float64(want)) {
				t.Errorf("schema %s = %v, want %d (0 means omitted)", key, got, want)
			}
		}
	}
}

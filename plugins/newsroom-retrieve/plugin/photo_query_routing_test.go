package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestPhotoQueryTranslationStaysInBM25(t *testing.T) {
	const query = "des enfants jouent au basket"
	const english = "children playing basketball"
	for _, scoreSpace := range []string{"logit", "prob"} {
		t.Run(scoreSpace, func(t *testing.T) {
			var calls atomic.Int32
			translator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var input map[string]string
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input["query"] != query || input["target_language"] != "en" {
					t.Errorf("translation request = %v, decode error = %v", input, err)
					http.Error(w, "bad query", http.StatusBadRequest)
					return
				}
				fmt.Fprint(w, `{"translation":"children playing basketball"}`)
			}))
			defer translator.Close()
			tei := newTEI(t, func(string, int) float64 { return 0.6 })
			mm := newMMServer(t, func(i int) float64 { return float64(i) })
			extra := fmt.Sprintf(`,"photo_query_routing_endpoint":%q,"rerank_score_space":%q,"lexical_coverage_power":1`, translator.URL, scoreSpace)
			req := photoOnlyRequest(tei.srv.URL, mm.srv.URL, extra, 3)
			photos := req.Served[0].Candidates
			req.Round, req.Query.Text, req.Query.Mode = 1, query, "hybrid"
			req.Served = nil
			r := retriever{client: newRerankHTTPClient()}

			req.Scope.Modalities = nil
			mixed, err := r.Search(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			for _, leg := range mixed.Requests {
				if leg.QueryText == english {
					t.Fatalf("mixed scope requested English translation: %+v", leg)
				}
			}
			if got := calls.Load(); got != 0 {
				t.Fatalf("mixed scope called the photo translation service %d times", got)
			}

			req.Scope.Modalities = []string{"image"}
			first, err := r.Search(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if len(first.Requests) != 3 {
				t.Fatalf("want native visual and BM25 plus English BM25, got %+v", first.Requests)
			}
			for i, want := range []struct {
				primitive, text string
			}{{"near_vector", query}, {"bm25", "enfants jouent basket"}, {"bm25", english}} {
				got := first.Requests[i]
				if got.Primitive != want.primitive || got.QueryText != want.text {
					t.Fatalf("leg %d = %+v, want %s %q", i, got, want.primitive, want.text)
				}
				req.Served = append(req.Served, quivrplugin.ServedRequest{
					Round: 1, RequestIndex: i, Request: got, Candidates: photos[i : i+1],
				})
			}

			req.Round = 2
			answer, err := r.Search(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			got := rankIDs(answer)
			slices.Sort(got)
			if want := []string{"P000", "P001", "P002"}; !slices.Equal(got, want) {
				t.Fatalf("ranking must fuse candidates from all legs, got %v, want %v", got, want)
			}
			mm.mu.Lock()
			defer mm.mu.Unlock()
			if len(mm.bodies) != 1 || mm.bodies[0]["query"] != query {
				t.Fatalf("VLM must receive the native query, got %v", mm.bodies)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("translation was called %d times across two rounds", got)
			}
		})
	}
}

func TestPhotoQueryRoutingChangesFirstStagePreference(t *testing.T) {
	for _, tc := range []struct {
		name, text, config, top string
		dense, lexical          float64
	}{
		{"default", "boats moored by the harbour", "", "caption", 0.45, 0.55},
		{"named", "boats off Port Gray", `,"photo_query_routing_endpoint":"http://translator.example"`, "caption", 0.55, 0.45},
		{"descriptive", "boats moored by the harbour", `,"photo_query_routing_endpoint":"http://translator.example"`, "visual", 0.45, 0.55},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := photoOnlyRequest("", "", "", 2)
			req.Profile, req.Query.Text, req.Query.Mode = "default", tc.text, "hybrid"
			req.Configuration = json.RawMessage(fmt.Sprintf(`{"fusion":"rrf","dense_weight":%g,"lexical_weight":%g,"title_lead_weight":0,"passage_ratio_weight":0,"passage_support_weight":0%s}`, tc.dense, tc.lexical, tc.config))
			req.Served = []quivrplugin.ServedRequest{
				{Round: 1, RequestIndex: 0, Request: quivrplugin.CandidateRequest{
					Primitive: quivrplugin.PrimitiveNearVector, QueryText: tc.text, Space: "sp", Filter: textToImageFilter(),
				}, Candidates: []quivrplugin.Candidate{{SegmentID: "visual", RecordID: "v", Modality: "image", Score: 0.8}}},
				{Round: 1, RequestIndex: 1, Request: quivrplugin.CandidateRequest{
					Primitive: quivrplugin.PrimitiveBM25, QueryText: tc.text,
				}, Candidates: []quivrplugin.Candidate{{SegmentID: "caption", RecordID: "c", Modality: "image", Score: 1}}},
			}
			answer, err := (retriever{}).Search(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if ids := rankIDs(answer); len(ids) != 2 || ids[0] != tc.top {
				t.Fatalf("ranking = %v, want %q first", ids, tc.top)
			}
		})
	}
}

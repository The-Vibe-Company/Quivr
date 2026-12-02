package plugin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestImageQueryRerankSearch(t *testing.T) {
	for _, tc := range []struct {
		name, mode, profile, queryMode string
		wantsCall, wantsCaption        bool
		order                          []string
	}{
		{"default off", "", "deep", "image", false, false, []string{"a", "b", "c"}},
		{"fast", "image", "default", "image", false, false, []string{"a", "b", "c"}},
		{"image", "image", "deep", "image", true, false, []string{"c", "a", "b"}},
		{"image and caption", "image_caption", "deep", "image", true, true, []string{"c", "a", "b"}},
		{"older server", "image", "deep", "", true, false, []string{"a", "b", "c"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan multimodalRequest, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req multimodalRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				requests <- req
				fmt.Fprintf(w, `[{"index":2,"score":2,"raw_score":2,"query_mode":%q},{"index":1,"score":-1,"raw_score":-1,"query_mode":%q},{"index":0,"score":1,"raw_score":1,"query_mode":%q}]`,
					tc.queryMode, tc.queryMode, tc.queryMode)
			}))
			defer server.Close()

			cfg := fmt.Sprintf(`{"rerank_multimodal_endpoint":%q}`, server.URL)
			if tc.mode != "" {
				cfg = fmt.Sprintf(`{"rerank_multimodal_endpoint":%q,"rerank_image_query":%q}`, server.URL, tc.mode)
			}
			req := &quivrplugin.SearchRequest{Configuration: json.RawMessage(cfg), Round: 1, Profile: tc.profile, Limit: 10,
				Spaces: []quivrplugin.SearchSpace{{ID: "vision", Role: "served", Indexes: []string{"image"}, QueryModalities: []string{"image"}}}}
			req.Query.BlobID, req.Query.Modality, req.Query.Mode = "query", "image", "hybrid"
			ranker := retriever{client: server.Client()}
			first, err := ranker.Search(t.Context(), req)
			if err != nil || len(first.Requests) != 1 {
				t.Fatalf("first round: %v, %v", first, err)
			}
			leg := first.Requests[0]
			if leg.IncludeQueryImage != tc.wantsCall || (leg.Thumbnails > 0) != tc.wantsCall {
				t.Fatalf("unexpected image transport request: %+v", leg)
			}
			req.Round = 2
			req.Query.ImageBase64 = []byte("query pixels")
			req.Served = []quivrplugin.ServedRequest{{Round: 1, Request: leg}}
			for i, id := range []string{"a", "b", "c"} {
				req.Served[0].Candidates = append(req.Served[0].Candidates, quivrplugin.Candidate{
					SegmentID: id, RecordID: id, Modality: "image", Score: 0.9 - 0.1*float64(i),
					Text: "Distinct photograph caption", Thumbnail: &quivrplugin.CandidateThumbnail{Data: []byte("candidate pixels " + id)},
				})
			}

			result, err := ranker.Search(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			var order []string
			for _, hit := range result.Ranking {
				order = append(order, hit.SegmentID)
			}
			if !slices.Equal(tc.order, order) {
				t.Fatalf("order %v, want %v", order, tc.order)
			}
			if got := strings.Contains(result.Ranking[0].Explanation, "i2i_fallback="); got != (tc.wantsCall && tc.queryMode == "") {
				t.Fatalf("unexpected fallback marker: %s", result.Ranking[0].Explanation)
			}
			select {
			case attempt := <-requests:
				if !tc.wantsCall || string(attempt.QueryImageBase64) != "query pixels" ||
					attempt.Query != "" || len(attempt.Documents) != 3 || !attempt.RawScore {
					t.Fatalf("unexpected request: %+v", attempt)
				}
				for _, doc := range attempt.Documents {
					if (doc.Text != "") != tc.wantsCaption || doc.ImageBase64 == "" {
						t.Fatalf("unexpected document: %+v", doc)
					}
				}
			default:
				if tc.wantsCall {
					t.Fatal("expected image reranker call")
				}
			}
		})
	}
}

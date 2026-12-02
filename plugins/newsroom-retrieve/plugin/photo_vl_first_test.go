package plugin

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// The same Search call owns scope isolation, incumbent eligibility and the
// image-only VL ordering. Stub only the inference endpoints and candidate IO.
func TestPhotoVLFirstSearch(t *testing.T) {
	for _, scoreSpace := range []string{"logit", "prob"} {
		t.Run(scoreSpace, func(t *testing.T) {
			tei := newSigmoidTEI(t, func(string) float64 { return 4 })
			mm := newMMServer(t, func(i int) float64 { return []float64{1, 2, 4}[i] })
			dense := []quivrplugin.Candidate{
				compositionPhoto(0, .84, "A cap near the fountain."),
				compositionPhoto(1, .79, "A brimmed hat on the bench."),
			}
			newPhoto := compositionPhoto(2, .77, "A hat above the fountain.")
			config := map[string]any{
				"rerank_endpoint": tei.srv.URL, "rerank_multimodal_endpoint": mm.srv.URL,
				"rerank_score_space": scoreSpace, "rerank_ranking": "rerank_only",
				"rerank_multimodal_scale": 1, "rerank_multimodal_top_k": 2,
			}
			r := retriever{client: newRerankHTTPClient()}
			search := func(profile, modality, mode string, optIn bool, limit int) *quivrplugin.SearchAnswer {
				t.Helper()
				if optIn {
					config["photo_vl_first"] = true
				} else {
					delete(config, "photo_vl_first")
				}
				raw, err := json.Marshal(config)
				if err != nil {
					t.Fatal(err)
				}
				req := &quivrplugin.SearchRequest{Round: 1, Profile: profile, Limit: limit, Configuration: raw,
					Spaces: []quivrplugin.SearchSpace{
						{ID: "photos", Role: "served", Indexes: []string{"image"}, QueryModalities: []string{"text", "image"}},
						{ID: "articles", Role: "served", Indexes: []string{"text"}, QueryModalities: []string{"text"}},
					}}
				if modality != "" {
					req.Scope.Modalities = []string{modality}
				}
				req.Query.Text, req.Query.Mode = "a hat at the fountain", mode
				if mode == "image" {
					req.Query.Modality, req.Query.BlobID = "image", "blob"
					req.Query.Mode = "semantic"
				}
				first, err := r.Search(t.Context(), req)
				if err != nil {
					t.Fatal(err)
				}
				wantAlternate := profile == "deep" && modality == "image" && mode == "hybrid" && optIn
				if !wantAlternate {
					return first
				}
				if len(first.Requests) != 6 {
					t.Fatalf("got %d requests, want two incumbent and four alternate legs", len(first.Requests))
				}
				legs := [][]quivrplugin.Candidate{dense, nil, dense, {newPhoto}, {newPhoto}, {dense[0]}}
				for i, leg := range first.Requests {
					if i >= 2 && (leg.K != 100 || leg.GroupBy != "record" || leg.Thumbnails != 30) {
						t.Fatalf("bad alternate leg %d: %+v", i, leg)
					}
					req.Served = append(req.Served, quivrplugin.ServedRequest{
						Round: 1, RequestIndex: i, Request: leg, Candidates: legs[i],
					})
				}
				req.Round = 2
				answer, err := r.Search(t.Context(), req)
				if err != nil {
					t.Fatal(err)
				}
				return answer
			}

			for _, route := range []struct{ profile, modality, mode string }{
				{"default", "image", "hybrid"}, {"deep", "", "hybrid"}, {"deep", "text", "hybrid"},
				{"deep", "image", "lexical"}, {"deep", "image", "image"},
			} {
				off := search(route.profile, route.modality, route.mode, false, 2)
				on := search(route.profile, route.modality, route.mode, true, 2)
				offJSON, _ := json.Marshal(off)
				onJSON, _ := json.Marshal(on)
				if string(offJSON) != string(onJSON) {
					t.Fatalf("routing changed for %+v", route)
				}
			}
			answer := search("deep", "image", "hybrid", true, 2)
			if !slices.Equal(rankIDs(answer), []string{"P002", "P000"}) || mm.calls() != 2 {
				t.Fatalf("got ranked %v with %d VL calls, want the crop+joint photo promoted after eligibility", rankIDs(answer), mm.calls())
			}
			for _, doc := range mm.bodies[1]["documents"].([]any) {
				if _, ok := doc.(map[string]any)["text"]; ok {
					t.Fatal("photo VL ordering must score pixels alone")
				}
			}
			config["relevance_floor"] = 1.5
			config["relevance_cutoff_conf"] = 0
			config["relevance_cutoff_min_keep"] = 0
			short := search("deep", "image", "hybrid", true, 2)
			if !slices.Equal(rankIDs(short), []string{"P001"}) || mm.calls() != 3 {
				t.Fatalf("short incumbent page changed or invoked alternate VL: %v, calls=%d", rankIDs(short), mm.calls())
			}
			config["abstention_logit_floor"] = 10
			config["abstention_carz_floor"] = 20
			empty := search("deep", "image", "hybrid", true, 2)
			if len(empty.Ranking) != 0 || mm.calls() != 4 {
				t.Fatalf("abstention must avoid alternate VL: %v, calls=%d", rankIDs(empty), mm.calls())
			}
			config["soft_abstention"] = true
			soft := search("deep", "image", "hybrid", true, 2)
			if len(soft.Ranking) != 2 || !strings.HasSuffix(soft.Ranking[0].Explanation, softAbstentionMarker) || mm.calls() != 5 {
				t.Fatalf("soft abstention must avoid alternate VL: %v, calls=%d", rankIDs(soft), mm.calls())
			}
		})
	}
}

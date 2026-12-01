package plugin

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestProtectedAgreementSearchDepth(t *testing.T) {
	for _, space := range []string{"logit", "prob"} {
		t.Run(space, func(t *testing.T) {
			for _, tc := range []struct {
				name, policy string
				scope        []string
				limit, swap  int
				weak         bool
				want         int
			}{
				{name: "strong", scope: []string{"image"}, limit: 10, want: 8},
				{name: "moderate", scope: []string{"image"}, limit: 10, swap: 2, want: 12},
				{name: "disagreement", scope: []string{"image"}, limit: 10, swap: 10, want: 20},
				{name: "weak", scope: []string{"image"}, limit: 10, weak: true, want: 20},
				{name: "mixed", scope: []string{"text", "image"}, limit: 10, want: 20},
				{name: "recall", scope: []string{"image"}, limit: 50, want: 20},
				{name: "default", scope: []string{"image"}, limit: 10, policy: "omitted", want: 20},
			} {
				t.Run(tc.name, func(t *testing.T) {
					tei := newSigmoidTEI(t, func(string) float64 { return 1 })
					mm := newMMServer(t, func(i int) float64 { return 2.5 - .1*float64(i) })
					cfg := map[string]any{
						"rerank_endpoint": tei.srv.URL, "rerank_multimodal_endpoint": mm.srv.URL,
						"rerank_score_space": space, "visual_reserve_k": 6,
					}
					if tc.policy == "" {
						cfg["rerank_multimodal_depth_policy"] = "protected_agreement"
					}
					raw, err := json.Marshal(cfg)
					if err != nil {
						t.Fatal(err)
					}
					req := deepReq("harbour rescue", tc.scope...)
					req.Configuration, req.Round, req.Limit = raw, 1, tc.limit
					req.Spaces = []quivrplugin.SearchSpace{
						{ID: "text", Role: "served", Indexes: []string{"text"}, QueryModalities: []string{"text"}},
						{ID: "image", Role: "served", Indexes: []string{"image"}, QueryModalities: []string{"text", "image"}},
					}
					r := retriever{client: newRerankHTTPClient()}
					first, err := r.Search(t.Context(), req)
					if err != nil {
						t.Fatal(err)
					}
					for i, leg := range first.Requests {
						var candidates []quivrplugin.Candidate
						for j := range 20 {
							score := .59 - .001*float64(j)
							if j == 0 {
								score = .96
							}
							caption := fmt.Sprintf("Photo %d harbour rescue. %s", j, strings.Repeat("Photographers gathered at the coastal harbour for the annual rescue exercise. ", 3))
							if j == 0 && tc.weak {
								caption = "Harbour rescue"
							}
							bundle := vlmPhotoWithScores(j, score, 0, 0, false, caption)
							photo := bundle.BestSeg
							photo.Thumbnail = bundle.Thumbnail
							switch {
							case leg.Primitive == quivrplugin.PrimitiveBM25:
								rank := j
								if j >= 10-tc.swap && j < 10 {
									rank += tc.swap
								} else if j >= 10 && j < 10+tc.swap {
									rank -= tc.swap
								}
								photo.Score = float64(30 - rank)
								candidates = append(candidates, photo)
							case leg.Space == "image":
								candidates = append(candidates, photo)
							}
						}
						req.Served = append(req.Served, quivrplugin.ServedRequest{Round: 1, RequestIndex: i, Request: leg, Candidates: candidates})
					}
					req.Round = 2
					answer, err := r.Search(t.Context(), req)
					if err != nil {
						t.Fatal(err)
					}
					if len(answer.Ranking) == 0 || mm.calls() != 1 {
						t.Fatalf("expected ranking and one VL call, got %d results and %d calls", len(answer.Ranking), mm.calls())
					}
					sent := make(map[int]bool)
					for _, doc := range mm.bodies[0]["documents"].([]any) {
						raw, err := base64.StdEncoding.DecodeString(doc.(map[string]any)["image_base64"].(string))
						if err != nil || len(raw) == 0 {
							t.Fatal("expected encoded test thumbnail")
						}
						sent[int(raw[len(raw)-1])] = true
					}
					if len(sent) != tc.want {
						t.Fatalf("VL sent %d photos, want %d", len(sent), tc.want)
					}
					for i := range 6 {
						if _, ok := sent[i]; !ok {
							t.Fatalf("the visual reserve lost photo %d", i)
						}
					}
				})
			}
		})
	}
}

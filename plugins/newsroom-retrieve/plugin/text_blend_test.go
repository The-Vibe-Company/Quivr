package plugin

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestTextLanguageBlendThroughSearch(t *testing.T) {
	for _, space := range []string{"logit", "prob"} {
		t.Run(space, func(t *testing.T) {
			tei := newSigmoidTEI(t, func(doc string) float64 {
				if strings.Contains(doc, "survey") {
					return 8
				}
				return -8
			})
			mm := newMMServer(t, func(int) float64 { return 1 })
			config := compositionConfig(t, space, tei, mm)
			config["relevance_cutoff_fill"] = true
			config["relevance_fill_min_prefix"] = 1
			config["soft_abstention"] = true
			config["rerank_ranking"] = "rerank_only"
			articles := []quivrplugin.Candidate{
				compositionText("T000", "", "A rail timetable", .96),
				compositionText("T001", "", "A local river survey", .88),
				compositionText("T002", "", "A food market", .75),
			}
			photos := []quivrplugin.Candidate{compositionPhoto(0, .89, "A river survey team works beside the stone bridge at sunset after taking measurements earlier that afternoon.")}
			run := func(t *testing.T, query, profile string, scope []string, overrides map[string]any) *quivrplugin.SearchAnswer {
				t.Helper()
				current := maps.Clone(config)
				maps.Copy(current, overrides)
				raw, err := json.Marshal(current)
				if err != nil {
					t.Fatal(err)
				}
				req := &quivrplugin.SearchRequest{Round: 1, Profile: profile, Limit: 3, Configuration: raw,
					Spaces: []quivrplugin.SearchSpace{
						{ID: "text-space", Role: "served", Indexes: []string{"text"}, QueryModalities: []string{"text"}},
						{ID: "image-space", Role: "served", Indexes: []string{"image"}, QueryModalities: []string{"text", "image"}},
					}}
				req.Query.Text, req.Query.Mode = query, "hybrid"
				req.Scope.Modalities = scope
				r := retriever{client: newRerankHTTPClient()}
				first, err := r.Search(t.Context(), req)
				if err != nil {
					t.Fatal(err)
				}
				for i, leg := range first.Requests {
					var candidates []quivrplugin.Candidate
					if leg.Primitive == "near_vector" {
						switch leg.Space {
						case "text-space":
							if !isImageOnlyScope(scope) {
								candidates = articles
							}
						case "image-space":
							if scopeAllowsImage(scope) {
								candidates = photos
							}
						}
					}
					req.Served = append(req.Served, quivrplugin.ServedRequest{Round: 1, RequestIndex: i, Request: leg, Candidates: candidates})
				}
				req.Round = 2
				answer, err := r.Search(t.Context(), req)
				if err != nil {
					t.Fatal(err)
				}
				for _, hit := range answer.Ranking {
					if strings.Contains(hit.Explanation, "fallback=") {
						t.Fatalf("unexpected fallback: %s", hit.Explanation)
					}
				}
				return answer
			}
			enabled := map[string]any{
				"rerank_text_language_blend": true,
				"photo_abstention_cascade":   compositionPhotoGate(-2),
			}
			text := []string{"text"}
			for _, tc := range []struct {
				name, query, mode string
				weight            float64
			}{
				{"English", "The bridge over the river", "linear", .50},
				{"French", "Les ponts dans une ville", "zscore", .75},
			} {
				t.Run(tc.name, func(t *testing.T) {
					off := run(t, tc.query, "deep", text, nil)
					if len(off.Ranking) == 0 || !strings.Contains(off.Ranking[0].Explanation, "deep(rerank_only,") {
						t.Fatalf("omitting the knob must keep the configured ranking, got %+v", off.Ranking)
					}
					want := run(t, tc.query, "deep", text, map[string]any{"rerank_ranking": tc.mode, "rerank_weight": tc.weight})
					got := run(t, tc.query, "deep", text, enabled)
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("routed answer = %+v, want configured %s at %.2f: %+v", got, tc.mode, tc.weight, want)
					}
					if len(got.Ranking) != 3 || got.Ranking[0].SegmentID != "T001" ||
						!strings.Contains(got.Ranking[0].Explanation, "deep("+tc.mode+",") {
						t.Fatalf("expected the routed prefix and two filled hits, got %+v", got.Ranking)
					}
					options := maps.Clone(enabled)
					options["relevance_cutoff_fill"] = false
					short := run(t, tc.query, "deep", text, options)
					if len(short.Ranking) != 1 || short.Ranking[0] != got.Ranking[0] {
						t.Fatalf("cutoff fill must preserve the singleton prefix, got %+v", short.Ranking)
					}
					options["relevance_cutoff_fill"] = true
					options["abstention_logit_floor"], options["abstention_carz_floor"] = 20, 20
					assertSoftAbstentionPage(t, run(t, tc.query, "default", text, options),
						run(t, tc.query, "deep", text, options), 3)
				})
			}
			t.Run("photo cascade", func(t *testing.T) {
				const query = "The bridge over the river"
				photo := []string{"image"}
				options := maps.Clone(enabled)
				options["rerank_multimodal_skip_4b_margin"] = 0
				options["rerank_multimodal_depth_policy"] = "fixed"
				fast := run(t, query, "default", photo, options)
				beforeVLM, beforeText := mm.calls(), tei.sent()
				assertSoftAbstentionPage(t, fast, run(t, query, "deep", photo, options), 1)
				options["soft_abstention"] = false
				if got := run(t, query, "deep", photo, options); len(got.Ranking) != 0 {
					t.Fatalf("below the band without soft abstention, got %v", rankIDs(got))
				}
				options["soft_abstention"] = true
				options["photo_abstention_cascade"] = compositionPhotoGate(2)
				if got := run(t, query, "deep", photo, options); !slices.Equal(got.Ranking, fast.Ranking) {
					t.Fatalf("above the band, got %v, want fast page %v", rankIDs(got), rankIDs(fast))
				}
				if mm.calls() != beforeVLM || tei.sent() != beforeText {
					t.Fatal("cheap rejects and accepts must avoid both rerankers")
				}

				delete(options, "photo_abstention_cascade")
				deep := run(t, query, "deep", photo, options)
				beforeVLM = mm.calls()
				options["photo_abstention_cascade"] = compositionPhotoGate(0)
				got := run(t, query, "deep", photo, options)
				if mm.calls() != beforeVLM+1 || !slices.Equal(got.Ranking, deep.Ranking) || len(got.Ranking) == 0 {
					t.Fatalf("inside the band, got %v, want ordinary deep page %v from one VLM call", rankIDs(got), rankIDs(deep))
				}
			})
			for _, tc := range []struct {
				name, query, profile string
				scope                []string
			}{
				{"unknown", "Bridge repairs", "deep", text},
				{"ambiguous", "The bridge avec un pont", "deep", text},
				{"mixed", "The bridge over the river", "deep", []string{"text", "image"}},
				{"photo", "The bridge over the river", "deep", []string{"image"}},
				{"unscoped", "The bridge over the river", "deep", nil},
				{"fast", "The bridge over the river", "default", text},
			} {
				t.Run(tc.name, func(t *testing.T) {
					options := map[string]any{"rerank_multimodal_skip_4b_margin": 0, "rerank_multimodal_depth_policy": "fixed"}
					want := run(t, tc.query, tc.profile, tc.scope, options)
					priorVLCalls := mm.calls()
					options["rerank_text_language_blend"] = true
					got := run(t, tc.query, tc.profile, tc.scope, options)
					if tc.profile == "deep" && scopeAllowsImage(tc.scope) && mm.calls() <= priorVLCalls {
						t.Fatal("expected the normal visual scoring path")
					}
					if len(got.Ranking) == 0 || !slices.Equal(got.Ranking, want.Ranking) {
						t.Fatalf("expected configured ranking for %s, got %+v, want %+v", tc.name, got.Ranking, want.Ranking)
					}
				})
			}
		})
	}
}

func compositionPhotoGate(bias float64) map[string]any {
	return map[string]any{"low": .3, "high": .7, "weights": make([]float64, 17), "bias": bias}
}

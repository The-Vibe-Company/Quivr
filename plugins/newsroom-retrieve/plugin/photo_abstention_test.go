package plugin

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestPhotoAbstentionSearchComposition(t *testing.T) {
	for _, space := range []string{"logit", "prob"} {
		t.Run(space, func(t *testing.T) {
			tei := newSigmoidTEI(t, func(caption string) float64 {
				switch {
				case strings.Contains(caption, "matching"):
					return 6
				case strings.Contains(caption, "ambiguous"):
					return -1
				default:
					return -8
				}
			})
			mm := newMMServer(t, func(photo int) float64 {
				if photo == 4 {
					return 3
				}
				return -4
			})
			mm.weakImageOnly = true
			cfg := compositionConfig(t, space, tei, mm)
			cfg["photo_abstention_caption_band"] = []float64{-2, -1}
			cfg["fast_photo_full_frame_rrf"] = true
			cfg["visual_regions"] = []string{"visual_full", "joint"}
			cfg["relevance_cutoff_fill"] = true
			cfg["relevance_fill_min_prefix"] = 1
			cfg["rerank_text_language_blend"] = true

			r := retriever{client: newRerankHTTPClient()}
			query := quivrplugin.SearchRequest{
				Profile: "deep", Round: 1, Limit: 10,
				Spaces: []quivrplugin.SearchSpace{{ID: "served", Role: "served",
					Indexes: []string{"text", "image"}, QueryModalities: []string{"text", "image"}}},
			}
			query.Query.Text, query.Query.Mode = "Lena Varga portrait sunset", "hybrid"
			query.Scope.Modalities = []string{"image"}

			run := func(req quivrplugin.SearchRequest, current map[string]any, photos []quivrplugin.Candidate) (*quivrplugin.SearchAnswer, error) {
				t.Helper()
				raw, err := json.Marshal(current)
				if err != nil {
					t.Fatal(err)
				}
				req.Configuration = raw
				plan, err := r.Search(t.Context(), &req)
				if err != nil {
					return nil, err
				}
				req.Round = 2
				for i, request := range plan.Requests {
					candidates := photos
					if !isImageOnlyScope(req.Scope.Modalities) && !requestFiltersOnlyImage(request) {
						candidates = []quivrplugin.Candidate{compositionText("article", "Lena Varga", "A matching article about a sunset portrait.", .8)}
					}
					if request.Thumbnails == 0 && len(candidates) > 0 {
						candidates = slices.Clone(candidates)
						for i := range candidates {
							candidates[i].Thumbnail = nil
						}
					}
					req.Served = append(req.Served, quivrplugin.ServedRequest{Round: 1, RequestIndex: i, Request: request, Candidates: candidates})
				}
				return r.Search(t.Context(), &req)
			}
			mustRun := func(req quivrplugin.SearchRequest, current map[string]any, photos []quivrplugin.Candidate) *quivrplugin.SearchAnswer {
				t.Helper()
				out, err := run(req, current, photos)
				if err != nil {
					t.Fatal(err)
				}
				return out
			}
			for _, scenario := range []struct {
				name, caption, route string
				offset, text, vl     int
				keep                 bool
			}{
				{"confident keep", "matching caption", "caption", 0, 5, 0, true},
				{"confident reject", "irrelevant caption", "", 0, 5, 0, false},
				{"band edge keep", "ambiguous caption", "vl", 0, 5, 1, true},
				{"band edge reject", "ambiguous caption", "", 10, 5, 1, false},
				{"captionless top five", "", "vl", 0, 0, 1, true},
			} {
				t.Run(scenario.name, func(t *testing.T) {
					photos := make([]quivrplugin.Candidate, 0, 6)
					for i := range 5 {
						photos = append(photos, compositionPhoto(scenario.offset+i, .9-.08*float64(i), scenario.caption))
					}
					photos = append(photos, compositionPhoto(scenario.offset+5, .3, "matching sixth caption"))
					fast := query
					fast.Profile = "default"
					want := rankIDs(mustRun(fast, cfg, photos))
					if len(want) != 6 || want[5] != photos[5].SegmentID {
						t.Fatalf("test requires the matching sixth caption outside the gate: %v", want)
					}
					textBefore, vlBefore := tei.sent(), mm.calls()
					out := mustRun(query, cfg, photos)
					if tei.sent()-textBefore != scenario.text || mm.calls()-vlBefore != scenario.vl {
						t.Fatalf("caption pairs and VL calls = %d/%d, want %d/%d", tei.sent()-textBefore, mm.calls()-vlBefore, scenario.text, scenario.vl)
					}
					if scenario.vl > 0 {
						body := mm.bodies[vlBefore]
						if len(body["documents"].([]any)) != 5 || body["weak_caption_image_only"] != true {
							t.Fatalf("expected bounded VL call with weak caption opt-in, got %v", body)
						}
					}
					if !scenario.keep {
						if len(out.Ranking) != 0 {
							t.Fatalf("hard abstention must return an empty page, got %v", rankIDs(out))
						}
						return
					}
					if !slices.Equal(rankIDs(out), want) || !strings.Contains(out.Ranking[0].Explanation, "photo_abstention="+scenario.route) {
						t.Fatalf("accepted photo page must preserve fusion order through %s, got %v want %v", scenario.route, rankIDs(out), want)
					}
				})
			}

			t.Run("legacy routes", func(t *testing.T) {
				legacy := maps.Clone(cfg)
				delete(legacy, "photo_abstention_caption_band")
				legacy["two_model_photo_visual_floor"] = 0
				for _, scope := range [][]string{{"text"}, {"text", "image"}} {
					req := query
					req.Scope.Modalities = scope
					photos := []quivrplugin.Candidate{compositionPhoto(0, .8, "matching portrait caption")}
					vlBefore, textBefore := mm.calls(), tei.sent()
					want := mustRun(req, legacy, photos)
					textPairs := tei.sent() - textBefore
					got := mustRun(req, cfg, photos)
					if len(got.Ranking) == 0 || !slices.Equal(got.Ranking, want.Ranking) ||
						mm.calls() != vlBefore || textPairs == 0 || tei.sent()-textBefore != 2*textPairs {
						t.Fatalf("%v route must keep the legacy 4B behavior, got %v want %v", scope, rankIDs(got), rankIDs(want))
					}
				}
			})

			t.Run("image query", func(t *testing.T) {
				image := query
				image.Query.Text, image.Query.Modality, image.Query.BlobID = "", "image", "query-image"
				photos := []quivrplugin.Candidate{compositionPhoto(0, .9, "caption")}
				off := maps.Clone(cfg)
				delete(off, "photo_abstention_caption_band")
				textBefore, vlBefore := tei.sent(), mm.calls()
				want, got := mustRun(image, off, photos), mustRun(image, cfg, photos)
				if len(got.Ranking) != 1 || !slices.Equal(got.Ranking, want.Ranking) ||
					tei.sent() != textBefore || mm.calls() != vlBefore {
					t.Fatalf("image query must keep the EG2 route, got %v want %v", rankIDs(got), rankIDs(want))
				}
			})

			t.Run("missing visual evidence", func(t *testing.T) {
				photo := compositionPhoto(0, .9, "")
				photo.Thumbnail = nil
				if _, err := run(query, cfg, []quivrplugin.Candidate{photo}); err == nil {
					t.Fatal("strict scoring must distinguish unavailable visual evidence from abstention")
				}
			})

			t.Run("alternative gate conflict", func(t *testing.T) {
				invalid := maps.Clone(cfg)
				invalid["two_model_photo_visual_floor"] = 0
				if _, err := run(query, invalid, nil); err == nil {
					t.Fatal("alternative gates cannot both be active")
				}
			})
		})
	}
}

package plugin

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// This owns the mixed Search composition. The individual lexical and reranker
// tests cover their local score math and routing edge cases.
func TestAllKnobsOnComposition(t *testing.T) {
	const query = "Lena Varga — portrait sunset"
	for _, space := range []string{"logit", "prob"} {
		t.Run(space, func(t *testing.T) {
			t.Run("work-shedding", func(t *testing.T) { testCompositionWorkShedding(t, space) })
			tei := newSigmoidTEI(t, func(doc string) float64 {
				switch {
				case strings.Contains(doc, "Singer Lena Varga"), strings.Contains(doc, "Lena Varga."):
					return 6.5
				case strings.Contains(doc, "portrait of Lena Varga"), strings.Contains(doc, "Lena left"):
					return 5
				default:
					return -8
				}
			})
			mm := newMMServer(t, func(photo int) float64 {
				return []float64{1, .6, .8, -1.5, -1.2}[photo]
			})
			mm.weakImageOnly = true
			config := compositionConfig(t, space, tei, mm)
			config["rerank_text_language_blend"] = true
			near := compositionText("T000", "A portrait of Lena Varga", "A portrait of Lena Varga at sunset, taken on the coast.", .95)
			far := compositionText("T001", "", "Lena left the stage following three encores before Varga discussed the portrait at sunset.", .78)
			junk := compositionText("T002", "Weather | Rail | Budget | Markets", "08:30 Weather\n09:15 Rail\n11:00 Budget\n14:00 Markets", .60)
			lexOnly := compositionText("T003", "", "A portrait commissioned by Lena Varga!", 9)
			viewOnly := compositionText("T004", "", "A portrait of a fisher at sunset.", 5)
			denseViewOnly := compositionText("T005", "", "An archive of photographs taken near the coast.", .87)
			photos := []quivrplugin.Candidate{
				compositionPhoto(0, .80, "Singer Lena Varga poses for a portrait at sunset, photographed for the spring culture supplement."),
				compositionPhoto(1, .70, "Lena Varga."),
				compositionPhoto(2, .84, ""),
				compositionPhoto(3, .99, "Fishermen mend their nets on the quay at dawn before the ferry leaves for the islands today."),
				compositionPhoto(4, .48, "Market stalls."),
			}
			bm25Near := near
			bm25Near.SegmentID, bm25Near.Score = "T000-lex", 7
			// The primary BM25 leg covers three of the four query terms.
			bm25Near.Text = "A portrait of Lena Varga."
			legs := [][]quivrplugin.Candidate{{near, far, junk}, {denseViewOnly}, {lexOnly, bm25Near}, {viewOnly}, photos}
			run := func(profile string, limit int, overrides map[string]any) *quivrplugin.SearchAnswer {
				t.Helper()
				current := maps.Clone(config)
				maps.Copy(current, overrides)
				return compositionSearch(t, query, "Lena Varga portrait sunset", "portrait sunset", 3,
					profile, limit, current, legs)
			}

			const limit = 11
			fast := run("default", limit, nil)
			for _, id := range []string{"T003", "T004", "T005"} {
				compositionHit(t, fast, id)
			}
			unscaled := run("default", limit, map[string]any{"lexical_coverage_power": 0})
			for _, id := range []string{"T003", "T004"} {
				if compositionHit(t, fast, id).Score >= compositionHit(t, unscaled, id).Score {
					t.Fatalf("%s must lose lexical weight when primary BM25 covers only part of the query", id)
				}
			}

			deep := run("deep", limit, nil)
			if mm.calls() != 1 || tei.sent() != limit {
				t.Fatalf("aspects with blended margins require both passes, VLM calls=%d, TEI docs=%d", mm.calls(), tei.sent())
			}
			body := mm.bodies[0]
			aspects, _ := body["aspects"].([]any)
			if len(aspects) != 2 || aspects[0].(map[string]any)["role"] != "entity" || aspects[1].(map[string]any)["role"] != "descriptor" {
				t.Fatalf("VLM must receive entity and descriptor aspects, got %v", aspects)
			}
			if body["weak_caption_image_only"] != true {
				t.Fatal("VLM request must opt in to weak-caption image-only routing")
			}
			if weak := compositionVLMPhotos(t, body); !maps.Equal(weak, map[int]bool{0: false, 1: true, 2: true, 3: false, 4: true}) {
				t.Fatalf("expected weak captions only on the short and captionless photos, got flags by photo %v", weak)
			}

			deepIDs := rankIDs(deep)
			wantSurvivors := []string{"P000", "P001", "P002", "P003", "T000", "T001"}
			if got := sortedCopy(deepIDs); !slices.Equal(got, wantSurvivors) {
				t.Fatalf("deep survivors = %v, want %v", got, wantSurvivors)
			}
			if hit := compositionHit(t, deep, "P002"); !strings.Contains(hit.Explanation, ",mm)") {
				t.Fatalf("captionless photo must have a visual verdict, got %q", hit.Explanation)
			}
			unprotected := run("deep", limit, map[string]any{"rerank_visual_protect": 0})
			if slices.Contains(rankIDs(unprotected), "P003") {
				t.Fatalf("weak VLM verdict must drop P003 without visual protection, got %v", rankIDs(unprotected))
			}
			noProximity := run("deep", limit, map[string]any{"entity_gate_proximity": 0})
			if compositionHit(t, deep, "T001").Score >= compositionHit(t, noProximity, "T001").Score {
				t.Fatal("entity proximity must penalize the article with separated name terms")
			}

			noCaptionlessWeight := run("deep", limit, map[string]any{"rerank_captionless_vlm_weight": 0})
			if compositionHit(t, deep, "P002").Score == compositionHit(t, noCaptionlessWeight, "P002").Score {
				t.Fatal("the captionless photo's visual verdict must affect its blend")
			}

			t.Run("pinned", func(t *testing.T) {
				callsBefore := mm.calls()
				pinned := run("deep", limit, map[string]any{"rerank_visual_mode": "preserve_rank"})
				for _, id := range []string{"P002", "P004"} {
					if hit := compositionHit(t, pinned, id); !strings.Contains(hit.Explanation, "visual=preserved") {
						t.Fatalf("%s must survive as a pinned hit, got %q", id, hit.Explanation)
					}
				}
				if slices.Contains(rankIDs(pinned), "T002") {
					t.Fatalf("pinning must still apply the cutoff to scored junk, got %v", rankIDs(pinned))
				}
				if got := mm.calls() - callsBefore; got != 1 {
					t.Fatalf("expected one VLM call for the captioned photos, got %d", got)
				}
				want := map[int]bool{0: false, 3: false}
				if got := compositionVLMPhotos(t, mm.bodies[callsBefore]); !maps.Equal(got, want) {
					t.Fatalf("pinned search VLM flags by photo = %v, want %v", got, want)
				}
			})

			for _, page := range []struct {
				name      string
				limit     int
				overrides map[string]any
			}{
				{"empty", 4, map[string]any{"abstention_logit_floor": 10, "rerank_multimodal_rescue_floor": 2}},
				{"short", limit, nil},
				{"full", 3, nil},
			} {
				t.Run("fill/"+page.name, func(t *testing.T) {
					before := deep
					if page.name != "short" {
						before = run("deep", page.limit, page.overrides)
					}
					options := map[string]any{"relevance_cutoff_fill": true, "relevance_fill_min_prefix": 1}
					maps.Copy(options, page.overrides)
					after := run("deep", page.limit, options)
					options["soft_abstention"] = true
					soft := run("deep", page.limit, options)
					switch page.name {
					case "empty":
						if len(before.Ranking) != 0 || len(after.Ranking) != 0 {
							t.Fatalf("fill must honor abstention, off=%v on=%v", rankIDs(before), rankIDs(after))
						}
						assertSoftAbstentionPage(t, run("default", page.limit, options), soft, page.limit)
					case "short":
						if len(before.Ranking) >= page.limit || !slices.Equal(after.Ranking[:min(len(after.Ranking), len(deepIDs))], before.Ranking) {
							t.Fatalf("fill must preserve the short deep prefix, off=%v on=%v", rankIDs(before), rankIDs(after))
						}
						want := slices.Clone(deepIDs)
						for _, id := range rankIDs(fast) {
							if !slices.Contains(deepIDs, id) {
								want = append(want, id)
							}
						}
						if !slices.Equal(rankIDs(after), want) {
							t.Fatalf("filled page = %v, want deep prefix and distinct fast hits %v", rankIDs(after), want)
						}
						if !slices.Equal(soft.Ranking, after.Ranking) {
							t.Fatalf("soft abstention must preserve ordinary fill, got %v, want %v", soft.Ranking, after.Ranking)
						}
					case "full":
						if len(before.Ranking) != page.limit || !slices.Equal(after.Ranking, before.Ranking) || !slices.Equal(soft.Ranking, before.Ranking) {
							t.Fatalf("fill must leave a full deep page unchanged, off=%v on=%v", rankIDs(before), rankIDs(after))
						}
					}
				})
			}

			t.Run("short-visual-fill", func(t *testing.T) {
				options := map[string]any{"relevance_cutoff_fill": true, "relevance_fill_min_prefix": 7,
					"soft_abstention": true}
				before := run("deep", limit, options)
				if !slices.Equal(before.Ranking, deep.Ranking) {
					t.Fatalf("the omitted short-fill option must retain the minimum prefix, got %v", rankIDs(before))
				}
				options["relevance_cutoff_fill_short_visual"] = true
				after := run("deep", limit, options)
				if len(after.Ranking) != len(before.Ranking)+1 ||
					!slices.Equal(after.Ranking[:len(before.Ranking)], before.Ranking) {
					t.Fatalf("short fill must keep the whole reranked prefix and append one hit, got %v", rankIDs(after))
				}
				tail := after.Ranking[len(before.Ranking)]
				if tail.SegmentID != "P004" || !strings.Contains(tail.Explanation, "cutoff_fill") ||
					tail.Score > before.Ranking[len(before.Ranking)-1].Score {
					t.Fatalf("expected only the remaining visual fast hit behind the prefix, got %+v", tail)
				}
			})

			t.Run("pinned-abstention", func(t *testing.T) {
				options := map[string]any{"soft_abstention": true, "relevance_cutoff_fill": true,
					"relevance_cutoff_fill_short_visual": true,
					"rerank_visual_mode":                 "preserve_rank", "abstention_logit_floor": 10,
					"rerank_multimodal_rescue_floor": 2, "abstention_carz_floor": 20}
				assertSoftAbstentionPage(t, run("default", 4, options), run("deep", 4, options), 4)
			})
		})
	}
}

func compositionConfig(t *testing.T, space string, tei *sigmoidTEI, mm *mmServer) map[string]any {
	t.Helper()
	configJSON := fmt.Sprintf(`{"rerank_endpoint":%q,"rerank_multimodal_endpoint":%q,"rerank_score_space":%q,
		"rerank_top_k":20,"rerank_multimodal_top_k":20,"rerank_parallel_requests":1,"rerank_band_start":0,"rerank_band_end":0,
		"dense_view_mode":"question","lexical_view_mode":"question","bm25_soft_and_ratio":0.75,"bm25_soft_and_min_aspects":2,
		"lexical_coverage_power":2,"entity_gate_mode":"multi","entity_gate_strength":1,"entity_gate_proximity":0.75,
		"rerank_multimodal_aspects":true,"rerank_multimodal_depth_policy":"disagreement","rerank_multimodal_rescue_floor":0.45,
		"visual_reserve_k":6,"rerank_visual_protect_tau":1,"rerank_visual_protect":0.65,"rerank_visual_protect_source":"visual_only",
		"rerank_query_snippets":true,"rerank_metadata_header":true,"rerank_photo_weight":0.8,"rerank_bimodal_div_lambda":0.2,
		"rerank_photo_rich_runes":140,"relevance_cutoff_min_keep":0,"relevance_cutoff_conf":-30,"abstention_logit_floor":0.5,
		"genre_prior_weight":0.6,"split_visual_joint_buckets":true,"fallback_on_error":false%s}`,
		tei.srv.URL, mm.srv.URL, space, championShortCaption)
	var config map[string]any
	if err := json.Unmarshal([]byte(configJSON), &config); err != nil {
		t.Fatal(err)
	}
	config["tail_drop_gap"], config["relevance_floor"], config["rerank_multimodal_skip_4b_margin"] = 4.5, -1, 2.5
	if space == "prob" {
		config["tail_drop_gap"], config["relevance_floor"] = .9, .25
		config["rerank_multimodal_scale"], config["rerank_multimodal_bias"] = .6, .25
		config["rerank_multimodal_io_scale"], config["rerank_multimodal_io_bias"] = .6, .2
	}
	return config
}

func compositionText(id, title, text string, score float64) quivrplugin.Candidate {
	return quivrplugin.Candidate{SegmentID: id, RecordID: "rec_" + id, PartKey: "body", Modality: "text", Title: title, Text: text, Score: score}
}

func compositionPhoto(index int, score float64, caption string) quivrplugin.Candidate {
	id := fmt.Sprintf("P%03d", index)
	return quivrplugin.Candidate{SegmentID: id, RecordID: "rec_" + id, PartKey: "image", Modality: "image", Text: caption, Score: score,
		Region:    &quivrplugin.ImageRegion{CoordinateSystem: "normalized_bbox", Width: 1, Height: 1, Label: "visual_full"},
		Thumbnail: &quivrplugin.CandidateThumbnail{MediaType: "image/jpeg", Data: append(slices.Clone(testThumb), byte(index))}}
}

func compositionSearch(t *testing.T, query, lexical, view string, minPrimary int, profile string, limit int,
	config map[string]any, legs [][]quivrplugin.Candidate) *quivrplugin.SearchAnswer {
	t.Helper()
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	req := &quivrplugin.SearchRequest{Round: 1, Profile: profile, Limit: limit, Configuration: raw,
		Spaces: []quivrplugin.SearchSpace{
			{ID: "text-space", Role: "served", Indexes: []string{"text"}, QueryModalities: []string{"text"}},
			{ID: "image-space", Role: "served", Indexes: []string{"image"}, QueryModalities: []string{"text", "image"}},
		}}
	req.Query.Text, req.Query.Mode = query, "hybrid"
	r := retriever{client: newRerankHTTPClient()}
	first, err := r.Search(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	thumbnails := 0
	if profile == "deep" {
		thumbnails = 20
	}
	want := []quivrplugin.CandidateRequest{
		{Primitive: "near_vector", QueryText: query, Space: "text-space", K: 100, IncludeLead: true},
		{Primitive: "near_vector", QueryText: view, Space: "text-space", K: 100, GroupBy: "record", IncludeLead: true},
		{Primitive: "bm25", QueryText: lexical, Field: "source", K: 60, GroupBy: "record", IncludeLead: true,
			KeywordMatch: &quivrplugin.KeywordMatch{Operator: "or", MinimumOrTokensMatch: minPrimary}},
		{Primitive: "bm25", QueryText: view, Field: "source", K: 60, GroupBy: "record", IncludeLead: true,
			KeywordMatch: &quivrplugin.KeywordMatch{Operator: "or", MinimumOrTokensMatch: 2}},
		{Primitive: "near_vector", QueryText: query, Space: "image-space", K: 50, Thumbnails: thumbnails,
			Filter: &quivrplugin.CandidateFilter{Modalities: []string{"image"}, RegionLabels: []string{"joint", "visual_full", ""}}},
	}
	if len(first.Requests) != len(want) {
		t.Fatalf("round one requested %d legs, want %d: %+v", len(first.Requests), len(want), first.Requests)
	}
	for i, request := range first.Requests {
		if !reflect.DeepEqual(request, want[i]) {
			gotJSON, _ := json.Marshal(request)
			wantJSON, _ := json.Marshal(want[i])
			t.Fatalf("round-one request %d = %s, want %s", i, gotJSON, wantJSON)
		}
		req.Served = append(req.Served, quivrplugin.ServedRequest{Round: 1, RequestIndex: i, Request: request, Candidates: legs[i]})
	}
	req.Round = 2
	answer, err := r.Search(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	for _, hit := range answer.Ranking {
		if strings.Contains(hit.Explanation, "fallback") {
			t.Fatalf("unexpected rerank fallback for %s: %s", hit.SegmentID, hit.Explanation)
		}
	}
	return answer
}

func compositionHit(t *testing.T, answer *quivrplugin.SearchAnswer, id string) quivrplugin.RankedHit {
	t.Helper()
	for _, hit := range answer.Ranking {
		if hit.SegmentID == id {
			return hit
		}
	}
	t.Fatalf("%s is missing from %v", id, rankIDs(answer))
	return quivrplugin.RankedHit{}
}

func compositionVLMPhotos(t *testing.T, body map[string]any) map[int]bool {
	t.Helper()
	weakByPhoto := map[int]bool{}
	for _, raw := range body["documents"].([]any) {
		doc := raw.(map[string]any)
		image, err := base64.StdEncoding.DecodeString(doc["image_base64"].(string))
		if err != nil || len(image) == 0 {
			t.Fatalf("invalid VLM thumbnail: %v", err)
		}
		index := int(image[len(image)-1])
		if _, seen := weakByPhoto[index]; seen {
			t.Fatalf("photo %d was sent to the VLM twice", index)
		}
		weakByPhoto[index] = doc["weak_caption"] == true
	}
	return weakByPhoto
}

func testCompositionWorkShedding(t *testing.T, space string) {
	const query = "harbour cranes — container terminal"
	article := compositionText("T000", "harbour cranes", "A report on container terminal expansion.", .95)
	photos := []quivrplugin.Candidate{
		compositionPhoto(0, .93, "harbour cranes at the container terminal unload refrigerators from a cargo ship as the crew waits."),
		compositionPhoto(1, .91, "harbour cranes carry steel from the container terminal while dock workers supervise the operation."),
		compositionPhoto(2, .90, "harbour cranes in operation at the container terminal on a clear morning as barges arrive."),
		compositionPhoto(3, .35, "harbour cranes stand empty at the container terminal with fog covering the nearby bridge."),
	}
	legs := [][]quivrplugin.Candidate{{article}, {article}, {article}, {article}, photos}
	for _, route := range []string{"conditional", "replace-text"} {
		t.Run(route, func(t *testing.T) {
			tei := newSigmoidTEI(t, func(string) float64 { return 6 })
			mm := newMMServer(t, func(photo int) float64 { return 1 - .1*float64(photo) })
			config := compositionConfig(t, space, tei, mm)
			config["relevance_cutoff_fill"] = true
			config["relevance_cutoff_fill_short_visual"] = true
			config["rerank_text_language_blend"] = true
			config["rerank_top_k"] = 4 // one article, three reachable photos, and one photo outside the window
			config["visual_reserve_k"] = 3
			if route == "replace-text" {
				// Conditional VLM skipping needs caption scores. Unconditional VLM
				// replacement can shed the selected photos from the text pass.
				config["rerank_multimodal_skip_4b_margin"] = 0
				config["rerank_multimodal_alpha"] = 1
			}
			answer := compositionSearch(t, query, "harbour cranes container terminal", "container terminal", 3, "deep", 4, config, legs)
			if got := sortedCopy(rankIDs(answer)); !slices.Equal(got, []string{"P000", "P001", "P002", "T000"}) {
				t.Fatalf("work-shedding must keep the scored page, got %v", got)
			}
			hit := compositionHit(t, answer, "T000")
			if route == "conditional" && space == "logit" {
				if mm.calls() != 0 || tei.sent() != 4 || !strings.Contains(hit.Explanation, ",mm_skip)") {
					t.Fatalf("confident logit captions must skip VLM, VLM calls=%d, TEI docs=%d, explanation=%q", mm.calls(), tei.sent(), hit.Explanation)
				}
				return
			}
			wantTextDocs := 4 // the probability path blends the VLM and text scores
			if route == "replace-text" {
				wantTextDocs = 1
			}
			if mm.calls() != 1 || tei.sent() != wantTextDocs || !strings.Contains(hit.Explanation, ",mm)") {
				t.Fatalf("expected one VLM call and %d TEI docs, got VLM calls=%d, TEI docs=%d, explanation=%q", wantTextDocs, mm.calls(), tei.sent(), hit.Explanation)
			}
			if docs := compositionVLMPhotos(t, mm.bodies[0]); !maps.Equal(docs, map[int]bool{0: false, 1: false, 2: false}) {
				t.Fatalf("VLM should receive only the three reachable photos, got flags by photo %v", docs)
			}
		})
	}
}

package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// --- 1. Thumbnails only when the deep rerank consumes them -----------------

func TestThumbnailsOnlyWhenDeepRerankConsumesThem(t *testing.T) {
	spaces := []quivrplugin.SearchSpace{{ID: "text-space", Role: "served", QueryModalities: []string{"text"}, Indexes: []string{"text"}},
		{ID: "image-space", Role: "served", QueryModalities: []string{"text", "image"}, Indexes: []string{"image"}}}
	const base = `"rerank_endpoint":"https://gpu.example.invalid/rerank","rerank_multimodal_endpoint":"https://gpu.example.invalid/v1/rerank-multimodal","rerank_multimodal_top_k":12`
	for _, tc := range []struct {
		name, profile, mode, extra string
		scope                      []string
		want                       int
	}{
		{name: "default profile mixed", profile: "default", mode: "hybrid", want: 0},
		{name: "default profile photos", profile: "default", mode: "hybrid", scope: []string{"image"}, want: 0},
		{name: "unset profile", mode: "semantic", scope: []string{"image"}, want: 0},
		{name: "deep mixed", profile: "deep", mode: "hybrid", want: 12},
		{name: "deep photos", profile: "deep", mode: "semantic", scope: []string{"image"}, want: 12},
		{name: "deep lexical photos", profile: "deep", mode: "lexical", scope: []string{"image"}, want: 0},
		{name: "deep skip_rerank photos", profile: "deep", mode: "hybrid", scope: []string{"image"}, extra: `,"rerank_visual_mode":"skip_rerank"`, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &quivrplugin.SearchRequest{Round: 1, Profile: tc.profile, Limit: 10, Spaces: spaces,
				Configuration: json.RawMessage(`{` + base + tc.extra + `}`)}
			req.Query.Text, req.Query.Mode = "harbour storm", tc.mode
			req.Scope.Modalities = tc.scope
			ans, err := retriever{}.Search(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			photoLegs := 0
			for _, r := range ans.Requests {
				if r.Thumbnails != 0 && r.Thumbnails != tc.want {
					t.Fatalf("leg %+v asks for %d thumbnails, want %d", r, r.Thumbnails, tc.want)
				}
				if r.Thumbnails == tc.want && tc.want > 0 {
					photoLegs++
				}
			}
			if tc.want > 0 && photoLegs == 0 {
				t.Fatalf("no photo leg asked for thumbnails: %+v", ans.Requests)
			}
		})
	}
	// Without a text rerank endpoint the deep profile cannot rerank: none.
	req := &quivrplugin.SearchRequest{Round: 1, Profile: "deep", Limit: 10, Spaces: spaces,
		Configuration: json.RawMessage(`{"rerank_multimodal_endpoint":"https://gpu.example.invalid/v1/rerank-multimodal"}`)}
	req.Query.Text, req.Query.Mode = "harbour storm", "hybrid"
	ans, err := retriever{}.Search(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range ans.Requests {
		if r.Thumbnails != 0 {
			t.Fatalf("no rerank_endpoint: leg %+v must not ask for thumbnails", r)
		}
	}
}

// --- 2. VLM photos skip the redundant text pass ----------------------------

// photoOnlyRequest is a deep, image-scoped Round 2 request over n photos with
// thumbnails (the last thumbnail byte is the photo index, see newMMServer).
func photoOnlyRequest(teiURL, mmURL, extra string, n int) *quivrplugin.SearchRequest {
	cands := make([]quivrplugin.Candidate, n)
	for i := range cands {
		id := fmt.Sprintf("P%03d", i)
		cands[i] = quivrplugin.Candidate{SegmentID: id, RecordID: "rec_" + id, PartKey: "image", Modality: "image",
			Title: id, Text: "Photo " + id + " of harbour cranes at dusk.", Score: 0.9 - 0.01*float64(i),
			Thumbnail: &quivrplugin.CandidateThumbnail{MediaType: "image/jpeg", Data: append(slices.Clone(testThumb), byte(i))}}
	}
	cfg := fmt.Sprintf(`{"rerank_endpoint":%q,"rerank_multimodal_endpoint":%q,"rerank_parallel_requests":1,"rerank_band_end":0,"rerank_top_k":%d,"modality_calibration":"none"%s}`, teiURL, mmURL, n, extra)
	req := &quivrplugin.SearchRequest{Profile: "deep", Round: 2, Limit: n, Configuration: json.RawMessage(cfg),
		Spaces: []quivrplugin.SearchSpace{{ID: "sp", Role: "served", Indexes: []string{"image"}, QueryModalities: []string{"text", "image"}}},
		Served: []quivrplugin.ServedRequest{{Round: 1, Request: quivrplugin.CandidateRequest{Primitive: quivrplugin.PrimitiveNearVector, QueryText: "harbour cranes", Space: "sp", K: 50, Filter: textToImageFilter()}, Candidates: cands}},
	}
	req.Query.Text, req.Query.Mode = "harbour cranes", "semantic"
	req.Scope.Modalities = []string{"image"}
	return req
}

func TestImageOnlyDeepSkipsRedundantTextRerank(t *testing.T) {
	tei := newTEI(t, func(string, int) float64 { return 0 })
	mm := newMMServer(t, func(photo int) float64 { return float64(photo) * 2 }) // the VLM prefers later photos
	ans, err := retriever{client: newRerankHTTPClient()}.Search(context.Background(), photoOnlyRequest(tei.srv.URL, mm.srv.URL, "", 4))
	if err != nil {
		t.Fatal(err)
	}
	if tei.count() != 0 {
		t.Fatalf("the text reranker must not score photos the VLM fully scores, got %d requests: %v", tei.count(), tei.requests)
	}
	if mm.calls() != 1 {
		t.Fatalf("VLM calls = %d, want 1", mm.calls())
	}
	if got := rankIDs(ans); !slices.Equal(got, []string{"P003", "P002", "P001", "P000"}) {
		t.Fatalf("ranking %v must follow the VLM margins", got)
	}
	for _, h := range ans.Ranking {
		if !strings.Contains(h.Explanation, ",mm") {
			t.Fatalf("explanation %q must record the multimodal rerank", h.Explanation)
		}
	}
}

// When the VLM fails, the skipped photos are text-scored after all, so the
// result equals the classic text-margin fallback.
func TestImageOnlyDeepTextScoresSkippedPhotosWhenVLMFails(t *testing.T) {
	tei := newTEI(t, func(doc string, _ int) float64 {
		if strings.Contains(doc, "P002") {
			return 5
		}
		return -1
	})
	mm := newMMServer(t, func(int) float64 { return 9 })
	mm.status = http.StatusServiceUnavailable
	ans, err := retriever{client: newRerankHTTPClient()}.Search(context.Background(), photoOnlyRequest(tei.srv.URL, mm.srv.URL, "", 4))
	if err != nil {
		t.Fatal(err)
	}
	if tei.count() != 1 || !slices.Equal(sortedCopy(tei.ids(0)), []string{"P000", "P001", "P002", "P003"}) {
		t.Fatalf("the failed VLM's photos must be text-scored once: %v", tei.requests)
	}
	if got := rankIDs(ans); got[0] != "P002" {
		t.Fatalf("ranking %v must follow the text margins", got)
	}
	if !strings.Contains(ans.Ranking[0].Explanation, "mm_fallback=error") {
		t.Fatalf("explanation %q must record the multimodal fallback", ans.Ranking[0].Explanation)
	}
}

// With the affine bridge a mixed pool sends only articles (and photos the VLM
// does not score) to the text reranker; VLM photos get scale*m + bias.
func TestMixedPoolAffineBridgeSkipsTextPassForVLMPhotos(t *testing.T) {
	tei := newTEI(t, func(string, int) float64 { return 1 })
	mm := newMMServer(t, func(photo int) float64 { return float64(photo) * 4 })
	cfg := mmConfig(t, tei.srv.URL, mm.srv.URL, `,"rerank_multimodal_scale":0.5,"rerank_multimodal_bias":-1`)
	photos := []*recordBundle{photoBundle(0, true, 0.9), photoBundle(1, true, 0.8), photoBundle(2, false, 0.7)}
	bundles := append(textBundles(3), photos...)
	_, meta, _, err := retriever{client: newRerankHTTPClient()}.applyDeepRerankWithState(context.Background(), deepReq("harbour storm"), cfg, time.Now(), bundles, cascadeTierFull, nil)
	if err != nil {
		t.Fatal(err)
	}
	if tei.count() != 1 || !slices.Equal(sortedCopy(tei.ids(0)), []string{"P002", "T000", "T001", "T002"}) {
		t.Fatalf("text request must hold the articles and the unthumbnailed photo only: %v", tei.requests)
	}
	if meta.TextSkipped != 2 || meta.MultimodalDocs != 2 || meta.DocsSent != 4 {
		t.Fatalf("meta = %+v", meta)
	}
	if photos[0].RerankScore != -1 || photos[1].RerankScore != 1 || !photos[0].MultimodalScored || photos[2].MultimodalScored || photos[2].RerankScore != 1 {
		t.Fatalf("bridged scores = %v/%v/%v", photos[0].RerankScore, photos[1].RerankScore, photos[2].RerankScore)
	}
	// The bridge also maps a single VLM photo, which the z-score mapping keeps.
	scores := []float64{5, 1}
	text := textBundles(1)
	if n := applyMultimodalMargins(cfg, []*recordBundle{text[0], photos[0]}, scores, map[*recordBundle]float64{photos[0]: 6}); n != 1 || scores[1] != 2 || scores[0] != 5 {
		t.Fatalf("bridge on one photo: n=%d scores=%v", n, scores)
	}
}

// When the VLM fails and the late text call for the skipped photos fails too,
// the articles keep their scores and the photos get neutral ones instead of
// throwing the whole rerank away.
func TestSkippedPhotosGetNeutralScoresWhenBothRerankersFail(t *testing.T) {
	tei := newTEI(t, func(_ string, idx int) float64 { return float64(idx) })
	tei.failFrom = 2 // the articles' call succeeds, the photos' late call fails
	mm := newMMServer(t, func(int) float64 { return 9 })
	mm.status = http.StatusServiceUnavailable
	cfg := mmConfig(t, tei.srv.URL, mm.srv.URL, `,"rerank_multimodal_scale":0.5`)
	photos := []*recordBundle{photoBundle(0, true, 0.9), photoBundle(1, true, 0.8)}
	bundles := append(textBundles(3), photos...)
	out, meta, _, err := retriever{client: newRerankHTTPClient()}.applyDeepRerankWithState(context.Background(), deepReq("harbour storm"), cfg, time.Now(), bundles, cascadeTierFull, nil)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Fallback || meta.MultimodalFallback != "error" || meta.PartialReason != "photo_text_error" || tei.count() != 2 {
		t.Fatalf("meta = %+v, text requests = %d", meta, tei.count())
	}
	for i, b := range bundles[:3] {
		if b.RerankScore != float64(i) {
			t.Fatalf("article %s lost its text score: %v", b.RecordID, b.RerankScore)
		}
	}
	if photos[0].RerankScore != 1 || photos[1].RerankScore != 1 {
		t.Fatalf("skipped photos must get the mean score 1: %v %v", photos[0].RerankScore, photos[1].RerankScore)
	}
	if !strings.Contains(out[0].Explanation, "fallback=photo_text_error") {
		t.Fatalf("explanation %q must record the partial fallback", out[0].Explanation)
	}
	if !photos[0].RerankNeutral || !photos[1].RerankNeutral || bundles[0].RerankNeutral {
		t.Fatal("only the unjudged photos are marked neutral")
	}
	// Unjudged photos never let the abstention gate or the floor drop them.
	strict, _ := readConfig(json.RawMessage(`{"abstention_logit_floor":30,"relevance_floor":30,"relevance_cutoff_conf":-30,"relevance_cutoff_min_keep":0}`))
	if shouldAbstain(out, strict) {
		t.Fatal("unjudged photos must veto abstention")
	}
	if kept := applyRelevanceCutoff(out, strict); len(kept) != 2 || !kept[0].RerankNeutral || !kept[1].RerankNeutral {
		t.Fatalf("the floor must keep exactly the unjudged photos, got %d", len(kept))
	}

	// Photo-only: nothing else was scored, so it is a full Stage-1 fallback.
	tei2 := newTEI(t, func(string, int) float64 { return 0 })
	tei2.failFrom = 1
	ans, err := retriever{client: newRerankHTTPClient()}.Search(context.Background(), photoOnlyRequest(tei2.srv.URL, mm.srv.URL, "", 3))
	if err != nil {
		t.Fatal(err)
	}
	if got := rankIDs(ans); !slices.Equal(got, []string{"P000", "P001", "P002"}) || !strings.Contains(ans.Ranking[0].Explanation, "fallback=error") {
		t.Fatalf("photo-only double failure must return the Stage-1 order: %v %q", got, ans.Ranking[0].Explanation)
	}
}

// --- 3. Zero-relevance abstention ------------------------------------------

func TestZeroRelevanceAbstentionThroughSearch(t *testing.T) {
	const layout = "TTTT"
	runLayout := func(t *testing.T, layout, extra string, score func(string, int) float64) *quivrplugin.SearchAnswer {
		t.Helper()
		tei := newTEI(t, score)
		ans, err := retriever{client: newRerankHTTPClient()}.Search(context.Background(), poolRequest(tei.srv.URL, extra, layout, nil, 10))
		if err != nil {
			t.Fatal(err)
		}
		return ans
	}
	run := func(t *testing.T, extra string, score func(string, int) float64) *quivrplugin.SearchAnswer {
		t.Helper()
		return runLayout(t, layout, extra, score)
	}
	rejectAll := func(string, int) float64 { return -8 }
	sparse := func(doc string, _ int) float64 {
		if strings.Contains(doc, "T002") {
			return -1
		}
		return -8
	}
	const abstain = `,"abstention_logit_floor":-3`

	// Every candidate confidently rejected: the confidence gate alone falls
	// back to the pure Stage-1 order (weight 0) and returns everything...
	if w := confidenceGateWeight([]float64{-8, -8, -8}, 0.9, -2.2, 2.2); w != 0 {
		t.Fatalf("gate weight on zero-relevance logits = %v, want 0", w)
	}
	if got := run(t, "", rejectAll); len(got.Ranking) != len(layout) {
		t.Fatalf("without abstention all %d candidates are returned, got %d", len(layout), len(got.Ranking))
	}
	// ...while the abstention gate answers "nothing matches".
	if got := run(t, abstain, rejectAll); len(got.Ranking) != 0 {
		t.Fatalf("zero-relevance query must abstain, got %v", rankIDs(got))
	}
	// A sparse genuine hit with a low but above-floor logit keeps the whole
	// result, and the gate still gives the reranker a say.
	if w := confidenceGateWeight([]float64{-1, -8, -8}, 0.9, -2.2, 2.2); !(w > 0) {
		t.Fatalf("gate weight on a sparse hit = %v, want > 0", w)
	}
	got := run(t, abstain, sparse)
	if len(got.Ranking) != len(layout) || !slices.Contains(rankIDs(got), "T002") {
		t.Fatalf("a sparse hit must keep the result, got %v", rankIDs(got))
	}
	// The fixture photos are near-captionless ("Photo P000 showing harbour
	// cranes.") and sit at a strong Stage-1 visual peak (z about 14 on the
	// image prior): the text reranker cannot judge them, so they veto it.
	if got := runLayout(t, "TTTTPP", abstain, rejectAll); len(got.Ranking) != 6 {
		t.Fatalf("strong captionless visual evidence must veto abstention, got %v", rankIDs(got))
	}
	if got := runLayout(t, "TTTTPP", abstain+`,"abstention_carz_floor":20`, rejectAll); len(got.Ranking) != 0 {
		t.Fatalf("a veto above every visual peak must let the query abstain, got %v", rankIDs(got))
	}
}

func captionlessPhoto(id string, visualScore float64) *recordBundle {
	seg := quivrplugin.Candidate{SegmentID: id, RecordID: "rec_" + id, PartKey: "image", Modality: "image", Score: visualScore}
	return &recordBundle{RecordID: "rec_" + id, BestSeg: seg, HasBestSeg: true, Modality: "image",
		DenseByModality: map[string]modDenseHit{"image": {BestSeg: seg, Score: visualScore}},
		RerankScore:     -9, HasRerankScore: true}
}

func TestAbstentionVetoedByStrongCaptionlessVisualEvidence(t *testing.T) {
	cfg, err := readConfig(json.RawMessage(`{"abstention_logit_floor":-3}`))
	if err != nil {
		t.Fatal(err)
	}
	pool := func(photo *recordBundle) []*recordBundle {
		text := textBundles(2)
		for _, b := range text {
			b.RerankScore, b.HasRerankScore = -8, true
		}
		return append(text, photo)
	}
	// Image prior 0.53 / 0.032: 0.70 is a z of about 5.3 (above the 4.2
	// default), 0.55 of about 0.6.
	if shouldAbstain(pool(captionlessPhoto("P000", 0.70)), cfg) {
		t.Fatal("a captionless photo with a strong visual peak must veto abstention")
	}
	if !shouldAbstain(pool(captionlessPhoto("P000", 0.55)), cfg) {
		t.Fatal("a weak captionless photo must not veto abstention")
	}
	vlm := captionlessPhoto("P000", 0.70)
	vlm.MultimodalScored = true
	if !shouldAbstain(pool(vlm), cfg) {
		t.Fatal("a photo the VLM judged from its pixels must not veto abstention")
	}
	captioned := captionlessPhoto("P000", 0.70)
	captioned.BestSeg.Text = "A long descriptive caption of the harbour cranes unloading containers at dusk."
	if !shouldAbstain(pool(captioned), cfg) {
		t.Fatal("a captioned photo the text reranker judged must not veto abstention")
	}
	strict := cfg
	strict.AbstentionCARZFloor = 6
	if !shouldAbstain(pool(captionlessPhoto("P000", 0.70)), strict) {
		t.Fatal("abstention_carz_floor must bound the veto")
	}
	off, _ := readConfig(json.RawMessage(`{}`))
	if shouldAbstain(pool(captionlessPhoto("P000", 0.55)), off) {
		t.Fatal("abstention is opt-in")
	}
	// Nothing reranked (Stage-1 order, fallback or cascade skip): never abstain.
	if shouldAbstain(textBundles(3), cfg) {
		t.Fatal("an unreranked pool must never abstain")
	}
}

func TestRelevanceCutoffMinKeepZeroCanEmpty(t *testing.T) {
	cfg, err := readConfig(json.RawMessage(`{"relevance_floor":0,"relevance_cutoff_conf":-10,"relevance_cutoff_min_keep":0}`))
	if err != nil {
		t.Fatal(err)
	}
	rejected := []*recordBundle{scored("a", -5), scored("b", -6), {RecordID: "tail"}}
	if got := applyRelevanceCutoff(rejected, cfg); len(got) != 0 {
		t.Fatalf("min_keep 0 with every reranked Record below the floor must empty, got %d", len(got))
	}
	cfg.RelevanceCutoffMinKeep = 1
	if got := applyRelevanceCutoff([]*recordBundle{scored("a", -5), scored("b", -6)}, cfg); len(got) != 1 {
		t.Fatalf("min_keep 1 keeps the top Record, got %d", len(got))
	}
}

func TestDeepCutoffFill(t *testing.T) {
	const limit = 3
	const fill = `,"relevance_cutoff_fill":true`
	const soft = `,"soft_abstention":true`
	for _, tc := range []struct {
		name, layout, winner string
		scope                []string
	}{
		{"text", "TTTT", "T003", []string{"text"}},
		{"photo", "PPPP", "P003", []string{"image"}},
	} {
		for _, space := range []string{"logit", "prob"} {
			t.Run(tc.name+"/"+space, func(t *testing.T) {
				tei := newSigmoidTEI(t, func(doc string) float64 {
					if strings.Contains(doc, tc.winner) {
						return 6
					}
					return -8
				})
				config := fmt.Sprintf(`,"rerank_score_space":%q,"rerank_ranking":"rerank_only","relevance_floor":0.5,"relevance_cutoff_conf":0.6,"relevance_cutoff_min_keep":0,"abstention_logit_floor":0.5,"abstention_carz_floor":20`, space)
				ranker := retriever{client: newRerankHTTPClient()}
				run := func(req *quivrplugin.SearchRequest) *quivrplugin.SearchAnswer {
					t.Helper()
					answer, err := ranker.Search(t.Context(), req)
					if err != nil {
						t.Fatal(err)
					}
					return answer
				}

				fast := poolRequest(tei.srv.URL, config+fill, tc.layout, tc.scope, limit)
				fast.Profile = "default"
				fastPage := run(fast)
				fastIDs := rankIDs(fastPage)
				remaining := slices.DeleteFunc(fastIDs, func(id string) bool { return id == tc.winner })
				if len(remaining) < limit-1 {
					t.Fatalf("fixture needs two distinct fast candidates besides %s, got %v", tc.winner, remaining)
				}
				want := append([]string{tc.winner}, remaining[:limit-1]...)
				if got := rankIDs(run(poolRequest(tei.srv.URL, config, tc.layout, tc.scope, limit))); !slices.Equal(got, want[:1]) {
					t.Fatalf("omitted fill option must return only the candidate above the cutoff, got %v", got)
				}
				if got := rankIDs(run(poolRequest(tei.srv.URL, config+fill, tc.layout, tc.scope, limit))); !slices.Equal(got, want) {
					t.Fatalf("deep hit followed by remaining fast candidates: got %v, want %v", got, want)
				}

				rejectAll := newSigmoidTEI(t, func(string) float64 { return -8 })
				if got := run(poolRequest(rejectAll.srv.URL, config+fill, tc.layout, tc.scope, limit)); len(got.Ranking) != 0 {
					t.Fatalf("rejected query must still abstain with fill enabled, got %v", rankIDs(got))
				}
				got := run(poolRequest(rejectAll.srv.URL, config+fill+soft, tc.layout, tc.scope, limit))
				assertSoftAbstentionPage(t, fastPage, got, limit)

				// Every verdict clears abstention but falls below the relevance floor.
				score := newSigmoidTEI(t, func(string) float64 { return 2 })
				cutoffOnly := fmt.Sprintf(`,"rerank_score_space":%q,"relevance_floor":10,"relevance_cutoff_conf":0.6,"relevance_cutoff_min_keep":0,"abstention_logit_floor":0.5`, space)
				if got := run(poolRequest(score.srv.URL, cutoffOnly+fill+soft, tc.layout, tc.scope, limit)); len(got.Ranking) != 0 {
					t.Fatalf("a relevance cutoff without abstention must stay empty, got %v", rankIDs(got))
				}
			})
		}
	}
}

func TestDeepRelevanceGate(t *testing.T) {
	for _, scope := range []string{"text", "image"} {
		layout, prefix := "TTTT", "T"
		if scope == "image" {
			layout, prefix = "PPPP", "P"
		}
		for _, space := range []string{"logit", "prob"} {
			t.Run(scope+"/"+space, func(t *testing.T) {
				winner := prefix + "002"
				tei := newSigmoidTEI(t, func(doc string) float64 {
					if strings.Contains(doc, winner) {
						return 6
					}
					return -8
				})
				const limit = 3
				const fill = `,"relevance_cutoff_fill":true`
				config := fmt.Sprintf(`,"rerank_score_space":%q,"rerank_ranking":"rerank_only","rerank_band_start":1,"rerank_band_end":4,"relevance_floor":0.5,"relevance_cutoff_conf":0.6,"relevance_cutoff_min_keep":0,"abstention_logit_floor":0.5,"abstention_carz_floor":20,"fallback_on_error":false`, space)
				r := retriever{client: newRerankHTTPClient()}
				run := func(endpoint, profile, options string) *quivrplugin.SearchAnswer {
					t.Helper()
					req := poolRequest(endpoint, config+options, layout, []string{scope}, limit)
					req.Profile = profile
					answer, err := r.Search(t.Context(), req)
					if err != nil {
						t.Fatal(err)
					}
					return answer
				}
				gate := fmt.Sprintf(`,"rerank_gate_top_k":{%q:3}`, scope)
				fast := run(tei.srv.URL, "default", gate)
				if got := rankIDs(run(tei.srv.URL, "deep", gate)); !slices.Equal(got, []string{winner}) {
					t.Fatalf("cutoff survivors = %v, want [%s]", got, winner)
				}
				if got := tei.sent(); got != 3 {
					t.Fatalf("gate must score only the first three fused candidates, scored %d", got)
				}
				filled := run(tei.srv.URL, "deep", gate+fill)
				if !slices.Equal(rankIDs(filled), rankIDs(fast)) {
					t.Fatalf("filled hits must return in fused order, got %v, want %v", rankIDs(filled), rankIDs(fast))
				}
				for i, hit := range filled.Ranking {
					if hit.Score != fast.Ranking[i].Score {
						t.Fatalf("hit %s lost its fused score: %v vs %v", hit.SegmentID, hit.Score, fast.Ranking[i].Score)
					}
				}
				deep := run(tei.srv.URL, "deep", fill)
				otherScope := "text"
				if scope == "text" {
					otherScope = "image"
				}
				otherGate := fmt.Sprintf(`,"rerank_gate_top_k":{%q:3}`, otherScope)
				if deep.Ranking[0].SegmentID != winner || !slices.Equal(deep.Ranking, run(tei.srv.URL, "deep", fill+otherGate).Ranking) {
					t.Fatalf("gate on another scope must preserve deep ranking %v with %s first", rankIDs(deep), winner)
				}
				rejectAll := newSigmoidTEI(t, func(string) float64 { return -8 })
				if got := run(rejectAll.srv.URL, "deep", gate+fill); len(got.Ranking) != 0 {
					t.Fatalf("all rejected must abstain with fill enabled, got %v", rankIDs(got))
				}
			})
		}
	}
}

func assertSoftAbstentionPage(t *testing.T, fast, soft *quivrplugin.SearchAnswer, limit int) {
	t.Helper()
	const marker = " [newsroom:low_confidence=abstained]"
	if len(fast.Ranking) != limit || len(soft.Ranking) != limit {
		t.Fatalf("expected %d fast hits and %d marked hits, got %v and %v", limit, limit, rankIDs(fast), rankIDs(soft))
	}
	for i, got := range soft.Ranking {
		want := fast.Ranking[i]
		want.Explanation += marker
		if got != want {
			t.Fatalf("hit %d must preserve the fast hit and append the marker: got %+v, want %+v", i, got, want)
		}
	}
}

func TestDeepCutoffFillMinimumPrefix(t *testing.T) {
	const layout = "TTTTTTT"
	const config = `,"relevance_cutoff_fill":true,"relevance_fill_min_prefix":5,"rerank_ranking":"rerank_only","relevance_floor":0.5,"relevance_cutoff_conf":0.6,"relevance_cutoff_min_keep":0,"abstention_logit_floor":0.5`
	for _, tc := range []struct {
		prefix int
		want   []string
	}{
		{4, []string{"T003", "T004", "T005", "T006"}},
		{5, []string{"T002", "T003", "T004", "T005", "T006", "T000", "T001"}},
		{0, nil},
	} {
		t.Run(fmt.Sprint(tc.prefix), func(t *testing.T) {
			rejected := idRange("T", 0, len(layout)-tc.prefix)
			tei := newSigmoidTEI(t, func(doc string) float64 {
				for _, id := range rejected {
					if strings.Contains(doc, id) {
						return -8
					}
				}
				return 6
			})
			req := poolRequest(tei.srv.URL, config, layout, []string{"text"}, len(layout))
			answer, err := retriever{client: newRerankHTTPClient()}.Search(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			if got := rankIDs(answer); !slices.Equal(got, tc.want) {
				t.Fatalf("prefix %d: got %v, want %v", tc.prefix, got, tc.want)
			}
		})
	}
}

func TestDeepCutoffFillUsesOnlyReturnedFastPage(t *testing.T) {
	winner := &recordBundle{RecordID: "deep-hit", FinalScore: 2}
	shared := &recordBundle{RecordID: "shared-hit", FinalScore: 1}
	fastOnly := &recordBundle{RecordID: "fast-hit", FinalScore: 0.5}
	nextFast := &recordBundle{RecordID: "next-fast-hit", FinalScore: 3}
	fastCut := &recordBundle{RecordID: "fast-cut", FinalScore: 0.25}
	fused := []*recordBundle{shared, fastOnly, nextFast, fastCut}

	// A short fast page can include a shared hit and still contribute its
	// remaining hit alongside a record that only deep kept.
	got := fillShortDeepResults([]*recordBundle{winner, shared}, resultPage(fused, 3), 5, 0)
	if !slices.Equal(got, []*recordBundle{winner, shared, fastOnly, nextFast}) {
		ids := make([]string, 0, len(got))
		for _, b := range got {
			ids = append(ids, b.RecordID)
		}
		t.Fatalf("expected [deep-hit shared-hit fast-hit next-fast-hit] without fast-cut, got %v", ids)
	}
	if got[3].FinalScore != got[2].FinalScore {
		t.Fatalf("a filled hit with higher deep score must be clamped to its predecessor: got %v after %v", got[3].FinalScore, got[2].FinalScore)
	}
}

// --- 4. Query-focused surrogates and the metadata header -------------------

func longArticle() *recordBundle {
	filler := strings.Repeat("Les marchés ont ouvert en légère hausse dans un climat attentiste. ", 30)
	deep := filler + "La banque centrale européenne relève ses taux pour freiner l'inflation persistante. " + filler
	ord0, ord3 := 0, 3
	return &recordBundle{
		RecordID: "rec_T900",
		Title:    "Prévisions de la semaine",
		LeadSeg: &quivrplugin.Candidate{SegmentID: "T900-0", RecordID: "rec_T900", PartKey: "body", Modality: "text", PassageOrdinal: &ord0,
			Text: "Point d'étape hebdomadaire sur les principaux rendez-vous économiques et politiques. " + filler},
		BestSeg:    quivrplugin.Candidate{SegmentID: "T900-3", RecordID: "rec_T900", PartKey: "body", Modality: "text", PassageOrdinal: &ord3, TotalPassages: 6, Text: deep},
		HasBestSeg: true,
		Modality:   "text",
		CommonMetadata: &quivrplugin.CommonMetadata{PublishedAt: "2024-03-07T10:00:00Z", Place: []string{"Frankfurt"}, Country: []string{"Germany"},
			Subjects: []string{"economy"}, Tags: []string{"rates"}},
	}
}

func TestQueryFocusedSurrogateKeepsMatchedWindowAndMetadata(t *testing.T) {
	const query = "inflation banque centrale europeenne"
	b := longArticle()
	legacy := buildRerankDoc(b, 900, 800, false)
	if strings.Contains(legacy, "banque centrale") {
		t.Fatalf("test premise: the legacy surrogate front-truncates the match away:\n%s", legacy)
	}
	off, _ := readConfig(json.RawMessage(`{}`))
	if got := newSurrogateOpts(off, query).rerankDoc(b, 900, 800, false); got != legacy {
		t.Fatalf("disabled options must equal buildRerankDoc:\n%s\n---\n%s", got, legacy)
	}
	on, _ := readConfig(json.RawMessage(`{"rerank_query_snippets":true,"rerank_metadata_header":true}`))
	opts := newSurrogateOpts(on, query)
	doc := opts.rerankDoc(b, 900, 800, false)
	for _, want := range []string{
		"[TITLE]: Prévisions de la semaine",
		"[DATE] 2024-03-07 [LOCATION] Frankfurt, Germany [TOPICS] economy, rates",
		"[LEAD]: Point d'étape hebdomadaire",
		"[MATCHED DEEP PASSAGE]: Les marchés",
		snippetGap,
		"banque centrale européenne relève ses taux",
	} {
		if !strings.Contains(doc, want) {
			t.Fatalf("focused surrogate lacks %q:\n%s", want, doc)
		}
	}
	if n := utf8.RuneCountInString(doc); n > 900 {
		t.Fatalf("focused surrogate is %d runes, cap 900", n)
	}
	// Header only (no snippets): the legacy layout on the budget the header
	// leaves, with the header line after [TITLE].
	hdr, _ := readConfig(json.RawMessage(`{"rerank_metadata_header":true}`))
	header := metadataHeader(b, 900/5)
	doc = newSurrogateOpts(hdr, query).rerankDoc(b, 900, 800, false)
	if utf8.RuneCountInString(doc) > 900 || !strings.Contains(doc, "\n\n"+header+"\n\n[LEAD]: ") ||
		strings.Replace(doc, "\n\n"+header, "", 1) != buildRerankDoc(b, 900-utf8.RuneCountInString(header)-2, 800, false) {
		t.Fatalf("header-only surrogate must be the legacy one plus the header:\n%s", doc)
	}
	noMeta := longArticle()
	noMeta.CommonMetadata = nil
	if got := newSurrogateOpts(hdr, query).rerankDoc(noMeta, 900, 800, false); got != buildRerankDoc(noMeta, 900, 800, false) {
		t.Fatalf("header-only without metadata must equal the legacy document:\n%s", got)
	}
	// Band (title + lead) view gets the header within its own budget.
	if band := opts.rerankDoc(b, 400, 800, true); !strings.Contains(band, "[DATE]") || !strings.Contains(band, "[LEAD]: ") || utf8.RuneCountInString(band) > 400 {
		t.Fatalf("band view:\n%s", band)
	}
	// Photos keep their own surrogate.
	p := photoBundle(1, false, 0.5)
	if got, want := opts.rerankDoc(p, 900, 800, false), buildRerankDoc(p, 900, 800, false); got != want {
		t.Fatalf("photo document changed:\n%s\n---\n%s", got, want)
	}
}

func TestFocusSnippetBoundsAndFallbacks(t *testing.T) {
	aspects := queryAspects("banque centrale inflation")
	words := []string{"marché", "hausse", "été", "banque", "taux", "centrale", "inflation", "écart", "zone", "euro", "œuvre", "2024"}
	rng := rand.New(rand.NewPCG(7, 11))
	for trial := 0; trial < 300; trial++ {
		var sb strings.Builder
		for i := 0; i < 20+rng.IntN(400); i++ {
			sb.WriteString(words[rng.IntN(len(words))])
			sb.WriteString([]string{" ", ", ", ". ", "\n"}[rng.IntN(4)])
		}
		text := sb.String()
		budget := 1 + rng.IntN(700)
		got := focusSnippet(text, budget, aspects)
		if utf8.RuneCountInString(text) <= budget {
			if got != text {
				t.Fatalf("a text within budget must be unchanged")
			}
			continue
		}
		if n := utf8.RuneCountInString(got); n > budget {
			t.Fatalf("trial %d: snippet of %d runes exceeds budget %d", trial, n, budget)
		}
		if !utf8.ValidString(got) {
			t.Fatalf("trial %d: invalid UTF-8", trial)
		}
	}
	text := strings.Repeat("rien à signaler ici. ", 60)
	if got := focusSnippet(text, 300, aspects); got != string([]rune(text)[:300]) {
		t.Fatalf("no query aspect beyond the lead: the end is cut, got %q", got)
	}
	if got := focusSnippet(text, 300, nil); got != string([]rune(text)[:300]) {
		t.Fatalf("no aspects: the end is cut, got %q", got)
	}
}

func TestMetadataHeaderReachesTextRerankerThroughSearch(t *testing.T) {
	tei := newTEI(t, func(string, int) float64 { return 1 })
	req := poolRequest(tei.srv.URL, `,"rerank_metadata_header":true`, "TTP", nil, 10)
	req.Served[0].Candidates[0].CommonMetadata = &quivrplugin.CommonMetadata{PublishedAt: "2023-11-02T08:00:00Z", Place: []string{"Rotterdam"}}
	if _, err := (retriever{client: newRerankHTTPClient()}).Search(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, doc := range tei.requests[0] {
		if strings.Contains(doc, "T000") {
			found = strings.Contains(doc, "[DATE] 2023-11-02 [LOCATION] Rotterdam")
		}
	}
	if !found {
		t.Fatalf("the text reranker must see the metadata header: %q", tei.requests[0])
	}
}

// --- 5. Soft-AND keyword match ---------------------------------------------

func TestSoftAndKeywordMatchOnTextBM25Legs(t *testing.T) {
	spaces := []quivrplugin.SearchSpace{{ID: "text-space", Role: "served", QueryModalities: []string{"text"}, Indexes: []string{"text"}}}
	round1 := func(cfg, query string) []quivrplugin.CandidateRequest {
		t.Helper()
		req := &quivrplugin.SearchRequest{Round: 1, Limit: 10, Spaces: spaces, Configuration: json.RawMessage(cfg)}
		req.Query.Text, req.Query.Mode = query, "hybrid"
		ans, err := retriever{}.Search(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		return ans.Requests
	}
	bm25 := func(reqs []quivrplugin.CandidateRequest) []quivrplugin.CandidateRequest {
		var out []quivrplugin.CandidateRequest
		for _, r := range reqs {
			if r.Primitive == quivrplugin.PrimitiveBM25 {
				out = append(out, r)
			}
		}
		return out
	}
	for _, tc := range []struct {
		query string
		want  int // minimum_or_tokens_match, 0 for no keyword_match
	}{
		{"guerre ukraine drones", 2},
		{"inflation banque centrale européenne", 3},
		{"ukraine drones", 0},          // below bm25_soft_and_min_aspects
		{"la guerre et les drones", 0}, // stopwords cleaned: two tokens
		{"Quels effets de la guerre en Ukraine sur les drones ?", 3},
	} {
		legs := bm25(round1(`{"bm25_soft_and_ratio":0.6}`, tc.query))
		if len(legs) == 0 {
			t.Fatalf("%q: no BM25 leg", tc.query)
		}
		for _, r := range legs {
			switch {
			case tc.want == 0 && r.KeywordMatch != nil:
				t.Fatalf("%q: unexpected keyword_match %+v", tc.query, r.KeywordMatch)
			case tc.want > 0 && (r.KeywordMatch == nil || r.KeywordMatch.Operator != "or" || r.KeywordMatch.MinimumOrTokensMatch < 2):
				t.Fatalf("%q: leg %q keyword_match = %+v", tc.query, r.QueryText, r.KeywordMatch)
			}
		}
		if tc.want > 0 && legs[0].KeywordMatch.MinimumOrTokensMatch != tc.want {
			t.Fatalf("%q: minimum = %d, want %d", tc.query, legs[0].KeywordMatch.MinimumOrTokensMatch, tc.want)
		}
	}
	// Disabled (the default): the wire request carries no keyword_match.
	raw, _ := json.Marshal(round1(`{}`, "guerre ukraine drones"))
	if strings.Contains(string(raw), "keyword_match") {
		t.Fatalf("default requests must not carry keyword_match: %s", raw)
	}
	// Round 2 still recognizes the lexical leg that carried keyword_match.
	reqs := round1(`{"bm25_soft_and_ratio":0.6,"dense_view_mode":"none","lexical_view_mode":"none"}`, "guerre ukraine drones")
	served := make([]quivrplugin.ServedRequest, len(reqs))
	for i, r := range reqs {
		served[i] = quivrplugin.ServedRequest{Round: 1, RequestIndex: i, Request: r}
		if r.Primitive == quivrplugin.PrimitiveBM25 {
			served[i].Candidates = []quivrplugin.Candidate{{SegmentID: "L1", RecordID: "rec_L1", Text: "Guerre en Ukraine : les drones", Score: 7}}
		}
	}
	req := &quivrplugin.SearchRequest{Round: 2, Limit: 10, Spaces: spaces, Served: served,
		Configuration: json.RawMessage(`{"bm25_soft_and_ratio":0.6,"dense_view_mode":"none","lexical_view_mode":"none"}`)}
	req.Query.Text, req.Query.Mode = "guerre ukraine drones", "hybrid"
	ans, err := retriever{}.Search(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if got := rankIDs(ans); !slices.Equal(got, []string{"L1"}) {
		t.Fatalf("round 2 ranking = %v", got)
	}
}

// --- 6. Separate visual_full and joint calibration buckets -----------------

func TestSplitVisualJointBucketsCalibratesEachScale(t *testing.T) {
	region := func(label string) *quivrplugin.ImageRegion {
		return &quivrplugin.ImageRegion{CoordinateSystem: "normalized", Width: 1, Height: 1, Label: label}
	}
	visual := []quivrplugin.Candidate{
		// A: a strong whole-image match, ordinary joint score.
		{SegmentID: "A-full", RecordID: "A", Modality: "image", Region: region("visual_full"), Score: 0.70},
		{SegmentID: "A-joint", RecordID: "A", Modality: "image", Region: region("joint"), Score: 0.69},
		// B: a weak whole-image match whose joint score is merely typical of
		// the joint scale, yet higher than A's raw whole-image score.
		{SegmentID: "B-full", RecordID: "B", Modality: "image", Region: region("visual_full"), Score: 0.50},
		{SegmentID: "B-joint", RecordID: "B", Modality: "image", Region: region("joint"), Score: 0.72},
	}
	req := &quivrplugin.SearchRequest{Round: 2, Limit: 10}
	req.Query.Text, req.Query.Mode = "crane collapse", "semantic"
	req.Scope.Modalities = []string{"image"}
	order := func(raw string) []string {
		t.Helper()
		cfg, err := readConfig(json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		bundles, _ := fuseAndScoreWithVisual(req, cfg, nil, visual, nil, nil)
		var ids []string
		for _, b := range bundles {
			if !isPhotoBundle(b) {
				t.Fatalf("bundle %s lost its image modality (%q)", b.RecordID, b.Modality)
			}
			ids = append(ids, b.RecordID)
		}
		return ids
	}
	const calib = `"modality_calibration":"carz_static","carz_joint_mu":0.70,"carz_joint_sigma":0.02`
	if got := order(`{` + calib + `}`); !slices.Equal(got, []string{"B", "A"}) {
		t.Fatalf("one raw-max bucket: the joint scale wins, got %v", got)
	}
	if got := order(`{"split_visual_joint_buckets":true,` + calib + `}`); !slices.Equal(got, []string{"A", "B"}) {
		t.Fatalf("split buckets: the strong whole-image match wins, got %v", got)
	}
	// Under carz_moor_gap, the joint bucket never gates its own image sibling.
	if got := order(`{"split_visual_joint_buckets":true,"modality_calibration":"carz_moor_gap","carz_joint_mu":0.70,"carz_joint_sigma":0.02}`); !slices.Equal(got, []string{"A", "B"}) {
		t.Fatalf("carz_moor_gap split buckets: got %v", got)
	}
	// The progressive-depth pool signals still see one image peak.
	cfg, _ := readConfig(json.RawMessage(`{"split_visual_joint_buckets":true,` + calib + `}`))
	bundles, _ := fuseAndScoreWithVisual(req, cfg, nil, visual, nil, nil)
	peaks, _ := cfg.stage1PoolSignals(bundles)
	if !peaks.HasImage || peaks.HasText || peaks.mixed() {
		t.Fatalf("split buckets must stay one image modality for pool signals: %+v", peaks)
	}
}

// --- 7. Multi-entity gate ---------------------------------------------------

func textDoc(id, text string) *recordBundle {
	b := textBundles(1)[0]
	b.RecordID, b.Title = "rec_"+id, ""
	b.BestSeg.SegmentID, b.BestSeg.RecordID, b.BestSeg.Text = id, "rec_"+id, text
	return b
}

func TestMultiEntityGateIsLanguageSafe(t *testing.T) {
	head := []*recordBundle{
		textDoc("A", "Marie Dupont remporte l'élection municipale."),
		textDoc("B", "En mars, l'élection municipale a été reportée."),
		textDoc("C", "Résultats de l'élection régionale."),
	}
	// The French light stemmer folds "Marie" and "mars" to the same stem, so
	// the single gate sees the entity in B.
	if frenchLightStem("marie") != frenchLightStem("mars") {
		t.Fatal("test premise: marie and mars share a light stem")
	}
	single := entityGatePenalties("Marie élection", head, 1)
	if single == nil || single[1] != 0 {
		t.Fatalf("test premise: the single gate conflates Marie with mars: %v", single)
	}
	multi := multiEntityGatePenalties("Marie élection", head, 1, 0)
	if multi == nil || multi[0] != 0 || multi[1] != 1 || multi[2] != 1 {
		t.Fatalf("multi gate must match the name exactly: %v", multi)
	}
}

func TestMultiEntityGateRequiresTwoRarestEntitiesAndPhrases(t *testing.T) {
	head := []*recordBundle{
		textDoc("A", "Obama and Merkel met at the summit."),
		textDoc("B", "Obama spoke at the summit."),
		textDoc("C", "Merkel spoke at the summit."),
		textDoc("D", "The summit opened."),
		photoWithCaption("P", ""),
	}
	pen := multiEntityGatePenalties("Obama Merkel summit", head, 1, 0)
	if want := []float64{0, 0.5, 0.5, 1, 0}; !slices.Equal(pen, want) {
		t.Fatalf("penalties = %v, want %v (captionless photo never penalized)", pen, want)
	}
	// Phrase proximity: every document holds all three words, so only the
	// adjacency of "banque centrale" and "centrale europeenne" discriminates.
	phrase := []*recordBundle{
		textDoc("A", "La banque centrale européenne relève ses taux."),
		textDoc("B", "La banque publique finance depuis des années une nouvelle centrale solaire, un projet salué par la Commission européenne."),
		textDoc("C", "Selon la banque centrale, la croissance de la zone ralentit nettement selon la Commission européenne."),
	}
	if multiEntityGatePenalties("banque centrale européenne", phrase, 1, 0) != nil {
		t.Fatal("without proximity no term discriminates: no penalty")
	}
	pen = multiEntityGatePenalties("banque centrale européenne", phrase, 1, 0.5)
	if pen == nil || pen[0] != 0 || !(pen[1] > pen[2]) || !(pen[2] > 0) {
		t.Fatalf("proximity penalties = %v: the phrase match must be free, the scattered words worst", pen)
	}
	// The configuration routes to the right gate.
	cfg, _ := readConfig(json.RawMessage(`{"entity_gate_strength":1,"entity_gate_mode":"multi","entity_gate_proximity":0.5}`))
	if got := cfg.entityGate("banque centrale européenne", phrase); !slices.Equal(got, pen) {
		t.Fatalf("entityGate(multi) = %v, want %v", got, pen)
	}
	legacy, _ := readConfig(json.RawMessage(`{"entity_gate_strength":1}`))
	if got := legacy.entityGate("Obama Merkel summit", head); !slices.Equal(got, entityGatePenalties("Obama Merkel summit", head, 1)) {
		t.Fatalf("default entity_gate_mode must stay the single gate: %v", got)
	}
}

// --- 8. Near-duplicate folding ---------------------------------------------

func TestNearDuplicateFoldingFreesRerankBudget(t *testing.T) {
	tei := newTEI(t, func(string, int) float64 { return 1 })
	req := poolRequest(tei.srv.URL, `,"near_dup_jaccard":0.9,"rerank_top_k":2,"rerank_band_end":0`, "TTTT", nil, 10)
	// T001 re-sends T000's story (same headline and lead).
	dup := &req.Served[0].Candidates[1]
	dup.Title, dup.Text = req.Served[0].Candidates[0].Title, req.Served[0].Candidates[0].Text
	ans, err := retriever{client: newRerankHTTPClient()}.Search(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if tei.count() != 1 || !slices.Equal(tei.ids(0), []string{"T000", "T002"}) {
		t.Fatalf("the reranker must score distinct stories only: %v", tei.requests)
	}
	got := rankIDs(ans)
	if len(got) != 4 || !slices.Contains(got, "T001") || slices.Index(got, "T001") < 2 {
		t.Fatalf("the folded duplicate stays in the result after the window: %v", got)
	}
	for i := 1; i < len(ans.Ranking); i++ {
		if ans.Ranking[i].Score > ans.Ranking[i-1].Score {
			t.Fatalf("scores must stay non-increasing: %+v", ans.Ranking)
		}
	}
	if !strings.Contains(ans.Ranking[slices.Index(got, "T001")].Explanation, "near_dup") {
		t.Fatalf("folded explanation = %q", ans.Ranking[slices.Index(got, "T001")].Explanation)
	}
}

// With the default Recall Band on, folded duplicates are parked past the band
// so neither the window nor the band scores them, and they keep their tag.
func TestNearDuplicateFoldingSkipsRecallBand(t *testing.T) {
	for _, policy := range []string{"fixed", "map_safe"} {
		t.Run(policy, func(t *testing.T) {
			tei := newTEI(t, func(string, int) float64 { return 1 })
			layout := strings.Repeat("T", 60)
			req := poolRequest(tei.srv.URL, `,"near_dup_jaccard":0.9,"rerank_depth_policy":"`+policy+`"`, layout, nil, 60)
			dup := &req.Served[0].Candidates[1]
			dup.Title, dup.Text = req.Served[0].Candidates[0].Title, req.Served[0].Candidates[0].Text
			ans, err := retriever{client: newRerankHTTPClient()}.Search(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			sent := 0
			for n := 0; n < tei.count(); n++ {
				for _, id := range tei.ids(n) {
					sent++
					if id == "T000" && sent > 1 {
						t.Fatalf("the duplicate of T000 was sent to the reranker: %v", tei.requests)
					}
				}
			}
			if policy == "fixed" && sent != 59 {
				t.Fatalf("the reranker must score the 59 distinct stories (window + band), got %d", sent)
			}
			got := rankIDs(ans)
			if i := slices.Index(got, "T001"); i != 59 || !strings.Contains(ans.Ranking[i].Explanation, "near_dup") {
				t.Fatalf("the folded duplicate must follow the band with its tag: rank %d, %q", i, ans.Ranking[max(0, i)].Explanation)
			}
		})
	}
}

// Under preserve_rank the text Records are folded (pinned photos do not
// count against the window).
func TestNearDuplicateFoldingUnderPreserveRank(t *testing.T) {
	tei := newTEI(t, func(string, int) float64 { return 1 })
	req := poolRequest(tei.srv.URL, `,"near_dup_jaccard":0.9,"rerank_top_k":4,"rerank_band_end":0,"rerank_visual_mode":"preserve_rank"`, "TTPPTTTT", nil, 10)
	dup := &req.Served[0].Candidates[1]
	dup.Title, dup.Text = req.Served[0].Candidates[0].Title, req.Served[0].Candidates[0].Text
	if _, err := (retriever{client: newRerankHTTPClient()}).Search(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if tei.count() != 1 || !slices.Equal(tei.ids(0), []string{"T000", "T002", "T003", "T004"}) {
		t.Fatalf("the text rerank window must hold four distinct stories: %v", tei.requests)
	}
}

// A pool no larger than rerank_top_k must not pull folded Records back into
// the rerank window.
func TestNearDuplicateFoldingSmallPool(t *testing.T) {
	tei := newTEI(t, func(string, int) float64 { return 1 })
	req := poolRequest(tei.srv.URL, `,"near_dup_jaccard":0.9`, strings.Repeat("T", 10), nil, 10)
	dup := &req.Served[0].Candidates[1]
	dup.Title, dup.Text = req.Served[0].Candidates[0].Title, req.Served[0].Candidates[0].Text
	ans, err := retriever{client: newRerankHTTPClient()}.Search(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if tei.count() != 1 || len(tei.ids(0)) != 9 {
		t.Fatalf("the reranker must score the 9 distinct stories only: %v", tei.requests)
	}
	got := rankIDs(ans)
	if i := slices.Index(got, "T001"); i != 9 || !strings.Contains(ans.Ranking[i].Explanation, "near_dup") {
		t.Fatalf("the folded duplicate must rank last with its tag: rank %d, %q", i, ans.Ranking[max(0, i)].Explanation)
	}
}

func TestFoldNearDuplicatesNeverFoldsPhotosOrShortTexts(t *testing.T) {
	photos := []*recordBundle{photoWithCaption("P1", "Harbour cranes unloading containers at dusk in the port"), photoWithCaption("P2", "Harbour cranes unloading containers at dusk in the port")}
	if got := foldNearDuplicates(photos, 1, 1, 0.5, 250); got[0] != photos[0] || got[1] != photos[1] {
		t.Fatal("photos must never be folded")
	}
	short := []*recordBundle{textDoc("A", "Storm"), textDoc("B", "Storm")}
	if got := foldNearDuplicates(short, 1, 1, 0.5, 250); got[0] != short[0] || got[1] != short[1] {
		t.Fatal("too-short texts must never be folded")
	}
	if got := foldNearDuplicates(short, 1, 1, 0, 250); got[1] != short[1] {
		t.Fatal("tau 0 disables folding")
	}
}

// --- 9. Configuration -------------------------------------------------------

func TestPrecisionConfigDefaultsAndBounds(t *testing.T) {
	cfg, err := readConfig(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SoftAbstention || cfg.AbstentionLogitFloor != nil || cfg.AbstentionCARZFloor != 4.2 || cfg.RerankMultimodalScale != 0 || cfg.RerankMultimodalBias != 0 ||
		cfg.RerankQuerySnippets || cfg.RerankMetadataHeader || cfg.BM25SoftAndRatio != 0 || cfg.BM25SoftAndMinAspects != 3 ||
		cfg.SplitVisualJointBuckets || cfg.CARZJointMu != 0.53 || cfg.CARZJointSigma != 0.032 ||
		cfg.EntityGateMode != "single" || cfg.EntityGateProximity != 0 || cfg.NearDupJaccard != 0 || cfg.RelevanceCutoffMinKeep != 3 {
		t.Fatalf("unexpected precision defaults: %+v", cfg)
	}
	if _, err := readConfig(json.RawMessage(`{"abstention_logit_floor":-3,"abstention_carz_floor":4,"rerank_multimodal_scale":0.5,"rerank_multimodal_bias":-2,
		"rerank_query_snippets":true,"rerank_metadata_header":true,"bm25_soft_and_ratio":0.6,"bm25_soft_and_min_aspects":4,
		"split_visual_joint_buckets":true,"carz_joint_mu":0.6,"carz_joint_sigma":0.05,"entity_gate_mode":"multi","entity_gate_proximity":0.5,
		"near_dup_jaccard":0.85,"relevance_cutoff_min_keep":0}`)); err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]string{
		"scale":                    `{"rerank_multimodal_scale":-1}`,
		"scale_hi":                 `{"rerank_multimodal_scale":11}`,
		"bias":                     `{"rerank_multimodal_bias":31}`,
		"abst":                     `{"abstention_logit_floor":31}`,
		"carz":                     `{"abstention_carz_floor":-1}`,
		"soft_abstention_no_floor": `{"soft_abstention":true}`,
		"ratio":                    `{"bm25_soft_and_ratio":1.5}`,
		"min_aspects":              `{"bm25_soft_and_min_aspects":1}`,
		"joint_sigma":              `{"carz_joint_sigma":0}`,
		"joint_mu":                 `{"carz_joint_mu":2}`,
		"gate_mode":                `{"entity_gate_mode":"pairs"}`,
		"proximity":                `{"entity_gate_proximity":3}`,
		"near_dup":                 `{"near_dup_jaccard":1.1}`,
	} {
		if _, err := readConfig(json.RawMessage(raw)); err == nil {
			t.Fatalf("%s: expected invalid_configuration for %s", name, raw)
		}
	}
}

// Every configuration key is declared in the manifest schema, which rejects
// unknown properties, so each knob can actually be set.
func TestEveryConfigKeyIsDeclaredInManifest(t *testing.T) {
	raw, err := os.ReadFile("../quivr-plugin.yaml")
	if err != nil {
		t.Fatal(err)
	}
	manifest := string(raw)
	typ := reflect.TypeOf(configuration{})
	for i := 0; i < typ.NumField(); i++ {
		key := strings.Split(typ.Field(i).Tag.Get("json"), ",")[0]
		if key == "" || key == "-" {
			continue
		}
		if !strings.Contains(manifest, "\n      "+key+":\n") {
			t.Errorf("configuration key %q is not declared in quivr-plugin.yaml", key)
		}
	}
}

// --- Benchmarks -------------------------------------------------------------

func BenchmarkRerankDocLegacy(b *testing.B) {
	doc := longArticle()
	for b.Loop() {
		_ = buildRerankDoc(doc, 2000, 800, false)
	}
}

func BenchmarkRerankDocFocused(b *testing.B) {
	cfg, _ := readConfig(json.RawMessage(`{"rerank_query_snippets":true,"rerank_metadata_header":true}`))
	opts := newSurrogateOpts(cfg, "inflation banque centrale europeenne")
	doc := longArticle()
	for b.Loop() {
		_ = opts.rerankDoc(doc, 2000, 800, false)
	}
}

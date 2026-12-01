package plugin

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

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// probTEI is a /rerank endpoint returning score = sigmoid(raw_score), so the
// same verdicts can be read in "logit" and in "prob" space.
func probTEI(t *testing.T, raw func(doc string) float64) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Texts []string `json:"texts"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		out := make([]map[string]any, len(body.Texts))
		for i, doc := range body.Texts {
			m := raw(doc)
			out[i] = map[string]any{"index": i, "score": 1 / (1 + math.Exp(-m)), "raw_score": m}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// uncaptionedPhoto is a wire photo without any text: the text reranker sees
// it as the no-caption marker.
func uncaptionedPhoto(i int, score float64) *recordBundle {
	b := photoBundle(i, true, score)
	b.BestSeg.Text = ""
	return b
}

// A head of uncaptioned photos the text reranker cannot read, around captioned
// photos whose caption only shares a false friend with the query, used to keep
// its Stage-1 order whatever the VLM said: the VLM margins were mapped onto the
// constant no-caption score, and the confidence gate never saw the VLM's own
// verdict. The photo the VLM is sure about must now lead, in both score
// spaces, on a photo-only and on a mixed head; a text-only head, where no VLM
// runs, keeps the gate on the text reranker alone.
func TestDeepRerankVLMVerdictLeadsAHeadTheTextRerankerCannotRead(t *testing.T) {
	const query = "joueur de basket noir"
	textMargin := func(doc string) float64 {
		switch {
		case strings.Contains(doc, photoNoCaptionMarker):
			return -5.7
		case strings.Contains(doc, "apples"):
			return -4
		case strings.Contains(doc, "Dispatch"):
			return -3
		default:
			return -6
		}
	}
	tei := probTEI(t, textMargin)
	mm := newMMServer(t, func(photo int) float64 { return map[int]float64{0: -3, 1: -2, 2: 3}[photo] })

	captioned := func(id, caption string, score float64) *recordBundle {
		return &recordBundle{
			RecordID:   "rec_" + id,
			BestSeg:    quivrplugin.Candidate{SegmentID: id, RecordID: "rec_" + id, PartKey: "image", Modality: "image", Text: caption},
			HasBestSeg: true,
			Modality:   "image",
			FinalScore: score,
		}
	}
	photoHead := func() []*recordBundle {
		// Stage-1 order: P000, C0 (false friend), P001, P002, C1.
		return []*recordBundle{
			uncaptionedPhoto(0, 0.90),
			captioned("C0", "A brown basket full of apples.", 0.85),
			uncaptionedPhoto(1, 0.80),
			uncaptionedPhoto(2, 0.70),
			captioned("C1", "A wicker basket on a table.", 0.60),
		}
	}
	for _, space := range []string{"logit", "prob"} {
		for _, pool := range []struct {
			name   string
			scope  []string
			head   func() []*recordBundle
			mmURL  string
			wantID string
		}{
			{"photo-only", []string{"image"}, photoHead, mm.srv.URL, "rec_P002"},
			{"mixed", nil, func() []*recordBundle { return append(photoHead(), textBundles(2)...) }, mm.srv.URL, "rec_P002"},
			// No photo, no VLM: an unsure text reranker (best margin -3) keeps
			// the gate nearly shut in logit space; in prob space the gate is off
			// and the flat reranker keeps the Stage-1 order.
			{"text-only", []string{"text"}, func() []*recordBundle { return textBundles(3) }, "", "rec_T000"},
		} {
			t.Run(space+"/"+pool.name, func(t *testing.T) {
				cfg := mmConfig(t, tei.URL, pool.mmURL, fmt.Sprintf(`,"rerank_score_space":%q,"rerank_multimodal_top_k":3`, space))
				r := retriever{client: newRerankHTTPClient()}
				out, meta, _, err := r.applyDeepRerankWithState(context.Background(), deepReq(query, pool.scope...), cfg, time.Now(), pool.head(), cascadeTierFull, nil)
				if err != nil {
					t.Fatal(err)
				}
				if pool.mmURL != "" && meta.MultimodalDocs != 3 {
					t.Fatalf("the VLM must score the three thumbnailed photos: %+v", meta)
				}
				ids := make([]string, len(out))
				for i, b := range out {
					ids[i] = b.RecordID
				}
				if ids[0] != pool.wantID {
					t.Fatalf("top = %s, want %s (order %v)", ids[0], pool.wantID, ids)
				}
				if pool.mmURL != "" {
					pos := map[string]int{}
					for i, id := range ids {
						pos[id] = i
					}
					if !(pos["rec_P002"] < pos["rec_C0"] && pos["rec_P001"] < pos["rec_P000"]) {
						t.Fatalf("the VLM verdicts must reorder the photos past the false friend: %v", ids)
					}
				}
			})
		}
	}
}

// A VLM margin that does not replace its photo's score (a mixed window with a
// single VLM photo keeps the text margin) must not open the confidence gate:
// the blend would then rerank on text scores the gate never trusted.
func TestDeepRerankGateIgnoresVLMMarginItDidNotApply(t *testing.T) {
	tei := probTEI(t, func(doc string) float64 {
		switch {
		case strings.Contains(doc, photoNoCaptionMarker):
			return -5.7
		case strings.Contains(doc, "Dispatch"):
			return -3
		default:
			return -4
		}
	})
	mm := newMMServer(t, func(int) float64 { return 3 })
	cfg := mmConfig(t, tei.URL, mm.srv.URL, `,"rerank_multimodal_top_k":1`)
	article := textBundles(1)[0]
	article.FinalScore = 0.5
	head := []*recordBundle{uncaptionedPhoto(0, 0.9), article}
	r := retriever{client: newRerankHTTPClient()}
	out, meta, _, err := r.applyDeepRerankWithState(context.Background(), deepReq("harbour storm"), cfg, time.Now(), head, cascadeTierFull, nil)
	if err != nil {
		t.Fatal(err)
	}
	if mm.calls() != 1 || meta.MultimodalDocs != 0 {
		t.Fatalf("the single VLM margin must be fetched but not applied: calls=%d meta=%+v", mm.calls(), meta)
	}
	if out[0].RecordID != "rec_P000" {
		t.Fatalf("an unsure text reranker must keep the Stage-1 order, got %s first", out[0].RecordID)
	}
}

// The VLM margins of uncaptioned photos take the mean and spread of the text
// scores of the documents the text reranker could read, not of the constant
// no-caption score; captioned VLM photos keep anchoring on themselves.
func TestApplyMultimodalMarginsAnchorOnReadableText(t *testing.T) {
	cfg, _ := readConfig(json.RawMessage(`{}`))
	photos := []*recordBundle{uncaptionedPhoto(0, 1), uncaptionedPhoto(1, 1), uncaptionedPhoto(2, 1)}
	text := textBundles(2)
	scored := []*recordBundle{text[0], photos[0], text[1], photos[1], photos[2]}
	scores := []float64{-1, -5.7, -7, -5.7, -5.7}
	if n := applyMultimodalMargins(cfg, scored, scores, map[*recordBundle]float64{photos[0]: 2, photos[1]: -1, photos[2]: 0}); n != 3 {
		t.Fatalf("replaced %d photos, want 3", n)
	}
	m, sd := meanSD([]float64{scores[1], scores[3], scores[4]})
	wm, wsd := meanSD([]float64{-1, -7})
	if math.Abs(m-wm) > 1e-9 || math.Abs(sd-wsd) > 1e-9 {
		t.Fatalf("uncaptioned photo mean/sd = %v/%v, want the readable articles' %v/%v (scores %v)", m, sd, wm, wsd, scores)
	}
	if !(scores[1] > scores[4] && scores[4] > scores[3]) || scores[0] != -1 || scores[2] != -7 {
		t.Fatalf("photos must follow the VLM order and articles keep their margins: %v", scores)
	}

	// A single readable document centres the photos on its score; the text
	// side has no spread, so they keep the VLM's own.
	scored = []*recordBundle{text[0], photos[0], photos[1], photos[2]}
	scores = []float64{-1, -5.7, -5.7, -5.7}
	vlm := []float64{2, -1, 0}
	if n := applyMultimodalMargins(cfg, scored, scores, map[*recordBundle]float64{photos[0]: vlm[0], photos[1]: vlm[1], photos[2]: vlm[2]}); n != 3 {
		t.Fatalf("replaced %d photos, want 3", n)
	}
	m, sd = meanSD(scores[1:])
	_, vsd := meanSD(vlm)
	if math.Abs(m-(-1)) > 1e-9 || math.Abs(sd-vsd) > 1e-9 {
		t.Fatalf("photo mean/sd = %v/%v, want the one readable article's -1 and the VLM spread %v (scores %v)", m, sd, vsd, scores)
	}
}

// lexical_coverage_power: on a French photo query over English captions, the
// one shared word ("basket", a false friend) cannot let the caption leg's
// container photos outrank the visual leg's basketball photos; a query whose
// words the captions all carry fuses exactly as without the knob, and the
// question-view BM25 leg is scaled with the primary one.
func TestLexicalCoverageScalesFalseFriendCaptionLeg(t *testing.T) {
	photo := func(id, caption string, score float64) quivrplugin.Candidate {
		return quivrplugin.Candidate{SegmentID: id, RecordID: "rec_" + id, PartKey: "image", Modality: "image", Text: caption, Score: score,
			Region: &quivrplugin.ImageRegion{CoordinateSystem: "normalized_bbox", Width: 1, Height: 1, Label: "visual_full"}}
	}
	var visual []quivrplugin.Candidate
	for i := range 8 {
		visual = append(visual, photo(fmt.Sprintf("V%d", i), "", 0.40-0.01*float64(i)))
	}
	lexical := []quivrplugin.Candidate{
		photo("B0", "A brown basket full of apples.", 9.1),
		photo("B1", "A cat asleep in a wicker basket.", 8.7),
		photo("B2", "Oranges for sale in a basket.", 8.2),
	}
	rank := func(query, extra string, extras []extraLeg) []string {
		t.Helper()
		cfg, err := readConfig(json.RawMessage(`{"fusion":"asinh_rrf"` + extra + `}`))
		if err != nil {
			t.Fatal(err)
		}
		req := &quivrplugin.SearchRequest{Profile: "default", Limit: 10}
		req.Query.Text = query
		req.Scope.Modalities = []string{"image"}
		bundles, _ := fuseAndScoreWithVisual(req, cfg, nil, visual, lexical, extras)
		sortBundlesDeterministic(bundles)
		ids := make([]string, len(bundles))
		for i, b := range bundles {
			ids[i] = b.RecordID
		}
		return ids
	}
	const fr = "joueur de basket noir"
	// visualFirst reports whether every visual hit ranks above every caption hit.
	visualFirst := func(ids []string) bool {
		for i, id := range ids {
			if strings.HasPrefix(id, "rec_B") {
				return i == len(visual)
			}
		}
		return true
	}
	if off := rank(fr, "", nil); visualFirst(off) {
		t.Fatalf("without the knob the false-friend captions must cut into the visual hits (the bug this knob addresses): %v", off)
	}
	if on := rank(fr, `,"lexical_coverage_power":1`, nil); !visualFirst(on) {
		t.Fatalf("with coverage 1/3 every visual hit must rank above the false-friend captions: %v", on)
	}
	const en = "basket apples"
	if off, on := rank(en, "", nil), rank(en, `,"lexical_coverage_power":1`, nil); fmt.Sprint(off) != fmt.Sprint(on) {
		t.Fatalf("a fully covered query must fuse unchanged: %v vs %v", off, on)
	}
	// Composition with the other lexical-stage knobs (soft-AND and the
	// question-view BM25 leg): the view leg is scaled too, so it cannot carry
	// the false friend back to the top.
	view := []extraLeg{{Name: legLexView, Weight: 0.10, Cands: lexical}}
	all := `,"lexical_coverage_power":1,"bm25_soft_and_ratio":0.6,"lexical_view_mode":"question"`
	if on := rank(fr, all, view); !visualFirst(on) {
		t.Fatalf("with every lexical knob on, the visual leg must still lead: %v", on)
	}
	if _, err := readConfig(json.RawMessage(`{"lexical_coverage_power":5}`)); err == nil {
		t.Fatal("lexical_coverage_power above 4 must be rejected")
	}
}

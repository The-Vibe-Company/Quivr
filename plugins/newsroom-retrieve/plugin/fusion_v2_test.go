package plugin

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// Stage-1 only baseline: the optional text-metadata stages are off so every
// assertion below reads one mechanism. Stage 3 keeps its defaults.
var fusionV2Base = map[string]any{
	"title_lead_weight":       0,
	"metadata_overlap_weight": 0,
	"date_alignment_weight":   0,
	"dense_view_mode":         "none",
	"lexical_view_mode":       "none",
}

func fusionV2Config(t *testing.T, overrides map[string]any) configuration {
	t.Helper()
	merged := map[string]any{}
	for k, v := range fusionV2Base {
		merged[k] = v
	}
	for k, v := range overrides {
		merged[k] = v
	}
	raw, err := json.Marshal(merged)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := readConfig(raw)
	if err != nil {
		t.Fatalf("readConfig(%s): %v", raw, err)
	}
	return cfg
}

func fusionV2Request() *quivrplugin.SearchRequest {
	req := &quivrplugin.SearchRequest{Profile: "default", Round: 2, Limit: 50}
	req.Query.Text = "coastal lighthouse"
	req.Query.Mode = "hybrid"
	return req
}

func fusionV2Text(id string, score float64) quivrplugin.Candidate {
	return quivrplugin.Candidate{SegmentID: "seg_" + id, RecordID: "rec_" + id, PartKey: "body", Modality: "text", Score: score}
}

func fusionV2Photo(id string, score float64) quivrplugin.Candidate {
	return quivrplugin.Candidate{SegmentID: "seg_" + id, RecordID: "rec_" + id, PartKey: "image", Modality: "image", Score: score}
}

func fusionV2Fuse(t *testing.T, overrides map[string]any, dense, visual, lexical []quivrplugin.Candidate) ([]*recordBundle, []quivrplugin.Candidate) {
	t.Helper()
	return fuseAndScoreWithVisual(fusionV2Request(), fusionV2Config(t, overrides), dense, visual, lexical, nil)
}

func fusionV2ByRecord(bundles []*recordBundle) map[string]*recordBundle {
	out := make(map[string]*recordBundle, len(bundles))
	for _, b := range bundles {
		out[b.RecordID] = b
	}
	return out
}

func TestFusionV2ConfigKeysDefaultsAndValidation(t *testing.T) {
	def, err := readConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	if def.Fusion != "convex" || def.ModalityCalibration != "minmax" {
		t.Fatalf("new modes must stay opt-in: fusion=%q calibration=%q", def.Fusion, def.ModalityCalibration)
	}
	if def.AsinhScale != 3.0 || def.AsinhScoreWeight != 0.70 || def.PhotoAsinhScoreWeight != 0.55 || def.PhotoRRFK != 20 {
		t.Fatalf("unexpected asinh_rrf defaults: %+v", def)
	}
	if def.CARZTextMu != 0.52 || def.CARZTextSigma != 0.045 || def.CARZImageMu != 0.53 || def.CARZImageSigma != 0.032 ||
		def.MOORPeaknessTau != 4.2 || def.MOORPeaknessGamma != 0.7 || def.MOORGateFloor != 0.70 || def.MOORDeltaGap != 1.5 {
		t.Fatalf("unexpected carz/moor defaults: %+v", def)
	}

	// Literal external keys: the manifest names are the contract.
	got, err := readConfig(json.RawMessage(`{"fusion":"asinh_rrf","modality_calibration":"carz_moor","asinh_scale":2.5,
		"asinh_score_weight":0.6,"photo_asinh_score_weight":0.4,"photo_rrf_k":10,"carz_text_mu":0.4,"carz_text_sigma":0.05,
		"carz_image_mu":0.41,"carz_image_sigma":0.03,"moor_peakness_tau":3.9,"moor_peakness_gamma":0.5,"moor_gate_floor":0.8,"moor_delta_gap":2.25}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.Fusion != "asinh_rrf" || got.ModalityCalibration != "carz_moor" || got.AsinhScale != 2.5 || got.AsinhScoreWeight != 0.6 ||
		got.PhotoAsinhScoreWeight != 0.4 || got.PhotoRRFK != 10 || got.CARZTextMu != 0.4 || got.CARZTextSigma != 0.05 ||
		got.CARZImageMu != 0.41 || got.CARZImageSigma != 0.03 || got.MOORPeaknessTau != 3.9 || got.MOORPeaknessGamma != 0.5 || got.MOORGateFloor != 0.8 || got.MOORDeltaGap != 2.25 {
		t.Fatalf("configuration keys not decoded: %+v", got)
	}

	for name, raw := range map[string]string{
		"calibration":  `{"modality_calibration":"carz"}`,
		"asinh_scale":  `{"asinh_scale":0}`,
		"photo_rrf_k":  `{"photo_rrf_k":0}`,
		"text_sigma":   `{"carz_text_sigma":0}`,
		"image_sigma":  `{"carz_image_sigma":-0.1}`,
		"gamma":        `{"moor_peakness_gamma":0}`,
		"gate_floor":   `{"moor_gate_floor":1.5}`,
		"delta_gap_lo": `{"moor_delta_gap":-0.1}`,
		"delta_gap_hi": `{"moor_delta_gap":20.5}`,
	} {
		if _, err := readConfig(json.RawMessage(raw)); err == nil {
			t.Errorf("%s: expected invalid_configuration for %s", name, raw)
		}
	}
}

func TestZScoreAndAsinhRRFKeepTop10SeparationWhereDBSFSaturates(t *testing.T) {
	// Ten strong hits sit above +3 sigma of a 200-candidate leg: dbsf clips all
	// of them to the same value, so their order is lost.
	var dense, lexical []quivrplugin.Candidate
	for i := 0; i < 10; i++ {
		dense = append(dense, fusionV2Text(fmt.Sprintf("top%02d", i), 0.89-0.01*float64(i)))
	}
	for i := 0; i < 190; i++ {
		dense = append(dense, fusionV2Text(fmt.Sprintf("bg%03d", i), 0.50+0.0001*float64(i)))
	}
	for _, c := range dense {
		lex := c
		lex.Score = c.Score * 20
		lexical = append(lexical, lex)
	}
	sort.SliceStable(lexical, func(i, j int) bool { return lexical[i].Score > lexical[j].Score })

	topOrder := func(fusion string) ([]*recordBundle, int) {
		bundles, _ := fusionV2Fuse(t, map[string]any{"fusion": fusion, "passage_ratio_weight": 0, "passage_support_weight": 0}, dense, nil, lexical)
		distinct := map[float64]bool{}
		for _, b := range bundles[:10] {
			distinct[b.Stage1Score] = true
		}
		return bundles, len(distinct)
	}

	if _, distinct := topOrder("dbsf"); distinct != 1 {
		t.Fatalf("precondition: dbsf should clip the whole top 10 to one score, got %d distinct", distinct)
	}
	for _, fusion := range []string{"zscore", "asinh_rrf"} {
		t.Run(fusion, func(t *testing.T) {
			bundles, distinct := topOrder(fusion)
			if distinct != 10 {
				t.Fatalf("%s: expected 10 distinct top-10 scores, got %d", fusion, distinct)
			}
			for i := 0; i < 10; i++ {
				if want := fmt.Sprintf("rec_top%02d", i); bundles[i].RecordID != want {
					t.Fatalf("%s: rank %d is %s, want %s", fusion, i+1, bundles[i].RecordID, want)
				}
				if i > 0 && !(bundles[i-1].FinalScore > bundles[i].FinalScore) {
					t.Fatalf("%s: scores not strictly decreasing at rank %d: %v then %v", fusion, i+1, bundles[i-1].FinalScore, bundles[i].FinalScore)
				}
			}
			if fusion == "asinh_rrf" {
				for _, b := range bundles {
					if b.Stage1Score < 0 || b.Stage1Score > 1+1e-12 {
						t.Fatalf("asinh_rrf score out of [0,1] for %s: %v", b.RecordID, b.Stage1Score)
					}
				}
			}
		})
	}
}

func TestAsinhRRFLegEdgeCases(t *testing.T) {
	st := computeLegStats([]quivrplugin.Candidate{{Score: 0.9}, {Score: 0.5}, {Score: 0.4}, {Score: 0.4}})
	spec := configuration{AsinhScale: 3, AsinhScoreWeight: 0.7, PhotoAsinhScoreWeight: 0.55, RRFK: 60, PhotoRRFK: 20, Fusion: fusionAsinhRRF}.fusionSpec("text")
	top := normalizeLegScore(0.9, 1, st, spec)
	low := normalizeLegScore(0.4, 4, st, spec)
	if math.Abs(top-1) > 1e-12 {
		t.Fatalf("best hit at rank 1 should score 1, got %v", top)
	}
	if want := 0.3 * 61.0 / 64.0; math.Abs(low-want) > 1e-12 {
		t.Fatalf("worst hit keeps only the rank term: got %v want %v", low, want)
	}
	flat := computeLegStats([]quivrplugin.Candidate{{Score: 0.5}, {Score: 0.5}})
	if got := normalizeLegScore(0.5, 1, flat, spec); math.Abs(got-(0.7*0.5+0.3)) > 1e-12 {
		t.Fatalf("flat leg must use the neutral score term, got %v", got)
	}
	if got := normalizeLegScore(0.5, 1, flat, fusionSpec{Mode: fusionZScore}); got != 0 {
		t.Fatalf("flat leg zscore must be 0, got %v", got)
	}
	photo := configuration{AsinhScale: 3, AsinhScoreWeight: 0.7, PhotoAsinhScoreWeight: 0.55, RRFK: 60, PhotoRRFK: 20, Fusion: fusionAsinhRRF}.fusionSpec("image")
	if got := normalizeLegScore(0.4, 4, st, photo); math.Abs(got-0.45*21.0/24.0) > 1e-12 {
		t.Fatalf("photo legs must use photo_asinh_score_weight and photo_rrf_k, got %v", got)
	}
}

func TestStage3PassageCountDedupAndNoTextBiasInMixedPools(t *testing.T) {
	// PassageCount: three views of one photo are not three passages; two text
	// segments reporting the same passage_ordinal are one passage.
	views := []quivrplugin.Candidate{fusionV2Photo("photo_v1", 0.70), fusionV2Photo("photo_v2", 0.69), fusionV2Photo("photo_v3", 0.68)}
	for i := range views {
		views[i].RecordID = "rec_photo"
	}
	ord := func(id string, score float64, ordinal int) quivrplugin.Candidate {
		c := fusionV2Text(id, score)
		c.RecordID = "rec_doc"
		c.PassageOrdinal = intPtr(ordinal)
		c.TotalPassages = 3
		return c
	}
	bundles, _ := fusionV2Fuse(t, nil,
		[]quivrplugin.Candidate{ord("doc_a", 0.80, 0), ord("doc_b", 0.75, 1), ord("doc_c", 0.74, 1), ord("doc_d", 0.70, 2)},
		views, nil)
	byID := fusionV2ByRecord(bundles)
	if got := byID["rec_photo"].PassageCount; got != 0 {
		t.Fatalf("multi-view photo PassageCount = %d, want 0", got)
	}
	if got := byID["rec_doc"].PassageCount; got != 3 {
		t.Fatalf("text PassageCount = %d, want 3 distinct ordinals", got)
	}

	// Mixed pool with mirrored text and photo score structure: text keeps its
	// intra-text support signal but gets no additive offset over photos.
	multi := func(id string, score float64, ordinal int) quivrplugin.Candidate {
		c := ord(id, score, ordinal)
		c.RecordID = "rec_" + id[:2]
		return c
	}
	text := []quivrplugin.Candidate{multi("t1_a", 0.90, 0), multi("t1_b", 0.70, 1), multi("t2_a", 0.80, 0), multi("t3_a", 0.70, 0)}
	photos := []quivrplugin.Candidate{fusionV2Photo("p1", 0.70), fusionV2Photo("p2", 0.60), fusionV2Photo("p3", 0.50)}
	delta := func(calibration string) (textDelta map[string]float64, photoDelta []float64) {
		bs, _ := fusionV2Fuse(t, map[string]any{"modality_calibration": calibration}, text, photos, nil)
		byID := fusionV2ByRecord(bs)
		textDelta = map[string]float64{}
		for _, id := range []string{"rec_t1", "rec_t2", "rec_t3"} {
			textDelta[id] = byID[id].FinalScore - byID[id].Stage1Score
		}
		for _, id := range []string{"rec_p1", "rec_p2", "rec_p3"} {
			photoDelta = append(photoDelta, byID[id].FinalScore-byID[id].Stage1Score)
		}
		return textDelta, photoDelta
	}
	for _, cal := range []string{"minmax", "carz_static", "carz_moor"} {
		td, pd := delta(cal)
		if sum := td["rec_t1"] + td["rec_t2"] + td["rec_t3"]; math.Abs(sum) > 1e-12 {
			t.Errorf("%s: text Stage-3 bonuses must be zero-centered, sum=%v (%v)", cal, sum, td)
		}
		if !(td["rec_t1"] > td["rec_t2"]) || math.Abs(td["rec_t2"]-td["rec_t3"]) > 1e-12 {
			t.Errorf("%s: multi-passage support must still lift rec_t1 over single-passage texts: %v", cal, td)
		}
		for i, d := range pd {
			if d != 0 {
				t.Errorf("%s: photo %d received a Stage-3 bonus %v", cal, i+1, d)
			}
		}
	}
	// modality_calibration none keeps the legacy additive bonuses untouched.
	td, _ := delta("none")
	if want := 0.10 + 0.12*0.5; math.Abs(td["rec_t1"]-want) > 1e-12 {
		t.Errorf("none: legacy Stage-3 bonus for rec_t1 = %v, want %v", td["rec_t1"], want)
	}
}

// carzMixedPools builds a text pool with no real peak (best hit z about 3.1)
// next to a photo pool with a clear one (best hit z about 5.9).
func carzMixedPools() (text, photos []quivrplugin.Candidate) {
	for i, s := range []float64{0.66, 0.65, 0.64, 0.62, 0.60, 0.58, 0.56, 0.54} {
		text = append(text, fusionV2Text(fmt.Sprintf("t%d", i+1), s))
	}
	for i, s := range []float64{0.72, 0.71, 0.70, 0.60, 0.55, 0.50} {
		photos = append(photos, fusionV2Photo(fmt.Sprintf("p%d", i+1), s))
	}
	return text, photos
}

func TestCARZCalibrationIsMonotoneWithinModalityAndStopsWeakTextOutrankingStrongPhotos(t *testing.T) {
	text, photos := carzMixedPools()
	isPhoto := func(id string) bool { return id[len(id)-2] == 'p' }
	minmax, _ := fusionV2Fuse(t, map[string]any{"modality_calibration": "minmax"}, text, photos, nil)

	topIDs := func(bs []*recordBundle, n int) []string {
		var ids []string
		for _, b := range bs[:n] {
			ids = append(ids, b.RecordID)
		}
		return ids
	}
	weakTextInTop3 := false
	for _, id := range topIDs(minmax, 3) {
		weakTextInTop3 = weakTextInTop3 || !isPhoto(id)
	}
	if !weakTextInTop3 {
		t.Fatalf("precondition: minmax should let the peakless text pool into the top 3, got %v", topIDs(minmax, 3))
	}

	for _, cal := range []string{"carz_static", "carz_moor"} {
		t.Run(cal, func(t *testing.T) {
			bundles, qpp := fusionV2Fuse(t, map[string]any{"modality_calibration": cal}, text, photos, nil)
			if got := topIDs(bundles, 3); !slices.Equal(got, []string{"rec_p1", "rec_p2", "rec_p3"}) {
				t.Fatalf("expected the three strong photos on top, got %v", got)
			}
			// Zero intra-modality regression: each modality keeps its raw order,
			// strictly, and the same order min-max gives.
			for _, pool := range [][]quivrplugin.Candidate{text, photos} {
				byID := fusionV2ByRecord(bundles)
				for i := 1; i < len(pool); i++ {
					hi, lo := byID[recordKey(pool[i-1])], byID[recordKey(pool[i])]
					if !(hi.Stage1Score > lo.Stage1Score) || !(hi.FinalScore > lo.FinalScore) {
						t.Fatalf("not strictly monotone: %s (%v) vs %s (%v)", hi.RecordID, hi.Stage1Score, lo.RecordID, lo.Stage1Score)
					}
				}
			}
			// denseForQPP carries the calibrated scores, best first, one per record.
			if len(qpp) != len(text)+len(photos) {
				t.Fatalf("denseForQPP has %d entries, want %d", len(qpp), len(text)+len(photos))
			}
			for i, c := range qpp {
				if c.Score <= 0 || c.Score >= 1 || (i > 0 && c.Score > qpp[i-1].Score) {
					t.Fatalf("denseForQPP[%d] = %v is not a descending calibrated score: %+v", i, c.Score, qpp)
				}
			}
			if qpp[0].SegmentID != "seg_p1" || math.Abs(qpp[0].Score-bundles[0].Stage1Score) > 1e-12 {
				t.Fatalf("denseForQPP head %+v does not match the calibrated Stage-1 head %v", qpp[0], bundles[0].Stage1Score)
			}
		})
	}
}

func TestMOORGateDownweightsPeaklessModalityOnly(t *testing.T) {
	ratios := func(cal string, text, photos []quivrplugin.Candidate) (textRatio, photoRatio float64) {
		score := func(cal, id string) float64 {
			bs, _ := fusionV2Fuse(t, map[string]any{"modality_calibration": cal}, text, photos, nil)
			return fusionV2ByRecord(bs)[id].Stage1Score
		}
		return score(cal, "rec_t1") / score("carz_static", "rec_t1"), score(cal, "rec_p1") / score("carz_static", "rec_p1")
	}
	// Peakless text (z 3.1) beside a peaked photo pool (z 5.9): both gates
	// shrink the text channel and keep the photo one.
	text, photos := carzMixedPools()
	for _, cal := range []string{"carz_moor", "carz_moor_gap"} {
		if tr, pr := ratios(cal, text, photos); tr > 0.78 || pr < 0.95 || pr > 1 {
			t.Fatalf("%s should keep the peaked photo channel and shrink the peakless text one: text x%.3f photo x%.3f", cal, tr, pr)
		}
	}
	// Both modalities peakless and level (z 3.1 each): carz_moor shrinks both,
	// carz_moor_gap sees no gap and keeps both near full weight.
	var level []quivrplugin.Candidate
	for i, s := range []float64{0.63, 0.62, 0.61, 0.59, 0.57, 0.55} {
		level = append(level, fusionV2Photo(fmt.Sprintf("p%d", i+1), s))
	}
	if tr, pr := ratios("carz_moor", text, level); tr > 0.78 || pr > 0.78 {
		t.Fatalf("carz_moor should shrink both peakless channels: text x%.3f photo x%.3f", tr, pr)
	}
	if tr, pr := ratios("carz_moor_gap", text, level); tr < 0.97 || pr < 0.97 {
		t.Fatalf("carz_moor_gap must not gate level modalities: text x%.3f photo x%.3f", tr, pr)
	}
}

func TestCARZNullEstimateUsesStaticPriorThenQueryTail(t *testing.T) {
	cfg := fusionV2Config(t, map[string]any{"modality_calibration": "carz_static"})
	desc := func(n int, f func(i int) float64) []quivrplugin.Candidate {
		out := make([]quivrplugin.Candidate, n)
		for i := range out {
			out[i] = quivrplugin.Candidate{Score: f(i)}
		}
		return out
	}

	few := cfg.newModalityBucket("text", desc(12, func(i int) float64 { return 0.70 - 0.01*float64(i) }))
	if few.cz.Mu != 0.52 || few.cz.Sigma != 0.045 || few.cz.Gate != 1 {
		t.Fatalf("too few candidates must use the static prior, got %+v", few.cz)
	}

	// 10 head hits then a 40-candidate tail from 0.40 down to 0.01 (median 0.205,
	// IQR 0.195): the tail replaces the prior, and sigma never drops below it.
	many := cfg.newModalityBucket("text", desc(50, func(i int) float64 {
		if i < 10 {
			return 0.90 - 0.01*float64(i)
		}
		return 0.40 - 0.39*float64(i-10)/39
	}))
	if math.Abs(many.cz.Mu-0.205) > 1e-9 || math.Abs(many.cz.Sigma-0.195/1.349) > 1e-9 {
		t.Fatalf("tail estimate wrong: %+v", many.cz)
	}
	tight := cfg.newModalityBucket("image", desc(40, func(i int) float64 { return 0.60 - 0.0001*float64(i) }))
	if tight.cz.Sigma != 0.032 {
		t.Fatalf("a tight tail must be floored by the static sigma, got %+v", tight.cz)
	}
}

func TestCARZLeavesSingleModalityRankingUnchanged(t *testing.T) {
	var text, lexical, photos []quivrplugin.Candidate
	for i := 0; i < 12; i++ {
		text = append(text, fusionV2Text(fmt.Sprintf("t%02d", i), 0.80-0.02*float64(i)))
		photos = append(photos, fusionV2Photo(fmt.Sprintf("p%02d", i), 0.70-0.015*float64(i)))
	}
	for _, i := range []int{3, 0, 7, 1, 9} {
		c := text[i]
		c.Score = 30 - 2*float64(i)
		lexical = append(lexical, c)
	}
	sort.SliceStable(lexical, func(i, j int) bool { return lexical[i].Score > lexical[j].Score })

	for name, run := range map[string]func(cal string) []*recordBundle{
		"pure_text": func(cal string) []*recordBundle {
			bs, _ := fusionV2Fuse(t, map[string]any{"modality_calibration": cal}, text, nil, lexical)
			return bs
		},
		"pure_photo": func(cal string) []*recordBundle {
			bs, _ := fusionV2Fuse(t, map[string]any{"modality_calibration": cal}, nil, photos, nil)
			return bs
		},
	} {
		t.Run(name, func(t *testing.T) {
			want := run("minmax")
			for _, cal := range []string{"none", "carz_static", "carz_moor", "carz_moor_gap"} {
				got := run(cal)
				if len(got) != len(want) {
					t.Fatalf("%s: %d bundles, want %d", cal, len(got), len(want))
				}
				for i := range want {
					if got[i].RecordID != want[i].RecordID || got[i].FinalScore != want[i].FinalScore {
						t.Fatalf("%s: rank %d is %s/%v, want %s/%v", cal, i+1, got[i].RecordID, got[i].FinalScore, want[i].RecordID, want[i].FinalScore)
					}
				}
			}
		})
	}
}

package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func textBundles(n int) []*recordBundle {
	out := make([]*recordBundle, n)
	for i := range out {
		id := fmt.Sprintf("T%03d", i)
		out[i] = &recordBundle{
			RecordID:   "rec_" + id,
			Title:      id,
			BestSeg:    quivrplugin.Candidate{SegmentID: id, RecordID: "rec_" + id, PartKey: "body", Modality: "text", Text: "Dispatch " + id + " about harbour cranes."},
			HasBestSeg: true,
			Modality:   "text",
			FinalScore: 1 - 0.01*float64(i),
		}
	}
	return out
}

// BUG-2: with adaptive_cascade on, the full tier must never rerank fewer
// documents than the fast tier, whatever the progressive depth policy wants.
func TestAdaptiveCascadeFullTierNeverShallowerThanFast(t *testing.T) {
	for _, policy := range []string{"joint_15_20", "map_fast", "probe_cv", "fixed"} {
		for _, cascade := range []bool{false, true} {
			f := newTEI(t, func(_ string, idx int) float64 { return float64(-idx) })
			raw := fmt.Sprintf(`{"rerank_endpoint":%q,"rerank_depth_policy":%q,"adaptive_cascade":%v,"cascade_medium_top_k":20,"rerank_parallel_requests":1,"rerank_band_start":0,"rerank_band_end":0}`, f.srv.URL, policy, cascade)
			cfg, err := readConfig(json.RawMessage(raw))
			if err != nil {
				t.Fatal(err)
			}
			req := &quivrplugin.SearchRequest{Profile: "deep", Limit: 10}
			req.Query.Text = "harbour cranes"
			req.Scope.Modalities = []string{"text"}
			r := retriever{client: newRerankHTTPClient()}
			_, fast, err := r.applyDeepRerank(context.Background(), req, cfg, time.Now(), textBundles(60), cascadeTierFast)
			if err != nil {
				t.Fatal(err)
			}
			_, full, err := r.applyDeepRerank(context.Background(), req, cfg, time.Now(), textBundles(60), cascadeTierFull)
			if err != nil {
				t.Fatal(err)
			}
			if fast.HeadDocs != 20 {
				t.Fatalf("%s: fast tier reranked %d docs, want 20", policy, fast.HeadDocs)
			}
			if cascade && full.HeadDocs < fast.HeadDocs {
				t.Fatalf("%s: depth inversion, full reranked %d < fast %d", policy, full.HeadDocs, fast.HeadDocs)
			}
		}
	}
}

// BUG-3: captionless photos never fall through to the text surrogate, and
// Source / PublishedAt / filenames are not caption evidence.
func TestCaptionlessPhotoNeverUsesDeepBodySurrogate(t *testing.T) {
	photo := &recordBundle{
		RecordID:   "rec_p",
		Title:      "IMG_0042.JPG",
		BestSeg:    quivrplugin.Candidate{SegmentID: "p", RecordID: "rec_p", Modality: "image", Text: "dsc-1234.jpeg"},
		HasBestSeg: true,
		Modality:   "image",
		CommonMetadata: &quivrplugin.CommonMetadata{
			Source:      "Wire photo service with a deliberately long source attribution string",
			PublishedAt: "2026-03-14T18:30:00Z",
		},
	}
	if !isPureVisualBundle(photo) {
		t.Fatal("Source, PublishedAt and filenames must not count as caption evidence")
	}
	if n := photoCaptionRunes(photo); n != 0 {
		t.Fatalf("filename caption must count as captionless, got %d runes", n)
	}
	bare := *photo
	bare.CommonMetadata = nil
	for name, doc := range map[string]string{
		"surrogate": buildSurrogate(&bare, 2000),
		"lead":      buildLeadView(&bare, 900),
		"rerank":    buildRerankDoc(&bare, 2000, 800, false),
		"band":      buildRerankDoc(&bare, 900, 800, true),
	} {
		if strings.Contains(doc, "DEEP BODY") || doc != photoNoCaptionMarker {
			t.Fatalf("%s: captionless photo got %q, want %q", name, doc, photoNoCaptionMarker)
		}
	}
	// A real caption still makes the photo text-rerankable.
	captioned := *photo
	captioned.BestSeg.Text = "Dock workers unload containers from a cargo ship at the harbour at dawn."
	if isPureVisualBundle(&captioned) {
		t.Fatal("captioned photo must not be pinned as pure-visual")
	}
}

func TestVisualAwareBlendReducesToGatedZBlend(t *testing.T) {
	logits := []float64{3, -1, 0.5, -4, 2}
	base := []float64{0.9, 0.8, 0.7, 0.6, 0.5}
	info := []blendInfo{{}, {IsPhoto: true}, {}, {IsPhoto: true, CaptionRunes: 10}, {}}
	want, _ := gatedZBlend(logits, base, 0.9, -2.2, 2.2)
	got, prot := visualAwareBlend(logits, base, info, blendParams{W: 0.9, Lo: -2.2, Hi: 2.2})
	for i := range want {
		if math.Abs(want[i]-got[i]) > 1e-12 || prot[i] {
			t.Fatalf("defaults must match gatedZBlend: i=%d want %v got %v", i, want[i], got[i])
		}
	}
}

func TestVisualAwareBlendCaptionGatingAndOneSidedProtection(t *testing.T) {
	logits := []float64{4, -3, -3, 3}
	base := []float64{0.2, 0.95, 0.95, 0.1}
	zb := zScores(base)
	// Captionless photo (index 1): w=0, keeps its Stage-1 z-score exactly.
	info := []blendInfo{{}, {IsPhoto: true}, {IsPhoto: true, CaptionRunes: 400}, {IsPhoto: true, CaptionRunes: 400}}
	got, _ := visualAwareBlend(logits, base, info, blendParams{W: 0.9, PhotoW: 0.6, RichRunes: 160})
	if math.Abs(got[1]-zb[1]) > 1e-12 {
		t.Fatalf("captionless photo must keep its Stage-1 z-score, got %v want %v", got[1], zb[1])
	}
	// Protection damps only the negative text verdict of a strong-visual photo.
	p := blendParams{W: 0.9, PhotoW: 0.6, RichRunes: 160, ProtectTau: 0.5, Protect: 1}
	prot, flags := visualAwareBlend(logits, base, info, p)
	if !flags[2] || flags[3] || flags[0] {
		t.Fatalf("unexpected protection flags %v", flags)
	}
	if !(prot[2] > got[2]) {
		t.Fatalf("protected photo must score higher: %v <= %v", prot[2], got[2])
	}
	if prot[3] != got[3] {
		t.Fatal("photos below tau_v must be untouched")
	}
	// Positive text confirmation of a strong-visual photo is never reduced.
	pos, flags := visualAwareBlend([]float64{-2, 4, -1, 0}, base, info, p)
	ref, _ := visualAwareBlend([]float64{-2, 4, -1, 0}, base, info, blendParams{W: 0.9, PhotoW: 0.6, RichRunes: 160})
	if flags[1] || pos[1] != ref[1] {
		t.Fatal("positive reranker evidence must not be altered by protection")
	}
}

func photoWithCaption(id, caption string) *recordBundle {
	return &recordBundle{
		RecordID:   "rec_" + id,
		BestSeg:    quivrplugin.Candidate{SegmentID: id, RecordID: "rec_" + id, Modality: "image", Text: caption},
		HasBestSeg: true,
		Modality:   "image",
	}
}

func TestEntityGatePenalizesGenericOnlyMatches(t *testing.T) {
	head := []*recordBundle{
		photoWithCaption("a", "The president of the regional council opens a bridge."),
		photoWithCaption("b", "Former US president Barack Obama speaks at a rally."),
		photoWithCaption("c", "The French president meets farmers."),
		photoWithCaption("d", ""),
	}
	pen := entityGatePenalties("Obama president", head, 0.5)
	if pen == nil || pen[0] != 0.5 || pen[1] != 0 || pen[2] != 0.5 || pen[3] != 0 {
		t.Fatalf("unexpected penalties %v", pen)
	}
	if entityGatePenalties("Obama president", head, 0) != nil {
		t.Fatal("gate must be off at strength 0")
	}
	if entityGatePenalties("obama", head, 0.5) != nil {
		t.Fatal("single-aspect queries are never gated")
	}
	// French elision: d'Obama binds the entity "obama".
	if pen := entityGatePenalties("le président d'Obama", head, 0.5); pen == nil || pen[1] != 0 || pen[0] != 0.5 {
		t.Fatalf("elided entity must gate on obama, got %v", pen)
	}
	// Entity present in every document: no discrimination, no penalty.
	all := []*recordBundle{photoWithCaption("x", "Obama president"), photoWithCaption("y", "Obama visits")}
	if entityGatePenalties("Obama president", all, 0.5) != nil {
		t.Fatal("non-discriminating entity must not gate")
	}
}

func scored(id string, s float64) *recordBundle {
	return &recordBundle{RecordID: id, BestSeg: quivrplugin.Candidate{SegmentID: id}, HasBestSeg: true, RerankScore: s, HasRerankScore: true}
}

func TestRelevanceCutoff(t *testing.T) {
	floor := -4.0
	cfg, err := readConfig(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	tailDoc := &recordBundle{RecordID: "tail", BestSeg: quivrplugin.Candidate{SegmentID: "tail"}, HasBestSeg: true}
	sparse := []*recordBundle{scored("a", 5), scored("b", -1), scored("c", -6), scored("d", -7), scored("e", -2), tailDoc}
	if got := applyRelevanceCutoff(sparse, cfg); len(got) != len(sparse) {
		t.Fatal("cutoff must be off by default")
	}
	cfg.RelevanceFloor = &floor
	cfg.RelevanceCutoffMinKeep = 1
	ids := func(bs []*recordBundle) string {
		var s []string
		for _, b := range bs {
			s = append(s, b.RecordID)
		}
		return strings.Join(s, ",")
	}
	if got := ids(applyRelevanceCutoff(sparse, cfg)); got != "a,b,e" {
		t.Fatalf("sparse query cutoff = %s", got)
	}
	// Visually protected photos survive the floor.
	sparse[2].VisualProtected = true
	if got := ids(applyRelevanceCutoff(sparse, cfg)); got != "a,b,c,e" {
		t.Fatalf("protected cutoff = %s", got)
	}
	sparse[2].VisualProtected = false
	// Unconfident top-1: no cutoff (zero-match queries are left to the caller).
	weak := []*recordBundle{scored("a", 1), scored("b", -9)}
	if got := applyRelevanceCutoff(weak, cfg); len(got) != 2 {
		t.Fatal("cutoff must require a confident top-1")
	}
	// Broad query: everything clears the floor, nothing is dropped, tail kept.
	broad := []*recordBundle{scored("a", 6), scored("b", 4), scored("c", 1), tailDoc}
	if got := applyRelevanceCutoff(broad, cfg); len(got) != 4 {
		t.Fatal("broad queries must be untouched")
	}
	// min_keep is honoured and the result is never empty.
	cfg.RelevanceCutoffMinKeep = 3
	if got := ids(applyRelevanceCutoff(sparse, cfg)); got != "a,b,c,e" {
		t.Fatalf("min_keep cutoff = %s", got)
	}
}

func TestVisualRerankConfigValidation(t *testing.T) {
	for _, raw := range []string{
		`{"rerank_photo_weight":1.5}`, `{"rerank_photo_rich_runes":-1}`, `{"rerank_visual_protect":2}`,
		`{"rerank_visual_protect_tau":-1}`, `{"entity_gate_strength":9}`, `{"relevance_floor":99}`, `{"relevance_cutoff_min_keep":-1}`, `{"relevance_cutoff_min_keep":401}`,
	} {
		if _, err := readConfig(json.RawMessage(raw)); err == nil {
			t.Fatalf("expected invalid_configuration for %s", raw)
		}
	}
	if _, err := readConfig(json.RawMessage(`{"rerank_photo_weight":0.6,"rerank_photo_rich_runes":160,"rerank_visual_protect_tau":1.5,"rerank_visual_protect":0.5,"entity_gate_strength":0.5,"relevance_floor":-4}`)); err != nil {
		t.Fatal(err)
	}
}

func TestVisualAwareBlendVisualOnlyProtectSource(t *testing.T) {
	// Photo 2 has a generic caption (low fused Stage-1 zb, negative text logit)
	// but the highest pure-visual cosine (0.95 vs 0.50/0.51). Under "fused" it
	// is NOT protected; under "visual_only" it IS protected.
	logits := []float64{4.0, 3.0, -3.5, 2.0}
	base := []float64{0.95, 0.90, 0.20, 0.85} // photo 2 has low fused Stage-1 score
	info := []blendInfo{
		{IsPhoto: true, CaptionRunes: 200, VisualScore: 0.50, HasVisualScore: true},
		{IsPhoto: true, CaptionRunes: 200, VisualScore: 0.51, HasVisualScore: true},
		{IsPhoto: true, CaptionRunes: 200, VisualScore: 0.95, HasVisualScore: true},
		{IsPhoto: true, CaptionRunes: 200}, // BM25-only caption hit, no pure-visual score
	}
	fusedScores, fusedFlags := visualAwareBlend(logits, base, info, blendParams{
		W: 0.9, PhotoW: 0.6, RichRunes: 160, ProtectTau: 1.0, Protect: 0.8, ProtectSource: visualProtectFused,
	})
	if fusedFlags[2] {
		t.Fatalf("fused source must not protect low-zb photo 2, got flags=%v", fusedFlags)
	}
	visScores, visFlags := visualAwareBlend(logits, base, info, blendParams{
		W: 0.9, PhotoW: 0.6, RichRunes: 160, ProtectTau: 1.0, Protect: 0.8, ProtectSource: visualProtectVisualOnly,
	})
	if !visFlags[2] || visFlags[0] || visFlags[1] || visFlags[3] {
		t.Fatalf("visual_only source expected only photo 2 protected, got flags=%v", visFlags)
	}
	if !(visScores[2] > fusedScores[2]) {
		t.Fatalf("visual_only protection should lift photo 2: %v <= %v", visScores[2], fusedScores[2])
	}
}

func TestTailDropGapAndVLMRescueFloorCutoffAndAbstention(t *testing.T) {
	cfg, err := readConfig(json.RawMessage(`{"tail_drop_gap":5.8,"rerank_multimodal_rescue_floor":0.45,"relevance_cutoff_min_keep":1}`))
	if err != nil {
		t.Fatal(err)
	}
	ids := func(bs []*recordBundle) string {
		s := make([]string, len(bs))
		for i, b := range bs {
			s[i] = b.RecordID
		}
		return strings.Join(s, ",")
	}
	a := scored("a", 6.0)
	b := scored("b", 1.0)  // gap 5.0 <= 5.8 -> kept
	c := scored("c", -1.0) // gap 7.0 > 5.8 -> dropped unless rescued/protected
	d := scored("d", -2.0) // gap 8.0 > 5.8 -> rescued by raw VLM >= 0.45
	e := scored("e", -3.0) // gap 9.0 > 5.8 -> raw VLM 0.20 < 0.45 -> dropped
	tailDoc := &recordBundle{RecordID: "tail", BestSeg: quivrplugin.Candidate{SegmentID: "tail"}, HasBestSeg: true}
	pool := []*recordBundle{a, b, c, d, e, tailDoc}
	rawVLM := map[*recordBundle]float64{d: 0.60, e: 0.20}

	if got := ids(applyRelevanceCutoffWithVLM(pool, cfg, rawVLM)); got != "a,b,d" {
		t.Fatalf("tail_drop_gap + rescue_floor = %s, want a,b,d", got)
	}
	// Visual protection also shields c from tail_drop_gap.
	c.VisualProtected = true
	if got := ids(applyRelevanceCutoffWithVLM(pool, cfg, rawVLM)); got != "a,b,c,d" {
		t.Fatalf("visually protected photo must survive tail_drop_gap, got %s", got)
	}
	c.VisualProtected = false

	// Abstention gate with rerank_multimodal_rescue_floor:
	absFloor := -3.0
	cfg.AbstentionLogitFloor = &absFloor

	// 1) Junk query: bridged photo RerankScore (-2.0) >= abstention_logit_floor (-3.0),
	//    but maxRawVLM (-0.5) < rescue_floor (0.45) -> MUST abstain!
	junkPhoto := scored("jp", -2.0)
	junkPhoto.Modality = "image"
	junkPhoto.MultimodalScored = true
	junkText := scored("jt", -4.0)
	if !shouldAbstainWithVLM([]*recordBundle{junkPhoto, junkText}, cfg, map[*recordBundle]float64{junkPhoto: -0.5}) {
		t.Fatal("expected abstention when text < floor and maxRawVLM < rescue_floor")
	}

	// 2) Genuine visual match: bridged RerankScore (-4.0) < floor (-3.0),
	//    but raw VLM margin (0.80) >= rescue_floor (0.45) -> rescued, NO abstention!
	goodPhoto := scored("gp", -4.0)
	goodPhoto.Modality = "image"
	goodPhoto.MultimodalScored = true
	if shouldAbstainWithVLM([]*recordBundle{goodPhoto, junkText}, cfg, map[*recordBundle]float64{goodPhoto: 0.80}) {
		t.Fatal("raw VLM >= rescue_floor must veto abstention")
	}

	// 3) Genuine text match in mixed pool: text passes floor (4.0 >= -3.0) while
	//    photo raw VLM is junk (-1.5 < 0.45) -> NO abstention!
	goodText := scored("gt", 4.0)
	if shouldAbstainWithVLM([]*recordBundle{goodText, junkPhoto}, cfg, map[*recordBundle]float64{junkPhoto: -1.5}) {
		t.Fatal("passing text article must veto abstention even when photos fail rescue_floor")
	}
}

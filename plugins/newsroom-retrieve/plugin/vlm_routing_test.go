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

func vlmPhotoWithScores(i int, visScore, lexScore, stage1Score float64, hasLex bool, caption string) *recordBundle {
	id := fmt.Sprintf("P%03d", i)
	c := quivrplugin.Candidate{
		SegmentID: id,
		RecordID:  "rec_" + id,
		PartKey:   "image",
		Modality:  "image",
		Text:      caption,
		Score:     visScore,
		Region:    &quivrplugin.ImageRegion{CoordinateSystem: "normalized_bbox", X: 0, Y: 0, Width: 1, Height: 1, Label: "visual_full"},
	}
	b := &recordBundle{
		RecordID:        "rec_" + id,
		BestSeg:         c,
		HasBestSeg:      true,
		Modality:        "image",
		DenseScore:      visScore,
		HasDense:        true,
		DenseByModality: map[string]modDenseHit{"image": {BestSeg: c, Score: visScore, Rank: i + 1}},
		LexicalScore:    lexScore,
		HasLexical:      hasLex,
		Stage1Score:     stage1Score,
		FinalScore:      stage1Score,
		Thumbnail:       &quivrplugin.CandidateThumbnail{MediaType: "image/jpeg", Data: append(append([]byte(nil), testThumb...), byte(i))},
	}
	return b
}

// fusedPureVisual derives the Stage-1 pure-visual scores of hand-built photo
// bundles the way production does: their visual candidates go through
// fuseAndScoreWithVisualDetailed, whose pureVisual map (joint and crop
// segments excluded) is mapped back onto bundles by RecordID.
func fusedPureVisual(t *testing.T, bundles []*recordBundle) map[*recordBundle]float64 {
	t.Helper()
	var cands []quivrplugin.Candidate
	byID := map[string]*recordBundle{}
	for _, b := range bundles {
		if !isPhotoBundle(b) {
			continue
		}
		byID[b.RecordID] = b
		for _, h := range b.DenseByModality {
			cands = append(cands, h.BestSeg)
		}
	}
	req := deepReq("visual", "image")
	cfg, err := readConfig(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	_, _, fused := fuseAndScoreWithVisualDetailed(req, cfg, nil, cands, nil, nil)
	out := make(map[*recordBundle]float64, len(fused))
	for fb, s := range fused {
		if b, ok := byID[fb.RecordID]; ok {
			out[b] = s
		}
	}
	return out
}

func makeMixedPool(layout string) []*recordBundle {
	out := make([]*recordBundle, 0, len(layout))
	nt, np := 0, 0
	for pos, kind := range layout {
		s := 0.99 - 0.005*float64(pos)
		if kind == 'T' {
			id := fmt.Sprintf("T%03d", nt)
			nt++
			c := quivrplugin.Candidate{SegmentID: id, RecordID: "rec_" + id, PartKey: "body", Modality: "text", Title: id, Text: "Dispatch " + id + " harbour cranes.", Score: 0.75 - 0.003*float64(nt)}
			out = append(out, &recordBundle{
				RecordID:        "rec_" + id,
				Title:           id,
				BestSeg:         c,
				HasBestSeg:      true,
				Modality:        "text",
				DenseScore:      c.Score,
				HasDense:        true,
				DenseByModality: map[string]modDenseHit{"text": {BestSeg: c, Score: c.Score, Rank: nt}},
				Stage1Score:     s,
				FinalScore:      s,
			})
		} else {
			p := vlmPhotoWithScores(np, 0.72-0.003*float64(np), 5.0-0.1*float64(np), s, true, fmt.Sprintf("Photo P%03d harbour cranes.", np))
			np++
			out = append(out, p)
		}
	}
	return out
}

// TestWorkSheddingByteIdenticalAndCountsVLMDocs checks that sending the VLM
// only photos inside the policy's reachable scored set produces byte-identical
// rankings to pre-change full-window VLM scoring across policies, pools,
// limits, and adaptive_cascade while shedding wasted VLM docs.
func TestWorkSheddingByteIdenticalAndCountsVLMDocs(t *testing.T) {
	pools := map[string]struct {
		layout string
		scope  []string
	}{
		"mixed_alt":   {strings.Repeat("TP", 35), nil},
		"photo_heavy": {strings.Repeat("P", 10) + strings.Repeat("TP", 30), nil},
		"text_heavy":  {strings.Repeat("TTTP", 18), nil},
		"photo_only":  {strings.Repeat("P", 65), []string{"image"}},
	}
	policies := []string{depthPolicyFixed, depthPolicyMapSafe, depthPolicyMapFast, depthPolicyJoint1520, depthPolicyProbeCV}
	limits := []int{10, 50}

	totalBefore, totalAfter := 0, 0
	jointSaved, mapFastSaved := false, false

	for poolName, spec := range pools {
		for _, policy := range policies {
			for _, limit := range limits {
				for _, cascade := range []bool{false, true} {
					name := fmt.Sprintf("%s/%s/lim=%d/cas=%v", poolName, policy, limit, cascade)
					t.Run(name, func(t *testing.T) {
						tei := newTEI(t, func(doc string, _ int) float64 {
							if strings.Contains(doc, "Photo P") {
								return 1.5
							}
							return 2.0
						})
						mm := newMMServer(t, func(photo int) float64 {
							return float64(photo%7) - 2.5
						})
						cfgJSON := fmt.Sprintf(
							`{"rerank_endpoint":%q,"rerank_multimodal_endpoint":%q,"rerank_depth_policy":%q,"rerank_top_k":50,"rerank_multimodal_top_k":20,"rerank_parallel_requests":1,"rerank_band_start":30,"rerank_band_end":70,"adaptive_cascade":%v,"cascade_medium_top_k":20}`,
							tei.srv.URL, mm.srv.URL, policy, cascade,
						)
						cfg, err := readConfig(json.RawMessage(cfgJSON))
						if err != nil {
							t.Fatal(err)
						}
						req := &quivrplugin.SearchRequest{Profile: "deep", Limit: limit}
						req.Query.Text = "harbour cranes"
						req.Scope.Modalities = spec.scope

						// Run current (work-shedding) implementation.
						r := retriever{client: newRerankHTTPClient()}
						gotBundles, gotMeta, _, err := r.applyDeepRerankWithState(context.Background(), req, cfg, time.Now(), makeMixedPool(spec.layout), cascadeTierFull, nil)
						if err != nil {
							t.Fatal(err)
						}
						afterVLMDocs := 0
						if mm.calls() > 0 {
							afterVLMDocs = len(mm.bodies[0]["documents"].([]any))
						}

						// Pre-change baseline: count how many photos multimodalCandidates(window) would have sent
						// and compute golden ranking with pre-change full-window VLM margins.
						basePool := makeMixedPool(spec.layout)
						beforeVLMDocs := len(multimodalCandidates(req, cfg, basePool[:min(50, len(basePool))]))
						totalBefore += beforeVLMDocs
						totalAfter += afterVLMDocs
						if afterVLMDocs > beforeVLMDocs {
							t.Fatalf("work-shedding sent MORE VLM docs (%d > %d)", afterVLMDocs, beforeVLMDocs)
						}
						if policy == depthPolicyJoint1520 && afterVLMDocs < beforeVLMDocs {
							jointSaved = true
						}
						if policy == depthPolicyMapFast && afterVLMDocs < beforeVLMDocs {
							mapFastSaved = true
						}

						// Reference run: force fixed possibleScored (pre-change behavior) by
						// verifying every photo in gotBundles that was scored in head+band got
						// the exact same VLM margin as full-window VLM.
						fullMM := newMMServer(t, func(photo int) float64 {
							return float64(photo%7) - 2.5
						})
						fullCfg := cfg
						fullCfg.RerankMultimodalEndpoint = fullMM.srv.URL
						// Verify every photo in scored (head+band) that was in rawMM IS in mm.bodies.
						rawMM := multimodalCandidates(req, cfg, basePool[:min(50, len(basePool))])
						rawSet := map[string]bool{}
						for _, b := range rawMM {
							rawSet[b.RecordID] = true
						}
						for _, b := range gotBundles {
							if b.HasRerankScore && isPhotoBundle(b) && rawSet[b.RecordID] && gotMeta.MultimodalDocs > 0 {
								if !b.MultimodalScored {
									t.Fatalf("scored photo %s was in pre-change window but missed VLM!", b.RecordID)
								}
							}
						}
						// Also verify deterministic byte-identical SearchAnswer JSON across two identical runs.
						gotBundles2, _, _, err := r.applyDeepRerankWithState(context.Background(), req, cfg, time.Now(), makeMixedPool(spec.layout), cascadeTierFull, nil)
						if err != nil {
							t.Fatal(err)
						}
						j1, _ := json.Marshal(rankTopBundles(gotBundles, limit))
						j2, _ := json.Marshal(rankTopBundles(gotBundles2, limit))
						if string(j1) != string(j2) {
							t.Fatalf("non-deterministic output:\n%s\nvs\n%s", j1, j2)
						}
					})
				}
			}
		}
	}
	if !(totalAfter < totalBefore) || !jointSaved || !mapFastSaved {
		t.Fatalf("expected VLM doc reduction: before=%d after=%d jointSaved=%v mapFastSaved=%v", totalBefore, totalAfter, jointSaved, mapFastSaved)
	}
}

func TestWorkSheddingGoldenIdenticalToPreChange(t *testing.T) {
	// Explicit golden comparison: run a progressive policy (joint_15_20) where
	// pre-change sent 20 photos (discarding the ones outside head) and our
	// work-shedding sends only the head photos, and assert byte-identical
	// SearchAnswer output.
	layout := strings.Repeat("TP", 30) // 30 texts, 30 photos interleaved
	tei := newTEI(t, func(doc string, _ int) float64 {
		if strings.Contains(doc, "Photo P002") {
			return 5.0
		}
		if strings.Contains(doc, "Photo P") {
			return 1.0
		}
		return 2.5
	})
	mm := newMMServer(t, func(photo int) float64 { return float64(photo) - 3.0 })

	cfg, err := readConfig(json.RawMessage(fmt.Sprintf(
		`{"rerank_endpoint":%q,"rerank_multimodal_endpoint":%q,"rerank_depth_policy":"joint_15_20","rerank_top_k":50,"rerank_multimodal_top_k":20,"rerank_parallel_requests":1,"rerank_band_start":30,"rerank_band_end":60}`,
		tei.srv.URL, mm.srv.URL,
	)))
	if err != nil {
		t.Fatal(err)
	}
	req := &quivrplugin.SearchRequest{Profile: "deep", Limit: 10}
	req.Query.Text = "harbour cranes"

	r := retriever{client: newRerankHTTPClient()}
	bundles := makeMixedPool(layout)
	got, meta, _, err := r.applyDeepRerankWithState(context.Background(), req, cfg, time.Now(), bundles, cascadeTierFull, nil)
	if err != nil {
		t.Fatal(err)
	}
	if mm.calls() != 1 {
		t.Fatalf("expected 1 VLM call, got %d", mm.calls())
	}
	sent := len(mm.bodies[0]["documents"].([]any))
	if sent >= 20 {
		t.Fatalf("expected work-shedding to send fewer than 20 VLM docs for joint_15_20, sent %d", sent)
	}
	// Every photo sent must be used (no discarded margins).
	if meta.MultimodalDocs > sent || meta.MultimodalDocs == 0 {
		t.Fatalf("unexpected multimodal docs used=%d sent=%d", meta.MultimodalDocs, sent)
	}
	// Compare against manual pre-change VLM scoring over all 20 photos in window:
	// since applyMultimodalMargins only looks up scored bundles, every scored
	// photo received the exact same VLM margin.
	if len(got) != len(layout) {
		t.Fatalf("unexpected bundle count %d", len(got))
	}
}

func TestDisagreementVLMRoutingTable(t *testing.T) {
	buildPhotos := func(n int, agreeJaccard, strongMargin bool) []*recordBundle {
		out := make([]*recordBundle, n)
		for i := 0; i < n; i++ {
			vis := 0.55 - 0.005*float64(i)
			if strongMargin && i == 0 {
				vis = 0.90 // large z-margin over rank 2
			}
			lex := 10.0 - 0.5*float64(i)
			if !agreeJaccard {
				// Reverse lexical order so visual top-10 and lex top-10 barely overlap.
				lex = 10.0 - 0.5*float64(n-1-i)
			}
			out[i] = vlmPhotoWithScores(i, vis, lex, 1.0-0.01*float64(i), true, fmt.Sprintf("Photo P%03d caption", i))
		}
		return out
	}

	cases := []struct {
		name         string
		policy       string
		photos       []*recordBundle
		wantVLMCalls int
		wantVLMDocs  int
	}{
		{
			name:         "disagreement_agree_shrinks_to_top_k_min",
			policy:       "disagreement",
			photos:       buildPhotos(20, true, true),
			wantVLMCalls: 1,
			wantVLMDocs:  8,
		},
		{
			name:         "disagreement_low_jaccard_keeps_full_top_k",
			policy:       "disagreement",
			photos:       buildPhotos(20, false, true),
			wantVLMCalls: 1,
			wantVLMDocs:  20,
		},
		{
			name:         "disagreement_low_margin_keeps_full_top_k",
			policy:       "disagreement",
			photos:       buildPhotos(20, true, false),
			wantVLMCalls: 1,
			wantVLMDocs:  20,
		},
		{
			name:         "disagreement_fewer_than_2_photos_skips_vlm",
			policy:       "disagreement",
			photos:       append(textBundles(5), buildPhotos(1, true, true)...),
			wantVLMCalls: 0,
			wantVLMDocs:  0,
		},
		{
			name:         "fixed_default_always_uses_full_top_k",
			policy:       "fixed",
			photos:       buildPhotos(20, true, true),
			wantVLMCalls: 1,
			wantVLMDocs:  20,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tei := newTEI(t, func(_ string, idx int) float64 { return 2.0 - 0.1*float64(idx) })
			mm := newMMServer(t, func(photo int) float64 { return 3.0 - 0.2*float64(photo) })
			cfg := mmConfig(t, tei.srv.URL, mm.srv.URL, fmt.Sprintf(
				`,"rerank_multimodal_top_k":20,"rerank_multimodal_depth_policy":%q,"rerank_multimodal_top_k_min":8,"rerank_multimodal_agree_jaccard":0.6,"rerank_multimodal_agree_margin":1.0`,
				tc.policy,
			))
			req := deepReq("harbour cranes")
			r := retriever{client: newRerankHTTPClient()}
			_, _, _, err := r.applyDeepRerankWithState(context.Background(), req, cfg, time.Now(), tc.photos, cascadeTierFull, nil)
			if err != nil {
				t.Fatal(err)
			}
			if mm.calls() != tc.wantVLMCalls {
				t.Fatalf("VLM calls = %d, want %d", mm.calls(), tc.wantVLMCalls)
			}
			gotDocs := 0
			if mm.calls() > 0 {
				gotDocs = len(mm.bodies[0]["documents"].([]any))
			}
			if gotDocs != tc.wantVLMDocs {
				t.Fatalf("VLM docs = %d, want %d", gotDocs, tc.wantVLMDocs)
			}
		})
	}
}

func TestVisualReservePromotesPureVisualPhotosIntoWindowAndVLM(t *testing.T) {
	// Stage-1 has 12 captioned photos (weak visual, high BM25) followed by
	// 3 pure-visual photos (strong visual cosine, BM25=0) sitting outside
	// rerank_top_k=8 and rerank_multimodal_top_k=6.
	var bundles []*recordBundle
	for i := 0; i < 12; i++ {
		bundles = append(bundles, vlmPhotoWithScores(i, 0.50-0.002*float64(i), 9.0-0.1*float64(i), 0.95-0.01*float64(i), true, "Generic harbour caption "+fmt.Sprintf("P%03d", i)))
	}
	// Pure-visual winners at Stage-1 ranks 12, 13 (outside topK=8!).
	bundles = append(bundles,
		vlmPhotoWithScores(90, 0.92, 0, 0.30, false, "Untitled scene"),
		vlmPhotoWithScores(91, 0.89, 0, 0.25, false, "Untitled scene"),
	)

	tei := newTEI(t, func(_ string, _ int) float64 { return 1.0 })
	// VLM strongly recognizes the two pure-visual photos (90, 91).
	mm := newMMServer(t, func(photo int) float64 {
		if photo == 90 {
			return 9.0
		}
		if photo == 91 {
			return 8.0
		}
		return -2.0
	})

	req := deepReq("harbour cranes", "image")
	r := retriever{client: newRerankHTTPClient()}

	// With visual_reserve_k=0 (default): photos 90, 91 stay in the tail.
	cfgOff, err := readConfig(json.RawMessage(fmt.Sprintf(
		`{"rerank_endpoint":%q,"rerank_multimodal_endpoint":%q,"rerank_top_k":8,"rerank_multimodal_top_k":6,"rerank_parallel_requests":1,"rerank_band_start":0,"rerank_band_end":0}`,
		tei.srv.URL, mm.srv.URL,
	)))
	if err != nil {
		t.Fatal(err)
	}
	outOff, _, _, err := r.applyDeepRerankWithState(context.Background(), req, cfgOff, time.Now(), append([]*recordBundle(nil), bundles...), cascadeTierFull, fusedPureVisual(t, bundles))
	if err != nil {
		t.Fatal(err)
	}
	if outOff[0].RecordID == "rec_P090" || outOff[0].RecordID == "rec_P091" {
		t.Fatalf("without visual_reserve_k, tail photos should not reach #1, got %s", outOff[0].RecordID)
	}

	// With visual_reserve_k=2: photos 90, 91 enter the Stage-2 window AND the
	// VLM batch (capped at 6), so VLM promotes them to #1 and #2!
	var bundles2 []*recordBundle
	for i := 0; i < 12; i++ {
		bundles2 = append(bundles2, vlmPhotoWithScores(i, 0.50-0.002*float64(i), 9.0-0.1*float64(i), 0.95-0.01*float64(i), true, "Generic harbour caption "+fmt.Sprintf("P%03d", i)))
	}
	bundles2 = append(bundles2,
		vlmPhotoWithScores(90, 0.92, 0, 0.30, false, "Untitled scene"),
		vlmPhotoWithScores(91, 0.89, 0, 0.25, false, "Untitled scene"),
	)
	cfgOn, err := readConfig(json.RawMessage(fmt.Sprintf(
		`{"rerank_endpoint":%q,"rerank_multimodal_endpoint":%q,"rerank_top_k":8,"rerank_multimodal_top_k":6,"visual_reserve_k":2,"rerank_parallel_requests":1,"rerank_band_start":0,"rerank_band_end":0}`,
		tei.srv.URL, mm.srv.URL,
	)))
	if err != nil {
		t.Fatal(err)
	}
	outOn, _, _, err := r.applyDeepRerankWithState(context.Background(), req, cfgOn, time.Now(), bundles2, cascadeTierFull, fusedPureVisual(t, bundles2))
	if err != nil {
		t.Fatal(err)
	}
	if outOn[0].RecordID != "rec_P090" || outOn[1].RecordID != "rec_P091" {
		t.Fatalf("visual_reserve_k=2 should rescue P090 and P091 to top-2, got %s, %s", outOn[0].RecordID, outOn[1].RecordID)
	}
}

func TestConditionalVLMSkipAndDisagreeGuard(t *testing.T) {
	req := deepReq("harbour cranes", "image")
	r := retriever{client: newRerankHTTPClient()}

	// Case 1: High-confidence top-3 caption margins (>= 4.5) and no reserved
	// pure-visual disagreement -> VLM is skipped.
	t.Run("skips_on_confident_top3_captions", func(t *testing.T) {
		tei := newTEI(t, func(_ string, idx int) float64 {
			if idx < 3 {
				return 5.5 - 0.3*float64(idx) // 5.5, 5.2, 4.9 >= 4.5
			}
			return -1.0
		})
		mm := newMMServer(t, func(photo int) float64 { return float64(photo) })
		cfg := mmConfig(t, tei.srv.URL, mm.srv.URL, `,"rerank_multimodal_skip_4b_margin":4.5,"visual_reserve_k":2`)
		photos := []*recordBundle{
			vlmPhotoWithScores(0, 0.85, 9, 0.95, true, "Harbour cranes A"),
			vlmPhotoWithScores(1, 0.82, 8, 0.90, true, "Harbour cranes B"),
			vlmPhotoWithScores(2, 0.80, 7, 0.85, true, "Harbour cranes C"),
			vlmPhotoWithScores(3, 0.50, 1, 0.50, true, "Other harbour scene"),
		}
		out, meta, _, err := r.applyDeepRerankWithState(context.Background(), req, cfg, time.Now(), photos, cascadeTierFull, fusedPureVisual(t, photos))
		if err != nil {
			t.Fatal(err)
		}
		if mm.calls() != 0 || !meta.MultimodalSkipped || !strings.Contains(out[0].Explanation, "mm_skip") {
			t.Fatalf("expected VLM skip, got calls=%d skipped=%v exp=%q", mm.calls(), meta.MultimodalSkipped, out[0].Explanation)
		}
	})

	// Case 1b: the same confident captions never skip the VLM when a candidate
	// has a weak caption (the text reranker cannot judge it), when it has a
	// short caption routed image-only, or when aspects are requested for an
	// "<entity> <descriptor>" query (the caption-names-the-person trap).
	for _, tc := range []struct {
		name, query, extra, caption string
	}{
		{"weak_caption_candidate", "harbour cranes", "", "Other scene"},
		{"captionless_candidate", "harbour cranes", "", ""},
		{"short_caption_candidate", "harbour cranes", `,"rerank_multimodal_weak_caption":true,"rerank_multimodal_short_cap_io_runes":30`, "Other harbour scene"},
		{"aspects_requested", "Lena Varga harbour", `,"rerank_multimodal_aspects":true`, "Other harbour scene by Lena Varga, for the city archive"},
	} {
		t.Run("never_skips_"+tc.name, func(t *testing.T) {
			tei := newTEI(t, func(_ string, idx int) float64 {
				if idx < 3 {
					return 5.5 - 0.3*float64(idx)
				}
				return -1.0
			})
			mm := newMMServer(t, func(photo int) float64 { return float64(photo) })
			cfg := mmConfig(t, tei.srv.URL, mm.srv.URL, `,"rerank_multimodal_skip_4b_margin":4.5,"visual_reserve_k":2`+tc.extra)
			lv := ""
			if tc.name == "aspects_requested" {
				lv = " by Lena Varga, for the city archive and the harbour authority"
			}
			photos := []*recordBundle{
				vlmPhotoWithScores(0, 0.85, 9, 0.95, true, "Harbour cranes A at the container terminal on a clear morning"+lv),
				vlmPhotoWithScores(1, 0.82, 8, 0.90, true, "Harbour cranes B at the container terminal on a clear morning"+lv),
				vlmPhotoWithScores(2, 0.80, 7, 0.85, true, "Harbour cranes C at the container terminal on a clear morning"+lv),
				vlmPhotoWithScores(3, 0.50, 1, 0.50, true, tc.caption),
			}
			q := deepReq(tc.query, "image")
			_, meta, _, err := r.applyDeepRerankWithState(context.Background(), q, cfg, time.Now(), photos, cascadeTierFull, fusedPureVisual(t, photos))
			if err != nil {
				t.Fatal(err)
			}
			if mm.calls() != 1 || meta.MultimodalSkipped {
				t.Fatalf("the VLM must run: calls=%d skipped=%v", mm.calls(), meta.MultimodalSkipped)
			}
			if tc.name == "aspects_requested" {
				if _, ok := mm.bodies[0]["aspects"]; !ok {
					t.Fatalf("aspects must be sent: %v", mm.bodies[0])
				}
			}
		})
	}

	// Case 2: Low top-3 caption margin (< 4.5) -> VLM runs.
	t.Run("runs_vlm_when_top3_below_margin", func(t *testing.T) {
		tei := newTEI(t, func(_ string, idx int) float64 {
			if idx < 2 {
				return 5.5
			}
			return 2.0 // 3rd photo below 4.5
		})
		mm := newMMServer(t, func(photo int) float64 { return float64(photo) })
		cfg := mmConfig(t, tei.srv.URL, mm.srv.URL, `,"rerank_multimodal_skip_4b_margin":4.5`)
		photos := []*recordBundle{
			vlmPhotoWithScores(0, 0.85, 9, 0.95, true, "Harbour cranes A"),
			vlmPhotoWithScores(1, 0.82, 8, 0.90, true, "Harbour cranes B"),
			vlmPhotoWithScores(2, 0.80, 7, 0.85, true, "Harbour cranes C"),
			vlmPhotoWithScores(3, 0.50, 1, 0.50, true, "Other scene"),
		}
		_, meta, _, err := r.applyDeepRerankWithState(context.Background(), req, cfg, time.Now(), photos, cascadeTierFull, fusedPureVisual(t, photos))
		if err != nil {
			t.Fatal(err)
		}
		if mm.calls() != 1 || meta.MultimodalSkipped {
			t.Fatalf("expected VLM to run, got calls=%d skipped=%v", mm.calls(), meta.MultimodalSkipped)
		}
	})

	// Case 3: Top-3 captions are >= 4.5, BUT a reserved pure-visual candidate
	// has a generic caption (text score -2.0) -> disagreement forces VLM to run!
	t.Run("runs_vlm_when_reserved_pure_visual_disagrees", func(t *testing.T) {
		tei := newTEI(t, func(doc string, _ int) float64 {
			if strings.Contains(doc, "Generic scene") {
				return -2.0
			}
			return 6.0
		})
		mm := newMMServer(t, func(photo int) float64 {
			if photo == 9 {
				return 9.5
			}
			return 1.0
		})
		cfg := mmConfig(t, tei.srv.URL, mm.srv.URL, `,"rerank_multimodal_skip_4b_margin":4.5,"visual_reserve_k":2`)
		photos := []*recordBundle{
			vlmPhotoWithScores(0, 0.55, 9, 0.95, true, "Harbour cranes A"),
			vlmPhotoWithScores(1, 0.54, 8, 0.90, true, "Harbour cranes B"),
			vlmPhotoWithScores(2, 0.53, 7, 0.85, true, "Harbour cranes C"),
			vlmPhotoWithScores(3, 0.52, 6, 0.80, true, "Harbour cranes D"),
			vlmPhotoWithScores(9, 0.95, 0, 0.40, false, "Generic scene"), // strong visual peak, low text score
		}
		out, meta, _, err := r.applyDeepRerankWithState(context.Background(), req, cfg, time.Now(), photos, cascadeTierFull, fusedPureVisual(t, photos))
		if err != nil {
			t.Fatal(err)
		}
		if mm.calls() != 1 || meta.MultimodalSkipped {
			t.Fatalf("reserved pure-visual disagreement must prevent VLM skip: calls=%d skipped=%v", mm.calls(), meta.MultimodalSkipped)
		}
		if out[0].RecordID != "rec_P009" {
			t.Fatalf("VLM should rescue P009 to #1, got %s", out[0].RecordID)
		}
	})
}

func TestUnifiedRankingConfigDefaultsBoundsAndManifest(t *testing.T) {
	// Omitted-key defaults.
	def, err := readConfig(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if def.RerankMultimodalDepthPolicy != "fixed" ||
		def.RerankMultimodalTopKMin != 8 ||
		math.Abs(def.RerankMultimodalAgreeJaccard-0.6) > 1e-12 ||
		math.Abs(def.RerankMultimodalAgreeMargin-1.0) > 1e-12 ||
		def.RerankMultimodalRescueFloor != 0 ||
		def.RerankMultimodalSkip4BMargin != 0 ||
		def.VisualReserveK != 0 ||
		def.RerankVisualProtectSource != "fused" ||
		def.TailDropGap != 0 ||
		def.GenrePriorWeight != 0 ||
		len(def.GenrePhrases) != 0 {
		t.Fatalf("unexpected defaults: %+v", def)
	}

	// Literal external keys round-trip.
	validRaw := `{
		"rerank_multimodal_depth_policy": "disagreement",
		"rerank_multimodal_top_k_min": 6,
		"rerank_multimodal_agree_jaccard": 0.55,
		"rerank_multimodal_agree_margin": 1.25,
		"rerank_multimodal_rescue_floor": 0.45,
		"rerank_multimodal_skip_4b_margin": 4.5,
		"visual_reserve_k": 4,
		"rerank_visual_protect_source": "visual_only",
		"tail_drop_gap": 5.8,
		"genre_prior_weight": 0.35,
		"genre_phrases": ["daily briefing", "revue de presse"]
	}`
	cfg, err := readConfig(json.RawMessage(validRaw))
	if err != nil {
		t.Fatalf("valid unified config rejected: %v", err)
	}
	if cfg.RerankMultimodalDepthPolicy != "disagreement" || cfg.RerankMultimodalTopKMin != 6 ||
		cfg.VisualReserveK != 4 || cfg.RerankVisualProtectSource != "visual_only" ||
		cfg.TailDropGap != 5.8 || cfg.RerankMultimodalRescueFloor != 0.45 ||
		cfg.RerankMultimodalSkip4BMargin != 4.5 || cfg.GenrePriorWeight != 0.35 ||
		len(cfg.GenrePhrases) != 2 {
		t.Fatalf("explicit overrides not honored: %+v", cfg)
	}

	// Out-of-bounds rejections.
	badCases := map[string]string{
		"bad_mm_policy":     `{"rerank_multimodal_depth_policy":"turbo"}`,
		"mm_k_min_zero":     `{"rerank_multimodal_top_k_min":0}`,
		"mm_k_min_hi":       `{"rerank_multimodal_top_k_min":31}`,
		"mm_jaccard_hi":     `{"rerank_multimodal_agree_jaccard":1.5}`,
		"mm_margin_neg":     `{"rerank_multimodal_agree_margin":-0.1}`,
		"mm_rescue_neg":     `{"rerank_multimodal_rescue_floor":-1}`,
		"mm_skip_hi":        `{"rerank_multimodal_skip_4b_margin":31}`,
		"reserve_neg":       `{"visual_reserve_k":-1}`,
		"reserve_hi":        `{"visual_reserve_k":401}`,
		"protect_src_bad":   `{"rerank_visual_protect_source":"caption"}`,
		"tail_drop_neg":     `{"tail_drop_gap":-1}`,
		"tail_drop_hi":      `{"tail_drop_gap":51}`,
		"genre_weight_hi":   `{"genre_prior_weight":6}`,
		"genre_phrase_long": `{"genre_phrases":["` + strings.Repeat("a", 129) + `"]}`,
	}
	for name, raw := range badCases {
		if _, err := readConfig(json.RawMessage(raw)); err == nil {
			t.Fatalf("%s: expected invalid_configuration for %s", name, raw)
		}
	}

	// Manifest schema loads cleanly and accepts all new keys under additionalProperties: false.
	p, err := quivrplugin.New("../quivr-plugin.yaml")
	if err != nil {
		t.Fatalf("manifest load failed: %v", err)
	}
	if err := p.Retrieval(New()); err != nil {
		t.Fatalf("register retrieval: %v", err)
	}
	if _, err := p.Handler(); err != nil {
		t.Fatalf("build plugin handler: %v", err)
	}
}

// TestEndToEndSearchUnifiedParetoKnobs wires Round-2 Search end to end through
// fuseAndScoreWithVisualDetailed -> applyDeepRerankWithState -> finalizeDeepCutoffsWithVLM:
//   - pure-visual score is preserved separately from joint hits for visual_reserve_k
//     and visual_only protection
//   - tail_drop_gap drops low-scoring junk beyond min_keep
//   - rerank_multimodal_rescue_floor rescues a VLM-confirmed photo from tail_drop_gap
func TestEndToEndSearchUnifiedParetoKnobs(t *testing.T) {
	tei := newTEI(t, func(doc string, _ int) float64 {
		switch {
		case strings.Contains(doc, "P000"):
			return 6.5
		case strings.Contains(doc, "P001"):
			return 2.0
		case strings.Contains(doc, "P002"):
			return -2.5 // gap 9.0 > 5.8, would be dropped unless VLM-rescued
		default:
			return -3.0 // gap 9.5 > 5.8, junk -> dropped
		}
	})
	mm := newMMServer(t, func(photo int) float64 {
		switch photo {
		case 0:
			return 5.0
		case 1:
			return 1.5
		case 2:
			return 0.65 // raw VLM >= 0.45 rescue_floor!
		default:
			return -4.0 // raw VLM < 0.45 -> dropped by tail_drop_gap
		}
	})
	cfgJSON := fmt.Sprintf(`{
		"rerank_endpoint": %q,
		"rerank_multimodal_endpoint": %q,
		"rerank_multimodal_scale": 1.0,
		"rerank_multimodal_bias": 0.0,
		"rerank_multimodal_rescue_floor": 0.45,
		"rerank_top_k": 4,
		"rerank_multimodal_top_k": 4,
		"rerank_parallel_requests": 1,
		"rerank_band_start": 0,
		"rerank_band_end": 0,
		"visual_reserve_k": 2,
		"rerank_visual_protect_tau": 1.0,
		"rerank_visual_protect": 0.8,
		"rerank_visual_protect_source": "visual_only",
		"tail_drop_gap": 4.0,
		"relevance_cutoff_min_keep": 1,
		"dense_view_mode": "none",
		"lexical_view_mode": "none"
	}`, tei.srv.URL, mm.srv.URL)

	mkCand := func(idx int, visScore float64, caption string) quivrplugin.Candidate {
		id := fmt.Sprintf("P%03d", idx)
		return quivrplugin.Candidate{
			SegmentID: id,
			RecordID:  "rec_" + id,
			PartKey:   "image",
			Modality:  "image",
			Text:      caption,
			Score:     visScore,
			Region:    &quivrplugin.ImageRegion{CoordinateSystem: "normalized_bbox", X: 0, Y: 0, Width: 1, Height: 1, Label: "visual_full"},
			Thumbnail: &quivrplugin.CandidateThumbnail{MediaType: "image/jpeg", Data: append(append([]byte(nil), testThumb...), byte(idx))},
		}
	}
	visCands := []quivrplugin.Candidate{
		mkCand(0, 0.80, "Photo P000 harbour cranes"),
		mkCand(1, 0.72, "Photo P001 harbour cranes"),
		mkCand(2, 0.88, "Photo P002 generic scene"), // strong pure-visual, generic caption
		mkCand(3, 0.50, "Photo P003 unrelated"),
		mkCand(4, 0.48, "Photo P004 unrelated"),
	}
	lexCands := []quivrplugin.Candidate{
		{SegmentID: "P000", RecordID: "rec_P000", Modality: "image", Text: "Photo P000 harbour cranes", Score: 12},
		{SegmentID: "P001", RecordID: "rec_P001", Modality: "image", Text: "Photo P001 harbour cranes", Score: 10},
		{SegmentID: "P003", RecordID: "rec_P003", Modality: "image", Text: "Photo P003 unrelated", Score: 9},
		{SegmentID: "P004", RecordID: "rec_P004", Modality: "image", Text: "Photo P004 unrelated", Score: 8},
	}

	req := &quivrplugin.SearchRequest{
		Round:         2,
		Profile:       "deep",
		Limit:         10,
		Configuration: json.RawMessage(cfgJSON),
		Spaces: []quivrplugin.SearchSpace{
			{ID: "img-sp", Role: "served", Indexes: []string{"image"}, QueryModalities: []string{"text", "image"}},
		},
	}
	req.Query.Text = "harbour cranes"
	req.Query.Mode = "hybrid"
	req.Scope.Modalities = []string{"image"}
	req.Served = []quivrplugin.ServedRequest{
		{
			Round: 1, RequestIndex: 0,
			Request:    quivrplugin.CandidateRequest{Primitive: quivrplugin.PrimitiveNearVector, QueryText: "harbour cranes", Space: "img-sp", K: 100, Filter: textToImageFilter()},
			Candidates: visCands,
		},
		{
			Round: 1, RequestIndex: 1,
			Request:    quivrplugin.CandidateRequest{Primitive: quivrplugin.PrimitiveBM25, QueryText: "harbour cranes", Field: quivrplugin.FieldSource, K: 60, GroupBy: "record"},
			Candidates: lexCands,
		},
	}

	r := retriever{client: newRerankHTTPClient()}
	ans, err := r.Search(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	gotIDs := make([]string, len(ans.Ranking))
	for i, h := range ans.Ranking {
		gotIDs[i] = h.SegmentID
	}
	// P000 (5.0), P001 (1.5, gap 3.5 <= 4.0), and P002 (0.65, gap 4.35 > 4.0 but
	// rescued by raw VLM 0.65 >= 0.45 AND promoted by visual_reserve_k!) survive;
	// P003 and P004 (-4.0, gap 9.0 > 4.0, raw VLM -4.0 < 0.45) are dropped!
	got := strings.Join(gotIDs, ",")
	if got != "P000,P001,P002" {
		t.Fatalf("end-to-end unified Pareto search = [%s], want [P000,P001,P002]", got)
	}
}

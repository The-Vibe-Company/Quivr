package plugin

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// docIndex returns the rank-within-modality number of a poolRequest document.
func docIndex(doc string) int {
	n, _ := strconv.Atoi(docIDPattern.FindString(doc)[1:])
	return n
}

// The pools below hold fewer than 30 Records per modality, so the Stage-1 CARZ
// null is the static prior: the default priors put the photo peak 3.8 z above
// the text peak (a clear pool), and an image prior equal to the text prior
// brings them within 0.1 z (an ambiguous pool).
const ambiguousPriors = `,"carz_image_mu":0.52,"carz_image_sigma":0.045`

func TestJoint1520DepthPolicy(t *testing.T) {
	mixed := strings.Repeat("TP", 12)
	top15 := sortedCopy(stage1IDs(mixed)[:15])
	probe := sortedCopy(slices.Concat(idRange("T", 0, 5), idRange("P", 0, 5)))
	strat10 := sortedCopy(slices.Concat(idRange("T", 0, 10), idRange("P", 0, 10)))
	score := func(text, photo float64) func(string, int) float64 {
		return func(doc string, _ int) float64 {
			if isPhotoDoc(doc) {
				return photo
			}
			return text
		}
	}
	cases := []struct {
		name, layout, extra string
		score               func(string, int) float64
		wantRequests        [][]string // sorted ids per request
	}{
		{"single-modality pool: top 15 in one request", strings.Repeat("T", 24), "", score(4, 4), [][]string{idRange("T", 0, 15)}},
		{"clear mixed pool: top 15 in one request", mixed, "", score(4, 4), [][]string{top15}},
		{"top 15 is capped by rerank_top_k", mixed, `,"rerank_top_k":12`, score(4, 4), [][]string{sortedCopy(stage1IDs(mixed)[:12])}},
		{"ambiguous and bimodal probe: strat(10, 10)", mixed, ambiguousPriors, score(2, -4), [][]string{probe, diffIDs(strat10, probe)}},
		{"ambiguous, probe gap above 6.5: top 15", mixed, ambiguousPriors, score(4, -3), [][]string{probe, diffIDs(top15, probe)}},
		{"ambiguous, weaker best below -5.5 floor: top 15", mixed, ambiguousPriors, score(-1, -6), [][]string{probe, diffIDs(top15, probe)}},
		{"gap threshold is configurable", mixed, ambiguousPriors + `,"rerank_bimodal_gap_logits":8`, score(4, -3), [][]string{probe, diffIDs(strat10, probe)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newTEI(t, tc.score)
			req := poolRequest(f.srv.URL, `,"rerank_depth_policy":"joint_15_20","rerank_band_end":0`+tc.extra, tc.layout, nil, 20)
			ans, err := retriever{client: f.srv.Client()}.Search(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if f.count() != len(tc.wantRequests) {
				t.Fatalf("requests = %d, want %d", f.count(), len(tc.wantRequests))
			}
			var scored []string
			for i, want := range tc.wantRequests {
				if got := sortedCopy(f.ids(i)); !slices.Equal(got, sortedCopy(want)) {
					t.Fatalf("request %d scored %v, want %v", i, got, sortedCopy(want))
				}
				scored = append(scored, want...)
			}
			if head := sortedCopy(rankIDs(ans)[:len(scored)]); !slices.Equal(head, sortedCopy(scored)) {
				t.Fatalf("the scored set must rank above the Stage-1 tail, got %v", rankIDs(ans))
			}
		})
	}
}

func TestJoint1520SingleRequestFailureFallsBackToStage1(t *testing.T) {
	f := newTEI(t, func(string, int) float64 { return 4 })
	f.failFrom = 1
	layout := strings.Repeat("TP", 12)
	req := poolRequest(f.srv.URL, `,"rerank_depth_policy":"joint_15_20","rerank_band_end":0`, layout, nil, 20)
	ans, err := retriever{client: f.srv.Client()}.Search(context.Background(), req)
	if err != nil || f.count() != 1 {
		t.Fatalf("err=%v requests=%d, want nil and 1", err, f.count())
	}
	if got := rankIDs(ans); !slices.Equal(got, stage1IDs(layout)[:20]) || !strings.Contains(ans.Ranking[0].Explanation, "fallback=error") {
		t.Fatalf("expected the Stage-1 order with a full fallback, got %v (%q)", got, ans.Ranking[0].Explanation)
	}
}

func TestProgressiveVLTextDedupThroughSearch(t *testing.T) {
	for _, space := range []string{"logit", "prob"} {
		for _, tc := range []struct {
			name, settings, policy                        string
			bandEnd                                       int
			photoOnly, missingThumb, failure, expectEmpty bool
			photoIntent, noBridge                         bool
			saved                                         int
		}{
			{name: "mixed probe and partially covered extension"},
			{name: "mixed probe and fully covered photo extension", policy: depthPolicyMapFast, photoIntent: true, saved: 7},
			{name: "photo-only map policy keeps the probe", policy: depthPolicyMapFast, photoOnly: true, saved: 2},
			{name: "photo-only missing thumbnail", photoOnly: true, missingThumb: true},
			{name: "recall band needs text", photoOnly: true, bandEnd: 18},
			{name: "without affine bridge", policy: depthPolicyJoint1520, photoOnly: true, noBridge: true, saved: 12},
			{name: "blend uses text", settings: `,"rerank_multimodal_alpha":0.75`},
			{name: "conditional VL needs text", photoOnly: true, settings: `,"rerank_multimodal_skip_4b_margin":3`},
			{name: "VL failure recovers full extension", photoOnly: true, failure: true},
			{name: "abstention", policy: depthPolicyJoint1520, photoOnly: true, settings: `,"relevance_floor":20,"abstention_logit_floor":20,"abstention_carz_floor":20`, expectEmpty: true, saved: 12},
		} {
			if tc.expectEmpty && space != "logit" {
				continue
			}
			t.Run(space+"/"+tc.name, func(t *testing.T) {
				run := func(enabled bool) (*quivrplugin.SearchAnswer, [][]string, int) {
					f := newSigmoidTEI(t, func(doc string) float64 {
						margin := 2 - .1*float64(docIndex(doc))
						if tc.photoIntent && isPhotoDoc(doc) {
							return margin + 2
						}
						return margin
					})
					mm := newMMServer(t, func(photo int) float64 { return 1 - .15*float64(photo) })
					if tc.failure {
						mm.status = http.StatusServiceUnavailable
					}
					// The joint policy has no probe for a single-modality window.
					policy := tc.policy
					if policy == "" {
						policy = depthPolicyJoint1520
					}
					extra := fmt.Sprintf(`,"rerank_multimodal_endpoint":%q,"rerank_depth_policy":%q,
						"rerank_score_space":%q,"rerank_band_start":0,"rerank_band_end":%d`, mm.srv.URL, policy, space, tc.bandEnd)
					if !tc.noBridge {
						extra += `,"rerank_multimodal_scale":2`
					}
					if enabled {
						extra += `,"rerank_progressive_skip_vl_text":true`
					}
					layout, scope := strings.Repeat("TP", 12), []string(nil)
					if tc.photoOnly {
						layout, scope = strings.Repeat("P", 12), []string{"image"}
					}
					limit := 10
					if tc.bandEnd > 0 {
						layout, limit = strings.Repeat("P", tc.bandEnd), tc.bandEnd
						extra += `,"rerank_top_k":15,"rerank_multimodal_top_k":15`
					}
					req := poolRequest(f.srv.URL, extra+ambiguousPriors+tc.settings, layout, scope, limit)
					photos := req.Served[len(req.Served)-1].Candidates
					for i := range photos {
						// This extension photo requires 4B because it lacks pixels.
						if !tc.missingThumb || i != 6 {
							photos[i].Thumbnail = photoBundle(i, true, 0).Thumbnail
						}
					}
					answer, err := (retriever{client: newRerankHTTPClient()}).Search(t.Context(), req)
					if err != nil {
						t.Fatal(err)
					}
					if mm.calls() != 1 {
						t.Fatalf("expected one VL call, got %d", mm.calls())
					}
					return answer, f.docs, f.sent()
				}
				want, parentBatches, parentDocs := run(false)
				got, headBatches, headDocs := run(true)
				saved := tc.saved
				if space == "prob" && tc.name == "conditional VL needs text" {
					saved = 12 // the conditional VL gate only operates in logit space
				}
				if space == "prob" && tc.noBridge {
					saved = 0 // distribution matching in probability space needs text scores
				}
				if parentDocs-headDocs != saved || !reflect.DeepEqual(got.Ranking, want.Ranking) {
					t.Fatalf("want identical ranking and %d fewer 4B docs, got %d → %d; parent ranking=%v head ranking=%v",
						saved, parentDocs, headDocs, rankIDs(want), rankIDs(got))
				}
				if len(parentBatches) == 0 {
					t.Fatal("flag-off search must send a text extension")
				}
				expectedBatches := parentBatches
				if saved > 0 {
					expectedBatches = parentBatches[:len(parentBatches)-1]
				}
				if !slices.EqualFunc(headBatches, expectedBatches, slices.Equal) {
					t.Fatalf("retained 4B payloads changed: parent=%v head=%v", parentBatches, headBatches)
				}
				if tc.bandEnd > 0 && parentDocs != tc.bandEnd {
					t.Fatalf("recall band must extend the 4B batch to %d, got %d", tc.bandEnd, parentDocs)
				}
				if tc.expectEmpty && len(got.Ranking) != 0 {
					t.Fatalf("expected abstention, got %v", rankIDs(got))
				}
			})
		}
	}
}

func diffIDs(a, b []string) []string {
	var out []string
	for _, id := range a {
		if !slices.Contains(b, id) {
			out = append(out, id)
		}
	}
	return out
}

func TestProbeCVDepthHeads(t *testing.T) {
	// Raw feature vectors (max_logit, logit_gap_0_9, logit_min, probe_text_share,
	// stage1_carz_gap_1_10, stage1_moor_diff) and the depth the heads pick.
	for _, tc := range []struct {
		x     [6]float64
		limit int
		want  int
	}{
		{[6]float64{4.83, 10.33, -5.5, 0.21, 1.28, -1.03}, 50, 10}, // the training mean
		{[6]float64{-0.44, 0.16, -14.64, -0.58, -1.83, -5.42}, 50, 15},
		{[6]float64{-0.44, 0.16, -14.64, -0.58, -1.83, -1.03}, 50, 20},
		{[6]float64{-0.44, 0.16, -14.64, -0.58, -1.83, 3.36}, 50, 30},
		{[6]float64{-0.44, 0.16, -14.64, 1.0, -1.83, 3.36}, 50, 45},
		// No head reaches 0.77 (K=30 peaks at 0.749): the safe maximum, then the cap.
		{[6]float64{-3.07, -4.92, 8.21, 1.39, -3.39, 5.55}, 50, 50},
		{[6]float64{-3.07, -4.92, 8.21, 1.39, -3.39, 5.55}, 40, 40},
	} {
		f := probeCVFeatures{tc.x[0], tc.x[1], tc.x[2], tc.x[3], tc.x[4], tc.x[5]}
		if got := probeCVDepth(f, tc.limit); got != tc.want {
			t.Errorf("probeCVDepth(%v, %d) = %d, want %d", tc.x, tc.limit, got, tc.want)
		}
	}
}

func TestProbeCVProbeFeaturesAndExtension(t *testing.T) {
	// Probe scores 9, 8, ... 0 on a single-modality pool: best 9, 10th best 0.
	f := newTEI(t, func(doc string, _ int) float64 { return 9 - float64(docIndex(doc)) })
	req := poolRequest(f.srv.URL, `,"rerank_depth_policy":"probe_cv","rerank_band_end":0`, strings.Repeat("T", 60), []string{"text"}, 60)
	ans, err := retriever{client: f.srv.Client()}.Search(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if f.count() < 1 || f.count() > 2 {
		t.Fatalf("probe_cv must send one probe and at most one extension, got %d requests", f.count())
	}
	if got := f.ids(0); !slices.Equal(got, idRange("T", 0, 10)) {
		t.Fatalf("single-modality probe = %v, want the Stage-1 top 10", got)
	}
	scored := f.ids(0)
	if f.count() == 2 {
		scored = append(scored, f.ids(1)...)
	}
	if !slices.Contains([]int{10, 15, 20, 30, 45, 50}, len(scored)) || !slices.Equal(scored, idRange("T", 0, len(scored))) {
		t.Fatalf("scored set must be a Stage-1 prefix of a head depth, got %d docs %v", len(scored), scored)
	}
	if got := rankIDs(ans)[:3]; !slices.Equal(got, []string{"T000", "T001", "T002"}) {
		t.Fatalf("unexpected head %v", got)
	}

	// The probe features read the sorted probe scores and its text share.
	window := []*recordBundle{
		{Modality: "text"}, {Modality: "image"}, {Modality: "text"}, {Modality: "image"},
	}
	feat := newProbeCVFeatures(window, []int{0, 1, 2, 3}, []float64{1, 7, -2, 3},
		stage1Peaks{Text: 6, Image: 8.5, HasText: true, HasImage: true}, 1.25)
	if want := (probeCVFeatures{MaxLogit: 7, LogitGap09: 9, LogitMin: -2, ProbeTextShare: 0.5, CARZGap110: 1.25, MOORDiff: -2.5}); feat != want {
		t.Fatalf("features = %+v, want %+v", feat, want)
	}
	if single := newProbeCVFeatures(window[:1], []int{0}, []float64{1}, stage1Peaks{Text: 6, HasText: true}, 0); single.MOORDiff != 0 {
		t.Fatalf("a single-modality pool has no Z_text - Z_image, got %v", single.MOORDiff)
	}

	// A mixed pool probes the top 5 text and top 5 photos.
	f = newTEI(t, func(string, int) float64 { return 2 })
	req = poolRequest(f.srv.URL, `,"rerank_depth_policy":"probe_cv","rerank_band_end":0`, strings.Repeat("TTP", 20), nil, 60)
	if _, err := (retriever{client: f.srv.Client()}).Search(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if got, want := sortedCopy(f.ids(0)), sortedCopy(slices.Concat(idRange("T", 0, 5), idRange("P", 0, 5))); !slices.Equal(got, want) {
		t.Fatalf("mixed probe = %v, want %v", got, want)
	}
}

func TestBimodalAlignInterleavesOnlyWhenOptedIn(t *testing.T) {
	// Text outranks photos at Stage 1 and in the reranker, but both modalities
	// clearly answer (best scores 4 and 1.5: within 6.5 and above -5.5).
	layout := "TTTTTTPPPPPP"
	score := func(doc string, _ int) float64 {
		if isPhotoDoc(doc) {
			return 1.5 - 0.2*float64(docIndex(doc))
		}
		return 4 - 0.2*float64(docIndex(doc))
	}
	run := func(extra string) []string {
		f := newTEI(t, score)
		req := poolRequest(f.srv.URL, `,"rerank_band_end":0`+extra, layout, nil, 12)
		ans, err := retriever{client: f.srv.Client()}.Search(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]string, len(ans.Ranking))
		for i, h := range ans.Ranking {
			out[i] = fmt.Sprintf("%s/%v/%s", h.SegmentID, h.Score, h.Explanation)
		}
		return out
	}
	base := run("")
	if zero := run(`,"rerank_bimodal_div_lambda":0`); !slices.Equal(zero, base) {
		t.Fatalf("lambda 0 must be bit-identical to the default:\n got %v\nwant %v", zero, base)
	}
	id := func(s string) string { return s[:4] }
	if id(base[0])[0] != 'T' || id(base[1])[0] != 'T' {
		t.Fatalf("precondition: the plain blend puts text first, got %v", base)
	}

	aligned := run(`,"rerank_bimodal_div_lambda":1`)
	top2 := []byte{id(aligned[0])[0], id(aligned[1])[0]}
	if !slices.Contains(top2, 'T') || !slices.Contains(top2, 'P') {
		t.Fatalf("bimodal interleaving must put both modality peaks in the top 2, got %v", aligned)
	}
	if !strings.Contains(aligned[0], "bialign") {
		t.Fatalf("explanation must name the interleaving, got %q", aligned[0])
	}
	// Each modality keeps its own order.
	for _, kind := range []byte{'T', 'P'} {
		var seq []string
		for _, s := range aligned {
			if id(s)[0] == kind {
				seq = append(seq, id(s))
			}
		}
		if !slices.IsSorted(seq) {
			t.Fatalf("modality %c reordered: %v", kind, seq)
		}
	}

	// A pool far from bimodal (photo best 10 logits below text) stays text-first.
	f := newTEI(t, func(doc string, _ int) float64 {
		if isPhotoDoc(doc) {
			return -6
		}
		return 4
	})
	req := poolRequest(f.srv.URL, `,"rerank_band_end":0,"rerank_bimodal_div_lambda":1`, layout, nil, 12)
	ans, err := retriever{client: f.srv.Client()}.Search(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if got := rankIDs(ans)[:6]; !slices.Equal(got, idRange("T", 0, 6)) {
		t.Fatalf("a non-bimodal pool must keep text first, got %v", rankIDs(ans))
	}
}

func TestBimodalAlignRankDecayFavoursAlternation(t *testing.T) {
	// Blended scores: four close text Records, two photos far below. Reranker
	// scores 4 (text) and 1.5 (photo) make pBi ~ 0.9987.
	build := func() []*recordBundle {
		var head []*recordBundle
		for i, s := range []float64{3, 2.99, 2.98, 2.97} {
			head = append(head, &recordBundle{RecordID: fmt.Sprintf("T%d", i), Modality: "text", FinalScore: s, BestSeg: quivrplugin.Candidate{SegmentID: fmt.Sprintf("T%d", i)}})
		}
		for i, s := range []float64{1.0, 0.5} {
			head = append(head, &recordBundle{RecordID: fmt.Sprintf("P%d", i), Modality: "image", FinalScore: s, BestSeg: quivrplugin.Candidate{SegmentID: fmt.Sprintf("P%d", i)}})
		}
		return head
	}
	scores := []float64{4, 3.8, 3.6, 3.4, 1.5, 1.3}
	order := func(head []*recordBundle) []string {
		sortBundlesDeterministic(head)
		var ids []string
		for _, b := range head {
			ids = append(ids, b.RecordID)
		}
		return ids
	}
	head := build()
	if applyBimodalAlign(head, scores, 0, 6.5, -5.5) || !slices.Equal(order(head), []string{"T0", "T1", "T2", "T3", "P0", "P1"}) {
		t.Fatalf("lambda 0 must leave the head untouched, got %v", order(head))
	}
	// Lifted photos are 2.9975 and 2.4975; the decay -log1p(r) then drops T3
	// (2.97 - 1.386) below P1 (2.4975 - 0.693).
	head = build()
	if !applyBimodalAlign(head, scores, 1, 6.5, -5.5) {
		t.Fatal("expected the bimodal head to be aligned")
	}
	if got, want := order(head), []string{"T0", "P0", "T1", "T2", "P1", "T3"}; !slices.Equal(got, want) {
		t.Fatalf("aligned order = %v, want %v", got, want)
	}
}

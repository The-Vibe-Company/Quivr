package plugin

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestDeepPhotoVLSearchComposition(t *testing.T) {
	for _, space := range []string{"logit", "prob"} {
		t.Run(space, func(t *testing.T) {
			for _, outcome := range []string{"accept", "accept-empty-cutoff", "abstain", "soft-abstain"} {
				t.Run(outcome, func(t *testing.T) { testDeepPhotoVLSearch(t, space, outcome) })
			}
		})
	}
}

func testDeepPhotoVLSearch(t *testing.T, space, outcome string) {
	t.Helper()
	accepted := outcome == "accept" || outcome == "accept-empty-cutoff"
	tei := newSigmoidTEI(t, func(doc string) float64 {
		if accepted && strings.Contains(doc, "Lena Varga") {
			return 6
		}
		return -8
	})
	mm := newMMServer(t, func(photo int) float64 {
		if photo == 1 {
			return 8
		}
		if photo == 0 && accepted {
			return 2
		}
		return -8
	})
	mm.weakImageOnly = true
	cfg := compositionConfig(t, space, tei, mm)
	cfg["fast_photo_full_frame_rrf"] = true
	cfg["rerank_text_language_blend"] = true
	cfg["relevance_cutoff_fill"] = true
	cfg["soft_abstention"] = outcome == "soft-abstain"
	cfg["abstention_carz_floor"] = 20
	cfg["relevance_fill_min_prefix"] = 3
	cfg["deep_photo_vl_tail_carz_floor"] = 4.8
	if outcome == "accept-empty-cutoff" {
		// The two rerankers accept the query, but the result cutoff drops every hit.
		cfg["relevance_floor"] = 30
		cfg["rerank_multimodal_rescue_floor"] = 0
		cfg["rerank_visual_protect"] = 0
	}

	prior := compositionPhoto(0, .90, strings.Repeat("Lena Varga poses for a portrait at sunset by the sea. ", 3))
	added := compositionPhoto(1, .94, "Coastal portrait.")
	tail := compositionPhoto(2, .65, "Market stalls in the morning.")
	strongTail := compositionPhoto(3, .72, "Runners crossing the finish line.")
	weakTail := compositionPhoto(4, .57, "A bicycle on a busy street.")
	joint := added
	joint.SegmentID += "-joint"
	joint.Region = &quivrplugin.ImageRegion{Label: "joint"}
	r := retriever{client: newRerankHTTPClient()}
	search := func(profile string, k, limit int, preservePage bool) (*quivrplugin.SearchAnswer, []quivrplugin.CandidateRequest) {
		t.Helper()
		if preservePage {
			cfg["deep_photo_vl_preserve_page"] = true
		} else {
			delete(cfg, "deep_photo_vl_preserve_page")
		}
		if k == 0 {
			delete(cfg, "deep_photo_vl_top_k")
		} else {
			cfg["deep_photo_vl_top_k"] = k
		}
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		req := &quivrplugin.SearchRequest{
			Profile: profile, Round: 1, Limit: limit, Configuration: raw,
			Spaces: []quivrplugin.SearchSpace{{ID: "image", Role: "served", Indexes: []string{"image"}, QueryModalities: []string{"text"}}},
		}
		req.Scope.Modalities = []string{"image"}
		req.Query.Text, req.Query.Mode = "Lena Varga — portrait sunset", "hybrid"
		first, err := r.Search(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		for i, leg := range first.Requests {
			var candidates []quivrplugin.Candidate
			switch {
			case leg.Primitive == quivrplugin.PrimitiveBM25:
			case leg.GroupBy == "":
				candidates = []quivrplugin.Candidate{prior, tail}
			case slices.Contains(leg.Filter.RegionLabels, "visual_full"):
				candidates = []quivrplugin.Candidate{added, prior, strongTail, weakTail}
			default:
				candidates = []quivrplugin.Candidate{joint}
			}
			req.Served = append(req.Served, quivrplugin.ServedRequest{Round: 1, RequestIndex: i, Request: leg, Candidates: candidates})
		}
		req.Round = 2
		answer, err := r.Search(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		return answer, first.Requests
	}

	fast, _ := search("default", 2, 5, true)
	if got := rankIDs(fast); !slices.Equal(got, []string{prior.SegmentID, added.SegmentID, strongTail.SegmentID, weakTail.SegmentID, tail.SegmentID}) {
		t.Fatalf("W6-B pool order = %v", got)
	}
	if tei.sent() != 0 || mm.calls() != 0 {
		t.Fatal("fast pool called a reranker")
	}

	control, oldLegs := search("deep", 0, 5, false)
	textDocs := tei.sent()
	if len(oldLegs) != 2 || mm.calls() != 1 {
		t.Fatalf("omitted key should use incumbent plan and VL gate, legs=%d, VL calls=%d", len(oldLegs), mm.calls())
	}
	enabled, legs := search("deep", 2, 5, true)
	if len(legs) != 4 || legs[1].Thumbnails != 2 || legs[2].Thumbnails != 2 ||
		!reflect.DeepEqual(legs[0], oldLegs[0]) || !reflect.DeepEqual(legs[3], oldLegs[1]) {
		t.Fatalf("expected two new photo legs with the same incumbent gates, got %+v", legs)
	}
	if !reflect.DeepEqual(mm.bodies[0], mm.bodies[1]) || tei.sent() != 2*textDocs {
		t.Fatal("W7-A changed the incumbent gate payload or sent extra 4B documents")
	}
	if !accepted {
		if mm.calls() != 2 || !slices.Equal(control.Ranking, enabled.Ranking) {
			t.Fatalf("%s should preserve the incumbent abstention and skip the extra VL call", outcome)
		}
		if outcome == "abstain" && len(enabled.Ranking) != 0 {
			t.Fatal("fixture must produce a hard abstention")
		}
		if outcome == "soft-abstain" && (len(enabled.Ranking) == 0 || !slices.ContainsFunc(enabled.Ranking, func(hit quivrplugin.RankedHit) bool {
			return strings.HasSuffix(hit.Explanation, softAbstentionMarker)
		})) {
			t.Fatal("fixture must produce a soft abstention")
		}
		return
	}
	wantCutoffLength := 1
	if outcome == "accept-empty-cutoff" {
		wantCutoffLength = 0
	}
	if len(control.Ranking) != wantCutoffLength {
		t.Fatalf("fixture must exercise a cutoff of length %d, got %v", wantCutoffLength, rankIDs(control))
	}
	if mm.calls() != 3 || !slices.Equal(rankIDs(enabled), []string{added.SegmentID, prior.SegmentID, strongTail.SegmentID}) ||
		!slices.Equal(enabled.Ranking[2:], fast.Ranking[2:3]) {
		t.Fatalf("expected the same reranked head and only the passing fast tail, calls=%d, got %v, fast %v", mm.calls(), rankIDs(enabled), rankIDs(fast))
	}
	body := mm.bodies[2]
	photos := compositionVLMPhotos(t, body)
	if len(photos) != 2 || photos[0] || !photos[1] || body["aspect_verify"] != true {
		t.Fatalf("expected the two W6-B head photos with aspect and weak-caption routing, got %v", photos)
	}
	short, _ := search("deep", 2, 2, true)
	if !slices.Equal(short.Ranking, enabled.Ranking[:2]) {
		t.Fatalf("a head-only page must match the long page's head, got %v", rankIDs(short))
	}
	delete(cfg, "deep_photo_vl_tail_carz_floor")
	ungated, _ := search("deep", 2, 5, true)
	if !slices.Equal(ungated.Ranking[:2], enabled.Ranking[:2]) ||
		!slices.Equal(ungated.Ranking[2:], fast.Ranking[2:]) ||
		!reflect.DeepEqual(body, mm.bodies[mm.calls()-1]) {
		t.Fatalf("omitting the gate restores the complete tail with identical VL work, got %v", rankIDs(ungated))
	}
	cfg["deep_photo_vl_tail_carz_floor"] = 4.8
	legacy, _ := search("deep", 2, 5, false)
	if len(legacy.Ranking) != wantCutoffLength {
		t.Fatalf("omitting the preserve-page key must keep the cutoff length, got %v", rankIDs(legacy))
	}
}

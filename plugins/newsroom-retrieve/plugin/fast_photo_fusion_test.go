package plugin

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestFastPhotoFullFrameRRFSearch(t *testing.T) {
	for _, space := range []string{"logit", "prob"} {
		t.Run(space, func(t *testing.T) { testFastPhotoFullFrameRRFSearch(t, space) })
	}
}

func testFastPhotoFullFrameRRFSearch(t *testing.T, space string) {
	t.Helper()
	retriever := New()
	req := quivrplugin.SearchRequest{
		Profile: "default", Round: 1, Limit: 10,
		Spaces: []quivrplugin.SearchSpace{{
			ID: "served", Role: "served", Indexes: []string{"text", "image"},
			QueryModalities: []string{"text", "image"},
		}},
	}
	req.Scope.Modalities = []string{"image"}
	req.Query.Text, req.Query.Mode = "flooded road", "hybrid"

	// Fill and soft abstention are enabled here as well as in the deep Search
	// tests. They must leave the fast photo ranker in charge of this page.
	config := fmt.Sprintf(`"rerank_score_space":%q,"relevance_cutoff_fill":true,"soft_abstention":true,"abstention_logit_floor":0.5`, space)
	run := func(t *testing.T, req quivrplugin.SearchRequest, extra string) *quivrplugin.SearchAnswer {
		t.Helper()
		req.Configuration = []byte("{" + config + extra + "}")
		answer, err := retriever.Search(t.Context(), &req)
		if err != nil {
			t.Fatal(err)
		}
		return answer
	}
	control := func(t *testing.T, req quivrplugin.SearchRequest) *quivrplugin.SearchAnswer { return run(t, req, "") }
	enabled := func(t *testing.T, req quivrplugin.SearchRequest) *quivrplugin.SearchAnswer {
		return run(t, req, `,"fast_photo_full_frame_rrf":true`)
	}

	baseline := control(t, req).Requests
	legs := enabled(t, req).Requests
	if len(baseline) != 2 || len(legs) != 4 ||
		!reflect.DeepEqual(baseline[0], legs[0]) || !reflect.DeepEqual(baseline[1], legs[3]) {
		t.Fatalf("enabled plan should retain both incumbent legs and add two region pools: %+v", legs)
	}
	if legs[1].Filter == nil || legs[2].Filter == nil ||
		legs[1].GroupBy != "record" || legs[2].GroupBy != "record" ||
		!reflect.DeepEqual(legs[1].Filter.RegionLabels, []string{"visual_full", ""}) ||
		!reflect.DeepEqual(legs[2].Filter.RegionLabels, []string{"joint"}) {
		t.Fatalf("expected grouped full-frame and joint requests: %+v", legs)
	}

	for name, modify := range map[string]func(*quivrplugin.SearchRequest){
		"deep":    func(req *quivrplugin.SearchRequest) { req.Profile = "deep" },
		"text":    func(req *quivrplugin.SearchRequest) { req.Scope.Modalities = []string{"text"} },
		"mixed":   func(req *quivrplugin.SearchRequest) { req.Scope.Modalities = []string{"text", "image"} },
		"lexical": func(req *quivrplugin.SearchRequest) { req.Query.Mode = "lexical" },
		"blob": func(req *quivrplugin.SearchRequest) {
			req.Query.Modality, req.Query.BlobID = "image", "verified-blob"
		},
	} {
		t.Run(name, func(t *testing.T) {
			other := req
			modify(&other)
			if !reflect.DeepEqual(control(t, other).Requests, enabled(t, other).Requests) {
				t.Fatal("unexpected request plan change")
			}
		})
	}

	t.Run("multiple image spaces", func(t *testing.T) {
		multi := req
		second := multi.Spaces[0]
		second.ID = "second"
		multi.Spaces = append(slices.Clone(multi.Spaces), second)
		requests := enabled(t, multi).Requests
		if len(requests) != 7 {
			t.Fatalf("two image spaces and caption BM25 need seven requests, got %+v", requests)
		}
		for _, pool := range []struct {
			index  int
			space  string
			labels []string
		}{
			{2, "served", []string{"visual_full", ""}},
			{3, "served", []string{"joint"}},
			{4, "second", []string{"visual_full", ""}},
			{5, "second", []string{"joint"}},
		} {
			leg := requests[pool.index]
			if leg.Space != pool.space || leg.GroupBy != "record" || leg.Filter == nil ||
				!slices.Equal(leg.Filter.RegionLabels, pool.labels) {
				t.Fatalf("request %d got %+v, want grouped %v in %s", pool.index, leg, pool.labels, pool.space)
			}
		}
		first := quivrplugin.Candidate{RecordID: "photo-z", SegmentID: "photo-z:full", Modality: "image", Score: .9}
		secondHit := quivrplugin.Candidate{RecordID: "photo-a", SegmentID: "photo-a:full", Modality: "image", Score: .5}
		multi.Round = 2
		multi.Served = []quivrplugin.ServedRequest{
			{Round: 1, RequestIndex: 2, Request: requests[2], Candidates: []quivrplugin.Candidate{first}},
			{Round: 1, RequestIndex: 4, Request: requests[4], Candidates: []quivrplugin.Candidate{secondHit}},
		}
		hits := enabled(t, multi).Ranking
		if len(hits) != 2 || hits[0].SegmentID != secondHit.SegmentID || hits[1].SegmentID != first.SegmentID ||
			hits[0].Score != hits[1].Score || !strings.Contains(hits[0].Explanation, "fast_photo_full_frame_rrf") {
			t.Fatalf("top full frames from both spaces should tie regardless of raw scores, got %+v", hits)
		}
	})

	t.Run("image space budget", func(t *testing.T) {
		multi := req
		multi.Spaces = slices.Clone(req.Spaces)
		for _, id := range []string{"second", "third"} {
			space := multi.Spaces[0]
			space.ID = id
			multi.Spaces = append(multi.Spaces, space)
		}
		base := control(t, multi).Requests
		got := enabled(t, multi).Requests
		if len(base) != 4 || !reflect.DeepEqual(got, base) {
			t.Fatalf("search should keep all three incumbent visual legs and BM25 if the full plan exceeds the budget, got %+v", got)
		}
	})

	joint := quivrplugin.Candidate{
		RecordID: "a", SegmentID: "a:joint", Modality: "image", Score: 0.95,
		Region: &quivrplugin.ImageRegion{Label: "joint"},
	}
	full := quivrplugin.Candidate{RecordID: "b", SegmentID: "b:full", Modality: "image", Score: 0.70}
	caption := quivrplugin.Candidate{RecordID: "a", SegmentID: "a:full", Modality: "image", Score: 4, Text: "Brief caption."}
	req.Round = 2
	req.Served = []quivrplugin.ServedRequest{
		{Round: 1, RequestIndex: 0, Request: legs[0], Candidates: []quivrplugin.Candidate{joint, full}},
		{Round: 1, RequestIndex: 1, Request: legs[1], Candidates: []quivrplugin.Candidate{full}},
		{Round: 1, RequestIndex: 2, Request: legs[2], Candidates: []quivrplugin.Candidate{joint}},
		{Round: 1, RequestIndex: 3, Request: legs[3], Candidates: []quivrplugin.Candidate{caption}},
	}
	if ranked := enabled(t, req).Ranking; len(ranked) != 2 || ranked[0].SegmentID != full.SegmentID ||
		!strings.Contains(ranked[0].Explanation, "fast_photo_full_frame_rrf") {
		t.Fatalf("full frame should lead when competing caption is short: %+v", ranked)
	}
	req.Served[3].Candidates[0].Text = strings.Repeat("A longer editorial caption. ", 4)
	if ranked := enabled(t, req).Ranking; len(ranked) != 2 || !strings.HasPrefix(ranked[0].SegmentID, "a:") {
		t.Fatalf("long caption should retain the usual lexical weight: %+v", ranked)
	}

	req.Served = []quivrplugin.ServedRequest{
		{Round: 1, RequestIndex: 0, Request: legs[0], Candidates: []quivrplugin.Candidate{joint, full}},
		{Round: 1, RequestIndex: 1, Request: legs[1]},
		{Round: 1, RequestIndex: 2, Request: legs[2], Candidates: []quivrplugin.Candidate{joint}},
		{Round: 1, RequestIndex: 3, Request: legs[3], Candidates: []quivrplugin.Candidate{caption}},
	}
	withoutFull := enabled(t, req).Ranking
	req.Served = []quivrplugin.ServedRequest{req.Served[0], req.Served[3]}
	req.Served[1].RequestIndex = 1
	if !reflect.DeepEqual(withoutFull, control(t, req).Ranking) {
		t.Fatal("an empty full-frame pool should use the incumbent order")
	}
}

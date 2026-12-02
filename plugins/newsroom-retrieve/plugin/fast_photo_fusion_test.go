package plugin

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestFastPhotoFullFrameRRFSearch(t *testing.T) {
	for _, space := range []string{"logit", "prob"} {
		t.Run(space, func(t *testing.T) {
			testFastPhotoFullFrameRRFSearch(t, space)
		})
	}
}

func testFastPhotoFullFrameRRFSearch(t *testing.T, space string) {
	t.Helper()
	tei := newSigmoidTEI(t, func(string) float64 { return 1 })
	mm := newMMServer(t, func(int) float64 { return 1 })
	r := retriever{client: newRerankHTTPClient()}
	req := quivrplugin.SearchRequest{
		Profile: "default", Round: 1, Limit: 10,
		Spaces: []quivrplugin.SearchSpace{{
			ID: "served", Role: "served", Indexes: []string{"text", "image"},
			QueryModalities: []string{"text", "image"},
		}},
	}
	req.Scope.Modalities = []string{"image"}
	req.Query.Text, req.Query.Mode = "flooded road", "hybrid"

	config := map[string]any{
		"rerank_score_space": space, "rerank_text_language_blend": true,
		"relevance_cutoff_fill": true, "soft_abstention": true, "abstention_logit_floor": -2,
		"rerank_endpoint": tei.srv.URL, "rerank_multimodal_endpoint": mm.srv.URL,
	}
	search := func(t *testing.T, req quivrplugin.SearchRequest, enabled bool) *quivrplugin.SearchAnswer {
		t.Helper()
		if enabled {
			config["fast_photo_full_frame_rrf"] = true
		} else {
			delete(config, "fast_photo_full_frame_rrf")
		}
		raw, err := json.Marshal(config)
		if err != nil {
			t.Fatal(err)
		}
		req.Configuration = raw
		answer, err := r.Search(t.Context(), &req)
		if err != nil {
			t.Fatal(err)
		}
		return answer
	}

	baseline := search(t, req, false).Requests
	legs := search(t, req, true).Requests
	if len(baseline) != 2 || len(legs) != 4 ||
		!reflect.DeepEqual(baseline[0], legs[0]) || !reflect.DeepEqual(baseline[1], legs[3]) {
		t.Fatalf("enabled plan should retain both incumbent legs and add two region pools: %+v", legs)
	}
	if legs[1].GroupBy != "record" || legs[2].GroupBy != "record" ||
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
			if !reflect.DeepEqual(search(t, other, false).Requests, search(t, other, true).Requests) {
				t.Fatal("unexpected request plan change")
			}
		})
	}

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
	if ranked := search(t, req, true).Ranking; len(ranked) != 2 || ranked[0].SegmentID != full.SegmentID ||
		ranked[0].Explanation != "newsroom(fast_photo_full_frame_rrf)" {
		t.Fatalf("full frame should lead when competing caption is short: %+v", ranked)
	}
	req.Served[3].Candidates[0].Text = strings.Repeat("A longer editorial caption. ", 4)
	if ranked := search(t, req, true).Ranking; len(ranked) != 2 || !strings.HasPrefix(ranked[0].SegmentID, "a:") {
		t.Fatalf("long caption should retain the usual lexical weight: %+v", ranked)
	}

	req.Served = []quivrplugin.ServedRequest{
		{Round: 1, RequestIndex: 0, Request: legs[0], Candidates: []quivrplugin.Candidate{joint, full}},
		{Round: 1, RequestIndex: 1, Request: legs[1]},
		{Round: 1, RequestIndex: 2, Request: legs[2], Candidates: []quivrplugin.Candidate{joint}},
		{Round: 1, RequestIndex: 3, Request: legs[3], Candidates: []quivrplugin.Candidate{caption}},
	}
	withoutFull := search(t, req, true).Ranking
	req.Served = []quivrplugin.ServedRequest{req.Served[0], req.Served[3]}
	req.Served[1].RequestIndex = 1
	if !reflect.DeepEqual(withoutFull, search(t, req, false).Ranking) {
		t.Fatal("an empty full-frame pool should use the incumbent order")
	}
	if tei.sent() != 0 || mm.calls() != 0 {
		t.Fatalf("fast must not call either reranker, TEI docs=%d, VL calls=%d", tei.sent(), mm.calls())
	}
}

package plugin

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestTwoModelPhotoGateSearch(t *testing.T) {
	for _, space := range []struct {
		name  string
		floor float64
	}{{"logit", -2}, {"prob", .12}} {
		t.Run(space.name, func(t *testing.T) {
			tei := newSigmoidTEI(t, func(doc string) float64 {
				if strings.Contains(doc, "relevant") {
					return 2
				}
				return -8
			})
			mm := newMMServer(t, func(int) float64 { return 4 })
			r := retriever{client: newRerankHTTPClient()}
			config := map[string]any{
				"rerank_endpoint": tei.srv.URL, "rerank_multimodal_endpoint": mm.srv.URL,
				"rerank_score_space": space.name, "abstention_logit_floor": space.floor,
				"relevance_floor": space.floor, "fast_photo_full_frame_rrf": true,
				"relevance_cutoff_fill": true,
			}
			req := quivrplugin.SearchRequest{Profile: "deep", Round: 1, Limit: 10,
				Spaces: []quivrplugin.SearchSpace{{ID: "served", Role: "served",
					Indexes: []string{"image", "text"}, QueryModalities: []string{"image", "text"}}}}
			req.Query.Text, req.Query.Mode = "flooded road", "semantic"
			req.Scope.Modalities = []string{"image"}

			search := func(request quivrplugin.SearchRequest) *quivrplugin.SearchAnswer {
				t.Helper()
				raw, err := json.Marshal(config)
				if err != nil {
					t.Fatal(err)
				}
				request.Configuration = raw
				answer, err := r.Search(t.Context(), &request)
				if err != nil {
					t.Fatal(err)
				}
				return answer
			}
			if plans := search(req).Requests; len(plans) != 1 || plans[0].Thumbnails == 0 {
				t.Fatalf("omitted flag must keep the incumbent deep request plan: %+v", plans)
			}
			config["two_model_photo_visual_floor"] = 4.8
			plans := search(req).Requests
			if len(plans) != 3 || plans[0].Thumbnails != 0 ||
				!reflect.DeepEqual(plans[1].Filter.RegionLabels, []string{"visual_full", ""}) {
				t.Fatalf("two-model plan must request full frames without thumbnails: %+v", plans)
			}

			makePhoto := func(id, caption string, score float64) quivrplugin.Candidate {
				return quivrplugin.Candidate{RecordID: id, SegmentID: id + ":full", Modality: "image",
					PartKey: "image", Text: caption, Score: score,
					Thumbnail: &quivrplugin.CandidateThumbnail{MediaType: "image/jpeg", Data: testThumb}}
			}
			visual := makePhoto("visual", "", .8)
			caption := makePhoto("caption", "A relevant editorial caption showing the submerged roadway.", .55)
			junk := makePhoto("junk", "A separate editorial caption describing a theatre performance.", .54)
			photos := []quivrplugin.Candidate{visual, caption, junk}

			photoPage := req
			photoPage.Round = 2
			photoPage.Served = []quivrplugin.ServedRequest{
				{Round: 1, RequestIndex: 0, Request: plans[0], Candidates: photos},
				{Round: 1, RequestIndex: 1, Request: plans[1], Candidates: photos},
			}
			ranked := search(photoPage).Ranking
			if len(ranked) != 2 || ranked[0].SegmentID != visual.SegmentID ||
				ranked[1].SegmentID != caption.SegmentID ||
				!strings.Contains(ranked[0].Explanation, "photo_gate=visual") ||
				!strings.Contains(ranked[1].Explanation, "photo_gate=caption") {
				t.Fatalf("expected W6-B survivor order with separate visual and caption decisions: %+v", ranked)
			}
			if tei.sent() != 2 || mm.calls() != 0 {
				t.Fatalf("expected two usable captions and no VL calls, got %d and %d", tei.sent(), mm.calls())
			}

			photoPage.Served[0].Candidates = []quivrplugin.Candidate{junk}
			photoPage.Served[1].Candidates = []quivrplugin.Candidate{junk}
			if ranked := search(photoPage).Ranking; len(ranked) != 0 {
				t.Fatalf("the visual and caption rejection must produce an empty page: %+v", ranked)
			}

			// A mixed alert still sends text and described photos through 4B.
			req.Scope.Modalities = []string{"text", "image"}
			mixedPlans := search(req).Requests
			if len(mixedPlans) != 2 {
				t.Fatalf("mixed alerts should keep their regular pools: %+v", mixedPlans)
			}
			req.Round = 2
			article := quivrplugin.Candidate{RecordID: "article", SegmentID: "article:body",
				Modality: "text", Text: "A relevant article about local road closures.", Score: .7}
			req.Served = []quivrplugin.ServedRequest{
				{Round: 1, RequestIndex: 0, Request: mixedPlans[0], Candidates: []quivrplugin.Candidate{article}},
				{Round: 1, RequestIndex: 1, Request: mixedPlans[1], Candidates: []quivrplugin.Candidate{visual, caption}},
			}
			before := tei.sent()
			mixed := search(req).Ranking
			if len(mixed) != 3 || tei.sent()-before != 2 || mm.calls() != 0 {
				t.Fatalf("mixed route lost article/photo evidence or rescored empty captions: %+v, text pairs %d, VL calls %d",
					mixed, tei.sent()-before, mm.calls())
			}

			req.Scope.Modalities = []string{"text"}
			req.Round = 1
			textPlans := search(req).Requests
			if len(textPlans) != 1 {
				t.Fatalf("expected the normal single text pool: %+v", textPlans)
			}
			req.Round = 2
			req.Served = []quivrplugin.ServedRequest{{
				Round: 1, RequestIndex: 0, Request: textPlans[0], Candidates: []quivrplugin.Candidate{article},
			}}
			before = tei.sent()
			withFlag := search(req).Ranking
			delete(config, "two_model_photo_visual_floor")
			withoutFlag := search(req).Ranking
			if len(withFlag) != 1 || !reflect.DeepEqual(withFlag, withoutFlag) ||
				tei.sent()-before != 2 || mm.calls() != 0 {
				t.Fatalf("pure text must keep the original 4B behavior: on=%+v off=%+v, text pairs %d, VL calls %d",
					withFlag, withoutFlag, tei.sent()-before, mm.calls())
			}

		})
	}
}

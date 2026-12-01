package plugin

import (
	"encoding/base64"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestAnchoredPhotoRerankComposition(t *testing.T) {
	const count = 8
	const bound = 3
	const budget = 4
	for _, space := range []string{"logit", "prob"} {
		t.Run(space, func(t *testing.T) {
			tei := newSigmoidTEI(t, func(string) float64 { return 3 })
			var flat atomic.Bool
			mm := newMMServer(t, func(photo int) float64 {
				if flat.Load() {
					return 0.5
				}
				if photo < 2 {
					return -1
				}
				return 1
			})
			mm.weakImageOnly = true
			champion := strings.Replace(championShortCaption, `,"visual_regions":["full","joint"]`, "", 1)
			req := photoOnlyRequest(tei.srv.URL, mm.srv.URL, `,"rerank_score_space":"`+space+`","rerank_multimodal_top_k":4,
				"rerank_multimodal_aspects":true,"rerank_multimodal_depth_policy":"disagreement",
				"rerank_multimodal_rescue_floor":0.25,"rerank_visual_protect":0.65,"rerank_visual_protect_source":"visual_only",
				"visual_reserve_k":2,"entity_gate_mode":"multi","entity_gate_strength":2.2,"rerank_query_snippets":true,
				"rerank_metadata_header":true,"split_visual_joint_buckets":true,"tail_drop_gap":20`+champion, count)
			baseline := req.Configuration
			req.Configuration = withPhotoRankBound(baseline, bound)
			ranker := retriever{client: newRerankHTTPClient()}
			run := func(req quivrplugin.SearchRequest) *quivrplugin.SearchAnswer {
				t.Helper()
				ans, err := ranker.Search(t.Context(), &req)
				if err != nil {
					t.Fatal(err)
				}
				return ans
			}
			photos := req.Served[0].Candidates
			thumbs := slices.Clone(photos[:budget])
			for i := range photos {
				photos[i].Thumbnail = nil
			}
			duplicate := photos[0]
			duplicate.SegmentID += "-alternate-view"
			visual := append([]quivrplugin.Candidate{duplicate}, photos...)

			round1 := *req
			round1.Round = 1
			deepLegs := run(round1).Requests
			round1.Profile = "default"
			fastLegs := run(round1).Requests
			if len(deepLegs) != 2 || len(fastLegs) != 1 {
				t.Fatalf("deep must have one additional evidence request: deep %+v, fast %+v", deepLegs, fastLegs)
			}
			grouped := deepLegs[1]
			if grouped.GroupBy != "record" || grouped.Thumbnails != budget {
				t.Fatalf("thumbnail request must hydrate %d distinct records: %+v", budget, grouped)
			}

			// Only the thumbnails, never the evidence request's scores, may
			// influence the rank. Give the grouped responses reversed scores.
			for i := range thumbs {
				thumbs[i].Score = float64(i)
			}
			req.Served = []quivrplugin.ServedRequest{
				{Round: 1, RequestIndex: 0, Request: deepLegs[0], Candidates: visual},
				{Round: 1, RequestIndex: 1, Request: grouped, Candidates: thumbs},
			}
			fastReq := *req
			fastReq.Profile = "default"
			fastReq.Served = []quivrplugin.ServedRequest{{Round: 1, Request: fastLegs[0], Candidates: visual}}
			fast := rankIDs(run(fastReq))
			got := rankIDs(run(*req))
			if len(got) != len(fast) || slices.Equal(got, fast) {
				t.Fatalf("bounded VLM judgment must move at least one result: deep %v, fast %v", got, fast)
			}
			for i, id := range got {
				base := slices.Index(fast, id)
				if base < 0 || i-base > bound || base-i > bound {
					t.Fatalf("%s moved from %d to %d beyond bound %d", id, base, i, bound)
				}
			}
			docs := mm.bodies[0]["documents"].([]any)
			seen := map[byte]bool{}
			for _, doc := range docs {
				raw, err := base64.StdEncoding.DecodeString(doc.(map[string]any)["image_base64"].(string))
				if err != nil {
					t.Fatal(err)
				}
				seen[raw[len(raw)-1]] = true
			}
			if len(docs) != budget || len(seen) != budget {
				t.Fatalf("VLM saw %d documents / %d records, want %d distinct records", len(docs), len(seen), budget)
			}

			cutoffReq := *req
			cutoff := strings.TrimSuffix(string(req.Configuration), "}") +
				`,"relevance_floor":5,"relevance_cutoff_conf":-30,"relevance_cutoff_min_keep":1,"abstention_logit_floor":-8,"abstention_carz_floor":20,
				"rerank_visual_protect_tau":1,"rerank_photo_weight":0.75,"rerank_photo_rich_runes":80,"entity_gate_proximity":0.35,
				"rerank_bimodal_div_lambda":0.2,"genre_prior_weight":0.35,"rerank_multimodal_skip_4b_margin":10`
			cutoffReq.Configuration = json.RawMessage(cutoff + "}")
			prefix := rankIDs(run(cutoffReq))
			if len(prefix) == 0 || len(prefix) >= count {
				t.Fatalf("composition fixture needs a short anchored result, got %v", prefix)
			}
			cutoffReq.Configuration = json.RawMessage(cutoff + `,"relevance_cutoff_fill":true,"relevance_fill_min_prefix":1,"relevance_fill_min_score":-30}`)
			want := append(slices.Clone(prefix), slices.DeleteFunc(slices.Clone(fast), func(id string) bool {
				return slices.Contains(prefix, id)
			})...)
			if got := rankIDs(run(cutoffReq)); !slices.Equal(got, want) {
				t.Fatalf("expected anchored prefix followed by remaining fast candidates: got %v, want %v", got, want)
			}

			flat.Store(true)
			if got := rankIDs(run(*req)); !slices.Equal(got, fast) {
				t.Fatalf("flat VLM margins changed fused order: deep %v, fast %v", got, fast)
			}

			text := quivrplugin.Candidate{
				RecordID: "text-record", SegmentID: "text-segment", PartKey: "body",
				Modality: "text", Text: "A report about harbour cranes.", Score: 0.85,
			}
			fillOnly := json.RawMessage(strings.TrimSuffix(string(baseline), "}") + `,"relevance_cutoff_fill":true}`)
			for _, scope := range [][]string{{"text"}, {"text", "image"}} {
				req.Scope.Modalities = scope
				req.Spaces = append(req.Spaces[:1:1], quivrplugin.SearchSpace{
					ID: "text-space", Role: "served", Indexes: []string{"text"}, QueryModalities: []string{"text"},
				})
				req.Round, req.Served, req.Configuration = 1, nil, fillOnly
				off := run(*req)
				req.Configuration = withPhotoRankBound(fillOnly, bound)
				assertPhotoScopeParity(t, off, run(*req), scope, 1)
				for i, leg := range off.Requests {
					candidates := []quivrplugin.Candidate{text}
					if leg.Space == "sp" {
						candidates = thumbs[:budget]
					}
					req.Served = append(req.Served, quivrplugin.ServedRequest{
						Round: 1, RequestIndex: i, Request: leg, Candidates: candidates,
					})
				}
				req.Round, req.Configuration = 2, fillOnly
				off = run(*req)
				req.Configuration = withPhotoRankBound(fillOnly, bound)
				assertPhotoScopeParity(t, off, run(*req), scope, 2)
			}
		})
	}
}

func withPhotoRankBound(base json.RawMessage, bound int) json.RawMessage {
	return json.RawMessage(string(base[:len(base)-1]) + `,"rerank_photo_rank_bound":` + strconv.Itoa(bound) + "}")
}

func assertPhotoScopeParity(t *testing.T, off, on *quivrplugin.SearchAnswer, scope []string, round int) {
	t.Helper()
	before, err := json.Marshal(off)
	if err != nil {
		t.Fatal(err)
	}
	after, err := json.Marshal(on)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("scope %v round %d differs with anchor enabled\noff %s\non  %s", scope, round, before, after)
	}
}

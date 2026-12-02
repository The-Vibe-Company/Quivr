package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestStage2ConfigDefaultsUseLiteralKeys(t *testing.T) {
	cfg, err := readConfig(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	const wantInstruction = "Given a newsroom search query, judge whether the news article or news photo (described by its caption and metadata) directly answers or illustrates the query"
	if cfg.RerankInstruction != wantInstruction || cfg.RerankMaxDocChars != 2000 || cfg.RerankPhotoMaxChars != 800 ||
		cfg.RerankConfidenceGateLo != -2.2 || cfg.RerankConfidenceGateHi != 2.2 ||
		cfg.RerankDepthPolicy != "fixed" || cfg.RerankVisualMode != "rerank_all" || cfg.RerankProgressiveSkipVLText ||
		cfg.RerankBimodalDivLambda != 0 || cfg.RerankBimodalGapLogits != 6.5 || cfg.RerankBimodalFloorLogits != -5.5 {
		t.Fatalf("unexpected Stage-2 defaults: %+v", cfg)
	}
	override, err := readConfig(json.RawMessage(`{"rerank_visual_mode":"preserve_rank","rerank_photo_max_chars":600,"rerank_confidence_gate_lo":-1,"rerank_confidence_gate_hi":1,"rerank_depth_policy":"map_fast",
		"rerank_bimodal_div_lambda":0.4,"rerank_bimodal_gap_logits":5,"rerank_bimodal_floor_logits":-3}`))
	if err != nil {
		t.Fatal(err)
	}
	if override.RerankVisualMode != "preserve_rank" || override.RerankPhotoMaxChars != 600 ||
		override.RerankConfidenceGateLo != -1 || override.RerankConfidenceGateHi != 1 || override.RerankDepthPolicy != "map_fast" ||
		override.RerankBimodalDivLambda != 0.4 || override.RerankBimodalGapLogits != 5 || override.RerankBimodalFloorLogits != -3 {
		t.Fatalf("explicit overrides were not honored: %+v", override)
	}
	for _, policy := range []string{"joint_15_20", "probe_cv"} {
		if got, err := readConfig(json.RawMessage(`{"rerank_depth_policy":"` + policy + `"}`)); err != nil || got.RerankDepthPolicy != policy {
			t.Fatalf("rerank_depth_policy %q: got %q, err %v", policy, got.RerankDepthPolicy, err)
		}
	}
	for name, raw := range map[string]string{
		"lambda_hi":  `{"rerank_bimodal_div_lambda":5.5}`,
		"lambda_lo":  `{"rerank_bimodal_div_lambda":-1}`,
		"gap_hi":     `{"rerank_bimodal_gap_logits":31}`,
		"floor_lo":   `{"rerank_bimodal_floor_logits":-31}`,
		"depth":      `{"rerank_depth_policy":"map_turbo"}`,
		"photo_low":  `{"rerank_photo_max_chars":199}`,
		"photo_high": `{"rerank_photo_max_chars":4001}`,
	} {
		if _, err := readConfig(json.RawMessage(raw)); err == nil {
			t.Fatalf("%s: expected invalid_configuration for %s", name, raw)
		}
	}
}

func TestPhotoSurrogateReservesMetadataBudget(t *testing.T) {
	photo := func(caption string) *recordBundle {
		return &recordBundle{
			RecordID:   "rec_p",
			Title:      "Harbour cranes at dusk",
			BestSeg:    quivrplugin.Candidate{SegmentID: "img_p", RecordID: "rec_p", Modality: "image", Text: caption},
			HasBestSeg: true,
			Modality:   "image",
			CommonMetadata: &quivrplugin.CommonMetadata{
				Place:       []string{"Marseille"},
				Country:     []string{"France"},
				PublishedAt: "2026-03-14T18:30:00Z",
				Subjects:    []string{strings.Repeat("distractor topic ", 30)},
				Author:      []string{"Staff Photographer"},
			},
		}
	}

	// Short caption: title and caption intact, then metadata in order; the
	// oversized topics line is capped at maxChars/8 runes so [AUTHOR] survives.
	short := photo("Trawlers moored beside gantry cranes.")
	got, ok := buildPhotoSurrogate(short, 400)
	if !ok || len([]rune(got)) > 400 {
		t.Fatalf("surrogate exceeds 400 runes: ok=%v len=%d", ok, len([]rune(got)))
	}
	wantPrefix := "[TITLE] Harbour cranes at dusk\n[CAPTION] Trawlers moored beside gantry cranes.\n[LOCATION] Marseille, France\n[DATE] 2026-03-14\n[TOPICS] distractor topic"
	if !strings.HasPrefix(got, wantPrefix) || !strings.HasSuffix(got, "\n[AUTHOR] Staff Photographer") {
		t.Fatalf("section order or content changed:\ngot:\n%s", got)
	}

	// Long caption: only the caption is truncated; every metadata line survives.
	for _, maxChars := range []int{400, 800} {
		long := photo(strings.Repeat("Detailed photographic description of harbour activity. ", 40))
		got, ok = buildPhotoSurrogate(long, maxChars)
		if !ok || len([]rune(got)) > maxChars {
			t.Fatalf("surrogate exceeds %d runes: ok=%v len=%d", maxChars, ok, len([]rune(got)))
		}
		if !strings.HasPrefix(got, "[TITLE] Harbour cranes at dusk\n[CAPTION] Detailed photographic") {
			t.Fatalf("long caption must keep title and caption:\n%s", got)
		}
		for _, sec := range []string{"\n[LOCATION] Marseille, France", "\n[DATE] 2026-03-14", "\n[TOPICS] distractor", "\n[AUTHOR] Staff Photographer"} {
			if !strings.Contains(got, sec) {
				t.Fatalf("maxChars=%d: long caption wiped %q:\n%s", maxChars, sec, got)
			}
		}
	}

	// buildRerankDoc applies the photo cap to photos only; text keeps its own cap
	// and a photo cap never exceeds the cap in force.
	long := photo(strings.Repeat("Detailed photographic description of harbour activity. ", 40))
	if doc := buildRerankDoc(long, 2000, 400, false); len([]rune(doc)) > 400 {
		t.Fatalf("photo doc must honor rerank_photo_max_chars, got %d runes", len([]rune(doc)))
	}
	if doc := buildRerankDoc(long, 300, 400, false); len([]rune(doc)) > 300 {
		t.Fatalf("photo doc must not exceed the text cap, got %d runes", len([]rune(doc)))
	}
	article := &recordBundle{
		RecordID:   "rec_t",
		Title:      "Port tariff update",
		BestSeg:    quivrplugin.Candidate{SegmentID: "txt", RecordID: "rec_t", PartKey: "body", Modality: "text", Text: strings.Repeat("Freight tariffs were revised. ", 60)},
		HasBestSeg: true,
		Modality:   "text",
	}
	if n := len([]rune(buildRerankDoc(article, 2000, 400, false))); n <= 400 || n > 2000 {
		t.Fatalf("text doc must keep its 2000-char cap independent of the photo cap, got %d runes", n)
	}
}

func TestGatedZBlend(t *testing.T) {
	const w, lo, hi = 0.9, -2.2, 2.2
	base := []float64{3, 2, 1}
	cases := []struct {
		name   string
		logits []float64
		wantWQ float64
	}{
		{"confident: max above hi keeps full weight", []float64{4, 0, -1}, w},
		{"at hi keeps full weight", []float64{2.2, 0, -1}, w},
		{"unsure: max at lo falls back to Stage-1", []float64{-2.2, -3, -4}, 0},
		{"unsure: max below lo falls back to Stage-1", []float64{-5, -6, -7}, 0},
		{"midpoint scales to half weight", []float64{0, -1, -2}, 0.5 * w},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, wq := gatedZBlend(tc.logits, base, w, lo, hi)
			if math.Abs(wq-tc.wantWQ) > 1e-12 {
				t.Fatalf("wq = %v, want %v", wq, tc.wantWQ)
			}
			zr, zb := zScores(tc.logits), zScores(base)
			for i := range got {
				if want := tc.wantWQ*zr[i] + (1-tc.wantWQ)*zb[i]; math.Abs(got[i]-want) > 1e-12 {
					t.Fatalf("blend[%d] = %v, want %v", i, got[i], want)
				}
			}
		})
	}
	// Disabled gate (hi <= lo) keeps the configured weight whatever the confidence.
	for _, g := range [][2]float64{{1, 1}, {2, -2}} {
		if _, wq := gatedZBlend([]float64{-9, -10}, []float64{1, 0}, w, g[0], g[1]); wq != w {
			t.Fatalf("gate lo=%v hi=%v must be disabled, got wq=%v", g[0], g[1], wq)
		}
	}
}

// tei is a fake TEI reranker that records every request and scores documents
// with a caller-provided function of the document text.
type tei struct {
	mu       sync.Mutex
	requests [][]string
	instr    []string
	failFrom int // fail the Nth request (1-based) and later ones; 0 never fails
	score    func(doc string, idx int) float64
	srv      *httptest.Server
}

var docIDPattern = regexp.MustCompile(`[TP]\d{3}`)

func newTEI(t *testing.T, score func(doc string, idx int) float64) *tei {
	t.Helper()
	f := &tei{score: score}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Texts       []string `json:"texts"`
			Instruction string   `json:"instruction"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.requests = append(f.requests, body.Texts)
		f.instr = append(f.instr, body.Instruction)
		n := len(f.requests)
		f.mu.Unlock()
		if f.failFrom > 0 && n >= f.failFrom {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		out := make([]map[string]any, len(body.Texts))
		for i, doc := range body.Texts {
			out[i] = map[string]any{"index": i, "score": 0.5, "raw_score": f.score(doc, i)}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// ids returns the record IDs sent in request n (0-based), in document order.
func (f *tei) ids(n int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.requests[n]))
	for i, d := range f.requests[n] {
		out[i] = docIDPattern.FindString(d)
	}
	return out
}

func (f *tei) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func isPhotoDoc(doc string) bool { return strings.Contains(doc, "[CAPTION]") }

// intentScore makes documents of the winning modality confident and the others not.
func intentScore(photoWins bool) func(string, int) float64 {
	return func(doc string, _ int) float64 {
		if isPhotoDoc(doc) == photoWins {
			return 4
		}
		return -3
	}
}

// poolRequest builds a deep request over a Stage-1 pool whose rank order is the
// layout string ('T' = text article, 'P' = photo), e.g. "TTP" ranks text, text,
// photo. Documents are named T000.., P000.. by rank within their modality.
func poolRequest(endpoint, cfgExtra, layout string, scope []string, limit int) *quivrplugin.SearchRequest {
	var texts, photos []quivrplugin.Candidate
	nt, np := 0, 0
	for pos, kind := range layout {
		score := 0.99 - 0.004*float64(pos)
		if kind == 'T' {
			id := fmt.Sprintf("T%03d", nt)
			nt++
			texts = append(texts, quivrplugin.Candidate{SegmentID: id, RecordID: "rec_" + id, PartKey: "body", Start: 0, Title: id, Text: "Newsroom dispatch " + id + " about harbour cranes.", Modality: "text", Score: score})
		} else {
			id := fmt.Sprintf("P%03d", np)
			np++
			photos = append(photos, quivrplugin.Candidate{SegmentID: id, RecordID: "rec_" + id, PartKey: "photo", Title: id, Text: "Photo " + id + " showing harbour cranes.", Modality: "image", Score: score})
		}
	}
	var served []quivrplugin.ServedRequest
	if len(texts) > 0 {
		served = append(served, quivrplugin.ServedRequest{Round: 1, RequestIndex: len(served), Request: quivrplugin.CandidateRequest{Primitive: quivrplugin.PrimitiveNearVector, QueryText: "harbour cranes", Space: "sp", K: 100}, Candidates: texts})
	}
	if len(photos) > 0 {
		served = append(served, quivrplugin.ServedRequest{Round: 1, RequestIndex: len(served), Request: quivrplugin.CandidateRequest{Primitive: quivrplugin.PrimitiveNearVector, QueryText: "harbour cranes", Space: "sp", K: 50, Filter: &quivrplugin.CandidateFilter{Modalities: []string{"image"}}}, Candidates: photos})
	}
	cfg := fmt.Sprintf(`{"rerank_endpoint":%q,"modality_calibration":"none","rerank_parallel_requests":1,"dense_view_mode":"none","lexical_view_mode":"none","title_lead_weight":0,"passage_ratio_weight":0,"passage_support_weight":0,"metadata_overlap_weight":0,"date_alignment_weight":0%s}`, endpoint, cfgExtra)
	req := &quivrplugin.SearchRequest{
		Profile:       "deep",
		Round:         2,
		Limit:         limit,
		Configuration: json.RawMessage(cfg),
		Spaces:        []quivrplugin.SearchSpace{{ID: "sp", Role: "served", Indexes: []string{"text", "image"}, QueryModalities: []string{"text", "image"}}},
		Served:        served,
	}
	req.Query.Text = "harbour cranes"
	req.Query.Mode = "semantic"
	req.Scope.Modalities = scope
	return req
}

func rankIDs(ans *quivrplugin.SearchAnswer) []string {
	ids := make([]string, len(ans.Ranking))
	for i, h := range ans.Ranking {
		ids[i] = h.SegmentID
	}
	return ids
}

// idRange lists prefix000..prefix(n-1).
func idRange(prefix string, from, to int) []string {
	var out []string
	for i := from; i < to; i++ {
		out = append(out, fmt.Sprintf("%s%03d", prefix, i))
	}
	return out
}

func sortedCopy(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return out
}

// stage1IDs lists the document IDs of a poolRequest layout in Stage-1 order.
func stage1IDs(layout string) []string {
	var out []string
	nt, np := 0, 0
	for _, kind := range layout {
		if kind == 'T' {
			out = append(out, fmt.Sprintf("T%03d", nt))
			nt++
		} else {
			out = append(out, fmt.Sprintf("P%03d", np))
			np++
		}
	}
	return out
}

func TestMapProgressiveDepthBudgetsAndIntent(t *testing.T) {
	probeMixed := slices.Concat(idRange("T", 0, 5), idRange("P", 0, 5))
	// A 3:1 text-heavy and a 1:4 photo-heavy pool keep every budget satisfiable
	// inside the Stage-1 top 50.
	textHeavy := strings.Repeat("TTTP", 25)
	photoHeavy := strings.Repeat("PPPPT", 20)
	cases := []struct {
		name      string
		policy    string
		layout    string
		scope     []string
		photoWins bool
		wantTotal []string // every scored document, sorted by id
		wantProbe []string
	}{
		{"safe mixed text intent", "map_safe", textHeavy, nil, false, slices.Concat(idRange("T", 0, 25), idRange("P", 0, 10)), probeMixed},
		{"safe mixed photo intent", "map_safe", photoHeavy, nil, true, slices.Concat(idRange("T", 0, 10), idRange("P", 0, 40)), probeMixed},
		{"fast mixed text intent", "map_fast", textHeavy, nil, false, slices.Concat(idRange("T", 0, 30), idRange("P", 0, 10)), probeMixed},
		{"fast mixed photo intent", "map_fast", photoHeavy, nil, true, slices.Concat(idRange("T", 0, 5), idRange("P", 0, 15)), probeMixed},
		{"safe text scope", "map_safe", strings.Repeat("T", 80), []string{"text"}, false, idRange("T", 0, 45), idRange("T", 0, 10)},
		{"fast text scope", "map_fast", strings.Repeat("T", 80), []string{"text"}, false, idRange("T", 0, 50), idRange("T", 0, 10)},
		{"safe photo scope", "map_safe", strings.Repeat("P", 80), []string{"image"}, true, idRange("P", 0, 30), idRange("P", 0, 10)},
		{"fast photo scope", "map_fast", strings.Repeat("P", 80), []string{"image"}, true, idRange("P", 0, 20), idRange("P", 0, 10)},
	}
	for _, tc := range cases {
		tc.wantTotal, tc.wantProbe = sortedCopy(tc.wantTotal), sortedCopy(tc.wantProbe)
		t.Run(tc.name, func(t *testing.T) {
			f := newTEI(t, intentScore(tc.photoWins))
			// Limit 60 with the Recall Band off exposes the scored-above-tail order.
			req := poolRequest(f.srv.URL, fmt.Sprintf(`,"rerank_depth_policy":%q,"rerank_band_end":0`, tc.policy), tc.layout, tc.scope, 60)
			ans, err := retriever{client: f.srv.Client()}.Search(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if f.count() != 2 {
				t.Fatalf("expected exactly 2 reranker requests, got %d", f.count())
			}
			probe, extend := f.ids(0), f.ids(1)
			if got := sortedCopy(probe); !slices.Equal(got, tc.wantProbe) {
				t.Fatalf("probe = %v, want %v", got, tc.wantProbe)
			}
			// Each request lists its documents in Stage-1 order.
			stage1 := stage1IDs(tc.layout)
			for _, ids := range [][]string{probe, extend} {
				if !slices.IsSortedFunc(ids, func(a, b string) int { return slices.Index(stage1, a) - slices.Index(stage1, b) }) {
					t.Fatalf("documents not in Stage-1 order: %v", ids)
				}
			}
			for _, id := range extend {
				if slices.Contains(probe, id) {
					t.Fatalf("probe document %s was scored twice", id)
				}
			}
			got := sortedCopy(slices.Concat(probe, extend))
			if !slices.Equal(got, tc.wantTotal) {
				t.Fatalf("scored set = %v\nwant       %v", got, tc.wantTotal)
			}
			// The scored union ranks above every unscored Stage-1 tail document.
			ranked := rankIDs(ans)
			if head := sortedCopy(ranked[:len(tc.wantTotal)]); !slices.Equal(head, tc.wantTotal) {
				t.Fatalf("top %d hits must be the scored union, got %v", len(tc.wantTotal), ranked)
			}
			var wantTail []string
			for _, id := range stage1 {
				if !slices.Contains(tc.wantTotal, id) {
					wantTail = append(wantTail, id)
				}
			}
			if tail := ranked[len(tc.wantTotal):]; !slices.Equal(tail, wantTail[:len(tail)]) {
				t.Fatalf("unscored tail must keep Stage-1 order:\ngot  %v\nwant %v", tail, wantTail)
			}
		})
	}
}

func TestMapProgressiveProbeShapeAndSkippedExtension(t *testing.T) {
	// A pool the probe fully covers needs only one request.
	f := newTEI(t, intentScore(false))
	req := poolRequest(f.srv.URL, `,"rerank_depth_policy":"map_safe"`, "TPTPTP", nil, 10)
	if _, err := (retriever{client: f.srv.Client()}).Search(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if f.count() != 1 {
		t.Fatalf("expected 1 request when the probe covers the pool, got %d", f.count())
	}

	// Recall Band: with a limit above rerank_band_start the band documents ride in
	// the extension request, never in a third one; at or below it they are gated.
	for _, tc := range []struct {
		limit, wantExtend int
	}{{30, 25}, {80, 25 + 45}} {
		f := newTEI(t, intentScore(false))
		req := poolRequest(f.srv.URL, `,"rerank_depth_policy":"map_safe"`, strings.Repeat("TTTP", 25), nil, tc.limit)
		if _, err := (retriever{client: f.srv.Client()}).Search(context.Background(), req); err != nil {
			t.Fatal(err)
		}
		if f.count() != 2 || len(f.ids(1)) != tc.wantExtend {
			t.Fatalf("limit %d: requests=%d extension docs=%d, want 2 and %d", tc.limit, f.count(), len(f.ids(1)), tc.wantExtend)
		}
	}
}

func TestMapProgressiveExtensionFailureFallsBackToProbe(t *testing.T) {
	layout := strings.Repeat("TTTP", 25)
	probe := sortedCopy(slices.Concat(idRange("T", 0, 5), idRange("P", 0, 5)))

	f := newTEI(t, intentScore(false))
	f.failFrom = 2
	req := poolRequest(f.srv.URL, `,"rerank_depth_policy":"map_safe","rerank_band_end":0`, layout, nil, 60)
	ans, err := retriever{client: f.srv.Client()}.Search(context.Background(), req)
	if err != nil {
		t.Fatalf("fallback_on_error must absorb an extension failure: %v", err)
	}
	if f.count() != 2 {
		t.Fatalf("expected the failed extension to be the 2nd and last request, got %d", f.count())
	}
	if head := sortedCopy(rankIDs(ans)[:len(probe)]); !slices.Equal(head, probe) {
		t.Fatalf("probe documents must rank first on extension failure, got %v", rankIDs(ans))
	}
	if !strings.Contains(ans.Ranking[0].Explanation, "fallback=extend_error") {
		t.Fatalf("expected the degraded explanation to name the failure, got %q", ans.Ranking[0].Explanation)
	}

	// Without fallback the failure surfaces as a retryable error.
	f = newTEI(t, intentScore(false))
	f.failFrom = 2
	req = poolRequest(f.srv.URL, `,"rerank_depth_policy":"map_safe","fallback_on_error":false`, layout, nil, 60)
	if _, err := (retriever{client: f.srv.Client()}).Search(context.Background(), req); err == nil {
		t.Fatal("expected an error when the extension fails and fallback_on_error is false")
	}

	// A failing probe degrades to the pure Stage-1 order after a single request.
	f = newTEI(t, intentScore(false))
	f.failFrom = 1
	req = poolRequest(f.srv.URL, `,"rerank_depth_policy":"map_safe","rerank_band_end":0`, layout, nil, 12)
	ans, err = retriever{client: f.srv.Client()}.Search(context.Background(), req)
	if err != nil || f.count() != 1 {
		t.Fatalf("probe failure: err=%v requests=%d, want nil and 1", err, f.count())
	}
	if got := rankIDs(ans); !slices.Equal(got[:4], []string{"T000", "T001", "T002", "P000"}) {
		t.Fatalf("expected Stage-1 order after a probe failure, got %v", got)
	}
}

func TestRerankConfidenceGateAndInstructionEndToEnd(t *testing.T) {
	layout := strings.Repeat("T", 8)
	// The reranker prefers later documents; only a confident one may override Stage-1.
	run := func(offset float64) ([]string, *tei) {
		f := newTEI(t, func(_ string, idx int) float64 { return offset + 0.1*float64(idx) })
		req := poolRequest(f.srv.URL, `,"rerank_band_end":0`, layout, []string{"text"}, 8)
		ans, err := retriever{client: f.srv.Client()}.Search(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		return rankIDs(ans), f
	}
	unsure, f := run(-6)
	if unsure[0] != "T000" || unsure[7] != "T007" {
		t.Fatalf("a reranker unsure of everything (max logit <= -2.2) must keep the Stage-1 order, got %v", unsure)
	}
	if got := f.instr[0]; !strings.HasPrefix(got, "Given a newsroom search query, judge whether the news article or news photo") {
		t.Fatalf("default instruction was not forwarded, got %q", got)
	}
	confident, _ := run(3)
	if confident[0] != "T007" {
		t.Fatalf("a confident reranker must override Stage-1, got %v", confident)
	}
}

func TestRerankVisualModeDefaultsToRerankAll(t *testing.T) {
	// One pure-visual photo (no caption) among articles: the default reranks it
	// with the rest, while an explicit preserve_rank still pins it.
	build := func(cfgExtra string) (*tei, *quivrplugin.SearchRequest) {
		f := newTEI(t, func(string, int) float64 { return 3 })
		req := poolRequest(f.srv.URL, cfgExtra, "TTT", nil, 10)
		req.Served = append(req.Served, quivrplugin.ServedRequest{
			Round: 1, RequestIndex: 1,
			Request:    quivrplugin.CandidateRequest{Primitive: quivrplugin.PrimitiveNearVector, QueryText: "harbour cranes", Space: "sp", K: 50, Filter: &quivrplugin.CandidateFilter{Modalities: []string{"image"}}},
			Candidates: []quivrplugin.Candidate{{SegmentID: "P900", RecordID: "rec_P900", PartKey: "photo", Modality: "image", Score: 0.9}},
		})
		return f, req
	}
	f, req := build(``)
	if _, err := (retriever{client: f.srv.Client()}).Search(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if got := len(f.ids(0)); f.count() != 1 || got != 4 {
		t.Fatalf("default rerank_all must send all 4 documents in one request, got requests=%d docs=%d", f.count(), got)
	}
	f, req = build(`,"rerank_visual_mode":"preserve_rank"`)
	if _, err := (retriever{client: f.srv.Client()}).Search(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if got := len(f.ids(0)); f.count() != 1 || got != 3 {
		t.Fatalf("explicit preserve_rank must keep the pure-visual photo out of the request, got requests=%d docs=%d", f.count(), got)
	}
}

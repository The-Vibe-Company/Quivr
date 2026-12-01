package plugin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

var testThumb = []byte{0xFF, 0xD8, 0xFF, 0xE0, 'j', 'p', 'e', 'g'}

func photoBundle(i int, thumb bool, score float64) *recordBundle {
	id := fmt.Sprintf("P%03d", i)
	b := &recordBundle{
		RecordID:   "rec_" + id,
		BestSeg:    quivrplugin.Candidate{SegmentID: id, RecordID: "rec_" + id, PartKey: "image", Modality: "image", Text: "Photo " + id + " caption."},
		HasBestSeg: true,
		Modality:   "image",
		FinalScore: score,
	}
	if thumb {
		b.Thumbnail = &quivrplugin.CandidateThumbnail{MediaType: "image/jpeg", Data: append([]byte(nil), append(testThumb, byte(i))...)}
	}
	return b
}

// mmServer is a fake /v1/rerank-multimodal endpoint scoring each document by
// the last byte of its image (the photo index) through score.
type mmServer struct {
	srv      *httptest.Server
	mu       sync.Mutex
	bodies   []map[string]any
	status   int
	delay    time.Duration
	score    func(photo int) float64
	authSeen []string
	// weakImageOnly mimics an endpoint deployed with
	// MM_WEAK_CAPTION_IMAGE_ONLY=on: when the request opts in with
	// weak_caption_image_only, weak_caption documents report mode
	// "image_only". Documents without text report "image".
	weakImageOnly bool
	// noModes mimics an older endpoint whose results carry no mode.
	noModes bool
}

func newMMServer(t *testing.T, score func(photo int) float64) *mmServer {
	t.Helper()
	m := &mmServer{score: score, status: http.StatusOK}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		m.mu.Lock()
		m.bodies = append(m.bodies, body)
		m.authSeen = append(m.authSeen, r.Header.Get("Authorization"))
		status, delay, weakImageOnly, noModes := m.status, m.delay, m.weakImageOnly, m.noModes
		m.mu.Unlock()
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		if status != http.StatusOK {
			http.Error(w, "unavailable", status)
			return
		}
		docs, _ := body["documents"].([]any)
		out := make([]map[string]any, len(docs))
		for i, d := range docs {
			doc := d.(map[string]any)
			raw, _ := base64.StdEncoding.DecodeString(doc["image_base64"].(string))
			margin := m.score(int(raw[len(raw)-1]))
			out[i] = map[string]any{"index": i, "score": 0.5, "raw_score": margin}
			if !noModes {
				out[i]["mode"] = "image_text"
				if text, _ := doc["text"].(string); text == "" {
					out[i]["mode"] = "image"
				} else if weakImageOnly && body["weak_caption_image_only"] == true && doc["weak_caption"] == true {
					out[i]["mode"] = "image_only"
				}
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

// applyMultimodalMargins applies margins without any image-only photo, as a
// response without modes from text-carrying documents would.
func applyMultimodalMargins(cfg configuration, scored []*recordBundle, scores []float64, margins map[*recordBundle]float64) int {
	return applyMultimodalResult(cfg, scored, scores, multimodalResult{margins: margins})
}

func (m *mmServer) calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.bodies)
}

func mmConfig(t *testing.T, textURL, mmURL string, extra string) configuration {
	t.Helper()
	raw := fmt.Sprintf(`{"rerank_endpoint":%q,"rerank_parallel_requests":1,"rerank_band_start":0,"rerank_band_end":0,"rerank_top_k":30%s}`, textURL, extra)
	if mmURL != "" {
		raw = strings.TrimSuffix(raw, "}") + fmt.Sprintf(`,"rerank_multimodal_endpoint":%q}`, mmURL)
	}
	cfg, err := readConfig(json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestMultimodalConfigDefaultsAndBounds(t *testing.T) {
	cfg, err := readConfig(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	deep := &quivrplugin.SearchRequest{Profile: "deep"}
	if cfg.multimodalEnabled() || cfg.thumbnailsFor(deep) != 0 || cfg.RerankMultimodalTopK != 20 ||
		cfg.RerankMultimodalTimeoutMS != 500 || !cfg.multimodalSendCaption() {
		t.Fatalf("unexpected multimodal defaults: %+v", cfg)
	}
	on, err := readConfig(json.RawMessage(`{"rerank_endpoint":"https://gpu.example.invalid/rerank","rerank_multimodal_endpoint":"https://gpu.example.invalid/v1/rerank-multimodal","rerank_multimodal_top_k":30,"rerank_multimodal_timeout_ms":800,"rerank_multimodal_send_caption":false}`))
	if err != nil {
		t.Fatal(err)
	}
	if !on.multimodalEnabled() || on.thumbnailsFor(deep) != 30 || on.RerankMultimodalTimeoutMS != 800 || on.multimodalSendCaption() {
		t.Fatalf("multimodal overrides not honored: %+v", on)
	}
	for name, raw := range map[string]string{
		"top_k_high":   `{"rerank_multimodal_top_k":31}`,
		"top_k_low":    `{"rerank_multimodal_top_k":-1}`,
		"timeout_high": `{"rerank_multimodal_timeout_ms":10001}`,
		"bad_scheme":   `{"rerank_multimodal_endpoint":"ftp://gpu.example.invalid/x"}`,
		"userinfo":     `{"rerank_multimodal_endpoint":"https://user:pw@gpu.example.invalid/x"}`,
		"instruction":  `{"rerank_multimodal_instruction":"` + strings.Repeat("x", 2049) + `"}`,
	} {
		if _, err := readConfig(json.RawMessage(raw)); err == nil {
			t.Fatalf("%s: expected invalid_configuration", name)
		}
	}
}

// Disabled (the default), round-1 requests are byte-identical to before: no
// thumbnails field. Enabled on the deep profile, only the photo legs ask for
// thumbnails, and Image-to-Image (Path A) never does.
func TestRound1ThumbnailsOnlyOnPhotoLegsWhenEnabled(t *testing.T) {
	spaces := []quivrplugin.SearchSpace{{ID: "text-space", Role: "served", QueryModalities: []string{"text"}, Indexes: []string{"text"}},
		{ID: "image-space", QueryModalities: []string{"text", "image"}, Indexes: []string{"image"}}}
	newReq := func(scope []string) *quivrplugin.SearchRequest {
		req := &quivrplugin.SearchRequest{Round: 1, Limit: 10, Spaces: spaces, Profile: "deep"}
		req.Query.Text, req.Query.Mode = "harbour storm", "hybrid"
		req.Scope.Modalities = scope
		return req
	}
	off, _ := readConfig(json.RawMessage(`{}`))
	on, _ := readConfig(json.RawMessage(`{"rerank_endpoint":"https://gpu.example.invalid/rerank","rerank_multimodal_endpoint":"https://gpu.example.invalid/v1/rerank-multimodal","rerank_multimodal_top_k":12}`))
	for _, scope := range [][]string{nil, {"image"}, {"text"}} {
		reqs, err := buildRound1Requests(newReq(scope), off)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(reqs)
		if strings.Contains(string(raw), "thumbnails") {
			t.Fatalf("scope %v: disabled config must not ask for thumbnails: %s", scope, raw)
		}
		reqs, err = buildRound1Requests(newReq(scope), on)
		if err != nil {
			t.Fatal(err)
		}
		photoLegs := 0
		for _, r := range reqs {
			photo := requestFiltersOnlyImage(r) || (isImageOnlyScope(scope) && r.Primitive == quivrplugin.PrimitiveBM25)
			if photo {
				photoLegs++
				if r.Thumbnails != 12 {
					t.Fatalf("scope %v: photo leg %+v must ask for 12 thumbnails", scope, r)
				}
			} else if r.Thumbnails != 0 {
				t.Fatalf("scope %v: text leg %+v must not ask for thumbnails", scope, r)
			}
		}
		if len(scope) == 1 && scope[0] == "text" && photoLegs != 0 {
			t.Fatalf("text-only scope issued %d photo legs", photoLegs)
		}
	}
	img := newReq(nil)
	img.Query.Modality, img.Query.BlobID, img.Query.Text = "image", "blob_1", ""
	reqs, err := buildRound1Requests(img, on)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range reqs {
		if r.Thumbnails != 0 {
			t.Fatalf("Path A must never ask for thumbnails: %+v", r)
		}
	}
}

func TestApplyMultimodalMarginsPerRerankerStandardization(t *testing.T) {
	logit, _ := readConfig(json.RawMessage(`{}`))
	// Photo-only pool in logit space: VLM margins are used as they are.
	photos := []*recordBundle{photoBundle(0, true, 1), photoBundle(1, true, 1), photoBundle(2, true, 1)}
	scores := []float64{1, 2, 3}
	n := applyMultimodalMargins(logit, photos, scores, map[*recordBundle]float64{photos[0]: 7, photos[1]: -4, photos[2]: 0.5})
	if n != 3 || scores[0] != 7 || scores[1] != -4 || scores[2] != 0.5 {
		t.Fatalf("photo-only margins = %v (n=%d)", scores, n)
	}

	// Mixed pool: articles untouched; photos keep the text model's mean and
	// spread but take the VLM's order.
	text := textBundles(2)
	mixed := []*recordBundle{text[0], photos[0], text[1], photos[1], photos[2]}
	scores = []float64{5, 1, -3, 2, 3}
	n = applyMultimodalMargins(logit, mixed, scores, map[*recordBundle]float64{photos[0]: 10, photos[1]: -10, photos[2]: 0})
	if n != 3 || scores[0] != 5 || scores[2] != -3 {
		t.Fatalf("articles must keep their text margins: %v", scores)
	}
	if !(scores[1] > scores[4] && scores[4] > scores[3]) {
		t.Fatalf("photos must follow the VLM order: %v", scores)
	}
	m, sd := meanSD([]float64{scores[1], scores[3], scores[4]})
	wm, wsd := meanSD([]float64{1, 2, 3})
	if math.Abs(m-wm) > 1e-9 || math.Abs(sd-wsd) > 1e-9 {
		t.Fatalf("photo mean/sd = %v/%v, want the text reranker's %v/%v", m, sd, wm, wsd)
	}

	// One photo in a mixed pool, or a flat VLM, keeps the text margins.
	scores = []float64{5, 1}
	if n := applyMultimodalMargins(logit, []*recordBundle{text[0], photos[0]}, scores, map[*recordBundle]float64{photos[0]: 9}); n != 0 || scores[1] != 1 {
		t.Fatalf("single mixed photo must keep its text score, got %v", scores)
	}
	scores = []float64{5, 1, 2}
	if n := applyMultimodalMargins(logit, []*recordBundle{text[0], photos[0], photos[1]}, scores, map[*recordBundle]float64{photos[0]: 1, photos[1]: 1}); n != 0 {
		t.Fatalf("a flat VLM must not overwrite, got %v", scores)
	}
}

func deepReq(text string, scope ...string) *quivrplugin.SearchRequest {
	req := &quivrplugin.SearchRequest{Profile: "deep", Limit: 10}
	req.Query.Text = text
	req.Scope.Modalities = scope
	return req
}

// End to end: a mixed pool sends articles + photos to /rerank (unchanged) and
// only thumbnailed photos to the VLM, which reorders the photos.
func TestDeepRerankMultimodalReordersPhotosAndKeepsArticles(t *testing.T) {
	tei := newTEI(t, func(doc string, _ int) float64 {
		if strings.Contains(doc, "Photo P000") {
			return 4 // the text model likes the first photo's caption best
		}
		if strings.Contains(doc, "Photo P") {
			return 1
		}
		return 2
	})
	mm := newMMServer(t, func(photo int) float64 { return float64(photo) * 3 }) // the VLM prefers later photos
	cfg := mmConfig(t, tei.srv.URL, mm.srv.URL, `,"rerank_multimodal_top_k":3`)
	bundles := append(textBundles(4), photoBundle(0, true, 0.9), photoBundle(1, true, 0.8), photoBundle(2, true, 0.7), photoBundle(3, false, 0.6), photoBundle(4, true, 0.5))
	r := retriever{client: newRerankHTTPClient()}
	out, meta, _, err := r.applyDeepRerankWithState(context.Background(), deepReq("harbour storm"), cfg, time.Now(), bundles, cascadeTierFull, nil)
	if err != nil {
		t.Fatal(err)
	}
	if mm.calls() != 1 || meta.MultimodalDocs != 3 || meta.MultimodalFallback != "" {
		t.Fatalf("calls=%d meta=%+v", mm.calls(), meta)
	}
	body := mm.bodies[0]
	docs := body["documents"].([]any)
	if len(docs) != 3 || body["raw_score"] != true || body["query"] != "harbour storm" ||
		!strings.Contains(body["instruction"].(string), "visual content") {
		t.Fatalf("unexpected VLM request: %v", body)
	}
	for i, d := range docs {
		doc := d.(map[string]any)
		if !strings.Contains(doc["text"].(string), fmt.Sprintf("P%03d", i)) || doc["image_base64"] == "" {
			t.Fatalf("doc %d must carry its caption surrogate and thumbnail: %v", i, doc)
		}
	}
	if len(tei.requests) != 1 || len(tei.requests[0]) != len(bundles) {
		t.Fatalf("the text reranker must still score every document: %v", tei.requests)
	}
	pos := map[string]int{}
	for i, b := range out {
		pos[b.RecordID] = i
		if strings.HasPrefix(b.RecordID, "rec_P") && !strings.Contains(b.Explanation, ",mm") {
			t.Fatalf("explanation %q must record the multimodal rerank", b.Explanation)
		}
	}
	if !(pos["rec_P002"] < pos["rec_P001"] && pos["rec_P001"] < pos["rec_P000"]) {
		t.Fatalf("the VLM must reorder the thumbnailed photos: %v", pos)
	}
	for _, b := range bundles[:4] {
		if b.RerankScore != 2 {
			t.Fatalf("article %s margin = %v, want the text reranker's 2", b.RecordID, b.RerankScore)
		}
	}
	if bundles[7].RerankScore != 1 || bundles[8].RerankScore != 1 {
		t.Fatalf("photos without a thumbnail or beyond top_k keep text margins: %v %v", bundles[7].RerankScore, bundles[8].RerankScore)
	}
}

func TestDeepRerankMultimodalFallsBackToTextMargins(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		status       int
		delay        time.Duration
	}{
		{name: "error", reason: "error", status: http.StatusServiceUnavailable},
		{name: "timeout", reason: "timeout", status: http.StatusOK, delay: 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tei := newTEI(t, func(doc string, idx int) float64 { return float64(-idx) })
			mm := newMMServer(t, func(photo int) float64 { return 100 })
			mm.status, mm.delay = tc.status, tc.delay
			cfg := mmConfig(t, tei.srv.URL, mm.srv.URL, `,"rerank_multimodal_timeout_ms":100`)
			bundles := append(textBundles(3), photoBundle(0, true, 0.5), photoBundle(1, true, 0.4))
			r := retriever{client: newRerankHTTPClient()}
			started := time.Now()
			out, meta, _, err := r.applyDeepRerankWithState(context.Background(), deepReq("harbour"), cfg, started, bundles, cascadeTierFull, nil)
			if err != nil {
				t.Fatal(err)
			}
			if time.Since(started) > time.Second {
				t.Fatalf("a slow VLM must be cut at rerank_multimodal_timeout_ms, took %v", time.Since(started))
			}
			if meta.Fallback || meta.MultimodalFallback != tc.reason || meta.MultimodalDocs != 0 {
				t.Fatalf("meta = %+v", meta)
			}
			for i, b := range bundles {
				if b.RerankScore != float64(-i) {
					t.Fatalf("%s kept margin %v, want the text margin %v", b.RecordID, b.RerankScore, float64(-i))
				}
			}
			if !strings.Contains(out[0].Explanation, "mm_fallback="+tc.reason) {
				t.Fatalf("explanation %q must record the fallback", out[0].Explanation)
			}
		})
	}
}

// Disabled, or for an image query, or with no thumbnails, the VLM is never called
// and results equal the text-only rerank.
func TestDeepRerankMultimodalNeverCalledWhenNotApplicable(t *testing.T) {
	mm := newMMServer(t, func(int) float64 { return 50 })
	run := func(cfg configuration, req *quivrplugin.SearchRequest, bundles []*recordBundle) []string {
		r := retriever{client: newRerankHTTPClient()}
		out, _, _, err := r.applyDeepRerankWithState(context.Background(), req, cfg, time.Now(), bundles, cascadeTierFull, nil)
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]string, len(out))
		for i, b := range out {
			ids[i] = b.RecordID + "|" + b.Explanation
		}
		return ids
	}
	tei := newTEI(t, func(_ string, idx int) float64 { return float64(-idx) })
	mk := func(thumb bool) []*recordBundle {
		return append(textBundles(3), photoBundle(0, thumb, 0.5), photoBundle(1, thumb, 0.4))
	}
	base := run(mmConfig(t, tei.srv.URL, "", ""), deepReq("harbour"), mk(true))
	if got := run(mmConfig(t, tei.srv.URL, mm.srv.URL, ""), deepReq("harbour"), mk(false)); strings.Join(got, ",") != strings.Join(base, ",") {
		t.Fatalf("no thumbnails must equal text-only:\n%v\n%v", got, base)
	}
	img := deepReq("")
	img.Query.Modality, img.Query.BlobID = "image", "blob_1"
	run(mmConfig(t, tei.srv.URL, mm.srv.URL, ""), img, mk(true))
	if mm.calls() != 0 {
		t.Fatalf("the VLM was called %d times", mm.calls())
	}
}

// The thumbnail a photo leg's candidate carries reaches its Record bundle.
func TestBundlesKeepCandidateThumbnails(t *testing.T) {
	cfg, _ := readConfig(json.RawMessage(`{"rerank_multimodal_endpoint":"https://gpu.example.invalid/v1/rerank-multimodal"}`))
	req := &quivrplugin.SearchRequest{Round: 2, Limit: 10}
	req.Query.Text, req.Query.Mode = "harbour storm", "semantic"
	req.Scope.Modalities = []string{"image"}
	thumb := &quivrplugin.CandidateThumbnail{MediaType: "image/jpeg", Data: testThumb}
	visual := []quivrplugin.Candidate{
		{SegmentID: "s1", RecordID: "r1", VersionID: "v1", PartKey: "image", Modality: "image", Text: "Storm over the harbour", Score: 0.9, Thumbnail: thumb},
		{SegmentID: "s2", RecordID: "r2", VersionID: "v2", PartKey: "image", Modality: "image", Text: "Quay", Score: 0.8},
	}
	bundles, _ := fuseAndScoreWithVisual(req, cfg, nil, visual, nil, nil)
	byID := map[string]*recordBundle{}
	for _, b := range bundles {
		byID[b.BestSeg.RecordID] = b
	}
	if byID["r1"] == nil || byID["r1"].Thumbnail != thumb || byID["r2"] == nil || byID["r2"].Thumbnail != nil {
		t.Fatalf("bundle thumbnails not propagated: %+v", byID)
	}
}

func TestMultimodalRequestGoldens(t *testing.T) {
	const flags = `,"rerank_multimodal_weak_caption":true,"rerank_multimodal_aspects":true`
	off := mmConfig(t, "https://text.example.invalid/rerank", "https://mm.example.invalid/v1/rerank-multimodal", "")
	cfg := mmConfig(t, "https://text.example.invalid/rerank", "https://mm.example.invalid/v1/rerank-multimodal", flags)
	const instruction = `"instruction":"Given a news photo search query, judge whether the photo (its visual content and, when present, its caption and metadata) directly illustrates the query"`
	for _, tc := range []struct {
		name, query string
		cfg         configuration
		captions    []string
		want        string
	}{
		{
			// No entity aspect and no weak caption: no aspects, aspect_verify or
			// weak_caption keys; only the request-level image-only opt-in.
			name: "without aspects", query: "harbour storm", cfg: cfg,
			captions: []string{"Storm waves hit the harbour wall at night, flooding the quay and the old fish market."},
			want:     `{"query":"harbour storm",` + instruction + `,"documents":[{"text":"[CAPTION] Storm waves hit the harbour wall at night, flooding the quay and the old fish market.","image_base64":"/9j/4GpwZWcA"}],"raw_score":true,"weak_caption_image_only":true}`,
		},
		{
			// Flags off (the default): the pre-handshake body, byte for byte.
			name: "without aspects, flags off", query: "harbour storm", cfg: off,
			captions: []string{"Storm waves hit the harbour wall at night, flooding the quay and the old fish market."},
			want:     `{"query":"harbour storm",` + instruction + `,"documents":[{"text":"[CAPTION] Storm waves hit the harbour wall at night, flooding the quay and the old fish market.","image_base64":"/9j/4GpwZWcA"}],"raw_score":true}`,
		},
		{
			name: "weak caption flagged", query: "harbour storm", cfg: cfg,
			captions: []string{"Storm over the harbour.", "A view."},
			want:     `{"query":"harbour storm",` + instruction + `,"documents":[{"text":"[CAPTION] Storm over the harbour.","image_base64":"/9j/4GpwZWcA"},{"text":"[CAPTION] A view.","image_base64":"/9j/4GpwZWcB","weak_caption":true}],"raw_score":true,"weak_caption_image_only":true}`,
		},
		{
			name: "with aspects", query: "Lena Varga portrait", cfg: cfg,
			captions: []string{"Singer Lena Varga poses for a portrait in her studio.", "A portrait of a fisherman at dawn."},
			want:     `{"query":"Lena Varga portrait",` + instruction + `,"documents":[{"text":"[CAPTION] Singer Lena Varga poses for a portrait in her studio.","image_base64":"/9j/4GpwZWcA"},{"text":"[CAPTION] A portrait of a fisherman at dawn.","image_base64":"/9j/4GpwZWcB"}],"raw_score":true,"aspects":[{"text":"Lena Varga","role":"entity"},{"text":"portrait","role":"descriptor"}],"aspect_verify":true,"weak_caption_image_only":true}`,
		},
		{
			// Without captions there is no text to weigh: no weak flag, aspects still come from the evidence.
			name: "captions off", query: "Lena Varga portrait",
			cfg:      mmConfig(t, "https://text.example.invalid/rerank", "https://mm.example.invalid/v1/rerank-multimodal", `,"rerank_multimodal_send_caption":false`+flags),
			captions: []string{"Singer Lena Varga poses for a portrait.", "A view."},
			want:     `{"query":"Lena Varga portrait",` + instruction + `,"documents":[{"image_base64":"/9j/4GpwZWcA"},{"image_base64":"/9j/4GpwZWcB"}],"raw_score":true,"aspects":[{"text":"Lena Varga","role":"entity"},{"text":"portrait","role":"descriptor"}],"aspect_verify":true}`,
		},
		{
			// Flags off (the default): a weak caption sends no weak_caption key.
			name: "weak caption, flag off", query: "harbour storm", cfg: off,
			captions: []string{"Storm over the harbour.", "A view."},
			want:     `{"query":"harbour storm",` + instruction + `,"documents":[{"text":"[CAPTION] Storm over the harbour.","image_base64":"/9j/4GpwZWcA"},{"text":"[CAPTION] A view.","image_base64":"/9j/4GpwZWcB"}],"raw_score":true}`,
		},
		{
			// Flags off (the default): an entity query sends no aspects key.
			name: "aspects, flag off", query: "Lena Varga portrait", cfg: off,
			captions: []string{"Singer Lena Varga poses for a portrait in her studio.", "A portrait of a fisherman at dawn."},
			want:     `{"query":"Lena Varga portrait",` + instruction + `,"documents":[{"text":"[CAPTION] Singer Lena Varga poses for a portrait in her studio.","image_base64":"/9j/4GpwZWcA"},{"text":"[CAPTION] A portrait of a fisherman at dawn.","image_base64":"/9j/4GpwZWcB"}],"raw_score":true}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			photos := captionedPhotos(tc.captions...)
			raw, err := json.Marshal(buildMultimodalRequest(tc.cfg, tc.query, photos, tc.cfg.multimodalRequestAspects(tc.query, photos)))
			if err != nil {
				t.Fatal(err)
			}
			if string(raw) != tc.want {
				t.Fatalf("request body\n got: %s\nwant: %s", raw, tc.want)
			}
		})
	}
}

func TestWeakPhotoCaption(t *testing.T) {
	query := tokenSetOf("harbour storm")
	long := "Fishermen repair their nets on the quay while the morning ferry leaves for the islands."
	weak := func(b *recordBundle) bool { return weakPhotoCaption(b, query) }
	for caption, want := range map[string]bool{
		"":                        true,  // captionless
		"A view.":                 true,  // short and generic
		"Storm over the harbour.": false, // short but about the query
		"Harbours":                false, // stems match
		long:                      false, // long enough to carry its own evidence
	} {
		if got := weak(captionedPhoto(0, caption)); got != want {
			t.Errorf("weakPhotoCaption(%q) = %v, want %v", caption, got, want)
		}
	}
	// Metadata the endpoint would drop with the caption counts as evidence too.
	tagged := captionedPhoto(0, "A view.")
	tagged.CommonMetadata = &quivrplugin.CommonMetadata{Subjects: []string{"Harbour storm"}}
	if weak(tagged) {
		t.Fatal("a photo whose metadata matches the query must keep its text")
	}
	tagged.CommonMetadata = &quivrplugin.CommonMetadata{Subjects: []string{"Weather"}, PublishedAt: "2024-01-02"}
	if !weak(tagged) {
		t.Fatal("unrelated metadata does not make a generic caption informative")
	}
	// Surrogate labels, the no-caption marker and dates are not evidence.
	for _, q := range []string{"photo caption", "topics author", "harbour 2024"} {
		if !weakPhotoCaption(tagged, tokenSetOf(q)) && q != "harbour 2024" {
			t.Errorf("labels matched query %q", q)
		}
	}
	if !weakPhotoCaption(tagged, tokenSetOf("2024 storm")) || !weakPhotoCaption(captionedPhoto(0, ""), tokenSetOf("photo")) {
		t.Fatal("a date or the no-caption marker must not count as overlap")
	}
}

func TestCallMultimodalRerankerSendsAspects(t *testing.T) {
	mm := newMMServer(t, func(photo int) float64 { return float64(photo) })
	cfg := mmConfig(t, "http://text.example.invalid/rerank", mm.srv.URL, `,"rerank_multimodal_aspects":true`)
	off := mmConfig(t, "http://text.example.invalid/rerank", mm.srv.URL, "")
	r := retriever{client: newRerankHTTPClient()}
	photos := captionedPhotos("Singer Lena Varga poses for a portrait in her studio.", "A portrait of a fisherman at dawn.")
	if a := off.multimodalRequestAspects("Lena Varga portrait", photos); a != nil {
		t.Fatalf("aspects must be opt-in, got %v", a)
	}
	margins, _, err := r.callMultimodalReranker(context.Background(), cfg, "Lena Varga portrait", photos, cfg.multimodalRequestAspects("Lena Varga portrait", photos))
	if err != nil {
		t.Fatal(err)
	}
	if len(margins) != 2 || margins[0] != 0 || margins[1] != 1 {
		t.Fatalf("unexpected margins %v", margins)
	}
	if _, _, err := r.callMultimodalReranker(context.Background(), cfg, "harbour storm", photos, cfg.multimodalRequestAspects("harbour storm", photos)); err != nil {
		t.Fatal(err)
	}
	mm.mu.Lock()
	defer mm.mu.Unlock()
	want := []any{map[string]any{"text": "Lena Varga", "role": "entity"}, map[string]any{"text": "portrait", "role": "descriptor"}}
	if got := mm.bodies[0]["aspects"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("aspects sent = %#v, want %#v", got, want)
	}
	if _, ok := mm.bodies[1]["aspects"]; ok {
		t.Fatalf("a query without an entity aspect must omit the field: %v", mm.bodies[1])
	}
}

func TestMultimodalBridgeIsTheSameScaleForPhotoOnlyAndMixedPools(t *testing.T) {
	const scale, bias = 0.5, -1.0
	vlm := []float64{7, -4, 0.5}
	for _, space := range []string{"logit", "prob"} {
		cfg, err := readConfig(json.RawMessage(fmt.Sprintf(`{"rerank_score_space":%q,"rerank_multimodal_scale":%v,"rerank_multimodal_bias":%v}`, space, scale, bias)))
		if err != nil {
			t.Fatal(err)
		}
		// Affine in both spaces: the bridge is calibrated onto the configured text
		// scale, and "prob" also carries endpoints returning raw logits in score.
		want := make([]float64, len(vlm))
		for i, m := range vlm {
			want[i] = scale*m + bias
		}
		photos := []*recordBundle{photoBundle(0, true, 1), photoBundle(1, true, 1), photoBundle(2, true, 1)}
		margins := map[*recordBundle]float64{photos[0]: vlm[0], photos[1]: vlm[1], photos[2]: vlm[2]}
		text := textBundles(2)
		textScores := map[string][]float64{"logit": {5, -3}, "prob": {0.9, 0.1}}[space]
		for _, pool := range []struct {
			name   string
			scored []*recordBundle
			photo  []int // positions of photos[0..2] in scored
			text   []int // positions of the articles
		}{
			{"photo-only", photos, []int{0, 1, 2}, nil},
			{"mixed", []*recordBundle{text[0], photos[0], text[1], photos[1], photos[2]}, []int{1, 3, 4}, []int{0, 2}},
		} {
			t.Run(space+"/"+pool.name, func(t *testing.T) {
				if !cfg.multimodalReplacesText(len(pool.text) == 0) {
					t.Fatal("a bridged VLM score must replace the text pass")
				}
				scores := make([]float64, len(pool.scored))
				for j, i := range pool.text {
					scores[i] = textScores[j]
				}
				if n := applyMultimodalMargins(cfg, pool.scored, scores, margins); n != len(vlm) {
					t.Fatalf("replaced %d photos, want %d", n, len(vlm))
				}
				for j, i := range pool.photo {
					if math.Abs(scores[i]-want[j]) > 1e-12 {
						t.Fatalf("photo %d = %v, want bridged %v (scores %v)", j, scores[i], want[j], scores)
					}
				}
				for j, i := range pool.text {
					if scores[i] != textScores[j] {
						t.Fatalf("article %d changed to %v", j, scores[i])
					}
				}
			})
		}
	}

	// Without the bridge, a logit photo-only pool still uses raw margins and a
	// probability-space photo-only pool still z-maps onto the text scores.
	for space, wantRaw := range map[string]bool{"logit": true, "prob": false} {
		cfg, err := readConfig(json.RawMessage(fmt.Sprintf(`{"rerank_score_space":%q}`, space)))
		if err != nil {
			t.Fatal(err)
		}
		photos := []*recordBundle{photoBundle(0, true, 1), photoBundle(1, true, 1)}
		scores := []float64{0.2, 0.4}
		applyMultimodalMargins(cfg, photos, scores, map[*recordBundle]float64{photos[0]: 6, photos[1]: -6})
		if raw := scores[0] == 6 && scores[1] == -6; raw != wantRaw {
			t.Fatalf("%s without bridge: scores %v (raw=%v, want raw=%v)", space, scores, raw, wantRaw)
		}
		if !wantRaw && !(scores[0] > scores[1]) {
			t.Fatalf("%s without bridge must follow the VLM order: %v", space, scores)
		}
	}
}

func TestQueryIntegrityPreservesVLMScoresAcrossPools(t *testing.T) {
	tei := newTEI(t, func(_ string, pos int) float64 { return 0.2 + 0.1*float64(pos) })
	mm := newMMServer(t, func(photo int) float64 { return 0.2 + 0.1*float64(photo) })
	r := retriever{client: newRerankHTTPClient()}
	for _, space := range []string{"logit", "prob"} {
		for _, pool := range []string{"image", "mixed", "text"} {
			t.Run(space+"/"+pool, func(t *testing.T) {
				cfg := mmConfig(t, tei.srv.URL, mm.srv.URL, fmt.Sprintf(
					`,"rerank_score_space":%q,"entity_gate_mode":"multi","entity_gate_strength":2,"query_integrity":true`, space))
				bundles := func() []*recordBundle {
					var head []*recordBundle
					if pool != "text" {
						a, b := photoBundle(0, true, 0.9), photoBundle(1, true, 0.8)
						a.BestSeg.Text = "The Aurora summit opens."
						b.BestSeg.Text = "The coastal summit opens."
						head = append(head, a, b)
					}
					if pool != "image" {
						head = append(head,
							&recordBundle{RecordID: "match", Title: "The Aurora summit opens", FinalScore: 0.7},
							&recordBundle{RecordID: "missing", Title: "The coastal summit opens", FinalScore: 0.6})
					}
					return head
				}
				scores := func(cfg configuration) map[string]float64 {
					t.Helper()
					out, meta, _, err := r.applyDeepRerankWithState(context.Background(), deepReq("Aurora summit"), cfg, time.Now(), bundles(), cascadeTierFull, nil)
					if err != nil || meta.Fallback || meta.MultimodalFallback != "" || (pool != "text" && meta.MultimodalDocs != 2) {
						t.Fatalf("could not score the intended pool: meta=%+v err=%v", meta, err)
					}
					result := make(map[string]float64, len(out))
					for _, b := range out {
						result[b.RecordID] = b.FinalScore
					}
					return result
				}
				control := cfg
				control.EntityGateStrength = 0
				want, got := scores(control), scores(cfg)
				for id, before := range want {
					after, ok := got[id]
					if id == "missing" {
						before -= 2
					}
					if !ok || math.Abs(after-before) > 1e-9 {
						t.Errorf("record %s score = %v (present=%v), want %v", id, after, ok, before)
					}
				}
			})
		}
	}
}

package plugin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// champion is the Wave-3 W3_Hero_512QPP setting of the short-caption knobs.
const championShortCaption = `,"rerank_multimodal_scale":5,"rerank_multimodal_bias":-1.9,` +
	`"rerank_multimodal_io_scale":8,"rerank_multimodal_io_bias":0.6,"rerank_multimodal_alpha":0.75,` +
	`"rerank_multimodal_weak_caption":true,"rerank_multimodal_short_cap_io_runes":80,"rerank_multimodal_short_cap_trigger_runes":60,` +
	`"rerank_multimodal_short_cap_trigger_vis_z":0.5,"rerank_captionless_vlm_weight":0.85,"visual_regions":["full","joint"]`

// sigmoidTEI is a fake TEI /rerank endpoint returning score = sigmoid(raw)
// and raw_score = raw, so the "prob" and "logit" score spaces differ.
type sigmoidTEI struct {
	srv  *httptest.Server
	mu   sync.Mutex
	docs [][]string
}

func newSigmoidTEI(t *testing.T, raw func(doc string) float64) *sigmoidTEI {
	t.Helper()
	f := &sigmoidTEI{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Texts []string `json:"texts"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.docs = append(f.docs, body.Texts)
		f.mu.Unlock()
		out := make([]map[string]any, len(body.Texts))
		for i, doc := range body.Texts {
			m := raw(doc)
			out[i] = map[string]any{"index": i, "score": 1 / (1 + math.Exp(-m)), "raw_score": m}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *sigmoidTEI) sent() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, d := range f.docs {
		n += len(d)
	}
	return n
}

// capPhoto is photoBundle i with the given caption ("" = captionless).
func capPhoto(i int, caption string, stage1 float64) *recordBundle {
	b := photoBundle(i, true, stage1)
	b.BestSeg.Text = caption
	return b
}

func TestShortCaptionConfigDefaultsBoundsAndManifest(t *testing.T) {
	cfg, err := readConfig(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.VisualRegions != nil || cfg.RerankMultimodalShortCapIORunes != 0 || cfg.RerankMultimodalShortCapTriggerRunes != 0 ||
		cfg.RerankMultimodalShortCapTriggerVisZ != 0 || cfg.RerankMultimodalIOScale != 0 || cfg.RerankMultimodalIOBias != 0 ||
		cfg.RerankMultimodalAlpha != 1 || cfg.RerankCaptionlessVLMWeight != 0 || cfg.multimodalBlendEnabled() || cfg.multimodalIOBridgeEnabled() {
		t.Fatalf("unexpected short-caption defaults: %+v", cfg)
	}
	champion := strings.Replace(championShortCaption, `"visual_regions":["full","joint"]`, `"visual_regions":["joint","full","visual_full"]`, 1)
	on, err := readConfig(json.RawMessage("{" + strings.TrimPrefix(champion, ",") + "}"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(on.VisualRegions, []string{"joint", "visual_full"}) || !on.multimodalBlendEnabled() || !on.multimodalIOBridgeEnabled() ||
		on.RerankMultimodalShortCapIORunes != 80 || on.RerankMultimodalShortCapTriggerRunes != 60 || on.RerankMultimodalShortCapTriggerVisZ != 0.5 ||
		on.RerankCaptionlessVLMWeight != 0.85 {
		t.Fatalf("champion knobs not honored: %+v", on)
	}
	for name, raw := range map[string]string{
		"region_unknown":       `{"visual_regions":["center"]}`,
		"region_crop":          `{"visual_regions":["full","crop_tl"]}`,
		"region_empty":         `{"visual_regions":[]}`,
		"io_runes_neg":         `{"rerank_multimodal_short_cap_io_runes":-1}`,
		"io_runes_hi":          `{"rerank_multimodal_short_cap_io_runes":4001}`,
		"trigger_runes_hi":     `{"rerank_multimodal_short_cap_trigger_runes":4001}`,
		"trigger_z_hi":         `{"rerank_multimodal_short_cap_trigger_vis_z":10.5}`,
		"io_scale_neg":         `{"rerank_multimodal_scale":5,"rerank_multimodal_io_scale":-1}`,
		"io_scale_hi":          `{"rerank_multimodal_scale":5,"rerank_multimodal_io_scale":31}`,
		"io_bias_hi":           `{"rerank_multimodal_scale":5,"rerank_multimodal_io_scale":1,"rerank_multimodal_io_bias":31}`,
		"io_without_bridge":    `{"rerank_multimodal_io_scale":8}`,
		"alpha_without_bridge": `{"rerank_multimodal_alpha":0.75}`,
		"alpha_hi":             `{"rerank_multimodal_scale":5,"rerank_multimodal_alpha":1.5}`,
		"alpha_neg":            `{"rerank_multimodal_scale":5,"rerank_multimodal_alpha":-0.1}`,
		"weight_hi":            `{"rerank_captionless_vlm_weight":1.1}`,
	} {
		if _, err := readConfig(json.RawMessage(raw)); err == nil {
			t.Fatalf("%s: expected invalid_configuration for %s", name, raw)
		}
	}
	raw, err := os.ReadFile("../quivr-plugin.yaml")
	if err != nil {
		t.Fatal(err)
	}
	manifest := string(raw)
	for _, key := range []string{"visual_regions", "rerank_multimodal_short_cap_io_runes", "rerank_multimodal_short_cap_trigger_runes",
		"rerank_multimodal_short_cap_trigger_vis_z", "rerank_multimodal_io_scale", "rerank_multimodal_io_bias",
		"rerank_multimodal_alpha", "rerank_captionless_vlm_weight"} {
		if !strings.Contains(manifest, "\n      "+key+":\n") {
			t.Fatalf("manifest must declare %s", key)
		}
	}
	if !strings.Contains(manifest, "      rerank_multimodal_alpha:\n        type: number\n        minimum: 0\n        maximum: 1\n        default: 1\n") {
		t.Fatal("manifest must declare rerank_multimodal_alpha with default 1")
	}
}

// Defaults are byte-identical: omitting the knobs, setting them to their
// defaults, and an endpoint reporting (or not) per-document modes all send the
// same VLM request bytes and produce the same scores and order, in both score
// spaces and every pool.
func TestShortCaptionDefaultsByteIdenticalGolden(t *testing.T) {
	explicit := `,"rerank_multimodal_short_cap_io_runes":0,"rerank_multimodal_short_cap_trigger_runes":0,` +
		`"rerank_multimodal_short_cap_trigger_vis_z":0,"rerank_multimodal_io_scale":0,"rerank_multimodal_io_bias":0,` +
		`"rerank_multimodal_alpha":1,"rerank_captionless_vlm_weight":0`
	type run struct {
		order  []string
		scores map[string]float64
		bodies []string
	}
	exec := func(t *testing.T, space, bridge, extra string, noModes bool, pool func() []*recordBundle) run {
		tei := newSigmoidTEI(t, func(doc string) float64 { return float64(len(doc)%7) - 3 })
		mm := newMMServer(t, func(photo int) float64 { return float64(photo%4) - 1.5 })
		mm.weakImageOnly, mm.noModes = true, noModes
		cfg := mmConfig(t, tei.srv.URL, mm.srv.URL, `,"rerank_score_space":"`+space+`","rerank_photo_rich_runes":140`+bridge+extra)
		r := retriever{client: newRerankHTTPClient()}
		out, _, _, err := r.applyDeepRerankWithState(context.Background(), deepReq("harbour storm"), cfg, time.Now(), pool(), cascadeTierFull, nil)
		if err != nil {
			t.Fatal(err)
		}
		res := run{scores: map[string]float64{}}
		for _, b := range out {
			res.order = append(res.order, b.RecordID)
			res.scores[b.RecordID] = b.FinalScore
		}
		mm.mu.Lock()
		for _, body := range mm.bodies {
			raw, _ := json.Marshal(body)
			res.bodies = append(res.bodies, string(raw))
		}
		mm.mu.Unlock()
		return res
	}
	pools := map[string]func() []*recordBundle{
		"mixed": func() []*recordBundle {
			return append(textBundles(3), capPhoto(0, "Harbour at dusk.", 0.9), capPhoto(1, "", 0.8), capPhoto(2, strings.Repeat("A long wire caption about a storm. ", 4), 0.7))
		},
		"photo-only": func() []*recordBundle {
			return []*recordBundle{capPhoto(0, "Harbour at dusk.", 0.9), capPhoto(1, "", 0.8), capPhoto(2, strings.Repeat("A long wire caption about a storm. ", 4), 0.7)}
		},
		"text-only": func() []*recordBundle { return textBundles(4) },
	}
	for _, space := range []string{"logit", "prob"} {
		for _, bridge := range []string{"", `,"rerank_multimodal_scale":5,"rerank_multimodal_bias":-1.9`} {
			for name, pool := range pools {
				t.Run(fmt.Sprintf("%s/bridge=%v/%s", space, bridge != "", name), func(t *testing.T) {
					base := exec(t, space, bridge, "", false, pool)
					for variant, got := range map[string]run{
						"explicit": exec(t, space, bridge, explicit, false, pool),
						"no_modes": exec(t, space, bridge, "", true, pool),
					} {
						if !reflect.DeepEqual(got, base) {
							t.Fatalf("%s differs from omitted defaults:\n got %+v\nwant %+v", variant, got, base)
						}
					}
					if name == "text-only" && len(base.bodies) != 0 {
						t.Fatalf("a text-only pool must never call the VLM: %v", base.bodies)
					}
				})
			}
		}
	}

	// Round 1: without visual_regions every request is byte-identical to the
	// crop-excluding filter it always sent.
	off, _ := readConfig(json.RawMessage(`{}`))
	raw, _ := json.Marshal(off.textToImageVisualFilter())
	if string(raw) != `{"modalities":["image"],"exclude_region_labels":["visual_crop_tl","visual_crop_tr","visual_crop_bl","visual_crop_br"]}` {
		t.Fatalf("default T2I filter changed: %s", raw)
	}
}

func round1Req(scope []string, image bool) *quivrplugin.SearchRequest {
	spaces := []quivrplugin.SearchSpace{{ID: "text-space", Role: "served", QueryModalities: []string{"text"}, Indexes: []string{"text"}},
		{ID: "image-space", Role: "served", QueryModalities: []string{"text", "image"}, Indexes: []string{"image"}}}
	req := &quivrplugin.SearchRequest{Round: 1, Limit: 10, Spaces: spaces, Profile: "deep"}
	req.Query.Text, req.Query.Mode = "harbour storm", "hybrid"
	req.Scope.Modalities = scope
	if image {
		req.Query.Modality, req.Query.BlobID, req.Query.Text = "image", "blob_1", ""
	}
	return req
}

// visual_regions restricts the Text->Image visual legs (photo scope and the
// mixed-scope visual leg) to the listed regions and leaves every other leg,
// including Image->Image, byte-identical.
func TestVisualRegionsFilterT2ILegsOnlyAndLeavesI2IUntouched(t *testing.T) {
	off, _ := readConfig(json.RawMessage(`{}`))
	on, err := readConfig(json.RawMessage(`{"visual_regions":["full","joint"]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		scope []string
		image bool
		t2i   int
	}{
		{"photo-only", []string{"image"}, false, 1},
		{"mixed", nil, false, 1},
		{"text-only", []string{"text"}, false, 0},
		{"image-to-image", nil, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, err := buildRound1Requests(round1Req(tc.scope, tc.image), off)
			if err != nil {
				t.Fatal(err)
			}
			after, err := buildRound1Requests(round1Req(tc.scope, tc.image), on)
			if err != nil {
				t.Fatal(err)
			}
			if len(before) != len(after) {
				t.Fatalf("leg count changed: %d -> %d", len(before), len(after))
			}
			t2i := 0
			for i := range after {
				b, _ := json.Marshal(before[i])
				a, _ := json.Marshal(after[i])
				if after[i].QueryBlobID == "" && after[i].Filter != nil && len(after[i].Filter.ExcludeRegionLabels) == 0 && len(after[i].Filter.RegionLabels) > 0 {
					t2i++
					if !reflect.DeepEqual(after[i].Filter, &quivrplugin.CandidateFilter{Modalities: []string{"image"}, RegionLabels: []string{"joint", "visual_full", ""}}) {
						t.Fatalf("T2I leg filter = %+v", after[i].Filter)
					}
					if !reflect.DeepEqual(before[i].Filter, textToImageFilter()) {
						t.Fatalf("default T2I leg filter = %+v", before[i].Filter)
					}
					continue
				}
				if string(a) != string(b) {
					t.Fatalf("leg %d changed:\n%s\n%s", i, b, a)
				}
			}
			if t2i != tc.t2i {
				t.Fatalf("filtered %d T2I legs, want %d", t2i, tc.t2i)
			}
		})
	}
}

// rerank_multimodal_short_cap_io_runes flags every caption of at most that
// many runes weak_caption (the existing hint), even when it names the query.
func TestShortCaptionImageOnlyFlagsWeakCaption(t *testing.T) {
	const query = "harbour storm"
	captions := []string{
		"Harbour at dusk.",                                 // 16 runes, names the query
		strings.Repeat("é", 80),                            // exactly 80 runes, 160 bytes
		strings.Repeat("é", 81),                            // 81 runes
		strings.Repeat("Harbour cranes in the storm. ", 4), // > 80 runes
	}
	weak := func(cfg configuration) []bool {
		req := buildMultimodalRequest(cfg, query, captionedPhotos(captions...), nil)
		out := make([]bool, len(req.Documents))
		for i, d := range req.Documents {
			out[i] = d.WeakCaption
		}
		return out
	}
	off, _ := readConfig(json.RawMessage(`{}`))
	flagOnly, _ := readConfig(json.RawMessage(`{"rerank_multimodal_weak_caption":true}`))
	on, err := readConfig(json.RawMessage(`{"rerank_multimodal_weak_caption":true,"rerank_multimodal_short_cap_io_runes":80}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readConfig(json.RawMessage(`{"rerank_multimodal_short_cap_io_runes":80}`)); err == nil {
		t.Fatal("short-caption routing must require the weak_caption flag")
	}
	if got := weak(off); !reflect.DeepEqual(got, []bool{false, false, false, false}) {
		t.Fatalf("default weak_caption = %v", got)
	}
	if got := weak(flagOnly); !reflect.DeepEqual(got, []bool{false, false, false, false}) {
		t.Fatalf("weak_caption flag alone = %v", got)
	}
	generic := buildMultimodalRequest(off, query, captionedPhotos("A view."), nil)
	if generic.Documents[0].WeakCaption {
		t.Fatal("weak_caption must never be sent without rerank_multimodal_weak_caption")
	}
	if !buildMultimodalRequest(flagOnly, query, captionedPhotos("A view."), nil).Documents[0].WeakCaption {
		t.Fatal("rerank_multimodal_weak_caption must flag a generic short caption")
	}
	if got := weak(on); !reflect.DeepEqual(got, []bool{true, true, false, false}) {
		t.Fatalf("short_cap_io_runes=80 weak_caption = %v", got)
	}
	noCaption, _ := readConfig(json.RawMessage(`{"rerank_multimodal_weak_caption":true,"rerank_multimodal_short_cap_io_runes":80,"rerank_multimodal_send_caption":false}`))
	for i, d := range buildMultimodalRequest(noCaption, query, captionedPhotos(captions...), nil).Documents {
		if d.WeakCaption || d.Text != "" {
			t.Fatalf("doc %d: without captions nothing is flagged: %+v", i, d)
		}
	}
}

// The query-level trigger keeps the VLM running when a photo it would score
// has a short caption and a strong pure-visual z, whatever the text margins.
func TestShortCaptionTriggerOverridesConditionalSkip(t *testing.T) {
	long := strings.Repeat("Harbour cranes in the storm. ", 4)
	type pool struct {
		head   []*recordBundle
		scores []float64
		mm     []*recordBundle
	}
	build := func(kind, topCaption string) pool {
		p0 := vlmPhotoWithScores(0, 0.90, 5, 0.9, true, topCaption)
		p1 := vlmPhotoWithScores(1, 0.50, 5, 0.8, true, long)
		p2 := vlmPhotoWithScores(2, 0.40, 5, 0.7, true, long)
		photos := []*recordBundle{p0, p1, p2}
		switch kind {
		case "photo-only":
			return pool{photos, []float64{4, 4, 4}, photos}
		case "mixed":
			text := textBundles(2)
			return pool{[]*recordBundle{text[0], p0, text[1], p1, p2}, []float64{6, 4, 6, 4, 4}, photos}
		default: // text-only: nothing for the VLM to score
			return pool{textBundles(3), []float64{6, 6, 6}, nil}
		}
	}
	for _, space := range []string{"logit", "prob"} {
		for _, kind := range []string{"mixed", "photo-only", "text-only"} {
			t.Run(space+"/"+kind, func(t *testing.T) {
				base := `{"rerank_score_space":"` + space + `","rerank_multimodal_skip_4b_margin":3`
				cfgOff, _ := readConfig(json.RawMessage(base + `}`))
				cfgOn, err := readConfig(json.RawMessage(base + `,"rerank_multimodal_short_cap_trigger_runes":60,"rerank_multimodal_short_cap_trigger_vis_z":0.5}`))
				if err != nil {
					t.Fatal(err)
				}
				wantSkip := space == "logit" && kind != "text-only"
				for _, tc := range []struct {
					name, caption string
					cfg           configuration
					skip          bool
				}{
					{"off", "Harbour.", cfgOff, wantSkip},
					{"short+visual", "Harbour.", cfgOn, false},
					{"captionless+visual", "", cfgOn, false},
					{"long+visual", long, cfgOn, wantSkip},
				} {
					p := build(kind, tc.caption)
					if got := shouldSkipMultimodal(p.head, p.scores, p.mm, nil, nil, fusedPureVisual(t, p.head), tc.cfg, "harbour storm", nil); got != tc.skip {
						t.Fatalf("%s: skip = %v, want %v", tc.name, got, tc.skip)
					}
				}
				// A short caption without visual support does not fire.
				p := build(kind, "Harbour.")
				if kind != "text-only" {
					p0 := p.mm[0]
					h := p0.DenseByModality["image"]
					h.Score, h.BestSeg.Score = 0.10, 0.10
					p0.DenseByModality["image"] = h
					if got := shouldSkipMultimodal(p.head, p.scores, p.mm, nil, nil, fusedPureVisual(t, p.head), cfgOn, "harbour storm", nil); got != wantSkip {
						t.Fatalf("short caption with weak visual z: skip = %v, want %v", got, wantSkip)
					}
				}
			})
		}
	}
}

// Rule 8 matrix for the image-only bridge, the alpha blend and the cutoffs
// that read their output: mixed / photo-only / text-only pools in the logit
// and prob score spaces, end to end through the deep rerank.
func TestImageOnlyBridgeAndAlphaBlendAcrossPoolsAndScoreSpaces(t *testing.T) {
	const query = "harbour storm"
	longCaption := strings.Repeat("Waves break over the harbour wall during the storm. ", 2)
	vlm := map[int]float64{0: 1.0, 1: 0.5, 2: -0.2} // P000 image+text, P001 short caption, P002 captionless
	const textPhoto, textArticle = 2.0, 3.0
	pools := map[string]func() []*recordBundle{
		"mixed": func() []*recordBundle {
			return append(textBundles(2), capPhoto(0, longCaption, 0.9), capPhoto(1, "Harbour at dusk.", 0.8), capPhoto(2, "", 0.7))
		},
		"photo-only": func() []*recordBundle {
			return []*recordBundle{capPhoto(0, longCaption, 0.9), capPhoto(1, "Harbour at dusk.", 0.8), capPhoto(2, "", 0.7)}
		},
		"text-only": func() []*recordBundle { return textBundles(3) },
	}
	for _, space := range []string{"logit", "prob"} {
		textScore := func(raw float64) float64 {
			if space == "prob" {
				return sigmoid(raw)
			}
			return raw
		}
		for name, pool := range pools {
			for _, variant := range []string{"champion", "no_io_bridge"} {
				t.Run(space+"/"+name+"/"+variant, func(t *testing.T) {
					tei := newSigmoidTEI(t, func(doc string) float64 {
						if strings.Contains(doc, "[PHOTO]") || strings.Contains(doc, "[CAPTION]") || strings.Contains(doc, "Photo P") {
							return textPhoto
						}
						return textArticle
					})
					mm := newMMServer(t, func(photo int) float64 { return vlm[photo] })
					mm.weakImageOnly = true
					extra := `,"rerank_score_space":"` + space + `"` + championShortCaption +
						`,"relevance_floor":1.0,"relevance_cutoff_conf":-30,"relevance_cutoff_min_keep":0`
					if variant == "no_io_bridge" {
						extra = strings.Replace(extra, `"rerank_multimodal_io_scale":8`, `"rerank_multimodal_io_scale":0`, 1)
					}
					cfg := mmConfig(t, tei.srv.URL, mm.srv.URL, extra)
					bundles := pool()
					r := retriever{client: newRerankHTTPClient()}
					out, meta, rawVLM, err := r.applyDeepRerankWithState(context.Background(), deepReq(query), cfg, time.Now(), bundles, cascadeTierFull, nil)
					if err != nil {
						t.Fatal(err)
					}
					if tei.sent() != len(bundles) {
						t.Fatalf("alpha < 1 must text-score every document: sent %d of %d", tei.sent(), len(bundles))
					}
					byID := map[string]*recordBundle{}
					for _, b := range out {
						byID[b.RecordID] = b
					}
					if name == "text-only" {
						if mm.calls() != 0 || meta.MultimodalDocs != 0 {
							t.Fatalf("text-only pool must not call the VLM (calls=%d)", mm.calls())
						}
					} else {
						if meta.MultimodalDocs != 3 {
							t.Fatalf("multimodal docs = %d, want 3", meta.MultimodalDocs)
						}
						weak := []bool{}
						for _, d := range mm.bodies[0]["documents"].([]any) {
							w, _ := d.(map[string]any)["weak_caption"].(bool)
							weak = append(weak, w)
						}
						if !reflect.DeepEqual(weak, []bool{false, true, true}) {
							t.Fatalf("weak_caption flags = %v", weak)
						}
						ioScale, ioBias := 8.0, 0.6
						if variant == "no_io_bridge" {
							ioScale, ioBias = 5, -1.9
						}
						want := map[string]float64{
							"rec_P000": 0.75*(5*vlm[0]-1.9) + 0.25*textScore(textPhoto), // image+text: bridged, blended
							"rec_P001": ioScale*vlm[1] + ioBias,                         // image-only: own bridge, never blended
							"rec_P002": ioScale*vlm[2] + ioBias,
						}
						for id, w := range want {
							if got := byID[id].RerankScore; math.Abs(got-w) > 1e-9 {
								t.Fatalf("%s rerank score = %v, want %v", id, got, w)
							}
						}
						if rawVLM[byID["rec_P001"]] != vlm[1] {
							t.Fatalf("raw VLM margins must stay unbridged: %v", rawVLM)
						}
					}
					for _, b := range out {
						if strings.HasPrefix(b.RecordID, "rec_T") && b.RerankScore != textScore(textArticle) {
							t.Fatalf("article %s = %v, want its text margin", b.RecordID, b.RerankScore)
						}
					}

					// The relevance floor reads the bridged scores: the short-caption
					// photo clears it only through the image-only bridge (4.6 vs 0.6).
					kept := map[string]bool{}
					for _, b := range applyRelevanceCutoffWithVLM(out, cfg, rawVLM, nil) {
						kept[b.RecordID] = true
					}
					for _, b := range out {
						if strings.HasPrefix(b.RecordID, "rec_T") && kept[b.RecordID] != (textScore(textArticle) >= 1) {
							t.Fatalf("article %s cutoff changed: kept=%v", b.RecordID, kept[b.RecordID])
						}
					}
					if name != "text-only" {
						if kept["rec_P001"] != (variant == "champion") {
							t.Fatalf("short-caption photo kept=%v under %s", kept["rec_P001"], variant)
						}
						if kept["rec_P002"] {
							t.Fatal("a captionless photo the VLM rejects must stay below the floor")
						}
					}
				})
			}
		}
	}
}

// Unit-level overlay: the io bridge only touches image-only margins, alpha
// only blends image+text margins, and articles never move.
func TestOverlayIOBridgeOnlyOnImageOnlyMargins(t *testing.T) {
	for _, space := range []string{"logit", "prob"} {
		cfg, err := readConfig(json.RawMessage(`{"rerank_score_space":"` + space + `","rerank_multimodal_scale":2,"rerank_multimodal_bias":-1,"rerank_multimodal_io_scale":4,"rerank_multimodal_io_bias":0.5,"rerank_multimodal_alpha":0.5}`))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.multimodalReplacesText(true) || cfg.multimodalReplacesText(false) {
			t.Fatal("a blend needs the text margins: the text pass must not be skipped")
		}
		photos := []*recordBundle{photoBundle(0, true, 1), photoBundle(1, true, 1)}
		text := textBundles(1)
		scored := []*recordBundle{text[0], photos[0], photos[1]}
		scores := []float64{0.9, 0.3, 0.2}
		res := multimodalResult{
			margins:   map[*recordBundle]float64{photos[0]: 1, photos[1]: 1},
			imageOnly: map[*recordBundle]bool{photos[1]: true},
		}
		if n := applyMultimodalResult(cfg, scored, scores, res); n != 2 {
			t.Fatalf("replaced %d", n)
		}
		want := []float64{0.9, 0.5*(2*1-1) + 0.5*0.3, 4*1 + 0.5}
		for i := range want {
			if math.Abs(scores[i]-want[i]) > 1e-12 {
				t.Fatalf("%s: scores = %v, want %v", space, scores, want)
			}
		}
		if !photos[0].MultimodalScored || !photos[1].MultimodalScored {
			t.Fatal("VLM photos must be marked MultimodalScored")
		}
	}
}

func TestApplyCaptionlessVLMWeight(t *testing.T) {
	captionless := capPhoto(0, "", 0.5)
	shortIO := capPhoto(1, "Harbour.", 0.5)
	shortIOLow := capPhoto(2, "Harbour.", 0.5)
	captioned := capPhoto(3, "Harbour cranes at dawn.", 0.5)
	notVLM := capPhoto(4, "", 0.5)
	article := textBundles(1)[0]
	head := []*recordBundle{captionless, shortIO, shortIOLow, captioned, notVLM, article}
	rerank := []float64{3, 2, -3, 3, 3, 1}
	base := []float64{0, 0, 0, 0, 0, 0}
	vlm := map[*recordBundle]bool{captionless: true, shortIO: true, shortIOLow: true, captioned: true}
	imageOnly := map[*recordBundle]bool{shortIO: true, shortIOLow: true}
	zr := zScores(rerank)
	const w = 0.85

	blended := []float64{0, 0.1, 0.1, 0.2, 0, 0.3}
	protected := []bool{true, false, true, true, true, false}
	if n := applyCaptionlessVLMWeight(0, blended, protected, rerank, base, head, vlm, imageOnly); n != 0 {
		t.Fatal("a zero weight must be a no-op")
	}
	n := applyCaptionlessVLMWeight(w, blended, protected, rerank, base, head, vlm, imageOnly)
	if n != 2 {
		t.Fatalf("changed %d photos, want 2 (captionless + lifted short caption)", n)
	}
	if math.Abs(blended[0]-w*zr[0]) > 1e-12 || protected[0] {
		t.Fatalf("captionless VLM photo = %v (protected %v), want %v", blended[0], protected[0], w*zr[0])
	}
	if math.Abs(blended[1]-w*zr[1]) > 1e-12 {
		t.Fatalf("short-caption image-only photo must be lifted: %v", blended[1])
	}
	if blended[2] != 0.1 || !protected[2] {
		t.Fatal("an image-only verdict must never push a captioned photo below its regular blend")
	}
	if blended[3] != 0.2 || blended[4] != 0 || blended[5] != 0.3 {
		t.Fatalf("image+text, non-VLM and article scores must not move: %v", blended)
	}
}

// End to end: with rerank_photo_rich_runes a captionless photo gets weight 0
// and keeps its Stage-1 slot whatever the VLM saw; the captionless weight lets
// the VLM verdict move it, in both score spaces and pool kinds.
func TestCaptionlessVLMWeightLetsPixelsRankCaptionlessPhotos(t *testing.T) {
	long := strings.Repeat("Waves break over the harbour wall during the storm. ", 2)
	for _, space := range []string{"logit", "prob"} {
		for _, kind := range []string{"mixed", "photo-only"} {
			t.Run(space+"/"+kind, func(t *testing.T) {
				pos := func(weight string) int {
					tei := newSigmoidTEI(t, func(string) float64 { return 1 })
					mm := newMMServer(t, func(photo int) float64 {
						if photo == 2 {
							return 4 // the captionless photo is the clear visual match
						}
						return -1
					})
					cfg := mmConfig(t, tei.srv.URL, mm.srv.URL, `,"rerank_score_space":"`+space+`","rerank_photo_rich_runes":140,"rerank_multimodal_scale":1`+weight)
					pool := []*recordBundle{capPhoto(0, long, 0.9), capPhoto(1, long, 0.8), capPhoto(2, "", 0.1)}
					if kind == "mixed" {
						pool = append(textBundles(2), pool...)
					}
					r := retriever{client: newRerankHTTPClient()}
					out, _, _, err := r.applyDeepRerankWithState(context.Background(), deepReq("harbour storm"), cfg, time.Now(), pool, cascadeTierFull, nil)
					if err != nil {
						t.Fatal(err)
					}
					photoRank := 0
					for _, b := range out {
						if !isPhotoBundle(b) {
							continue
						}
						if b.RecordID == "rec_P002" {
							return photoRank
						}
						photoRank++
					}
					t.Fatal("captionless photo missing")
					return -1
				}
				if got := pos(""); got != 2 {
					t.Fatalf("without the weight the captionless photo keeps its Stage-1 slot, got photo rank %d", got)
				}
				if got := pos(`,"rerank_captionless_vlm_weight":0.85`); got != 0 {
					t.Fatalf("with the weight the VLM verdict must lift the captionless photo first, got photo rank %d", got)
				}
			})
		}
	}
}

// Endpoints that do not report modes fall back to "sent without text".
func TestCallMultimodalRerankerImageOnlyModes(t *testing.T) {
	photos := captionedPhotos("Harbour at dusk.", strings.Repeat("Harbour cranes in the storm. ", 4))
	for _, tc := range []struct {
		name, extra   string
		weak, noModes bool
		want          []bool
	}{
		{"endpoint honours weak_caption", `,"rerank_multimodal_weak_caption":true,"rerank_multimodal_short_cap_io_runes":80`, true, false, []bool{true, false}},
		{"endpoint ignores weak_caption", `,"rerank_multimodal_weak_caption":true,"rerank_multimodal_short_cap_io_runes":80`, false, false, []bool{false, false}},
		{"no modes, captions sent", `,"rerank_multimodal_weak_caption":true,"rerank_multimodal_short_cap_io_runes":80`, true, true, []bool{false, false}},
		{"no modes, no captions", `,"rerank_multimodal_send_caption":false`, false, true, []bool{true, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mm := newMMServer(t, func(photo int) float64 { return float64(photo) })
			mm.weakImageOnly, mm.noModes = tc.weak, tc.noModes
			cfg := mmConfig(t, "http://text.example.invalid/rerank", mm.srv.URL, tc.extra)
			r := retriever{client: newRerankHTTPClient()}
			margins, imageOnly, err := r.callMultimodalReranker(context.Background(), cfg, "harbour storm", photos, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(margins, []float64{0, 1}) || !reflect.DeepEqual(imageOnly, tc.want) {
				t.Fatalf("margins %v imageOnly %v, want %v", margins, imageOnly, tc.want)
			}
		})
	}
	if got := decodeMultimodalModes([]byte(`[{"index":1,"mode":"image"},{"index":0}]`), 2); got != nil {
		t.Fatalf("a partial mode report must be ignored, got %v", got)
	}
	if got := decodeMultimodalModes([]byte(`[{"index":1,"mode":"image"},{"index":0,"mode":"image_text"}]`), 2); !reflect.DeepEqual(got, []string{"image_text", "image"}) {
		t.Fatalf("modes by index = %v", got)
	}
}

// Aspect evidence is the whole rerank window (articles and photos), not the
// photos left after work-shedding / the VLM cap: a capitalized query word the
// window mostly writes in lower case ("prices rose") is not a name, whatever
// the one photo sent to the VLM says.
func TestMultimodalAspectsUseTheRerankWindowAsEvidence(t *testing.T) {
	const query = "Rose garden"
	tei := newSigmoidTEI(t, func(string) float64 { return 1 })
	mm := newMMServer(t, func(int) float64 { return 1 })
	cfg := mmConfig(t, tei.srv.URL, mm.srv.URL, `,"rerank_multimodal_aspects":true,"rerank_multimodal_top_k":1`)
	articles := textBundles(3)
	for i, b := range articles {
		b.BestSeg.Text = fmt.Sprintf("Bread prices rose again in March while fuel costs rose and rents rose too (%d).", i)
	}
	photo := capPhoto(0, "A walled garden in full bloom near the old abbey.", 0.9)
	window := append([]*recordBundle{photo}, articles...)
	photosOnly := multimodalAspects(query, []*recordBundle{photo})
	fromWindow := multimodalAspects(query, window)
	if reflect.DeepEqual(photosOnly, fromWindow) {
		t.Fatalf("fixture must tell the two evidence sets apart: %v", photosOnly)
	}
	r := retriever{client: newRerankHTTPClient()}
	if _, _, _, err := r.applyDeepRerankWithState(context.Background(), deepReq(query), cfg, time.Now(), window, cascadeTierFull, nil); err != nil {
		t.Fatal(err)
	}
	if mm.calls() != 1 || len(mm.bodies[0]["documents"].([]any)) != 1 {
		t.Fatalf("one photo must be sent: calls=%d", mm.calls())
	}
	raw, _ := json.Marshal(mm.bodies[0]["aspects"])
	want, _ := json.Marshal(fromWindow)
	if len(fromWindow) == 0 {
		want = []byte("null")
	}
	if string(raw) != string(want) {
		t.Fatalf("aspects sent %s, want the window's %s (photo-only evidence gives %v)", raw, want, photosOnly)
	}
}

// STOP rule 11: every knob on at once, end to end through Search on a mixed
// pool, in both score spaces. Aspects are requested ("<entity> <descriptor>"
// query), so the conditional skip must not fire even though the text reranker
// is confident; weak and short captions are flagged and bridged image-only;
// the captionless strong visual match survives the cutoffs and junk does not.
func TestAllKnobsOnComposition(t *testing.T) {
	const query = "lena varga portrait in a studio"
	long := "Singer Lena Varga poses for a portrait in her studio, photographed for the spring culture supplement."
	unrelated := "Fishermen mend their nets on the quay at dawn before the ferry leaves for the islands today."
	for _, space := range []string{"logit", "prob"} {
		t.Run(space, func(t *testing.T) {
			tei := newSigmoidTEI(t, func(doc string) float64 {
				switch {
				case strings.Contains(doc, "Singer Lena Varga"), strings.Contains(doc, "Lena Varga."):
					return 6.5
				case strings.Contains(doc, "portrait of Lena Varga"):
					return 5.0 // the article about her
				default:
					return -3
				}
			})
			mm := newMMServer(t, func(photo int) float64 {
				return map[int]float64{0: 1.0, 1: 0.6, 2: 0.8, 3: -1.5, 4: -1.2}[photo]
			})
			mm.weakImageOnly = true
			gap := `,"tail_drop_gap":4.5,"rerank_multimodal_skip_4b_margin":2.5`
			if space == "prob" {
				gap = `,"tail_drop_gap":0.9,"rerank_multimodal_skip_4b_margin":0.5`
			}
			cfgJSON := fmt.Sprintf(`{"rerank_endpoint":%q,"rerank_multimodal_endpoint":%q,"rerank_score_space":%q,
				"rerank_top_k":20,"rerank_multimodal_top_k":20,"rerank_parallel_requests":1,"rerank_band_start":0,"rerank_band_end":0,
				"dense_view_mode":"none","lexical_view_mode":"none",
				"rerank_multimodal_instruction":"Judge the entire photo query.",
				"rerank_multimodal_weak_caption":true,"rerank_multimodal_aspects":true,
				"rerank_photo_constraint_verification":true,"entity_gate_skip_descriptive":true,
				"rerank_multimodal_depth_policy":"disagreement","rerank_multimodal_rescue_floor":0.45,
				"visual_reserve_k":6,"rerank_visual_protect_tau":1.0,"rerank_visual_protect":0.65,"rerank_visual_protect_source":"visual_only",
				"rerank_photo_rich_runes":140,"relevance_cutoff_min_keep":0,"relevance_cutoff_conf":-30,"abstention_logit_floor":-2.0,
				"rerank_query_snippets":true,"rerank_metadata_header":true,
				"rerank_depth_policy":"joint_15_20","near_dup_jaccard":0.85,
				"rerank_photo_weight":0.8,"rerank_confidence_gate_lo":-4,"rerank_confidence_gate_hi":-2,
				"rerank_bimodal_div_lambda":0.2,"rerank_bimodal_gap_logits":3,"rerank_bimodal_floor_logits":-2,
				"relevance_floor":-2,
				"genre_prior_weight":0.6,"entity_gate_strength":1.0,"entity_gate_mode":"multi","entity_gate_proximity":0.35,
				"split_visual_joint_buckets":true%s%s}`,
				tei.srv.URL, mm.srv.URL, space, gap, championShortCaption)
			mkPhoto := func(idx int, vis float64, caption string) quivrplugin.Candidate {
				id := fmt.Sprintf("P%03d", idx)
				return quivrplugin.Candidate{SegmentID: id, RecordID: "rec_" + id, PartKey: "image", Modality: "image", Text: caption, Score: vis,
					Region:    &quivrplugin.ImageRegion{CoordinateSystem: "normalized_bbox", Width: 1, Height: 1, Label: "visual_full"},
					Thumbnail: &quivrplugin.CandidateThumbnail{MediaType: "image/jpeg", Data: append(append([]byte(nil), testThumb...), byte(idx))}}
			}
			visCands := []quivrplugin.Candidate{
				mkPhoto(0, 0.80, long),
				mkPhoto(1, 0.70, "Lena Varga."),
				mkPhoto(2, 0.90, ""), // captionless, strongest pixels
				mkPhoto(3, 0.50, unrelated),
				mkPhoto(4, 0.48, "Market stalls."),
			}
			textCands := []quivrplugin.Candidate{
				{SegmentID: "T000", RecordID: "rec_T000", PartKey: "body", Modality: "text", Title: "A portrait of Lena Varga",
					Text: "A portrait of Lena Varga, the singer, ahead of her spring tour.", Score: 0.78},
				{SegmentID: "T001", RecordID: "rec_T001", PartKey: "body", Modality: "text", Title: "Weather | Rail | Budget | Markets",
					Text: "08:30 Weather\n09:15 Rail\n11:00 Budget\n14:00 Markets", Score: 0.60},
			}
			req := &quivrplugin.SearchRequest{Round: 2, Profile: "deep", Limit: 10, Configuration: json.RawMessage(cfgJSON),
				Spaces: []quivrplugin.SearchSpace{
					{ID: "txt-sp", Role: "served", Indexes: []string{"text"}, QueryModalities: []string{"text"}},
					{ID: "img-sp", Role: "served", Indexes: []string{"image"}, QueryModalities: []string{"text", "image"}},
				}}
			req.Query.Text, req.Query.Mode = query, "hybrid"
			cfg, err := readConfig(req.Configuration)
			if err != nil {
				t.Fatal(err)
			}
			specs, err := round1Specs(req, cfg)
			if err != nil {
				t.Fatal(err)
			}
			for i, s := range specs {
				served := quivrplugin.ServedRequest{Round: 1, RequestIndex: i, Request: s.Req}
				switch s.Name {
				case legDense:
					served.Candidates = textCands
				case legVisualDense:
					served.Candidates = visCands
					if !reflect.DeepEqual(s.Req.Filter.RegionLabels, []string{"joint", "visual_full", ""}) {
						t.Fatalf("visual leg filter = %+v", s.Req.Filter)
					}
				}
				req.Served = append(req.Served, served)
			}
			run := func() []string {
				ans, err := retriever{client: newRerankHTTPClient()}.Search(context.Background(), req)
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, h := range ans.Ranking {
					got = append(got, h.SegmentID)
				}
				return got
			}
			got := run()
			if again := run(); !reflect.DeepEqual(again, got) {
				t.Fatalf("non-deterministic ranking: %v vs %v", got, again)
			}
			if mm.calls() != 6 {
				t.Fatalf("expected the full-query VLM and both checks on each search, got %d calls", mm.calls())
			}
			body := mm.bodies[0]
			if body["instruction"] != "Judge the entire photo query." {
				t.Fatalf("the full-query VLM instruction changed: %v", body)
			}
			if _, ok := body["aspects"]; !ok {
				t.Fatalf("aspects must be sent: %v", body)
			}
			weak := 0
			for _, d := range body["documents"].([]any) {
				if w, _ := d.(map[string]any)["weak_caption"].(bool); w {
					weak++
				}
			}
			if weak != 3 { // "Lena Varga." (short), captionless, "Market stalls." (short + generic)
				t.Fatalf("weak_caption flags = %d, want 3: %v", weak, body["documents"])
			}
			captionlessImage := base64.StdEncoding.EncodeToString(visCands[2].Thumbnail.Data)
			for i, instruction := range photoConstraintInstructions {
				check := mm.bodies[i+1]
				if check["query"] != query || check["instruction"] != instruction {
					t.Fatalf("verifier did not use the full query and its own instruction: %v", check)
				}
				docs := check["documents"].([]any)
				if len(docs) != len(visCands)-1 {
					t.Fatalf("verifier received %d photos, want %d", len(docs), len(visCands)-1)
				}
				for _, doc := range docs {
					if doc.(map[string]any)["image_base64"] == captionlessImage {
						t.Fatal("verifier received the captionless photo")
					}
				}
			}
			set := map[string]bool{}
			for _, id := range got {
				set[id] = true
			}
			for _, id := range []string{"P000", "P001", "P002"} {
				if !set[id] {
					t.Fatalf("%s must survive every cutoff: %v", id, got)
				}
			}
			for _, id := range []string{"P003", "P004"} {
				if set[id] {
					t.Fatalf("junk photo %s must be dropped: %v", id, got)
				}
			}
		})
	}
}

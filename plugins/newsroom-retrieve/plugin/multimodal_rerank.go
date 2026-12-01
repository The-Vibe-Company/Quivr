package plugin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// Multimodal (photo + caption) reranking, opt-in with rerank_multimodal_endpoint.
//
// When configured, the photo legs ask the core for the thumbnails of their top
// rerank_multimodal_top_k image candidates (Plugin API 0.24). The deep rerank
// then sends the photos of its window that carry a thumbnail to a VLM
// cross-encoder (POST /v1/rerank-multimodal of deploy/modal/inference_h100.py,
// Qwen3-VL-Reranker) as {text: buildPhotoSurrogate, image_base64}, concurrently
// with the text /rerank call, which is unchanged and still scores every
// document. The VLM's yes/no logit margins replace the text margins of those
// photos before the shared confidence-gated blend; a VLM error or timeout keeps
// the text margins (graceful fallback). Image-to-Image (Path A) never calls it.
// The opt-in short-caption cascade knobs (image-only routing, image-only
// bridge, VLM/text blend) are described in short_caption.go.
const (
	defaultRerankMultimodalTopK      = 20
	defaultRerankMultimodalTimeoutMS = 500
	maxRerankMultimodalTimeoutMS     = 10000
	maxRerankMultimodalInstruction   = 2048
	// maxMultimodalQueryBytes mirrors the endpoint's 2 KiB query bound: a
	// longer query is cut on a rune boundary rather than refused.
	maxMultimodalQueryBytes = 2048
	maxMultimodalDocBytes   = 8 * 1024
	// weakCaptionMaxRunes is the caption length under which a photo whose
	// title and caption share no content word with the query is flagged
	// weak_caption (see weakPhotoCaption).
	weakCaptionMaxRunes = 80
)

// defaultMultimodalInstruction asks about the pixels, not only the caption:
// the shared article/photo instruction says photos are "described by its
// caption and metadata", which is no longer true once the model sees them.
const defaultMultimodalInstruction = "Given a news photo search query, judge whether the photo (its visual content and, when present, its caption and metadata) directly illustrates the query"

var errMultimodalTimeout = errors.New("multimodal reranker request timed out")

// multimodalEnabled reports whether multimodal reranking is configured.
func (c configuration) multimodalEnabled() bool { return c.RerankMultimodalEndpoint != "" }

func (c configuration) multimodalSendCaption() bool {
	return c.RerankMultimodalSendCaption == nil || *c.RerankMultimodalSendCaption
}

// thumbnailsFor is the candidate-request thumbnails count for a photo leg of
// req: zero (the field is omitted, the request is unchanged) unless multimodal
// reranking is configured and req will run the deep rerank that consumes them,
// so the default profile, lexical mode and skip_rerank photo searches never
// make the core fetch thumbnails only to discard them.
func (c configuration) thumbnailsFor(req *quivrplugin.SearchRequest) int {
	if !c.multimodalEnabled() || !deepRerankActive(req, c) {
		return 0
	}
	return c.RerankMultimodalTopK
}

// multimodalRequestAspects returns the aspects to send with a VLM request for
// query: nil unless rerank_multimodal_aspects is set (an older endpoint
// rejects the unknown key, so the body stays byte-identical by default). The
// casing evidence comes from the whole rerank window (articles and photos),
// not only the photos that survive work-shedding, so it does not depend on
// the depth policy.
func (c configuration) multimodalRequestAspects(query string, window []*recordBundle) []multimodalAspect {
	if !c.RerankMultimodalAspects || !c.multimodalEnabled() {
		return nil
	}
	return multimodalAspects(truncateUTF8Bytes(query, maxMultimodalQueryBytes), window)
}

// multimodalBridgeEnabled reports whether VLM margins are mapped onto the text
// reranker's scale by the configured affine bridge.
func (c configuration) multimodalBridgeEnabled() bool { return c.RerankMultimodalScale > 0 }

// multimodalReplacesText reports whether a successful multimodal call fully
// determines the scores of its photos, whatever the text reranker said about
// them: either every document of the scored set is a VLM photo and scores are
// in logit space (the margins are used as they are, or bridged when the bridge
// is set), or the affine bridge is configured. The text reranker pass over those photos is then redundant and
// is skipped (they are text-scored only if the multimodal call fails).
//
// A blend (rerank_multimodal_alpha < 1) needs the text margins of the VLM
// photos, so they are then always text-scored.
func (c configuration) multimodalReplacesText(allScoredAreVLMPhotos bool) bool {
	if c.multimodalBlendEnabled() {
		return false
	}
	return (allScoredAreVLMPhotos && c.RerankScoreSpace == "logit") || c.multimodalBridgeEnabled()
}

// multimodalBlendEnabled reports whether bridged image+text VLM margins are
// blended with the text reranker margins (rerank_multimodal_alpha < 1).
func (c configuration) multimodalBlendEnabled() bool {
	return c.multimodalBridgeEnabled() && c.RerankMultimodalAlpha < 1
}

// multimodalIOBridgeEnabled reports whether image-only VLM margins get their
// own affine bridge (rerank_multimodal_io_scale > 0).
func (c configuration) multimodalIOBridgeEnabled() bool {
	return c.multimodalBridgeEnabled() && c.RerankMultimodalIOScale > 0
}

// validateMultimodal applies defaults and bounds to the multimodal knobs.
func validateMultimodal(cfg *configuration) error {
	if cfg.RerankMultimodalTopK == 0 {
		cfg.RerankMultimodalTopK = defaultRerankMultimodalTopK
	}
	if cfg.RerankMultimodalTimeoutMS == 0 {
		cfg.RerankMultimodalTimeoutMS = defaultRerankMultimodalTimeoutMS
	}
	if cfg.RerankMultimodalTopK < 1 || cfg.RerankMultimodalTopK > quivrplugin.MaxCandidateThumbnails {
		return quivrplugin.TerminalSearchError("invalid_configuration", fmt.Sprintf("rerank_multimodal_top_k must be between 1 and %d", quivrplugin.MaxCandidateThumbnails))
	}
	if cfg.RerankMultimodalTimeoutMS < 1 || cfg.RerankMultimodalTimeoutMS > maxRerankMultimodalTimeoutMS {
		return quivrplugin.TerminalSearchError("invalid_configuration", "rerank_multimodal_timeout_ms must be between 1 and 10000")
	}
	if len(cfg.RerankMultimodalInstruction) > maxRerankMultimodalInstruction || !utf8.ValidString(cfg.RerankMultimodalInstruction) {
		return quivrplugin.TerminalSearchError("invalid_configuration", "rerank_multimodal_instruction must be valid UTF-8 of at most 2048 bytes")
	}
	if cfg.RerankMultimodalEndpoint != "" {
		u, err := url.Parse(cfg.RerankMultimodalEndpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
			return quivrplugin.TerminalSearchError("invalid_configuration", "rerank_multimodal_endpoint must be an absolute HTTP(S) URL without embedded credentials or fragment")
		}
	}
	return nil
}

// multimodalCandidates returns, in Stage-1 order, the photos of window that
// carry a thumbnail, at most rerank_multimodal_top_k. Image queries (Path A)
// and queries without text return none.
func multimodalCandidates(req *quivrplugin.SearchRequest, cfg configuration, window []*recordBundle) []*recordBundle {
	if !cfg.multimodalEnabled() || isImageQuery(req) || strings.TrimSpace(req.Query.Text) == "" {
		return nil
	}
	var out []*recordBundle
	for _, b := range window {
		if len(out) >= cfg.RerankMultimodalTopK {
			break
		}
		if isPhotoBundle(b) && b.Thumbnail != nil && len(b.Thumbnail.Data) > 0 {
			out = append(out, b)
		}
	}
	return out
}

// multimodalResult is the outcome of one multimodal rerank call. imageOnly
// holds the photos the VLM scored on their image alone (see
// callMultimodalReranker).
type multimodalResult struct {
	margins   map[*recordBundle]float64
	imageOnly map[*recordBundle]bool
	err       error

	constraintPenalties  map[*recordBundle]float64
	verificationRequests int
	verificationErr      error
}

// startMultimodalRerank scores photos on the VLM endpoint in the background,
// bounded by rerank_multimodal_timeout_ms and ctx. The returned channel
// yields exactly one result; nil means there is nothing to score.
func (r retriever) startMultimodalRerank(ctx context.Context, cfg configuration, query string, photos []*recordBundle, aspects []multimodalAspect) <-chan multimodalResult {
	if len(photos) == 0 {
		return nil
	}
	ch := make(chan multimodalResult, 1)
	go func() {
		callCtx, cancel := context.WithTimeout(ctx, time.Duration(cfg.RerankMultimodalTimeoutMS)*time.Millisecond)
		defer cancel()
		margins, imageOnly, err := r.callMultimodalReranker(callCtx, cfg, query, photos, aspects)
		if err != nil {
			ch <- multimodalResult{err: err}
			return
		}
		out := make(map[*recordBundle]float64, len(photos))
		var imgOnly map[*recordBundle]bool
		for i, b := range photos {
			out[b] = margins[i]
			if imageOnly[i] {
				if imgOnly == nil {
					imgOnly = make(map[*recordBundle]bool)
				}
				imgOnly[b] = true
			}
		}
		result := multimodalResult{margins: out, imageOnly: imgOnly}
		if cfg.RerankPhotoConstraintVerification && hasExplicitPhotoConstraints(query) {
			result.constraintPenalties, result.verificationRequests, result.verificationErr = r.verifyPhotoConstraints(callCtx, cfg, query, photos)
		}
		ch <- result
	}()
	return ch
}

type multimodalDocument struct {
	Text        string `json:"text,omitempty"`
	ImageBase64 string `json:"image_base64"`
	// WeakCaption (sent only with rerank_multimodal_weak_caption, as an older
	// endpoint rejects the unknown key) flags a short caption that says
	// nothing about the query, or (rerank_multimodal_short_cap_io_runes) any
	// caption that short.
	// An endpoint deployed with MM_WEAK_CAPTION_IMAGE_ONLY=on scores such a
	// photo on its pixels alone, because a generic caption anchors even a VLM
	// on its text. Other endpoints score it with the caption as usual.
	WeakCaption bool `json:"weak_caption,omitempty"`
}

// multimodalRequest is the POST /v1/rerank-multimodal body. Aspects is set
// only with rerank_multimodal_aspects, for "<entity> <descriptor>" queries
// (see multimodalAspects and multimodalRequestAspects), together with the
// AspectVerify opt-in. WeakCaptionImageOnly is the request-level opt-in to
// image-only scoring of weak_caption documents
// (rerank_multimodal_weak_caption). The endpoint only honours each opt-in when
// its env ceiling allows it (MM_ASPECT_VERIFY, MM_WEAK_CAPTION_IMAGE_ONLY), and
// echoes the outcome; without them the body is the pre-handshake one, byte for
// byte.
type multimodalRequest struct {
	Query                string               `json:"query"`
	Instruction          string               `json:"instruction"`
	Documents            []multimodalDocument `json:"documents"`
	RawScore             bool                 `json:"raw_score"`
	Aspects              []multimodalAspect   `json:"aspects,omitempty"`
	AspectVerify         bool                 `json:"aspect_verify,omitempty"`
	WeakCaptionImageOnly bool                 `json:"weak_caption_image_only,omitempty"`
}

// buildMultimodalRequest builds the VLM request for query and photos, with the
// aspects of multimodalRequestAspects.
func buildMultimodalRequest(cfg configuration, query string, photos []*recordBundle, aspects []multimodalAspect) multimodalRequest {
	docs := make([]multimodalDocument, len(photos))
	var queryStems map[string]bool
	for i, b := range photos {
		docs[i].ImageBase64 = base64.StdEncoding.EncodeToString(b.Thumbnail.Data)
		if cfg.multimodalSendCaption() {
			if text, ok := buildPhotoSurrogate(b, min(cfg.RerankPhotoMaxChars, maxMultimodalDocBytes/4)); ok {
				docs[i].Text = truncateUTF8Bytes(text, maxMultimodalDocBytes)
				if cfg.RerankMultimodalWeakCaption {
					if queryStems == nil {
						queryStems = tokenSetOf(query)
					}
					docs[i].WeakCaption = weakPhotoCaption(b, queryStems) || cfg.shortCaptionImageOnly(b)
				}
			}
		}
	}
	instruction := cfg.RerankMultimodalInstruction
	if instruction == "" {
		instruction = defaultMultimodalInstruction
	}
	query = truncateUTF8Bytes(query, maxMultimodalQueryBytes)
	return multimodalRequest{
		Query:                query,
		Instruction:          instruction,
		Documents:            docs,
		RawScore:             true,
		Aspects:              aspects,
		AspectVerify:         len(aspects) > 0,
		WeakCaptionImageOnly: cfg.RerankMultimodalWeakCaption && cfg.multimodalSendCaption(),
	}
}

// weakPhotoCaption reports whether a photo's caption is weak for the query.
// The caption must be shorter than weakCaptionMaxRunes (or absent), and the
// values the document sends (title, caption, place, country, subjects, tags,
// author and depicted persons, without labels or dates) must share no content word with the
// query. A photo whose metadata names the query's subject keeps its text.
func weakPhotoCaption(b *recordBundle, queryStems map[string]bool) bool {
	title, caption := photoTitleAndCaption(b)
	if utf8.RuneCountInString(caption) >= weakCaptionMaxRunes {
		return false
	}
	values := title + " " + caption
	if m := b.CommonMetadata; m != nil {
		values += " " + joinUniqueTrimmed(m.Place, m.Country, m.Subjects, m.Tags, m.Author, m.Persons)
	}
	for stem := range tokenSetOf(values) {
		if queryStems[stem] {
			return false
		}
	}
	return true
}

// callMultimodalReranker posts the photos to the VLM endpoint and returns their
// yes/no logit margins in photo order, and which photos were scored on their
// image alone: those the endpoint reports in "image_only" (a weak caption it
// dropped) or "image" (sent without text) mode when every result carries a
// mode, else (older endpoints) those sent without text.
func (r retriever) callMultimodalReranker(ctx context.Context, cfg configuration, query string, photos []*recordBundle, aspects []multimodalAspect) ([]float64, []bool, error) {
	mmReq := buildMultimodalRequest(cfg, query, photos, aspects)
	body, err := json.Marshal(mmReq)
	if err != nil {
		return nil, nil, errors.New("could not encode multimodal reranker request")
	}
	margins, modes, err := r.postMultimodal(ctx, cfg, body, len(photos))
	if err != nil {
		return nil, nil, err
	}
	imageOnly := make([]bool, len(photos))
	for i := range imageOnly {
		if modes != nil {
			imageOnly[i] = modes[i] == "image_only" || modes[i] == "image"
		} else {
			imageOnly[i] = mmReq.Documents[i].Text == ""
		}
	}
	return margins, imageOnly, nil
}

// postMultimodal sends one encoded request and decodes the n margins (logit
// space) and, when every result reports one, the per-document scoring modes.
func (r retriever) postMultimodal(ctx context.Context, cfg configuration, body []byte, n int) ([]float64, []string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.RerankMultimodalEndpoint, bytes.NewReader(body))
	if err != nil {
		return nil, nil, errors.New("could not construct multimodal reranker request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if r.apiKey != "" {
		if req.URL.Scheme != "https" {
			return nil, nil, errors.New("multimodal reranker authentication requires HTTPS")
		}
		req.Header.Set("Authorization", "Bearer "+r.apiKey)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, nil, errMultimodalTimeout
		}
		return nil, nil, errors.New("multimodal reranker request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil, fmt.Errorf("multimodal reranker returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxRerankResponseBytes+1))
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, nil, errMultimodalTimeout
		}
		return nil, nil, errors.New("multimodal reranker read failed")
	}
	if len(raw) > maxRerankResponseBytes {
		return nil, nil, errors.New("multimodal reranker response exceeds size limit")
	}
	rs, err := decodeRerankScoresFull(raw, "tei", n)
	if err != nil {
		return nil, nil, err
	}
	// Margins are always compared in logit space: raw_score when present.
	return rs.logitSpace(), decodeMultimodalModes(raw, n), nil
}

// decodeMultimodalModes returns the "mode" of each result of a validated
// multimodal response by document index, or nil when any result lacks one.
// Indices were already checked by decodeRerankScoresFull.
func decodeMultimodalModes(raw []byte, n int) []string {
	var results []struct {
		Index *int    `json:"index"`
		Mode  *string `json:"mode"`
	}
	if json.Unmarshal(raw, &results) != nil || len(results) != n {
		return nil
	}
	modes := make([]string, n)
	for _, e := range results {
		if e.Index == nil || *e.Index < 0 || *e.Index >= n || e.Mode == nil {
			return nil
		}
		modes[*e.Index] = *e.Mode
	}
	return modes
}

// applyMultimodalResult overlays the VLM margins of res on the scores of the
// documents (head followed by band) the text reranker scored, and reports how
// many it replaced.
//
// The two models' margins have different scales, so they are standardized per
// reranker before pooling: when every scored document is a VLM-scored photo
// (photo-only search) and scores are in logit space, the VLM margins are used
// as they are, so the confidence gate reads real margins; otherwise the VLM
// margins of the photos are z-scored and mapped onto the mean and spread the
// text reranker gave those same photos, which keeps the pooled distribution
// (and the articles' scores) unchanged in scale while the photos' order and
// relative strength come from the pixels. Fewer than two photos, or photos the
// VLM cannot tell apart, keep their text scores in the mixed case. When
// rerank_multimodal_scale is set, every VLM margin m instead maps to
// scale*m + bias in every case, photo-only or mixed: a calibrated bridge onto
// the text reranker's configured scale that needs no text score at all.
// With the bridge, two opt-in refinements apply in both score spaces and in
// every pool: rerank_multimodal_io_scale > 0 maps the margins of photos the
// VLM scored image-only (their logit scale differs from image+text) to
// io_scale*m + io_bias instead, and rerank_multimodal_alpha < 1 blends each
// bridged image+text margin with the photo's text margin,
// alpha*bridged + (1-alpha)*text. Image-only margins are never blended: the
// caption the text reranker judged is the one that was set aside.
// Every replaced photo is marked MultimodalScored.
func applyMultimodalResult(cfg configuration, scored []*recordBundle, scores []float64, res multimodalResult) int {
	margins := res.margins
	n := overlayMultimodalMargins(cfg, scored, scores, res)
	if n > 0 {
		for _, b := range scored {
			if _, ok := margins[b]; ok {
				b.MultimodalScored = true
			}
		}
	}
	return n
}

func overlayMultimodalMargins(cfg configuration, scored []*recordBundle, scores []float64, res multimodalResult) int {
	margins, imageOnly, penalties := res.margins, res.imageOnly, res.constraintPenalties
	if len(margins) == 0 || len(scored) != len(scores) {
		return 0
	}
	var idx []int
	for i, b := range scored {
		if _, ok := margins[b]; ok {
			idx = append(idx, i)
		}
	}
	if len(idx) == 0 {
		return 0
	}
	// The bridge comes first: a calibrated scale must be the same whether or not
	// the query also scored articles, or the shared floors (relevance_floor,
	// abstention_logit_floor) would read photo-only searches on another scale.
	// It stays affine in both score spaces: it is calibrated onto the text
	// reranker's configured scale, and "prob" also carries endpoints that return
	// raw logits in score (see logitSpace), where a sigmoid would be wrong.
	if cfg.multimodalBridgeEnabled() {
		for _, i := range idx {
			b := scored[i]
			margin := margins[b] - penalties[b]
			if imageOnly[b] && cfg.multimodalIOBridgeEnabled() {
				scores[i] = cfg.RerankMultimodalIOScale*margin + cfg.RerankMultimodalIOBias
				continue
			}
			bridged := cfg.RerankMultimodalScale*margin + cfg.RerankMultimodalBias
			if cfg.multimodalBlendEnabled() && !imageOnly[b] {
				bridged = cfg.RerankMultimodalAlpha*bridged + (1-cfg.RerankMultimodalAlpha)*scores[i]
			}
			scores[i] = bridged
		}
		return len(idx)
	}
	if len(idx) == len(scored) && cfg.RerankScoreSpace == "logit" {
		for _, i := range idx {
			b := scored[i]
			scores[i] = margins[b] - penalties[b]
		}
		return len(idx)
	}
	if len(idx) < 2 {
		return 0
	}
	vlm := make([]float64, len(idx))
	for j, i := range idx {
		vlm[j] = margins[scored[i]]
	}
	vMean, vSD := meanSD(vlm)
	tMean, tSD := textAnchor(scored, scores, idx)
	if !(vSD > 1e-9) || math.IsNaN(tMean) {
		return 0
	}
	if !(tSD > 1e-9) {
		tSD = vSD // the text model could not separate them: keep the VLM's own spread
	}
	for j, i := range idx {
		// Anchor the mapping on the original VLM distribution so verification
		// cannot change the mapped scores of other photos in this window.
		scores[i] = tMean + tSD*(vlm[j]-vMean-penalties[scored[i]])/vSD
	}
	return len(idx)
}

// vlmGateMargins returns the VLM's own yes/no margins of the head photos it
// scored, for the confidence gate. On a mixed window overlayMultimodalMargins
// maps them onto the text reranker's scale by their z-score, which keeps the
// VLM's order but not its verdict: when the text reranker finds the whole head
// irrelevant (uncaptioned photos, a caption that only shares a false friend
// with the query), a photo the VLM is sure about still lands under the gate,
// and the search keeps its Stage-1 order. Both rerankers emit yes/no logit
// margins, so the gate reads the VLM's too. With the affine bridge the photos'
// scores already are the calibrated margins, and in "prob" space the gate is
// off, so it returns nil there.
func vlmGateMargins(cfg configuration, head []*recordBundle, rawVLM map[*recordBundle]float64) []float64 {
	if cfg.multimodalBridgeEnabled() || cfg.RerankScoreSpace != "logit" || len(rawVLM) == 0 {
		return nil
	}
	var out []float64
	for _, b := range head {
		if m, ok := rawVLM[b]; ok {
			out = append(out, m)
		}
	}
	return out
}

// textAnchor returns the mean and spread of the text reranker scores the VLM
// margins are mapped onto. Only scores the text reranker could form from text
// count: a photo without caption, title, persons or metadata is sent as the
// no-caption marker, so its text score is the same "cannot judge" value for
// every such photo and would pin the VLM's verdicts to it (and keep the
// confidence gate shut) on a head of uncaptioned photos. The anchor is the
// readable VLM photos when there are at least two, else every readable
// document of the scored set (a single one centres the photos on its score
// and the caller keeps the VLM's own spread), else (nothing readable) all the
// VLM photos.
func textAnchor(scored []*recordBundle, scores []float64, idx []int) (float64, float64) {
	pick := func(cands []int) []float64 {
		var out []float64
		for _, i := range cands {
			if textJudgeable(scored[i]) {
				out = append(out, scores[i])
			}
		}
		return out
	}
	if anchor := pick(idx); len(anchor) >= 2 {
		return meanSD(anchor)
	}
	all := make([]int, len(scored))
	for i := range all {
		all[i] = i
	}
	if anchor := pick(all); len(anchor) >= 1 {
		return meanSD(anchor)
	}
	text := make([]float64, len(idx))
	for j, i := range idx {
		text[j] = scores[i]
	}
	return meanSD(text)
}

// textJudgeable reports whether the text reranker saw any text for b: true for
// articles and for photos whose surrogate is not the no-caption marker.
func textJudgeable(b *recordBundle) bool {
	s, isPhoto := buildPhotoSurrogate(b, 4000)
	return !isPhoto || s != photoNoCaptionMarker
}

func meanSD(xs []float64) (float64, float64) {
	if len(xs) == 0 {
		return math.NaN(), 0
	}
	var sum float64
	for _, x := range xs {
		sum += x
	}
	mean := sum / float64(len(xs))
	var ss float64
	for _, x := range xs {
		ss += (x - mean) * (x - mean)
	}
	return mean, math.Sqrt(ss / float64(len(xs)))
}

// truncateUTF8Bytes cuts s to at most n bytes on a rune boundary.
func truncateUTF8Bytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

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

// multimodalBridgeEnabled reports whether VLM margins are mapped onto the text
// reranker's scale by the configured affine bridge.
func (c configuration) multimodalBridgeEnabled() bool { return c.RerankMultimodalScale > 0 }

// multimodalReplacesText reports whether a successful multimodal call fully
// determines the scores of its photos, whatever the text reranker said about
// them: either every document of the scored set is a VLM photo and scores are
// in logit space (the margins are used as they are, or bridged when the bridge
// is set), or the affine bridge is configured. The text reranker pass over those photos is then redundant and
// is skipped (they are text-scored only if the multimodal call fails).
func (c configuration) multimodalReplacesText(allScoredAreVLMPhotos bool) bool {
	return (allScoredAreVLMPhotos && c.RerankScoreSpace == "logit") || c.multimodalBridgeEnabled()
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

// multimodalResult is the outcome of one multimodal rerank call.
type multimodalResult struct {
	margins map[*recordBundle]float64
	err     error
}

// startMultimodalRerank scores photos on the VLM endpoint in the background,
// bounded by rerank_multimodal_timeout_ms and ctx. The returned channel
// yields exactly one result; nil means there is nothing to score.
func (r retriever) startMultimodalRerank(ctx context.Context, cfg configuration, query string, photos []*recordBundle) <-chan multimodalResult {
	if len(photos) == 0 {
		return nil
	}
	ch := make(chan multimodalResult, 1)
	go func() {
		callCtx, cancel := context.WithTimeout(ctx, time.Duration(cfg.RerankMultimodalTimeoutMS)*time.Millisecond)
		defer cancel()
		margins, err := r.callMultimodalReranker(callCtx, cfg, query, photos)
		if err != nil {
			ch <- multimodalResult{err: err}
			return
		}
		out := make(map[*recordBundle]float64, len(photos))
		for i, b := range photos {
			out[b] = margins[i]
		}
		ch <- multimodalResult{margins: out}
	}()
	return ch
}

type multimodalDocument struct {
	Text        string `json:"text,omitempty"`
	ImageBase64 string `json:"image_base64"`
	// WeakCaption flags a short caption that says nothing about the query.
	// An endpoint deployed with MM_WEAK_CAPTION_IMAGE_ONLY=on scores such a
	// photo on its pixels alone, because a generic caption anchors even a VLM
	// on its text. Other endpoints score it with the caption as usual.
	WeakCaption bool `json:"weak_caption,omitempty"`
}

// multimodalRequest is the POST /v1/rerank-multimodal body. Aspects is set
// only for "<entity> <descriptor>" queries (see multimodalAspects).
type multimodalRequest struct {
	Query       string               `json:"query"`
	Instruction string               `json:"instruction"`
	Documents   []multimodalDocument `json:"documents"`
	RawScore    bool                 `json:"raw_score"`
	Aspects     []multimodalAspect   `json:"aspects,omitempty"`
}

// buildMultimodalRequest builds the VLM request for query and photos.
func buildMultimodalRequest(cfg configuration, query string, photos []*recordBundle) multimodalRequest {
	docs := make([]multimodalDocument, len(photos))
	var queryStems map[string]bool
	for i, b := range photos {
		docs[i].ImageBase64 = base64.StdEncoding.EncodeToString(b.Thumbnail.Data)
		if cfg.multimodalSendCaption() {
			if text, ok := buildPhotoSurrogate(b, min(cfg.RerankPhotoMaxChars, maxMultimodalDocBytes/4)); ok {
				docs[i].Text = truncateUTF8Bytes(text, maxMultimodalDocBytes)
				if queryStems == nil {
					queryStems = tokenSetOf(query)
				}
				docs[i].WeakCaption = weakPhotoCaption(b, queryStems)
			}
		}
	}
	instruction := cfg.RerankMultimodalInstruction
	if instruction == "" {
		instruction = defaultMultimodalInstruction
	}
	query = truncateUTF8Bytes(query, maxMultimodalQueryBytes)
	return multimodalRequest{
		Query:       query,
		Instruction: instruction,
		Documents:   docs,
		RawScore:    true,
		Aspects:     multimodalAspects(query, photos),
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
// yes/no logit margins in photo order.
func (r retriever) callMultimodalReranker(ctx context.Context, cfg configuration, query string, photos []*recordBundle) ([]float64, error) {
	body, err := json.Marshal(buildMultimodalRequest(cfg, query, photos))
	if err != nil {
		return nil, errors.New("could not encode multimodal reranker request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.RerankMultimodalEndpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("could not construct multimodal reranker request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if r.apiKey != "" {
		if req.URL.Scheme != "https" {
			return nil, errors.New("multimodal reranker authentication requires HTTPS")
		}
		req.Header.Set("Authorization", "Bearer "+r.apiKey)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, errMultimodalTimeout
		}
		return nil, errors.New("multimodal reranker request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("multimodal reranker returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxRerankResponseBytes+1))
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, errMultimodalTimeout
		}
		return nil, errors.New("multimodal reranker read failed")
	}
	if len(raw) > maxRerankResponseBytes {
		return nil, errors.New("multimodal reranker response exceeds size limit")
	}
	rs, err := decodeRerankScoresFull(raw, "tei", len(photos))
	if err != nil {
		return nil, err
	}
	// Margins are always compared in logit space: raw_score when present.
	return rs.logitSpace(), nil
}

// applyMultimodalMargins overlays VLM margins on the scores of the documents
// (head followed by band) the text reranker scored, and reports how many it
// replaced.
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
// Every replaced photo is marked MultimodalScored.
func applyMultimodalMargins(cfg configuration, scored []*recordBundle, scores []float64, margins map[*recordBundle]float64) int {
	n := overlayMultimodalMargins(cfg, scored, scores, margins)
	if n > 0 {
		for _, b := range scored {
			if _, ok := margins[b]; ok {
				b.MultimodalScored = true
			}
		}
	}
	return n
}

func overlayMultimodalMargins(cfg configuration, scored []*recordBundle, scores []float64, margins map[*recordBundle]float64) int {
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
			scores[i] = cfg.RerankMultimodalScale*margins[scored[i]] + cfg.RerankMultimodalBias
		}
		return len(idx)
	}
	if len(idx) == len(scored) && cfg.RerankScoreSpace == "logit" {
		for _, i := range idx {
			scores[i] = margins[scored[i]]
		}
		return len(idx)
	}
	if len(idx) < 2 {
		return 0
	}
	vlm := make([]float64, len(idx))
	text := make([]float64, len(idx))
	for j, i := range idx {
		vlm[j], text[j] = margins[scored[i]], scores[i]
	}
	vMean, vSD := meanSD(vlm)
	tMean, tSD := meanSD(text)
	if !(vSD > 1e-9) || math.IsNaN(tMean) {
		return 0
	}
	if !(tSD > 1e-9) {
		tSD = vSD // the text model could not separate them: keep the VLM's own spread
	}
	for j, i := range idx {
		scores[i] = tMean + tSD*(vlm[j]-vMean)/vSD
	}
	return len(idx)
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

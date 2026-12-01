package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

const (
	maxRerankResponseBytes = 1 << 20
	// rerankSafetyMargin reserves headroom before an absolute context deadline
	// expires so fallback_on_error: true can serialize and return Stage-1 ranked
	// results cleanly instead of hitting the engine's hard HTTP 503 bound.
	rerankSafetyMargin = 300 * time.Millisecond
	// budgetTransportMargin adds extra conservative slack to relative
	// req.Budget.RemainingTimeMS snapshots, which the engine captures before
	// inbound HTTP transport and JSON request decoding (prior to started).
	budgetTransportMargin  = 200 * time.Millisecond
	rerankBudgetMargin     = rerankSafetyMargin + budgetTransportMargin
	defaultRerankTimeoutMS = 12000
)

var errRerankTimeout = errors.New("reranker request timed out")

// computeRerankDeadline bounds the reranker HTTP call to the earliest of:
//   - now + timeoutMS
//   - started + budget.RemainingTimeMS - (rerankSafetyMargin + budgetTransportMargin)
//   - ctx.Deadline() - rerankSafetyMargin
//
// Subtracting both inbound transport/decode slack and outbound serialization
// headroom from relative budget snapshots ensures fallback serialization fits
// before engine cancellation even when inbound HTTP latency is non-trivial.
// Returns (_, false) when no positive rerank window remains.
func computeRerankDeadline(
	ctx context.Context,
	budget *quivrplugin.SearchBudget,
	timeoutMS int,
	started, now time.Time,
) (time.Time, bool) {
	if timeoutMS <= 0 {
		timeoutMS = defaultRerankTimeoutMS
	}
	deadline := now.Add(time.Duration(timeoutMS) * time.Millisecond)
	if budget != nil {
		budgetDeadline := started.Add(time.Duration(budget.RemainingTimeMS)*time.Millisecond - rerankBudgetMargin)
		if budgetDeadline.Before(deadline) {
			deadline = budgetDeadline
		}
	}
	if parentDeadline, ok := ctx.Deadline(); ok {
		ctxDeadline := parentDeadline.Add(-rerankSafetyMargin)
		if ctxDeadline.Before(deadline) {
			deadline = ctxDeadline
		}
	}
	if !deadline.After(now) {
		return deadline, false
	}
	return deadline, true
}

type rerankResult struct {
	Index          *int     `json:"index"`
	Score          *float64 `json:"score"`
	RelevanceScore *float64 `json:"relevance_score"`
	RawScore       *float64 `json:"raw_score"`
}

// rerankScores carries calibrated probabilities (or raw scores) plus, when the
// endpoint exposes them, unsaturated raw relevance margins (e.g. logit(yes)-logit(no)).
type rerankScores struct {
	Prob []float64
	Raw  []float64 // nil when the endpoint returns no raw margins
}

// logitSpace returns per-document unsaturated relevance margins: the endpoint's
// explicit raw_score when present, else log(p/(1-p)) with p clamped away from 0
// and 1. Endpoints returning raw logits directly in score (without raw_score)
// should set rerank_score_space: "prob" so values pass through untransformed.
func (s rerankScores) logitSpace() []float64 {
	if s.Raw != nil {
		out := make([]float64, len(s.Raw))
		copy(out, s.Raw)
		return out
	}
	out := make([]float64, len(s.Prob))
	const eps = 1e-7
	for i, p := range s.Prob {
		p = math.Min(math.Max(p, eps), 1-eps)
		out[i] = math.Log(p / (1 - p))
	}
	return out
}

func newRerankHTTPClient() *http.Client {
	rt := http.DefaultTransport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		cloned := base.Clone()
		cloned.MaxIdleConns = 32
		cloned.MaxIdleConnsPerHost = 16
		rt = cloned
	}
	return &http.Client{
		Transport: rt,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// callRerankerSharded splits docs into n interleaved shards scored by
// concurrent requests (so a multi-container endpoint scores them on separate
// GPUs) and merges the results back into document order. Any shard failure
// cancels sibling shards and returns the root error that triggered cancellation.
func (r retriever) callRerankerSharded(ctx context.Context, cfg configuration, query string, docs []string, n int) (rerankScores, error) {
	if len(docs) == 0 {
		return rerankScores{}, nil
	}
	if n <= 1 || len(docs) < 2*n {
		return r.callRerankerScores(ctx, cfg, query, docs)
	}
	shards := make([][]int, n)
	for i := range docs {
		shards[i%n] = append(shards[i%n], i)
	}
	shardCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make([]rerankScores, n)
	var firstErr error
	var errOnce sync.Once
	var wg sync.WaitGroup
	for s := range shards {
		wg.Add(1)
		go func(s int) {
			defer wg.Done()
			part := make([]string, len(shards[s]))
			for j, idx := range shards[s] {
				part[j] = docs[idx]
			}
			res, err := r.callRerankerScores(shardCtx, cfg, query, part)
			if err != nil {
				errOnce.Do(func() { firstErr = err })
				cancel()
				return
			}
			results[s] = res
		}(s)
	}
	wg.Wait()
	if firstErr != nil {
		return rerankScores{}, firstErr
	}
	out := rerankScores{Prob: make([]float64, len(docs)), Raw: make([]float64, len(docs))}
	for s := range shards {
		if results[s].Raw == nil {
			out.Raw = nil
		}
		for j, idx := range shards[s] {
			out.Prob[idx] = results[s].Prob[j]
			if out.Raw != nil {
				out.Raw[idx] = results[s].Raw[j]
			}
		}
	}
	return out, nil
}

// shardedRequests is the number of HTTP requests callRerankerSharded issues
// for n documents.
func shardedRequests(cfg configuration, n int) int {
	if n == 0 {
		return 0
	}
	if p := cfg.RerankParallelRequests; p > 1 && n >= 2*p {
		return p
	}
	return 1
}

// fixedScores is the outcome of scoreFixedWindow.
type fixedScores struct {
	scores                          []float64
	docsSent, requests, textSkipped int
	// mm is the multimodal result when scoreFixedWindow had to wait for it.
	mm *multimodalResult
	// neutralReason is set when both the multimodal call and the text
	// fallback for the skipped photos failed: those photos got the mean of
	// the other documents' scores (neutral reranker evidence).
	neutralReason string
	neutral       []int
}

// scoreFixedWindow scores the fixed-depth window docs with the text reranker,
// except the documents skip marks: VLM photos whose multimodal scores will
// replace the text ones (see textSkipMask). Their slots are left for
// applyMultimodalMargins; when the multimodal call fails they are text-scored
// after all, so the outcome matches scoring every document with the text
// reranker up front. If that late text call fails too (typically because the
// VLM timeout consumed the deadline), the other documents keep their valid
// scores and the skipped photos get their mean, so the blend falls back to
// Stage-1 evidence for them; with no other document scored, the error is
// returned (a full Stage-1 fallback).
func (r retriever) scoreFixedWindow(ctx context.Context, cfg configuration, query string, docs []string, skip []bool, mmCh <-chan multimodalResult) (fixedScores, error) {
	out := fixedScores{scores: make([]float64, len(docs))}
	var textIdx, skipIdx []int
	for i := range docs {
		if i < len(skip) && skip[i] {
			skipIdx = append(skipIdx, i)
		} else {
			textIdx = append(textIdx, i)
		}
	}
	score := func(idx []int) error {
		if len(idx) == 0 {
			return nil
		}
		part := make([]string, len(idx))
		for j, i := range idx {
			part[j] = docs[i]
		}
		rs, err := r.callRerankerSharded(ctx, cfg, query, part, cfg.RerankParallelRequests)
		out.docsSent += len(part)
		out.requests += shardedRequests(cfg, len(part))
		if err != nil {
			return err
		}
		for j, v := range cfg.scoresOf(rs) {
			out.scores[idx[j]] = v
		}
		return nil
	}
	if err := score(textIdx); err != nil {
		return out, err
	}
	if len(skipIdx) == 0 || mmCh == nil {
		return out, nil
	}
	res := <-mmCh
	out.mm = &res
	if res.err == nil {
		out.textSkipped = len(skipIdx)
		return out, nil
	}
	err := score(skipIdx)
	if err == nil {
		return out, nil
	}
	if len(textIdx) == 0 {
		return out, err
	}
	mean := 0.0
	for _, i := range textIdx {
		mean += out.scores[i]
	}
	mean /= float64(len(textIdx))
	for _, i := range skipIdx {
		out.scores[i] = mean
	}
	out.neutral = skipIdx
	out.neutralReason = "photo_text_error"
	if errors.Is(err, errRerankTimeout) {
		out.neutralReason = "photo_text_timeout"
	}
	return out, nil
}

// textSkipMask marks the documents of scored (the fixed window: head then
// band) that are VLM photos whose text-reranker pass is redundant because a
// successful multimodal call fully replaces their scores. It returns nil when
// nothing can be skipped.
func textSkipMask(cfg configuration, scored, vlmPhotos []*recordBundle) []bool {
	if len(vlmPhotos) == 0 || len(scored) == 0 {
		return nil
	}
	inVLM := make(map[*recordBundle]bool, len(vlmPhotos))
	for _, b := range vlmPhotos {
		inVLM[b] = true
	}
	all := true
	for _, b := range scored {
		if !inVLM[b] {
			all = false
			break
		}
	}
	if !cfg.multimodalReplacesText(all) {
		return nil
	}
	mask := make([]bool, len(scored))
	for i, b := range scored {
		mask[i] = inVLM[b]
	}
	return mask
}

func (r retriever) callRerankerScores(ctx context.Context, cfg configuration, query string, docs []string) (rerankScores, error) {
	var payload any
	switch cfg.RerankProtocol {
	case "cohere":
		payload = struct {
			Model     string   `json:"model"`
			Query     string   `json:"query"`
			Documents []string `json:"documents"`
			TopN      int      `json:"top_n"`
		}{cfg.RerankModel, query, docs, len(docs)}
	default:
		payload = struct {
			Query       string   `json:"query"`
			Texts       []string `json:"texts"`
			Truncate    bool     `json:"truncate"`
			Instruction string   `json:"instruction,omitempty"`
		}{query, docs, true, cfg.RerankInstruction}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return rerankScores{}, errors.New("could not encode reranker request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.RerankEndpoint, bytes.NewReader(body))
	if err != nil {
		return rerankScores{}, errors.New("could not construct reranker request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if r.apiKey != "" {
		if req.URL.Scheme != "https" {
			return rerankScores{}, errors.New("reranker authentication requires HTTPS")
		}
		req.Header.Set("Authorization", "Bearer "+r.apiKey)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return rerankScores{}, errRerankTimeout
		}
		return rerankScores{}, errors.New("reranker request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return rerankScores{}, fmt.Errorf("reranker returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxRerankResponseBytes+1))
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return rerankScores{}, errRerankTimeout
		}
		return rerankScores{}, errors.New("reranker read failed")
	}
	if len(raw) > maxRerankResponseBytes {
		return rerankScores{}, errors.New("reranker response exceeds size limit")
	}
	return decodeRerankScoresFull(raw, cfg.RerankProtocol, len(docs))
}

func decodeRerankScoresFull(raw []byte, protocol string, count int) (rerankScores, error) {
	var results []rerankResult
	var err error
	if protocol == "cohere" {
		var envelope struct {
			Results []rerankResult `json:"results"`
		}
		err = json.Unmarshal(raw, &envelope)
		results = envelope.Results
	} else {
		err = json.Unmarshal(raw, &results)
	}
	invalid := errors.New("reranker response must contain one valid score per document")
	if err != nil || len(results) != count {
		return rerankScores{}, invalid
	}
	scores := make([]float64, count)
	rawScores := make([]float64, count)
	allRaw := count > 0
	seen := make([]bool, count)
	for _, entry := range results {
		score := entry.Score
		if protocol == "cohere" {
			score = entry.RelevanceScore
		}
		if entry.Index == nil || *entry.Index < 0 || *entry.Index >= count ||
			seen[*entry.Index] || score == nil || math.IsNaN(*score) || math.IsInf(*score, 0) {
			return rerankScores{}, invalid
		}
		scores[*entry.Index] = *score
		seen[*entry.Index] = true
		if entry.RawScore != nil && !math.IsNaN(*entry.RawScore) && !math.IsInf(*entry.RawScore, 0) {
			rawScores[*entry.Index] = *entry.RawScore
		} else {
			allRaw = false
		}
	}
	out := rerankScores{Prob: scores}
	if allRaw {
		out.Raw = rawScores
	}
	return out, nil
}

// Modality-adaptive progressive reranking (rerank_depth_policy).
//
// Instead of one fixed-depth request, a cheap probe request scores a small
// stratified sample, the probe's best-scoring document reveals the query's
// intent (text or photo), and at most one extension request scores only the
// extra documents that intent warrants. Documents scored by the probe are never
// sent again. Each request is a single unsharded call, so a rerank costs at
// most two HTTP requests.
const (
	depthPolicyFixed   = "fixed"
	depthPolicyMapSafe = "map_safe"
	depthPolicyMapFast = "map_fast"
	// depthPolicyJoint1520 scores the Stage-1 top 15 in one request unless the
	// pool is an ambiguous mix, where a stratified probe decides between a
	// stratified top 10 + 10 and the Stage-1 top 15.
	depthPolicyJoint1520 = "joint_15_20"
	// depthPolicyProbeCV picks the depth from a 10-document probe with
	// cross-validated ordinal logistic heads (see probeCVDepth).
	depthPolicyProbeCV = "probe_cv"

	// probeSingleN is the probe size for a single-modality scope.
	probeSingleN = 10
	// probeStratN is the per-modality probe size for a mixed scope.
	probeStratN = 5
)

// depthBudget holds the candidate budgets (counted within the Stage-1 rerank
// window) of one depth policy. TextK and PhotoK apply to single-modality
// scopes. For mixed scopes the budget is the stratified (text, photo) top-N
// pair of the intent the probe revealed.
type depthBudget struct {
	TextK, PhotoK        int
	MixTextT, MixTextP   int // text intent: top-T text + top-P photos
	MixPhotoT, MixPhotoP int // photo intent: top-T text + top-P photos
}

func depthBudgetFor(policy string) (depthBudget, bool) {
	switch policy {
	case depthPolicyMapSafe:
		return depthBudget{TextK: 45, PhotoK: 30, MixTextT: 25, MixTextP: 10, MixPhotoT: 10, MixPhotoP: 40}, true
	case depthPolicyMapFast:
		return depthBudget{TextK: 50, PhotoK: 20, MixTextT: 30, MixTextP: 10, MixPhotoT: 5, MixPhotoP: 15}, true
	}
	return depthBudget{}, false
}

// Constants of the joint_15_20 policy.
const (
	jointTopK = 15
	// jointStratN is the per-modality depth of the bimodal extension.
	jointStratN = 10
	// jointAmbiguousZGap is the largest |Z_text - Z_image| (Stage-1 CARZ peak
	// z-scores) at which a mixed pool is ambiguous and gets a probe.
	jointAmbiguousZGap = 2.5
)

// Constants of the probe_cv policy: the standardization and the five ordinal
// logistic heads were fitted with 5-fold cross-validation, then refitted on the
// full set. Feature order: max_logit, logit_gap_0_9, logit_min,
// probe_text_share, stage1_carz_gap_1_10, stage1_moor_diff.
var (
	probeCVMean  = [6]float64{4.82959, 10.33289, -5.50330, 0.20750, 1.27620, -1.02978}
	probeCVScale = [6]float64{2.63385, 5.08588, 4.57049, 0.39419, 1.55485, 2.19314}
	probeCVHeads = []struct {
		K int
		W [6]float64
		B float64
	}{
		{10, [6]float64{+0.40891, -0.01494, +0.25226, -0.17527, +0.45435, -0.48436}, +1.93875},
		{15, [6]float64{+0.34874, -0.07670, +0.28632, -0.21003, +0.32517, -0.54093}, +2.18845},
		{20, [6]float64{+0.29358, +0.07512, +0.08559, -0.35000, +0.13906, -0.50968}, +2.28898},
		{30, [6]float64{+0.01111, -0.11318, +0.13235, -0.15078, +0.23575, -0.30796}, +2.47395},
		{45, [6]float64{+0.07006, +0.09906, -0.06986, -0.45676, +0.21350, -0.18468}, +4.05753},
	}
)

const (
	// probeCVTauSafe is the probability a head must reach for its depth to be
	// judged safe; probeCVMaxK applies when no head reaches it.
	probeCVTauSafe = 0.77
	probeCVMaxK    = 50
)

// probeCVFeatures are the raw (unstandardized) probe_cv inputs.
type probeCVFeatures struct {
	MaxLogit       float64 // best probe score
	LogitGap09     float64 // best minus 10th-best probe score (last when fewer)
	LogitMin       float64 // lowest probe score
	ProbeTextShare float64 // fraction of probe documents that are text Records
	CARZGap110     float64 // Stage-1 best CARZ z-score, rank 1 minus rank 10
	MOORDiff       float64 // Z_text - Z_image (Stage-1 CARZ peaks), 0 when single-modality
}

func (f probeCVFeatures) vector() [6]float64 {
	return [6]float64{f.MaxLogit, f.LogitGap09, f.LogitMin, f.ProbeTextShare, f.CARZGap110, f.MOORDiff}
}

// probeCVDepth returns the smallest K whose head judges it safe, else
// probeCVMaxK, capped at limit (the rerank window).
func probeCVDepth(f probeCVFeatures, limit int) int {
	x := f.vector()
	var z [6]float64
	for i := range x {
		z[i] = (x[i] - probeCVMean[i]) / probeCVScale[i]
	}
	k := probeCVMaxK
	for _, h := range probeCVHeads {
		logit := h.B
		for i := range z {
			logit += h.W[i] * z[i]
		}
		if sigmoid(logit) >= probeCVTauSafe {
			k = h.K
			break
		}
	}
	return min(k, limit)
}

// newProbeCVFeatures computes the probe_cv features from the probe documents
// (window indices), their scores and the Stage-1 pool.
func newProbeCVFeatures(window []*recordBundle, probe []int, scores []float64, peaks stage1Peaks, carzGap float64) probeCVFeatures {
	var f probeCVFeatures
	if len(scores) > 0 {
		desc := slices.Clone(scores)
		sort.Sort(sort.Reverse(sort.Float64Slice(desc)))
		f.MaxLogit = desc[0]
		f.LogitGap09 = desc[0] - desc[min(9, len(desc)-1)]
		f.LogitMin = desc[len(desc)-1]
		text := 0
		for _, w := range probe {
			if !isPhotoBundle(window[w]) {
				text++
			}
		}
		f.ProbeTextShare = float64(text) / float64(len(probe))
	}
	f.CARZGap110 = carzGap
	if peaks.mixed() {
		f.MOORDiff = peaks.Text - peaks.Image
	}
	return f
}

// stage1Peaks holds the Stage-1 CARZ peak z-scores of the text and image
// modalities of a pool.
type stage1Peaks struct {
	Text, Image       float64
	HasText, HasImage bool
}

func (p stage1Peaks) mixed() bool { return p.HasText && p.HasImage }

// stage1PoolSignals returns the text and image CARZ peaks of the pool and the
// gap between the best and 10th-best Record CARZ z-score (each Record scored by
// its best modality).
func (c configuration) stage1PoolSignals(bundles []*recordBundle) (stage1Peaks, float64) {
	null := c.stage1CARZ(bundles)
	var p stage1Peaks
	for mod, cz := range null {
		if baseModality(mod) == "image" {
			if !p.HasImage || cz.Peak > p.Image {
				p.Image, p.HasImage = cz.Peak, true
			}
		} else if !p.HasText || cz.Peak > p.Text {
			p.Text, p.HasText = cz.Peak, true
		}
	}
	var zs []float64
	for _, b := range bundles {
		best, ok := 0.0, false
		for mod, h := range b.DenseByModality {
			if z := null[mod].z(h.Score); !ok || z > best {
				best, ok = z, true
			}
		}
		if ok {
			zs = append(zs, best)
		}
	}
	gap := 0.0
	if len(zs) > 1 {
		sort.Sort(sort.Reverse(sort.Float64Slice(zs)))
		gap = zs[0] - zs[min(9, len(zs)-1)]
	}
	return p, gap
}

// windowIsMixed reports whether the rerank window holds both text and photo
// Records.
func windowIsMixed(window []*recordBundle) bool {
	text, photo := false, false
	for _, b := range window {
		if isPhotoBundle(b) {
			photo = true
		} else {
			text = true
		}
	}
	return text && photo
}

// maxByModality returns the best probe score of the text and photo documents.
func maxByModality(window []*recordBundle, idx []int, scores []float64) (text, photo float64, hasText, hasPhoto bool) {
	for i, w := range idx {
		if isPhotoBundle(window[w]) {
			if !hasPhoto || scores[i] > photo {
				photo, hasPhoto = scores[i], true
			}
		} else if !hasText || scores[i] > text {
			text, hasText = scores[i], true
		}
	}
	return text, photo, hasText, hasPhoto
}

func isPhotoBundle(b *recordBundle) bool { return b.effectiveModality() == "image" }

// firstN returns the indices 0..n-1 clipped to the window length.
func firstN(window []*recordBundle, n int) []int {
	n = min(max(n, 0), len(window))
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// stratified returns, in Stage-1 order, the indices of the first text text
// bundles and the first photo photo bundles of the window.
func stratified(window []*recordBundle, text, photo int) []int {
	var out []int
	nt, np := 0, 0
	for i, b := range window {
		if isPhotoBundle(b) {
			if np < photo {
				np++
				out = append(out, i)
			}
		} else if nt < text {
			nt++
			out = append(out, i)
		}
	}
	return out
}

// unionIdx merges index sets into one ascending, duplicate-free slice.
func unionIdx(sets ...[]int) []int {
	var out []int
	for _, s := range sets {
		out = append(out, s...)
	}
	sort.Ints(out)
	return slices.Compact(out)
}

func diffIdx(a, b []int) []int {
	var out []int
	for _, i := range a {
		if !slices.Contains(b, i) {
			out = append(out, i)
		}
	}
	return out
}

// progressiveResult is the scored head (the scored union, in Stage-1 order),
// the unscored tail (Stage-1 order) and the scores of the head followed by the
// Recall Band documents, ready for the shared blend.
type progressiveResult struct {
	head, tail                      []*recordBundle
	scores                          []float64
	bs, tailOffset, bandN           int
	bandGated                       bool
	docsSent, requests, textSkipped int
	mm                              *multimodalResult
	// partialReason is set when the extension request failed and only the
	// probe documents were scored (fallback_on_error: true).
	partialReason string
}

// scoreProgressive runs the probe and extension requests over window (the
// Stage-1 top rerank_top_k of bundles). A probe failure is returned as an
// error; an extension failure returns the probe-only result when
// fallback_on_error is set and the error otherwise.
func (r retriever) scoreProgressive(
	ctx context.Context,
	req *quivrplugin.SearchRequest,
	cfg configuration,
	opts surrogateOpts,
	window, bundles []*recordBundle,
	maxDocChars int,
	tier cascadeTier,
	reserved map[*recordBundle]bool,
	mmPhotos []*recordBundle,
	mmCh <-chan multimodalResult,
) (progressiveResult, error) {
	policy := cfg.RerankDepthPolicy
	modalities := req.Scope.Modalities
	single := len(modalities) == 1

	var probe []int
	var peaks stage1Peaks
	var carzGap float64
	mixedPool := windowIsMixed(window)
	switch policy {
	case depthPolicyJoint1520, depthPolicyProbeCV:
		peaks, carzGap = cfg.stage1PoolSignals(bundles)
		switch {
		case policy == depthPolicyJoint1520 && (!mixedPool || !peaks.mixed() || math.Abs(peaks.Text-peaks.Image) > jointAmbiguousZGap):
			// Clear intent: no probe, the Stage-1 top 15 in one request.
		case mixedPool:
			probe = stratified(window, probeStratN, probeStratN)
		default:
			probe = firstN(window, probeSingleN)
		}
	case depthPolicyMapSafe, depthPolicyMapFast:
		if single {
			probe = firstN(window, probeSingleN)
		} else {
			probe = stratified(window, probeStratN, probeStratN)
		}
	}
	docsOf := func(idx []int) []string {
		docs := make([]string, len(idx))
		for i, w := range idx {
			docs[i] = opts.rerankDoc(window[w], maxDocChars, cfg.RerankPhotoMaxChars, false)
		}
		return docs
	}
	var res progressiveResult
	var probeScores []float64
	if len(probe) > 0 {
		probeDocs := docsOf(probe)
		res.docsSent, res.requests = len(probeDocs), 1
		rs, err := r.callRerankerScores(ctx, cfg, req.Query.Text, probeDocs)
		if err != nil {
			return res, err
		}
		probeScores = cfg.scoresOf(rs)
	}

	var want []int
	switch policy {
	case depthPolicyJoint1520:
		want = firstN(window, jointTopK)
		if len(probe) > 0 {
			lt, lp, hasT, hasP := maxByModality(window, probe, probeScores)
			if hasT && hasP && math.Abs(lt-lp) <= cfg.RerankBimodalGapLogits && min(lt, lp) >= cfg.RerankBimodalFloorLogits {
				want = stratified(window, jointStratN, jointStratN)
			}
		}
	case depthPolicyProbeCV:
		f := newProbeCVFeatures(window, probe, probeScores, peaks, carzGap)
		want = firstN(window, probeCVDepth(f, len(window)))
	default:
		want = mapDepthWant(cfg.RerankDepthPolicy, window, probe, probeScores, single, modalities)
	}
	want = unionIdx(probe, want)
	// Depth monotonicity: with adaptive_cascade on, the full tier must never
	// rerank fewer (or different leading) documents than the fast tier would
	// have, whatever the progressive policy decided.
	if tier == cascadeTierFull && cfg.AdaptiveCascade {
		if fastK, _ := cfg.rerankParams(cascadeTierFast); fastK > 0 {
			want = unionIdx(want, firstN(window, fastK))
		}
	}
	if len(reserved) > 0 {
		var resIdx []int
		for i, b := range window {
			if reserved[b] {
				resIdx = append(resIdx, i)
			}
		}
		if len(resIdx) > 0 {
			want = unionIdx(want, resIdx)
		}
	}
	extra := diffIdx(want, probe)

	scoreByIdx := make(map[int]float64, len(want))
	for i, w := range probe {
		scoreByIdx[w] = probeScores[i]
	}
	partition := func(idx []int) (head, tail []*recordBundle) {
		in := make(map[*recordBundle]bool, len(idx))
		for _, w := range idx {
			in[window[w]] = true
			head = append(head, window[w])
		}
		for _, b := range bundles {
			if !in[b] {
				tail = append(tail, b)
			}
		}
		return head, tail
	}
	head, tail := partition(want)
	res.bs, res.tailOffset, res.bandN, res.bandGated = recallBandWindow(tier, cfg, req.Limit, len(head), bandTailLen(tail))

	extDocs := docsOf(extra)
	for i := 0; i < res.bandN; i++ {
		extDocs = append(extDocs, opts.rerankDoc(tail[res.tailOffset+i], cfg.RerankBandMaxChars, cfg.RerankPhotoMaxChars, true))
	}
	var skip []bool
	if cfg.RerankProgressiveSkipVLText && mmCh != nil {
		// Use the entire overlay set to check authority, including the probe
		// and band. Only document slots in the extension may be omitted.
		overlay := slices.Clone(head)
		for i := 0; i < res.bandN; i++ {
			overlay = append(overlay, tail[res.tailOffset+i])
		}
		mask := textSkipMask(cfg, overlay, mmPhotos)
		if mask != nil {
			skip = make([]bool, len(extDocs))
			for i, w := range extra {
				skip[i] = mask[slices.Index(want, w)]
			}
			copy(skip[len(extra):], mask[len(head):])
		}
	}
	extScores, err := r.scoreProgressiveExtension(ctx, cfg, req.Query.Text, extDocs, skip, mmCh, &res)
	if err != nil {
		// Without a probe there are no scores to keep: a full fallback.
		if len(probe) == 0 || !cfg.fallbackOnError() {
			return res, err
		}
		// Keep the probe logits: rank the probe documents above the rest.
		reason := "extend_error"
		if errors.Is(err, errRerankTimeout) {
			reason = "extend_timeout"
		}
		res.head, res.tail = partition(probe)
		res.scores = probeScores
		res.bs, res.tailOffset, res.bandN, res.bandGated = 0, 0, 0, false
		res.partialReason = reason
		return res, nil
	}
	for i, w := range extra {
		scoreByIdx[w] = extScores[i]
	}
	res.head, res.tail = head, tail
	res.scores = make([]float64, 0, len(want)+res.bandN)
	for _, w := range want {
		res.scores = append(res.scores, scoreByIdx[w])
	}
	res.scores = append(res.scores, extScores[len(extra):]...)
	return res, nil
}

// scoreProgressiveExtension leaves slots for the shared VL overlay while
// scoring the remaining extension rows concurrently with VL. If VL fails,
// rescore the complete extension to recover the parent's text batch.
func (r retriever) scoreProgressiveExtension(ctx context.Context, cfg configuration, query string,
	docs []string, skip []bool, mmCh <-chan multimodalResult, res *progressiveResult,
) ([]float64, error) {
	score := func(batch []string) ([]float64, error) {
		if len(batch) == 0 {
			return nil, nil
		}
		res.docsSent += len(batch)
		res.requests++
		scores, err := r.callRerankerScores(ctx, cfg, query, batch)
		return cfg.scoresOf(scores), err
	}
	if !slices.Contains(skip, true) {
		return score(docs)
	}
	batch := make([]string, 0, len(docs))
	for i, doc := range docs {
		if !skip[i] {
			batch = append(batch, doc)
		}
	}
	scores, err := score(batch)
	if err != nil {
		return nil, err
	}
	mm := <-mmCh
	res.mm = &mm
	if mm.err != nil {
		return score(docs)
	}
	out := make([]float64, len(docs))
	j := 0
	for i, omitted := range skip {
		if omitted {
			res.textSkipped++
		} else {
			out[i] = scores[j]
			j++
		}
	}
	return out, nil
}

// mapDepthWant returns the documents the map_safe and map_fast budgets warrant
// once the probe revealed the intent: the scope's modality, or the modality of
// the probe's best document.
func mapDepthWant(policy string, window []*recordBundle, probe []int, probeScores []float64, single bool, modalities []string) []int {
	budget, _ := depthBudgetFor(policy)
	photoIntent := single && modalities[0] == "image"
	if !single && len(probeScores) > 0 {
		best := 0
		for i, v := range probeScores {
			if v > probeScores[best] {
				best = i
			}
		}
		photoIntent = isPhotoBundle(window[probe[best]])
	}
	switch {
	case single && photoIntent:
		return firstN(window, budget.PhotoK)
	case single:
		return firstN(window, budget.TextK)
	case photoIntent:
		return stratified(window, budget.MixPhotoT, budget.MixPhotoP)
	default:
		return stratified(window, budget.MixTextT, budget.MixTextP)
	}
}

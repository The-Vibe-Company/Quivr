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
	head, tail            []*recordBundle
	scores                []float64
	bs, tailOffset, bandN int
	bandGated             bool
	docsSent, requests    int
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
	window, bundles []*recordBundle,
	maxDocChars int,
	tier cascadeTier,
) (progressiveResult, error) {
	budget, _ := depthBudgetFor(cfg.RerankDepthPolicy)
	modalities := req.Scope.Modalities
	single := len(modalities) == 1

	var probe []int
	if single {
		probe = firstN(window, probeSingleN)
	} else {
		probe = stratified(window, probeStratN, probeStratN)
	}
	docsOf := func(idx []int) []string {
		docs := make([]string, len(idx))
		for i, w := range idx {
			docs[i] = buildRerankDoc(window[w], maxDocChars, cfg.RerankPhotoMaxChars, false)
		}
		return docs
	}
	probeDocs := docsOf(probe)
	res := progressiveResult{docsSent: len(probeDocs), requests: 1}
	rs, err := r.callRerankerScores(ctx, cfg, req.Query.Text, probeDocs)
	if err != nil {
		return res, err
	}
	probeScores := cfg.scoresOf(rs)

	// Intent: the scope's modality, or the modality of the probe's best document.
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
	var want []int
	switch {
	case single && photoIntent:
		want = firstN(window, budget.PhotoK)
	case single:
		want = firstN(window, budget.TextK)
	case photoIntent:
		want = stratified(window, budget.MixPhotoT, budget.MixPhotoP)
	default:
		want = stratified(window, budget.MixTextT, budget.MixTextP)
	}
	want = unionIdx(probe, want)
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
	res.bs, res.tailOffset, res.bandN, res.bandGated = recallBandWindow(tier, cfg, req.Limit, len(head), len(tail))

	extDocs := docsOf(extra)
	for i := 0; i < res.bandN; i++ {
		extDocs = append(extDocs, buildRerankDoc(tail[res.tailOffset+i], cfg.RerankBandMaxChars, cfg.RerankPhotoMaxChars, true))
	}
	var extScores []float64
	if len(extDocs) > 0 {
		res.docsSent += len(extDocs)
		res.requests++
		ers, err := r.callRerankerScores(ctx, cfg, req.Query.Text, extDocs)
		if err != nil {
			if !cfg.fallbackOnError() {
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
		extScores = cfg.scoresOf(ers)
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

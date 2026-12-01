package plugin

import (
	"math"
	"sort"
	"strings"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

const (
	multimodalDepthFixed              = "fixed"
	multimodalDepthDisagreement       = "disagreement"
	multimodalDepthProtectedAgreement = "protected_agreement"

	defaultRerankMultimodalTopKMin       = 8
	defaultRerankMultimodalAgreeJaccard  = 0.6
	defaultRerankMultimodalAgreeMargin   = 1.0
	defaultSkipVisualDisagreeZThreshold  = 1.0
	multimodalDisagreementTopN           = 10
	multimodalSkipRequiredTopConfidenceN = 3
)

// bundlePureVisualScore returns the photo's pure-visual (non-joint, non-crop)
// dense cosine score as captured by Stage-1 fusion
// (fuseAndScoreWithVisualDetailed), which is authoritative even when a joint
// segment outscored visual_full in the shared "image" bucket. A photo without
// a pure-visual hit, or a nil map, has none.
func bundlePureVisualScore(b *recordBundle, pureVisual map[*recordBundle]float64) (float64, bool) {
	if b == nil || !isPhotoBundle(b) {
		return 0, false
	}
	s, ok := pureVisual[b]
	return s, ok
}

// bundleVisualLegScore returns the best visual-leg dense score of a photo for
// cross-modal disagreement routing, preferring pure-visual cosine and falling
// back to joint image dense hits when no pure-visual hit exists.
func bundleVisualLegScore(b *recordBundle, pureVisual map[*recordBundle]float64) (float64, bool) {
	if s, ok := bundlePureVisualScore(b, pureVisual); ok {
		return s, true
	}
	if b == nil || !isPhotoBundle(b) {
		return 0, false
	}
	best, found := 0.0, false
	for k, h := range b.DenseByModality {
		if baseModality(k) != "image" {
			continue
		}
		if !found || h.Score > best {
			best, found = h.Score, true
		}
	}
	if found {
		return best, true
	}
	if b.HasDense {
		return b.DenseScore, true
	}
	return 0, false
}

// reserveVisualWindow guarantees that the top reserveK pure-visual ("full")
// photos across bundles sit inside the rerank window bundles[:topK], even when
// BM25/caption legs scored them 0. It returns the (possibly reordered) slice,
// the full set of top-reserveK pure-visual photos, and the subset that had to
// be promoted from bundles[topK:] into bundles[:topK].
//
// When reserveK <= 0 or topK <= 0, it returns bundles unchanged with nil maps.
func reserveVisualWindow(
	bundles []*recordBundle,
	topK, reserveK int,
	pureVisual map[*recordBundle]float64,
) (out []*recordBundle, reserved, promoted map[*recordBundle]bool) {
	if reserveK <= 0 || topK <= 0 || len(bundles) == 0 {
		return bundles, nil, nil
	}
	type visItem struct {
		b     *recordBundle
		pos   int
		score float64
	}
	var vis []visItem
	for i, b := range bundles {
		if b.NearDup {
			continue
		}
		if s, ok := bundlePureVisualScore(b, pureVisual); ok {
			vis = append(vis, visItem{b: b, pos: i, score: s})
		}
	}
	if len(vis) == 0 {
		return bundles, nil, nil
	}
	sort.SliceStable(vis, func(i, j int) bool {
		if vis[i].score != vis[j].score {
			return vis[i].score > vis[j].score
		}
		if vis[i].pos != vis[j].pos {
			return vis[i].pos < vis[j].pos
		}
		return vis[i].b.RecordID < vis[j].b.RecordID
	})
	limit := min(reserveK, min(topK, len(vis)))
	reserved = make(map[*recordBundle]bool, limit)
	var missing []*recordBundle
	for i := 0; i < limit; i++ {
		b := vis[i].b
		reserved[b] = true
		if vis[i].pos >= topK {
			missing = append(missing, b)
		}
	}
	if len(missing) == 0 {
		return bundles, reserved, nil
	}

	// Displace the lowest-ranked len(missing) non-reserved items from head into
	// the front of tail, preserving relative Stage-1 order everywhere.
	nonRes := make([]int, 0, topK)
	for i := 0; i < topK; i++ {
		if !reserved[bundles[i]] {
			nonRes = append(nonRes, i)
		}
	}
	dropN := min(len(missing), len(nonRes))
	if dropN == 0 {
		return bundles, reserved, nil
	}
	missing = missing[:dropN]
	promoted = make(map[*recordBundle]bool, dropN)
	for _, b := range missing {
		promoted[b] = true
	}
	displaced := make(map[*recordBundle]bool, dropN)
	displacedList := make([]*recordBundle, 0, dropN)
	for _, idx := range nonRes[len(nonRes)-dropN:] {
		displaced[bundles[idx]] = true
		displacedList = append(displacedList, bundles[idx])
	}

	out = make([]*recordBundle, 0, len(bundles))
	for i := 0; i < topK; i++ {
		if !displaced[bundles[i]] {
			out = append(out, bundles[i])
		}
	}
	out = append(out, missing...)
	out = append(out, displacedList...)
	for i := topK; i < len(bundles); i++ {
		if !promoted[bundles[i]] {
			out = append(out, bundles[i])
		}
	}
	return out, reserved, promoted
}

// possibleScoredBundles computes the exact union of Records in window that can
// land in the scored set (head + Recall Band) under the active rerank depth
// policy before launching the VLM. Sending the VLM only photos inside this set
// sheds wasted VLM calls while staying 100% ranking-neutral.
func possibleScoredBundles(
	req *quivrplugin.SearchRequest,
	cfg configuration,
	window, bundles []*recordBundle,
	tier cascadeTier,
	reserved map[*recordBundle]bool,
) map[*recordBundle]bool {
	possible := make(map[*recordBundle]bool, len(window))
	if len(window) == 0 {
		return possible
	}
	if tier != cascadeTierFull || cfg.RerankDepthPolicy == depthPolicyFixed {
		for _, b := range window {
			possible[b] = true
		}
		return possible
	}

	var reservedIdx []int
	if len(reserved) > 0 {
		for i, b := range window {
			if reserved[b] {
				reservedIdx = append(reservedIdx, i)
			}
		}
	}
	var fastIdx []int
	if cfg.AdaptiveCascade {
		if fastK, _ := cfg.rerankParams(cascadeTierFast); fastK > 0 {
			fastIdx = firstN(window, fastK)
		}
	}

	addOutcome := func(want []int) {
		want = unionIdx(want, fastIdx, reservedIdx)
		inHead := make(map[*recordBundle]bool, len(want))
		for _, w := range want {
			b := window[w]
			inHead[b] = true
			possible[b] = true
		}
		tail := make([]*recordBundle, 0, len(bundles)-len(want))
		for _, b := range bundles {
			if !inHead[b] {
				tail = append(tail, b)
			}
		}
		_, tailOffset, bandN, _ := recallBandWindow(tier, cfg, req.Limit, len(want), bandTailLen(tail))
		for i := 0; i < bandN && tailOffset+i < len(tail); i++ {
			possible[tail[tailOffset+i]] = true
		}
	}

	policy := cfg.RerankDepthPolicy
	modalities := req.Scope.Modalities
	single := len(modalities) == 1
	mixedPool := windowIsMixed(window)

	switch policy {
	case depthPolicyJoint1520:
		peaks, _ := cfg.stage1PoolSignals(bundles)
		if !mixedPool || !peaks.mixed() || math.Abs(peaks.Text-peaks.Image) > jointAmbiguousZGap {
			addOutcome(firstN(window, jointTopK))
		} else {
			probe := stratified(window, probeStratN, probeStratN)
			addOutcome(unionIdx(probe, firstN(window, jointTopK)))
			addOutcome(unionIdx(probe, stratified(window, jointStratN, jointStratN)))
		}
	case depthPolicyMapSafe, depthPolicyMapFast:
		budget, _ := depthBudgetFor(policy)
		if single {
			probe := firstN(window, probeSingleN)
			if modalities[0] == "image" {
				addOutcome(unionIdx(probe, firstN(window, budget.PhotoK)))
			} else {
				addOutcome(unionIdx(probe, firstN(window, budget.TextK)))
			}
		} else {
			probe := stratified(window, probeStratN, probeStratN)
			addOutcome(unionIdx(probe, stratified(window, budget.MixTextT, budget.MixTextP)))
			addOutcome(unionIdx(probe, stratified(window, budget.MixPhotoT, budget.MixPhotoP)))
		}
	case depthPolicyProbeCV:
		var probe []int
		if mixedPool {
			probe = stratified(window, probeStratN, probeStratN)
		} else {
			probe = firstN(window, probeSingleN)
		}
		for _, h := range probeCVHeads {
			addOutcome(unionIdx(probe, firstN(window, min(h.K, len(window)))))
		}
		addOutcome(unionIdx(probe, firstN(window, min(probeCVMaxK, len(window)))))
	default:
		for _, b := range window {
			possible[b] = true
		}
	}
	return possible
}

// multimodalDisagreementSignals computes, over the scored photos:
//   - J: Jaccard similarity between the visual-leg top-10 and text/caption-leg top-10
//   - margin: visual top-1 z-margin (z_0 - z_1 over the photos' visual-leg scores)
func multimodalDisagreementSignals(scoredPhotos []*recordBundle, pureVisual map[*recordBundle]float64) (jaccard10, top1ZMargin float64) {
	if len(scoredPhotos) < 2 {
		return 0, 0
	}
	type scoredRec struct {
		id    string
		score float64
	}
	var vis, lex []scoredRec
	for _, b := range scoredPhotos {
		if s, ok := bundleVisualLegScore(b, pureVisual); ok {
			vis = append(vis, scoredRec{id: b.RecordID, score: s})
		}
		if b.HasLexical {
			lex = append(lex, scoredRec{id: b.RecordID, score: b.LexicalScore})
		}
	}
	sort.SliceStable(vis, func(i, j int) bool {
		if vis[i].score != vis[j].score {
			return vis[i].score > vis[j].score
		}
		return vis[i].id < vis[j].id
	})
	sort.SliceStable(lex, func(i, j int) bool {
		if lex[i].score != lex[j].score {
			return lex[i].score > lex[j].score
		}
		return lex[i].id < lex[j].id
	})
	if len(vis) >= 2 {
		vals := make([]float64, len(vis))
		for i, v := range vis {
			vals[i] = v.score
		}
		zv := zScores(vals)
		top1ZMargin = zv[0] - zv[1]
	}
	if len(vis) == 0 || len(lex) == 0 {
		return 0, top1ZMargin
	}
	visTop := make(map[string]bool, min(multimodalDisagreementTopN, len(vis)))
	for i := 0; i < len(vis) && i < multimodalDisagreementTopN; i++ {
		visTop[vis[i].id] = true
	}
	lexTop := make(map[string]bool, min(multimodalDisagreementTopN, len(lex)))
	for i := 0; i < len(lex) && i < multimodalDisagreementTopN; i++ {
		lexTop[lex[i].id] = true
	}
	return jaccard(visTop, lexTop), top1ZMargin
}

// selectMultimodalPhotos picks the photos to send to the VLM reranker:
//  1. Work-shedding (always on, ranking-neutral): only photos inside
//     possibleScored are kept.
//  2. Disagreement depth routing (opt-in: rerank_multimodal_depth_policy ==
//     "disagreement"): skips VLM when fewer than 2 photos are in the scored
//     set; shrinks K_vlm to rerank_multimodal_top_k_min when visual and
//     text/caption top-10 Jaccard >= agree_jaccard and visual top-1 z-margin
//     >= agree_margin.
//  3. Visual recall reserve (opt-in: visual_reserve_k > 0): ensures reserved
//     pure-visual photos with thumbnails inside possibleScored enter the VLM
//     batch up to K_vlm even when many captioned photos precede them.
func selectMultimodalPhotos(
	req *quivrplugin.SearchRequest,
	cfg configuration,
	window []*recordBundle,
	possibleScored map[*recordBundle]bool,
	pureVisual map[*recordBundle]float64,
	reserved map[*recordBundle]bool,
) []*recordBundle {
	if !cfg.multimodalEnabled() || isImageQuery(req) || strings.TrimSpace(req.Query.Text) == "" {
		return nil
	}
	kVLM := cfg.RerankMultimodalTopK
	if cfg.RerankMultimodalDepthPolicy == multimodalDepthDisagreement {
		var scoredPhotos []*recordBundle
		for _, b := range window {
			if possibleScored[b] && isPhotoBundle(b) {
				scoredPhotos = append(scoredPhotos, b)
			}
		}
		if len(scoredPhotos) < 2 {
			return nil
		}
		j10, zMargin := multimodalDisagreementSignals(scoredPhotos, pureVisual)
		if j10 >= cfg.RerankMultimodalAgreeJaccard && zMargin >= cfg.RerankMultimodalAgreeMargin {
			kVLM = min(cfg.RerankMultimodalTopKMin, cfg.RerankMultimodalTopK)
		}
	}

	// Start from multimodalCandidates(req, cfg, window) filtered to
	// possibleScored so fixed-policy default work-shedding never promotes a
	// photo that pre-change code left out of the top_k cap.
	raw := multimodalCandidates(req, cfg, window)
	out := make([]*recordBundle, 0, min(len(raw), kVLM))
	inOut := make(map[*recordBundle]bool, len(raw))
	for _, b := range raw {
		if !possibleScored[b] {
			continue
		}
		if len(out) >= kVLM {
			break
		}
		out = append(out, b)
		inOut[b] = true
	}

	// When visual_reserve_k is active, guarantee reserved pure-visual photos
	// (with thumbnails and in possibleScored) enter the VLM call.
	if len(reserved) > 0 && kVLM > 0 {
		for _, b := range window {
			if !reserved[b] || inOut[b] || !possibleScored[b] {
				continue
			}
			if !isPhotoBundle(b) || b.Thumbnail == nil || len(b.Thumbnail.Data) == 0 {
				continue
			}
			if len(out) < kVLM {
				out = append(out, b)
				inOut[b] = true
				continue
			}
			for i := len(out) - 1; i >= 0; i-- {
				if !reserved[out[i]] {
					delete(inOut, out[i])
					out[i] = b
					inOut[b] = true
					break
				}
			}
		}
	}
	if cfg.RerankMultimodalDepthPolicy == multimodalDepthProtectedAgreement {
		return protectedAgreementPhotos(req, cfg, out, pureVisual, reserved)
	}
	return out
}

// protectedAgreementPhotos narrows the fixed-policy batch only when its photo
// head has strong independent lexical and visual support.
func protectedAgreementPhotos(req *quivrplugin.SearchRequest, cfg configuration, photos []*recordBundle, pureVisual map[*recordBundle]float64, reserved map[*recordBundle]bool) []*recordBundle {
	if !isImageOnlyScope(req.Scope.Modalities) || req.Limit <= 0 || req.Limit > 10 || len(photos) < 12 || !cfg.multimodalSendCaption() {
		return photos
	}
	for _, photo := range photos[:10] {
		if photoCaptionRunes(photo) < 140 {
			return photos
		}
	}
	agreement, margin := multimodalDisagreementSignals(photos, pureVisual)
	if agreement < .50 || margin < 1.0 {
		return photos
	}
	depth := 12
	if agreement >= .80 && margin >= 1.5 {
		depth = 8
	}
	// Keep every visual reserve and fill remaining slots in parent order.
	available := depth
	for _, photo := range photos {
		if reserved[photo] {
			available--
		}
	}
	if available < 0 {
		return photos
	}
	selected := make([]*recordBundle, 0, depth)
	for _, photo := range photos {
		if reserved[photo] {
			selected = append(selected, photo)
		} else if available > 0 {
			selected = append(selected, photo)
			available--
		}
	}
	return selected
}

// shouldSkipMultimodal implements the opt-in conditional VLM skip
// (rerank_multimodal_skip_4b_margin): after the text reranker scores head,
// skip the VLM call when the text reranker already returns high-confidence
// top-3 photo caption margins >= threshold, no reserved pure-visual
// candidate disagrees with the text verdict, and the short-caption trigger
// (rerank_multimodal_short_cap_trigger_runes) does not fire.
//
// It never skips when aspects are requested for the query (a high caption
// margin is exactly the "caption names the person" trap aspect verification
// catches) or when any candidate photo has a weak or short caption the text
// reranker cannot judge (see multimodalSkipVetoed).
func shouldSkipMultimodal(
	head []*recordBundle,
	headScores []float64,
	mmPhotos []*recordBundle,
	reserved, promoted map[*recordBundle]bool,
	pureVisual map[*recordBundle]float64,
	cfg configuration,
	query string,
	aspects []multimodalAspect,
) bool {
	if !(cfg.RerankMultimodalSkip4BMargin > 0) || cfg.RerankScoreSpace != "logit" || len(mmPhotos) == 0 {
		return false
	}
	if multimodalSkipVetoed(cfg, query, mmPhotos, aspects) {
		return false
	}
	scoreByBundle := make(map[*recordBundle]float64, len(head))
	for i, b := range head {
		if i < len(headScores) {
			scoreByBundle[b] = headScores[i]
		}
	}
	photoScores := make([]float64, 0, len(mmPhotos))
	for _, b := range mmPhotos {
		if s, ok := scoreByBundle[b]; ok {
			photoScores = append(photoScores, s)
		}
	}
	if len(photoScores) == 0 {
		return false
	}
	sort.Sort(sort.Reverse(sort.Float64Slice(photoScores)))
	need := min(multimodalSkipRequiredTopConfidenceN, len(photoScores))
	if photoScores[need-1] < cfg.RerankMultimodalSkip4BMargin {
		return false
	}
	if shortCaptionVLMTrigger(head, mmPhotos, pureVisual, cfg) {
		return false
	}

	// Check whether any reserved pure-visual candidate disagrees with the text
	// reranker (either promoted into the window by visual_reserve_k, or carrying
	// a strong pure-visual z-score while text scored it below threshold).
	if len(reserved) == 0 {
		return true
	}
	var visBundles []*recordBundle
	var visVals []float64
	for _, b := range head {
		if s, ok := bundlePureVisualScore(b, pureVisual); ok {
			visBundles = append(visBundles, b)
			visVals = append(visVals, s)
		}
	}
	visZ := make(map[*recordBundle]float64, len(visBundles))
	if len(visVals) >= 2 {
		zs := zScores(visVals)
		for i, b := range visBundles {
			visZ[b] = zs[i]
		}
	}
	disagreeTau := cfg.RerankVisualProtectTau
	if !(disagreeTau > 0) {
		disagreeTau = defaultSkipVisualDisagreeZThreshold
	}
	for _, b := range mmPhotos {
		if !reserved[b] {
			continue
		}
		textScore, scored := scoreByBundle[b]
		if !scored {
			continue
		}
		if textScore >= cfg.RerankMultimodalSkip4BMargin {
			continue
		}
		if promoted[b] {
			return false
		}
		if z, ok := visZ[b]; ok && z >= disagreeTau {
			return false
		}
	}
	return true
}

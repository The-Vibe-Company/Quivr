package plugin

import (
	"math"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

const (
	legVisualDense         = "visual_dense"
	maxRequests            = 8
	maxQueryTextRunes      = 8192
	maxVisualPrefixRunes   = 64
	pureVisualMaxTextRunes = 40
)

func isImageQuery(req *quivrplugin.SearchRequest) bool {
	return req != nil && req.Query.Modality == "image" && req.Query.BlobID != ""
}

func isImageOnlyScope(modalities []string) bool {
	return len(modalities) == 1 && modalities[0] == "image"
}

func scopeAllowsImage(modalities []string) bool {
	return len(modalities) == 0 || slices.Contains(modalities, "image")
}

func spaceIndexesImage(s quivrplugin.SearchSpace) bool {
	return slices.Contains(s.Indexes, "image")
}

func spaceIndexesText(s quivrplugin.SearchSpace) bool {
	return len(s.Indexes) == 0 || slices.Contains(s.Indexes, "text") || !slices.Contains(s.Indexes, "image")
}

func spaceQueriesText(s quivrplugin.SearchSpace) bool {
	return len(s.QueryModalities) == 0 || slices.Contains(s.QueryModalities, "text")
}

func spaceQueriesImage(s quivrplugin.SearchSpace) bool {
	return slices.Contains(s.QueryModalities, "image")
}

// servedTextSpace returns the first served space capable of text-to-text
// dense search. On text-only corpora (including legacy spaces with empty
// Indexes or QueryModalities), this returns the exact same space as
// req.ServedSpace().
func servedTextSpace(req *quivrplugin.SearchRequest) *quivrplugin.SearchSpace {
	for i := range req.Spaces {
		s := &req.Spaces[i]
		if s.Role == "served" && spaceIndexesText(*s) && spaceQueriesText(*s) {
			return s
		}
	}
	return nil
}

// imageQuerySpaces returns spaces accepting image queries (query_modalities
// includes "image"), preferring role == "served" spaces.
func imageQuerySpaces(req *quivrplugin.SearchRequest) []quivrplugin.SearchSpace {
	var served, fallback []quivrplugin.SearchSpace
	for _, s := range req.Spaces {
		if !spaceQueriesImage(s) {
			continue
		}
		if s.Role == "served" {
			served = append(served, s)
		} else {
			fallback = append(fallback, s)
		}
	}
	if len(served) > 0 {
		return served
	}
	return fallback
}

// servedImageIndexSpaces returns served spaces that index "image" segments and
// accept text queries.
func servedImageIndexSpaces(req *quivrplugin.SearchRequest) []quivrplugin.SearchSpace {
	var out []quivrplugin.SearchSpace
	for _, s := range req.Spaces {
		if s.Role == "served" && spaceIndexesImage(s) && spaceQueriesText(s) {
			out = append(out, s)
		}
	}
	return out
}

// cropRegionLabels are the localized crop regions image ingestion writes
// beside each whole image (visual_full) and its joint image+text segment.
var cropRegionLabels = []string{"visual_crop_tl", "visual_crop_tr", "visual_crop_bl", "visual_crop_br"}

// textToImageFilter keeps a Text->Image visual leg to whole-image segments.
// Without it, four crops per photo fill an ungrouped pool, so k=50 yields
// only about a quarter as many distinct photos. The engine applies the
// exclusion before ranking and keeps segments without a region label,
// including those projected before labels were. Image->Image legs keep the
// crops, which match localized query content.
func textToImageFilter() *quivrplugin.CandidateFilter {
	return &quivrplugin.CandidateFilter{Modalities: []string{"image"}, ExcludeRegionLabels: slices.Clone(cropRegionLabels)}
}

// textToImageSpaces resolves target vector spaces for Text->Image searches
// (scope.modalities == ["image"]), preferring served image-indexing spaces,
// falling back to non-served image-indexing spaces, and finally req.ServedSpace
// only when its Indexes are unspecified (unknown) rather than explicitly non-image.
func textToImageSpaces(req *quivrplugin.SearchRequest) []quivrplugin.SearchSpace {
	if served := servedImageIndexSpaces(req); len(served) > 0 {
		return served
	}
	var fallback []quivrplugin.SearchSpace
	for _, s := range req.Spaces {
		if spaceIndexesImage(s) && spaceQueriesText(s) {
			fallback = append(fallback, s)
		}
	}
	if len(fallback) > 0 {
		return fallback
	}
	if sp := req.ServedSpace(); sp != nil && len(sp.Indexes) == 0 && spaceQueriesText(*sp) {
		return []quivrplugin.SearchSpace{*sp}
	}
	return nil
}

func clampVisualK(configured int) int {
	if configured <= 0 {
		return 0
	}
	if configured > maxCandidates {
		return maxCandidates
	}
	return configured
}

// applyVisualQueryPrefix prepends prefix to query on visual near_vector legs,
// skipping when prefix or query is empty or when query already starts with
// prefix (case-insensitively).
func applyVisualQueryPrefix(query, prefix string) string {
	qTrim := strings.TrimSpace(query)
	pTrim := strings.TrimSpace(prefix)
	if qTrim == "" || pTrim == "" {
		return query
	}
	qLower := strings.ToLower(qTrim)
	lastRune, _ := utf8.DecodeLastRuneInString(prefix)
	if unicode.IsSpace(lastRune) && strings.HasPrefix(qLower, strings.ToLower(prefix)) {
		return query
	}
	pTrimLower := strings.ToLower(pTrim)
	if strings.HasPrefix(qLower, pTrimLower) {
		rest := qLower[len(pTrimLower):]
		if rest == "" {
			return query
		}
		nextRune, _ := utf8.DecodeRuneInString(rest)
		if !unicode.IsLetter(nextRune) && !unicode.IsDigit(nextRune) {
			return query
		}
	}
	var out string
	if unicode.IsSpace(lastRune) {
		out = prefix + qTrim
	} else {
		out = prefix + " " + qTrim
	}
	if utf8.RuneCountInString(out) > maxQueryTextRunes {
		return query
	}
	return out
}

func filterModalitiesEqual(a, b *quivrplugin.CandidateFilter) bool {
	var af, bf quivrplugin.CandidateFilter
	if a != nil {
		af = *a
	}
	if b != nil {
		bf = *b
	}
	return slices.Equal(af.Modalities, bf.Modalities) &&
		slices.Equal(af.RegionLabels, bf.RegionLabels) &&
		slices.Equal(af.ExcludeRegionLabels, bf.ExcludeRegionLabels)
}

func requestMatchesSpec(a, b quivrplugin.CandidateRequest) bool {
	return a.Primitive == b.Primitive &&
		strings.TrimSpace(a.QueryText) == strings.TrimSpace(b.QueryText) &&
		a.QueryBlobID == b.QueryBlobID &&
		a.Space == b.Space &&
		filterModalitiesEqual(a.Filter, b.Filter)
}

func requestFiltersOnlyImage(c quivrplugin.CandidateRequest) bool {
	return c.Filter != nil && isImageOnlyScope(c.Filter.Modalities)
}

func candidateModality(c quivrplugin.Candidate, fromVisual bool) string {
	if m := strings.TrimSpace(c.Modality); m != "" {
		return m
	}
	if fromVisual || c.Region != nil {
		return "image"
	}
	return "text"
}

// calibrateMinMax maps score into [0, 1] using the modality bucket's min/max.
// Guards against division by zero when bucket size <= 1 or all scores are equal.
func calibrateMinMax(score float64, st legStats) float64 {
	if st.n <= 1 || st.max-st.min < 1e-12 {
		return 1.0
	}
	return clamp01((score - st.min) / (st.max - st.min))
}

// Cross-modal score calibration modes ("modality_calibration").
const (
	calibrationNone       = "none"
	calibrationMinMax     = "minmax"
	calibrationCARZStatic = "carz_static"
	calibrationCARZMOOR   = "carz_moor"
	// calibrationCARZMOORGap gates a modality only when it shows no peak of its
	// own and another modality of the pool peaks clearly higher, so a pool where
	// both modalities peak (a bimodal query) keeps both at full weight.
	calibrationCARZMOORGap = "carz_moor_gap"
	// moorGapSteepness is the logistic steepness of the cross-modal gap term, in
	// null z-score units.
	moorGapSteepness = 0.5
)

func isCARZMode(mode string) bool {
	return mode == calibrationCARZStatic || mode == calibrationCARZMOOR || mode == calibrationCARZMOORGap
}

func sigmoid(x float64) float64 { return 1 / (1 + math.Exp(-x)) }

// moorGapGate is the carz_moor_gap weight of a modality whose best hit has null
// z-score zSelf while the best other modality of the pool peaks at zOther:
//
//	sSelf = sigmoid((zSelf - tau) / gamma)
//	sGap  = sigmoid(((zOther - zSelf) - deltaGap) / 0.5)
//	gate  = 1 - (1 - floor) * (1 - sSelf) * sGap
//
// The gate only drops toward floor when the modality has no peak (sSelf ~ 0)
// and trails the other modality by more than deltaGap.
func moorGapGate(zSelf, zOther, tau, gamma, floor, deltaGap float64) float64 {
	sSelf := sigmoid((zSelf - tau) / gamma)
	sGap := sigmoid(((zOther - zSelf) - deltaGap) / moorGapSteepness)
	return 1 - (1-floor)*(1-sSelf)*sGap
}

// applyMOORGapGates sets the carz_moor_gap gate of every bucket from its own
// peak and the highest peak of the other modalities. With fewer than two
// modalities every gate stays 1, so single-modality ranking is unchanged.
func (c configuration) applyMOORGapGates(buckets map[string]modalityBucket) {
	if c.ModalityCalibration != calibrationCARZMOORGap || len(buckets) < 2 {
		return
	}
	peaks := make(map[string]float64, len(buckets))
	for mod, mb := range buckets {
		peaks[mod] = mb.cz.Peak
	}
	for mod, mb := range buckets {
		// A split image_joint bucket is the same modality as image, so it never
		// gates (or is gated by) its own sibling bucket.
		zOther := math.Inf(-1)
		for other, p := range peaks {
			if baseModality(other) != baseModality(mod) && p > zOther {
				zOther = p
			}
		}
		if math.IsInf(zOther, -1) {
			continue
		}
		mb.cz.Gate = moorGapGate(mb.cz.Peak, zOther, c.MOORPeaknessTau, c.MOORPeaknessGamma, c.MOORGateFloor, c.MOORDeltaGap)
		buckets[mod] = mb
	}
}

const (
	// carzHeadSize candidates are skipped, and at least carzMinTail must remain,
	// before the query-conditioned null estimate replaces the static prior.
	carzHeadSize = 10
	carzMinTail  = 20
	// carzIQRToSigma converts an inter-quartile range to a normal sigma.
	carzIQRToSigma = 1.349
	// The transfer maps a null z-score through a fixed logistic. It is strictly
	// increasing, so it never reorders hits of one modality, and unlike a CDF it
	// does not saturate in the z range where relevant hits live (2 to 8).
	carzTransferCenter = 3.0
	carzTransferScale  = 1.5
)

// modalityBucket holds the per-modality statistics used to calibrate dense
// scores when a pool spans several modalities.
type modalityBucket struct {
	st legStats
	cz carzBucket
}

// carzBucket is a modality's null model for CARZ (Cross-modal Adaptive
// Reservoir-free Z-calibration): scores are standardized against a null
// location and scale, with no stored reservoir of past queries.
type carzBucket struct {
	Mu    float64
	Sigma float64
	// Peak is the z-score of the bucket's best hit (its peakness).
	Peak float64
	// Gate scales the modality channel; 1 unless carz_moor is active.
	Gate float64
}

func (z carzBucket) z(score float64) float64 { return (score - z.Mu) / z.Sigma }

// transfer is the order-statistic transfer onto a shared (0, 1) scale, scaled by
// the MOOR gate. Strictly increasing in score within one modality.
func (z carzBucket) transfer(score float64) float64 {
	return z.Gate / (1 + math.Exp(-(z.z(score)-carzTransferCenter)/carzTransferScale))
}

// carzPrior returns the static null prior for a calibration bucket: image_joint
// uses the joint prior, image the image prior and every other modality the
// text prior.
func (c configuration) carzPrior(mod string) (mu, sigma float64) {
	if mod == bucketImageJoint {
		return c.CARZJointMu, c.CARZJointSigma
	}
	if mod == "image" {
		return c.CARZImageMu, c.CARZImageSigma
	}
	return c.CARZTextMu, c.CARZTextSigma
}

// newModalityBucket builds the calibration bucket of one modality from its
// candidates sorted by descending score. Under carz_moor_gap the gate needs the
// other modalities' peaks; applyMOORGapGates sets it once every bucket exists.
func (c configuration) newModalityBucket(mod string, desc []quivrplugin.Candidate) modalityBucket {
	mb := modalityBucket{st: computeLegStats(desc)}
	if !isCARZMode(c.ModalityCalibration) || len(desc) == 0 {
		return mb
	}
	mu, sigma := c.carzPrior(mod)
	if len(desc) >= carzHeadSize+carzMinTail {
		tail := make([]float64, 0, len(desc)-carzHeadSize)
		for _, cand := range desc[carzHeadSize:] {
			tail = append(tail, cand.Score)
		}
		slices.Sort(tail)
		mu = quantileSorted(tail, 0.5)
		sigma = math.Max((quantileSorted(tail, 0.75)-quantileSorted(tail, 0.25))/carzIQRToSigma, sigma)
	}
	cz := carzBucket{Mu: mu, Sigma: sigma, Gate: 1}
	cz.Peak = cz.z(desc[0].Score)
	if c.ModalityCalibration == calibrationCARZMOOR {
		cz.Gate = c.MOORGateFloor + (1-c.MOORGateFloor)/(1+math.Exp(-(cz.Peak-c.MOORPeaknessTau)/c.MOORPeaknessGamma))
	}
	mb.cz = cz
	return mb
}

// stage1CARZ returns the CARZ null model of every modality in the Stage-1 pool,
// built from each Record's best dense hit per modality whatever
// modality_calibration is, so the progressive depth policies read the same
// peak z-scores on every calibration mode. Records without a dense hit are
// ignored.
func (c configuration) stage1CARZ(bundles []*recordBundle) map[string]carzBucket {
	byMod := map[string][]quivrplugin.Candidate{}
	for _, b := range bundles {
		for mod, h := range b.DenseByModality {
			cand := h.BestSeg
			cand.Score = h.Score
			byMod[mod] = append(byMod[mod], cand)
		}
	}
	cc := c
	cc.ModalityCalibration = calibrationCARZStatic
	out := make(map[string]carzBucket, len(byMod))
	for mod, cands := range byMod {
		sort.SliceStable(cands, func(i, j int) bool { return cands[i].Score > cands[j].Score })
		out[mod] = cc.newModalityBucket(mod, cands).cz
	}
	return out
}

// quantileSorted returns the linearly interpolated q-quantile of ascending vals.
func quantileSorted(vals []float64, q float64) float64 {
	pos := q * float64(len(vals)-1)
	lo := int(math.Floor(pos))
	hi := min(lo+1, len(vals)-1)
	return vals[lo] + (pos-float64(lo))*(vals[hi]-vals[lo])
}

// calibrateModalityHit calibrates one modality hit of a mixed-modality pool,
// either for Stage-1 fusion or (forQPP) for the adaptive-cascade dense
// distribution, which always uses a bounded scale.
func (c configuration) calibrateModalityHit(mod string, score float64, rank int, mb modalityBucket, forQPP bool) float64 {
	if isCARZMode(c.ModalityCalibration) && (forQPP || c.Fusion != fusionRRF) {
		if !forQPP && c.Fusion == fusionZScore {
			return mb.cz.Gate * mb.cz.z(score)
		}
		return mb.cz.transfer(score)
	}
	if !forQPP {
		switch c.Fusion {
		case fusionRRF, fusionZScore, fusionAsinhRRF:
			return normalizeLegScore(score, rank, mb.st, c.fusionSpec(baseModality(mod)))
		}
	}
	return calibrateMinMax(score, mb.st)
}

func isJointImageCandidate(c quivrplugin.Candidate) bool {
	return c.Region != nil && strings.HasPrefix(c.Region.Label, "joint")
}

func isVisualCropCandidate(c quivrplugin.Candidate) bool {
	return c.Region != nil && strings.HasPrefix(c.Region.Label, "visual_crop_")
}

// filterNonCropVisualCandidates removes pure-I2I corner-crop segments from T2I
// scoring, falling back to the original list if every candidate is a crop so
// empty results never occur.
func filterNonCropVisualCandidates(cands []quivrplugin.Candidate) []quivrplugin.Candidate {
	if len(cands) == 0 {
		return cands
	}
	kept := make([]quivrplugin.Candidate, 0, len(cands))
	for _, c := range cands {
		if !isVisualCropCandidate(c) {
			kept = append(kept, c)
		}
	}
	if len(kept) == 0 {
		return cands
	}
	return kept
}

// fuseImageToImage deduplicates visual near_vector candidates by record,
// routing strictly to pure-visual segments (skipping joint image+text segments
// unless every candidate is joint) and keeping the highest-scoring segment per
// record with deterministic tie-breaks.
func fuseImageToImage(visualCands []quivrplugin.Candidate) []*recordBundle {
	if len(visualCands) == 0 {
		return nil
	}
	pureVisual := make([]quivrplugin.Candidate, 0, len(visualCands))
	for _, c := range visualCands {
		if !isJointImageCandidate(c) {
			pureVisual = append(pureVisual, c)
		}
	}
	if len(pureVisual) > 0 {
		visualCands = pureVisual
	}
	byRecord := make(map[string]*recordBundle, len(visualCands))
	for _, c := range visualCands {
		if c.Modality == "" {
			c.Modality = "image"
		}
		key := recordKey(c)
		b, ok := byRecord[key]
		if !ok {
			byRecord[key] = &recordBundle{
				RecordID:    key,
				Title:       strings.TrimSpace(c.Title),
				BestSeg:     c,
				HasBestSeg:  true,
				DenseScore:  c.Score,
				HasDense:    true,
				Modality:    candidateModality(c, true),
				Stage1Score: c.Score,
				FinalScore:  c.Score,
				LegsMatched: 1,
				Explanation: "newsroom(image,legs=1)",
			}
			continue
		}
		if c.Score > b.FinalScore || (c.Score == b.FinalScore && c.SegmentID < b.BestSeg.SegmentID) {
			b.BestSeg = c
			b.DenseScore = c.Score
			b.Stage1Score = c.Score
			b.FinalScore = c.Score
			b.Modality = candidateModality(c, true)
			if b.Title == "" {
				b.Title = strings.TrimSpace(c.Title)
			}
		}
	}
	bundles := make([]*recordBundle, 0, len(byRecord))
	for _, b := range byRecord {
		bundles = append(bundles, b)
	}
	sortBundlesDeterministic(bundles)
	return bundles
}

// isPureVisualBundle reports whether b is an image candidate with empty or
// short record-level text evidence that a text-only cross-encoder reranker
// would mis-score. Inspects the semantic title and caption (see
// photoTitleAndCaption) plus the descriptive CommonMetadata (subjects, tags,
// place, country, author, and the depicted persons the photo surrogate's
// [PERSONS] line carries) so captioned photos whose BestSeg is an image segment
// are not wrongly pinned out of reranking. Non-semantic fields — Source,
// PublishedAt and bare media filenames — never count as evidence.
func isPureVisualBundle(b *recordBundle) bool {
	if b == nil || !b.HasBestSeg {
		return false
	}
	if b.effectiveModality() != "image" {
		return false
	}
	seen := map[string]bool{}
	var evidence []string
	add := func(raw string) {
		s := semanticPhotoText(raw)
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		evidence = append(evidence, s)
	}
	title, caption := photoTitleAndCaption(b)
	add(title)
	add(caption)
	if m := b.CommonMetadata; m != nil {
		for _, list := range [][]string{m.Subjects, m.Tags, m.Place, m.Country, m.Author, m.Persons} {
			for _, v := range list {
				add(v)
			}
		}
	}
	combined := strings.Join(evidence, " ")
	return utf8.RuneCountInString(combined) <= pureVisualMaxTextRunes
}

// partitionPureVisual separates bundles into pinned pure-visual slot markers
// and the remaining text-rerankable bundles in their Stage-1 order.
func partitionPureVisual(bundles []*recordBundle) (isPinned []bool, textBundles []*recordBundle, pinnedCount int) {
	isPinned = make([]bool, len(bundles))
	textBundles = make([]*recordBundle, 0, len(bundles))
	for i, b := range bundles {
		if isPureVisualBundle(b) {
			isPinned[i] = true
			pinnedCount++
		} else {
			textBundles = append(textBundles, b)
		}
	}
	return isPinned, textBundles, pinnedCount
}

// reassemblePreservedVisual splices reranked text bundles back around pinned
// pure-visual slots, preserving exact pre-rerank slots for pure-visual hits
// and interpolating monotonic scores across pinned runs when reranking succeeded.
func reassemblePreservedVisual(orig []*recordBundle, isPinned []bool, rerankedText []*recordBundle, fallback bool) []*recordBundle {
	out := make([]*recordBundle, len(orig))
	ti := 0
	for i := range orig {
		if isPinned[i] {
			out[i] = orig[i]
		} else {
			out[i] = rerankedText[ti]
			ti++
		}
	}
	if !fallback {
		interpolatePinnedScores(out, isPinned)
	}
	return out
}

// interpolatePinnedScores assigns monotonically non-increasing FinalScores to
// pinned pure-visual slots so the combined ranking preserves score monotonicity
// between surrounding reranked text hits.
func interpolatePinnedScores(out []*recordBundle, isPinned []bool) {
	n := len(out)
	for i := 0; i < n; {
		if !isPinned[i] {
			i++
			continue
		}
		lo := i
		for i < n && isPinned[i] {
			i++
		}
		hi := i - 1
		runLen := hi - lo + 1
		hasPrev := lo > 0
		hasNext := hi+1 < n
		switch {
		case hasPrev && hasNext:
			prevScore := out[lo-1].FinalScore
			nextScore := out[hi+1].FinalScore
			for k := 0; k < runLen; k++ {
				frac := float64(runLen-k) / float64(runLen+1)
				out[lo+k].FinalScore = nextScore + frac*(prevScore-nextScore)
			}
		case hasNext:
			nextScore := out[hi+1].FinalScore
			for k := 0; k < runLen; k++ {
				out[lo+k].FinalScore = nextScore + float64(runLen-k)*0.01
			}
		case hasPrev:
			prevScore := out[lo-1].FinalScore
			for k := 0; k < runLen; k++ {
				out[lo+k].FinalScore = prevScore - float64(k+1)*0.01
			}
		}
	}
}

// sortedModalityKeys returns the keys of m in deterministic ascending order.
func sortedModalityKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// filterQPPForBundles restricts a dense QPP candidate list to records present
// in allowed, preserving descending order.
func filterQPPForBundles(dense []quivrplugin.Candidate, allowed []*recordBundle) []quivrplugin.Candidate {
	if len(dense) == 0 || len(allowed) == 0 {
		return nil
	}
	keep := make(map[string]bool, len(allowed))
	for _, b := range allowed {
		keep[b.RecordID] = true
	}
	out := make([]quivrplugin.Candidate, 0, min(len(dense), len(allowed)))
	for _, c := range dense {
		if keep[recordKey(c)] {
			out = append(out, c)
		}
	}
	return out
}

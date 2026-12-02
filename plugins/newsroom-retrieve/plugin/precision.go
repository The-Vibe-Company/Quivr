package plugin

import (
	"math"
	"strings"
	"unicode"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// Precision and speed knobs. Every one is opt-in: the zero value (or the
// documented default) leaves requests and rankings exactly as before.

const (
	// bucketImageJoint is the calibration bucket of joint image+text segments
	// when split_visual_joint_buckets is set. Its modality is still "image".
	bucketImageJoint = "image_joint"

	entityGateSingle = "single"
	entityGateMulti  = "multi"

	// nearDupMinTokens is the smallest title+lead token set that can be folded:
	// shorter texts share too few tokens for Jaccard to mean "same story".
	nearDupMinTokens = 4
)

// baseModality maps a calibration bucket key back to its modality.
func baseModality(key string) string {
	if key == bucketImageJoint {
		return "image"
	}
	return key
}

// denseBucketKey is the calibration bucket of a dense hit of modality mod: the
// modality itself, except that joint image+text segments get their own bucket
// when split_visual_joint_buckets is set, because their cosine scale differs
// from whole-image (visual_full) segments.
func (c configuration) denseBucketKey(cand quivrplugin.Candidate, mod string) string {
	if c.SplitVisualJointBuckets && mod == "image" && isJointImageCandidate(cand) {
		return bucketImageJoint
	}
	return mod
}

func validatePrecision(cfg *configuration) error {
	if floor := cfg.TwoModelPhotoVisualFloor; floor != nil && !(*floor >= 0 && *floor <= 20) {
		return quivrplugin.TerminalSearchError("invalid_configuration", "two_model_photo_visual_floor must be between 0 and 20")
	}
	if band := cfg.PhotoAbstentionCaptionBand; band != nil {
		if len(band) != 2 || band[0] < -30 || band[1] > 30 || band[0] > band[1] {
			return quivrplugin.TerminalSearchError("invalid_configuration", "photo_abstention_caption_band requires two ordered logits between -30 and 30")
		}
		if cfg.TwoModelPhotoVisualFloor != nil {
			return quivrplugin.TerminalSearchError("invalid_configuration", "photo_abstention_caption_band and two_model_photo_visual_floor are mutually exclusive")
		}
	}
	if !(cfg.RerankMultimodalScale >= 0 && cfg.RerankMultimodalScale <= 10) ||
		!(cfg.RerankMultimodalBias >= -30 && cfg.RerankMultimodalBias <= 30) {
		return quivrplugin.TerminalSearchError("invalid_configuration", "rerank_multimodal_scale must be between 0 and 10 and rerank_multimodal_bias between -30 and 30")
	}
	if (cfg.AbstentionLogitFloor != nil && !(*cfg.AbstentionLogitFloor >= -30 && *cfg.AbstentionLogitFloor <= 30)) ||
		!(cfg.AbstentionCARZFloor >= 0 && cfg.AbstentionCARZFloor <= 20) {
		return quivrplugin.TerminalSearchError("invalid_configuration", "abstention_logit_floor must be between -30 and 30 and abstention_carz_floor between 0 and 20")
	}
	if cfg.SoftAbstention && cfg.AbstentionLogitFloor == nil {
		return quivrplugin.TerminalSearchError("invalid_configuration", "soft_abstention requires abstention_logit_floor")
	}
	if !(cfg.BM25SoftAndRatio >= 0 && cfg.BM25SoftAndRatio <= 1) || cfg.BM25SoftAndMinAspects < 2 || cfg.BM25SoftAndMinAspects > 32 {
		return quivrplugin.TerminalSearchError("invalid_configuration", "bm25_soft_and_ratio must be between 0 and 1 and bm25_soft_and_min_aspects between 2 and 32")
	}
	if !(cfg.LexicalCoveragePower >= 0 && cfg.LexicalCoveragePower <= 4) {
		return quivrplugin.TerminalSearchError("invalid_configuration", "lexical_coverage_power must be between 0 and 4")
	}
	if !(cfg.CARZJointSigma > 0 && cfg.CARZJointSigma <= 1) || !(cfg.CARZJointMu >= -1 && cfg.CARZJointMu <= 1) {
		return quivrplugin.TerminalSearchError("invalid_configuration", "carz_joint_mu must be between -1 and 1 and carz_joint_sigma above 0 and at most 1")
	}
	if cfg.EntityGateMode == "" {
		cfg.EntityGateMode = entityGateSingle
	}
	if cfg.EntityGateMode != entityGateSingle && cfg.EntityGateMode != entityGateMulti {
		return quivrplugin.TerminalSearchError("invalid_configuration", "entity_gate_mode must be \"single\" or \"multi\"")
	}
	if !(cfg.EntityGateProximity >= 0 && cfg.EntityGateProximity <= 2) {
		return quivrplugin.TerminalSearchError("invalid_configuration", "entity_gate_proximity must be between 0 and 2")
	}
	if !(cfg.NearDupJaccard >= 0 && cfg.NearDupJaccard <= 1) {
		return quivrplugin.TerminalSearchError("invalid_configuration", "near_dup_jaccard must be between 0 and 1")
	}
	return nil
}

// softAndMatch returns the Plugin API 0.24 soft-AND keyword operator for a
// BM25 leg: "or" with a minimum of ceil(bm25_soft_and_ratio * n) matching
// tokens, where n counts the distinct word tokens of query the engine will
// see. It returns nil (plain or) when the ratio is 0, the query has fewer than
// bm25_soft_and_min_aspects tokens, or the minimum would be 1.
func (c configuration) softAndMatch(query string) *quivrplugin.KeywordMatch {
	if !(c.BM25SoftAndRatio > 0) {
		return nil
	}
	seen := map[string]bool{}
	for _, tok := range strings.FieldsFunc(query, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if f := foldWord(tok); f != "" {
			seen[f] = true
		}
	}
	n := len(seen)
	if n < c.BM25SoftAndMinAspects {
		return nil
	}
	minimum := min(n, int(math.Ceil(c.BM25SoftAndRatio*float64(n)-1e-9)))
	if minimum <= 1 {
		return nil
	}
	return &quivrplugin.KeywordMatch{Operator: "or", MinimumOrTokensMatch: minimum}
}

// foldNearDuplicates is the opt-in pre-rerank near-duplicate folding. Walking
// the Stage-1 order, a text Record whose title+lead token set has Jaccard
// similarity of at least tau with an earlier kept Record of the rerank window
// is folded: the window instead takes the next distinct Record, so the
// reranker budget is spent on distinct stories, and the folded Record moves to
// position horizon (at least window: the end of everything the reranker may
// score, such as the Recall Band). Folded Records keep their relative order
// and stay in the result, with their scores capped at their new predecessor's
// so the order stays score-monotone. Photos are never folded: a series of
// photos legitimately shares one caption. tau 0 disables folding.
func foldNearDuplicates(bundles []*recordBundle, window, horizon int, tau float64, leadChars int) []*recordBundle {
	if !(tau > 0) || window <= 0 || len(bundles) < 2 {
		return bundles
	}
	var kept []*recordBundle
	var keptSets []map[string]bool
	var folded []*recordBundle
	i := 0
	for ; i < len(bundles) && len(kept) < window; i++ {
		b := bundles[i]
		var set map[string]bool
		if !isPhotoBundle(b) {
			title, lead := extractTitleAndLead(b, leadChars)
			set = tokenSetOf(title + " " + lead)
		}
		dup := false
		if len(set) >= nearDupMinTokens {
			for _, k := range keptSets {
				if len(k) >= nearDupMinTokens && jaccard(set, k) >= tau {
					dup = true
					break
				}
			}
		}
		if dup {
			folded = append(folded, b)
			continue
		}
		kept = append(kept, b)
		keptSets = append(keptSets, set)
	}
	if len(folded) == 0 {
		return bundles
	}
	rest := bundles[i:]
	split := min(len(rest), max(0, horizon-len(kept)))
	out := make([]*recordBundle, 0, len(bundles))
	out = append(out, kept...)
	out = append(out, rest[:split]...)
	ceiling := out[len(out)-1].FinalScore
	for _, b := range folded {
		b.FinalScore = math.Min(b.FinalScore, ceiling)
		b.NearDup = true
		appendExplanationTag(b, "near_dup")
		out = append(out, b)
	}
	return append(out, rest[split:]...)
}

// bandTailLen is the part of tail the Recall Band may reach: near-duplicates
// folded to the end of a pool shorter than the band are never band-scored.
func bandTailLen(tail []*recordBundle) int {
	n := len(tail)
	for n > 0 && tail[n-1].NearDup {
		n--
	}
	return n
}

func jaccard(a, b map[string]bool) float64 {
	if len(a) == 0 && len(b) == 0 {
		return 0
	}
	small, large := a, b
	if len(small) > len(large) {
		small, large = large, small
	}
	inter := 0
	for t := range small {
		if large[t] {
			inter++
		}
	}
	return float64(inter) / float64(len(a)+len(b)-inter)
}

// shouldAbstain implements the opt-in zero-relevance abstention. It answers
// "nothing in this corpus matches" when the reranker scored at least one
// Record and every scored Record lies below abstention_logit_floor (in
// rerank_score_space), and no photo the text reranker could not judge (a
// pure-visual photo it did not see through the multimodal reranker) carries a
// Stage-1 visual CARZ z-score of at least abstention_carz_floor. It reads the
// raw reranker scores, not the confidence-gated blend, so a query whose
// reranker is unsure (where the gate falls back to Stage-1 order) still
// abstains when every candidate is confidently rejected, while a sparse genuine
// hit scoring above the floor keeps the whole result.
func shouldAbstain(bundles []*recordBundle, cfg configuration) bool {
	if cfg.AbstentionLogitFloor == nil || len(bundles) == 0 {
		return false
	}
	floor := *cfg.AbstentionLogitFloor
	scored := 0
	for _, b := range bundles {
		if !b.HasRerankScore {
			continue
		}
		scored++
		if b.RerankScore >= floor || b.RerankNeutral {
			return false // a passing or an unjudged Record keeps the result
		}
	}
	if scored == 0 {
		return false
	}
	null := cfg.stage1CARZ(bundles)
	for _, b := range bundles {
		if !isPhotoBundle(b) || b.MultimodalScored || !isPureVisualBundle(b) {
			continue
		}
		for key, h := range b.DenseByModality {
			if baseModality(key) != "image" {
				continue
			}
			if cz, ok := null[key]; ok && cz.z(h.Score) >= cfg.AbstentionCARZFloor {
				return false
			}
		}
	}
	return true
}

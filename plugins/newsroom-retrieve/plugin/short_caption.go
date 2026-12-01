package plugin

import (
	"fmt"
	"slices"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// Wave-3 short-caption cascade knobs (all opt-in, the defaults leave every
// request and score unchanged). Blueprint names map to config keys as follows:
//
//	visual_regions                            T2I visual leg region labels
//	rerank_multimodal_short_cap_io_runes      per-photo image-only routing
//	rerank_multimodal_short_cap_trigger_runes query-level VLM trigger (caption)
//	rerank_multimodal_short_cap_trigger_vis_z query-level VLM trigger (visual z)
//	rerank_multimodal_io_scale / _io_bias     affine bridge for image-only margins
//	rerank_multimodal_alpha                   bridged VLM vs text margin blend
//	rerank_captionless_vlm_weight             blend weight of pixel-only VLM verdicts
const (
	maxShortCapRunes     = 4000
	maxShortCapTriggerZ  = 10
	maxMultimodalIOScale = 30
	maxMultimodalIOBias  = 30
)

// visualRegionLabels maps the accepted visual_regions values onto the
// labels for whole-image and joint segments. Corner crops are excluded from
// Text->Image scoring when non-crop candidates exist (filterNonCropVisualCandidates).
var visualRegionLabels = map[string]string{
	"full":        "visual_full",
	"visual_full": "visual_full",
	"joint":       "joint",
}

// validateShortCaption normalizes visual_regions to deduplicated, sorted
// region labels and bounds the short-caption cascade knobs.
func validateShortCaption(cfg *configuration) error {
	if cfg.VisualRegions != nil {
		labels := make([]string, 0, len(cfg.VisualRegions))
		for _, v := range cfg.VisualRegions {
			label, ok := visualRegionLabels[v]
			if !ok {
				return quivrplugin.TerminalSearchError("invalid_configuration", fmt.Sprintf("visual_regions entries must be \"full\", \"visual_full\" or \"joint\" (got %q)", v))
			}
			if !slices.Contains(labels, label) {
				labels = append(labels, label)
			}
		}
		if len(labels) == 0 {
			return quivrplugin.TerminalSearchError("invalid_configuration", "visual_regions must name at least one region when set")
		}
		slices.Sort(labels)
		cfg.VisualRegions = labels
	}
	if cfg.RerankMultimodalShortCapIORunes < 0 || cfg.RerankMultimodalShortCapIORunes > maxShortCapRunes ||
		cfg.RerankMultimodalShortCapTriggerRunes < 0 || cfg.RerankMultimodalShortCapTriggerRunes > maxShortCapRunes {
		return quivrplugin.TerminalSearchError("invalid_configuration", "rerank_multimodal_short_cap_io_runes and rerank_multimodal_short_cap_trigger_runes must be between 0 and 4000")
	}
	if !(cfg.RerankMultimodalShortCapTriggerVisZ >= -maxShortCapTriggerZ && cfg.RerankMultimodalShortCapTriggerVisZ <= maxShortCapTriggerZ) {
		return quivrplugin.TerminalSearchError("invalid_configuration", "rerank_multimodal_short_cap_trigger_vis_z must be between -10 and 10")
	}
	if !(cfg.RerankMultimodalIOScale >= 0 && cfg.RerankMultimodalIOScale <= maxMultimodalIOScale) ||
		!(cfg.RerankMultimodalIOBias >= -maxMultimodalIOBias && cfg.RerankMultimodalIOBias <= maxMultimodalIOBias) {
		return quivrplugin.TerminalSearchError("invalid_configuration", "rerank_multimodal_io_scale must be between 0 and 30 and rerank_multimodal_io_bias between -30 and 30")
	}
	if !(cfg.RerankMultimodalAlpha >= 0 && cfg.RerankMultimodalAlpha <= 1) {
		return quivrplugin.TerminalSearchError("invalid_configuration", "rerank_multimodal_alpha must be between 0 and 1")
	}
	if !(cfg.RerankCaptionlessVLMWeight >= 0 && cfg.RerankCaptionlessVLMWeight <= 1) {
		return quivrplugin.TerminalSearchError("invalid_configuration", "rerank_captionless_vlm_weight must be between 0 and 1")
	}
	// Short-caption routing rides on the weak_caption hint, so it needs it on.
	if cfg.RerankMultimodalShortCapIORunes > 0 && !cfg.RerankMultimodalWeakCaption {
		return quivrplugin.TerminalSearchError("invalid_configuration", "rerank_multimodal_short_cap_io_runes requires rerank_multimodal_weak_caption")
	}
	// The image-only bridge and the blend both read margins already mapped onto
	// the text reranker's scale by the main bridge: without it the image+text
	// margins are z-mapped per query and there is no fixed scale to share.
	if (cfg.RerankMultimodalIOScale > 0 || cfg.RerankMultimodalAlpha < 1) && !cfg.multimodalBridgeEnabled() {
		return quivrplugin.TerminalSearchError("invalid_configuration", "rerank_multimodal_io_scale and rerank_multimodal_alpha < 1 require rerank_multimodal_scale > 0")
	}
	return nil
}

// textToImageVisualFilter is the filter of a Text->Image visual leg (Path B
// and the Path C visual leg). With visual_regions set it keeps only those
// regions. Full-frame multimodal-embed segments have no label, so selecting
// visual_full also includes unlabeled images. Otherwise it is textToImageFilter.
// Image->Image legs keep crops for localized image queries.
func (c configuration) textToImageVisualFilter() *quivrplugin.CandidateFilter {
	if len(c.VisualRegions) == 0 {
		return textToImageFilter()
	}
	labels := slices.Clone(c.VisualRegions)
	if slices.Contains(labels, "visual_full") {
		labels = append(labels, "")
	}
	return &quivrplugin.CandidateFilter{Modalities: []string{"image"}, RegionLabels: labels}
}

// shortCaptionImageOnly reports whether rerank_multimodal_short_cap_io_runes
// routes the photo to image-only VLM scoring: its caption has at most that
// many runes. It only sets the existing weak_caption hint, so an endpoint
// deployed with MM_WEAK_CAPTION_IMAGE_ONLY=on scores it on its pixels alone.
func (c configuration) shortCaptionImageOnly(b *recordBundle) bool {
	if c.RerankMultimodalShortCapIORunes <= 0 {
		return false
	}
	_, caption := photoTitleAndCaption(b)
	return utf8.RuneCountInString(caption) <= c.RerankMultimodalShortCapIORunes
}

// shortCaptionVLMTrigger is the query-level override of the conditional VLM
// skip (rerank_multimodal_short_cap_trigger_runes > 0): the VLM must run when
// a photo it would score has a caption of at most that many runes and a
// pure-visual z-score (over the photos of head that have one) of at least
// rerank_multimodal_short_cap_trigger_vis_z. A confident text verdict on a
// short, generic caption says little about the pixels.
func shortCaptionVLMTrigger(head, mmPhotos []*recordBundle, pureVisual map[*recordBundle]float64, cfg configuration) bool {
	if cfg.RerankMultimodalShortCapTriggerRunes <= 0 || len(mmPhotos) == 0 {
		return false
	}
	visZ := pureVisualZ(head, pureVisual)
	for _, b := range mmPhotos {
		z, ok := visZ[b]
		if !ok || z < cfg.RerankMultimodalShortCapTriggerVisZ {
			continue
		}
		_, caption := photoTitleAndCaption(b)
		if utf8.RuneCountInString(caption) <= cfg.RerankMultimodalShortCapTriggerRunes {
			return true
		}
	}
	return false
}

// multimodalSkipVetoed reports whether the conditional VLM skip must not
// apply: aspects are requested for the query, or a candidate photo has a weak
// caption (weakPhotoCaption, captionless included) or a short one
// (rerank_multimodal_short_cap_io_runes). It reads the photos whatever
// rerank_multimodal_weak_caption sends: the text margin is unreliable for them
// either way.
func multimodalSkipVetoed(cfg configuration, query string, mmPhotos []*recordBundle, aspects []multimodalAspect) bool {
	if len(aspects) > 0 {
		return true
	}
	queryStems := tokenSetOf(query)
	for _, b := range mmPhotos {
		if weakPhotoCaption(b, queryStems) || cfg.shortCaptionImageOnly(b) {
			return true
		}
	}
	return false
}

// pureVisualZ z-scores the pure-visual cosine of the photos of bundles that
// have one; fewer than two such photos yield no z-score.
func pureVisualZ(bundles []*recordBundle, pureVisual map[*recordBundle]float64) map[*recordBundle]float64 {
	var vb []*recordBundle
	var vv []float64
	for _, b := range bundles {
		if s, ok := bundlePureVisualScore(b, pureVisual); ok {
			vb = append(vb, b)
			vv = append(vv, s)
		}
	}
	out := make(map[*recordBundle]float64, len(vb))
	if len(vv) < 2 {
		return out
	}
	for i, z := range zScores(vv) {
		out[vb[i]] = z
	}
	return out
}

// applyCaptionlessVLMWeight implements rerank_captionless_vlm_weight on the
// z-score blend of the reranked head. The visual-aware blend weighs a photo's
// reranker verdict by its caption length (rerank_photo_rich_runes), which is
// right for a text verdict but discards a VLM verdict on the pixels: a
// captionless photo gets weight 0. For each photo the VLM scored (vlm) that is
// captionless, or that the VLM scored on its image alone (imageOnly), the
// blended score becomes
//
//	w * z(rerank) + (1 - w) * z(stage1)
//
// with w = rerank_captionless_vlm_weight: as is for a captionless photo, and
// only when it lifts the photo for a captioned photo routed image-only, so the
// pixels can rescue a short generic caption but never push it below its
// regular blend. Visual protection is cleared on the photos it rescores (their
// verdict is already visual). It reports how many photos it changed; a zero
// weight or no such photo is a no-op.
func applyCaptionlessVLMWeight(w float64, blended []float64, protected []bool, rerank, base []float64, head []*recordBundle, vlm, imageOnly map[*recordBundle]bool) int {
	if !(w > 0) || len(vlm) == 0 || len(head) != len(blended) || len(rerank) != len(blended) || len(base) != len(blended) {
		return 0
	}
	var zr, zb []float64
	n := 0
	for i, b := range head {
		if !vlm[b] || !isPhotoBundle(b) {
			continue
		}
		captionless := photoCaptionRunes(b) == 0
		if !captionless && !imageOnly[b] {
			continue
		}
		if zr == nil {
			zr, zb = zScores(rerank), zScores(base)
		}
		v := w*zr[i] + (1-w)*zb[i]
		if !captionless && v <= blended[i] {
			continue
		}
		blended[i] = v
		if i < len(protected) {
			protected[i] = false
		}
		n++
	}
	return n
}

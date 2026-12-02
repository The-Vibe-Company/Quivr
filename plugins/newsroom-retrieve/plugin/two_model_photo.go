package plugin

import (
	"context"
	"math"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func (c configuration) deepPhotoGateActive(req *quivrplugin.SearchRequest) bool {
	return (c.TwoModelPhotoVisualFloor != nil && isImageOnlyScope(req.Scope.Modalities) && deepRerankActive(req, c)) ||
		c.captionPhotoGateActive(req)
}

func (r retriever) rankDeepPhotos(
	ctx context.Context, req *quivrplugin.SearchRequest, cfg configuration, started time.Time,
	bundles []*recordBundle, denseForQPP []quivrplugin.Candidate, pureVisual map[*recordBundle]float64,
	full, joint, lexical []quivrplugin.Candidate,
) (*quivrplugin.SearchAnswer, error) {
	captioned := make([]*recordBundle, 0, len(bundles))
	captionedVisual := make(map[*recordBundle]float64)
	for _, b := range bundles {
		if !isPureVisualBundle(b) && textJudgeable(b) {
			copyOfBundle := *b
			captioned = append(captioned, &copyOfBundle)
			if visual, ok := pureVisual[b]; ok {
				captionedVisual[&copyOfBundle] = visual
			}
		}
	}

	decision := cascadeDecision{Tier: cascadeTierFull}
	if cfg.AdaptiveCascade {
		decision.Confidence = computeStage1Confidence(denseForQPP, lexical, bundles)
		decision.Tier = decideCascadeTier(decision.Confidence, cfg.cascadeThresholds())
	}
	var scored []*recordBundle
	var meta rerankExecMeta
	if len(captioned) > 0 && decision.Tier != cascadeTierSkip {
		var err error
		scored, meta, _, err = r.applyDeepRerankWithState(ctx, req, cfg, started, captioned, decision.Tier, captionedVisual)
		logDeepDecision(ctx, req, cfg, started, decision, meta, err)
		if err != nil {
			return nil, err
		}
	}

	ranked := bundles
	if len(full) > 0 {
		ranked = fuseFastPhoto(bundles, full, joint, lexical)
	}
	if meta.Fallback || meta.PartialReason != "" {
		if !cfg.fallbackOnError() {
			return nil, &quivrplugin.SearchError{
				Code: "reranker_unavailable", Message: "incomplete photo text scoring", Retryable: true,
			}
		}
		reason := meta.FallbackReason
		if reason == "" {
			reason = meta.PartialReason
		}
		for _, b := range ranked {
			appendExplanationTag(b, "fallback="+reason)
		}
		return rankTopBundles(ranked, req.Limit), nil
	}

	textFloor := math.Inf(-1)
	if cfg.AbstentionLogitFloor != nil {
		textFloor = *cfg.AbstentionLogitFloor
	}
	if cfg.RelevanceFloor != nil {
		textFloor = max(textFloor, *cfg.RelevanceFloor)
	}
	textPass := make(map[string]bool, len(scored))
	for _, b := range scored {
		if b.HasRerankScore && !b.RerankNeutral && b.RerankScore >= textFloor {
			textPass[b.RecordID] = true
		}
	}

	cfg.ModalityCalibration = calibrationCARZStatic
	frames := dedupByRecord(full)
	null := cfg.newModalityBucket("image", frames).cz
	visualPass := make(map[string]bool, len(frames))
	for _, frame := range frames {
		if null.z(frame.Score) >= *cfg.TwoModelPhotoVisualFloor {
			visualPass[recordKey(frame)] = true
		}
	}

	eligible := make([]*recordBundle, 0, len(ranked))
	for _, b := range ranked {
		switch {
		case textPass[b.RecordID]:
			appendExplanationTag(b, "photo_gate=caption")
		case visualPass[b.RecordID]:
			appendExplanationTag(b, "photo_gate=visual")
		default:
			continue
		}
		eligible = append(eligible, b)
	}
	if len(eligible) == 0 && cfg.SoftAbstention {
		page := rankTopBundles(ranked, req.Limit)
		for i := range page.Ranking {
			page.Ranking[i].Explanation += softAbstentionMarker
		}
		return page, nil
	}
	return rankTopBundles(eligible, req.Limit), nil
}

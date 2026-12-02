package plugin

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

const (
	photoAbstentionTopK = 5
	// Raw VL margin corresponding to the reference photo relevance floor
	// with its scale of 5 and bias of -1.9.
	photoAbstentionVLFloor = -0.02
)

func (c configuration) captionPhotoGateActive(req *quivrplugin.SearchRequest) bool {
	return c.PhotoAbstentionCaptionBand != nil && isImageOnlyScope(req.Scope.Modalities) &&
		strings.TrimSpace(req.Query.Text) != "" && deepRerankActive(req, c)
}

func (r retriever) rankWithPhotoAbstention(
	ctx context.Context, req *quivrplugin.SearchRequest, cfg configuration, started time.Time,
	bundles []*recordBundle, full, joint, lexical []quivrplugin.Candidate,
) (*quivrplugin.SearchAnswer, error) {
	ranked := bundles
	if len(full) > 0 {
		ranked = fuseFastPhoto(bundles, full, joint, lexical)
	}
	if len(ranked) == 0 {
		return quivrplugin.Rank(), nil
	}

	top := resultPage(ranked, photoAbstentionTopK)
	captions := make([]string, 0, len(top))
	for _, photo := range top {
		if _, caption := photoTitleAndCaption(photo); caption != "" {
			captions = append(captions, truncateRunes(caption, cfg.RerankPhotoMaxChars))
		}
	}

	keep, route, err := r.judgePhotoPage(ctx, req, cfg, started, top, captions, full, joint)
	if err != nil {
		if !cfg.fallbackOnError() {
			return nil, err
		}
		for _, photo := range resultPage(ranked, req.Limit) {
			appendExplanationTag(photo, "fallback=photo_abstention")
		}
		return rankTopBundles(ranked, req.Limit), nil
	}
	if !keep && !cfg.SoftAbstention {
		return quivrplugin.Rank(), nil
	}
	for _, photo := range resultPage(ranked, req.Limit) {
		appendExplanationTag(photo, "photo_abstention="+route)
	}
	page := rankTopBundles(ranked, req.Limit)
	if !keep {
		for i := range page.Ranking {
			page.Ranking[i].Explanation += softAbstentionMarker
		}
	}
	return page, nil
}

func (r retriever) judgePhotoPage(
	ctx context.Context, req *quivrplugin.SearchRequest, cfg configuration, started time.Time,
	top []*recordBundle, captions []string, full, joint []quivrplugin.Candidate,
) (bool, string, error) {
	query := strings.TrimSpace(req.Query.Text)
	if len(captions) > 0 {
		deadline, ok := computeRerankDeadline(ctx, req.Budget, cfg.RerankTimeoutMS, started, time.Now())
		if !ok {
			return false, "caption", photoGateError("photo caption reranker budget exhausted")
		}
		callCtx, cancel := context.WithDeadline(ctx, deadline)
		scores, err := r.callRerankerScores(callCtx, cfg, query, captions)
		cancel()
		if err != nil {
			return false, "caption", photoGateError(err.Error())
		}
		best := slices.Max(scores.logitSpace())
		low, high := cfg.PhotoAbstentionCaptionBand[0], cfg.PhotoAbstentionCaptionBand[1]
		if best < low || best > high {
			return best > high, "caption", nil
		}
	}

	// The grouped photo pools can supply a thumbnail for a record that was
	// absent from the primary dense and lexical thumbnail windows.
	thumbnails := make(map[string]*quivrplugin.CandidateThumbnail)
	for _, leg := range [][]quivrplugin.Candidate{full, joint} {
		for _, candidate := range leg {
			if candidate.Thumbnail != nil && len(candidate.Thumbnail.Data) > 0 {
				thumbnails[recordKey(candidate)] = candidate.Thumbnail
			}
		}
	}
	for _, photo := range top {
		if photo.Thumbnail == nil {
			photo.Thumbnail = thumbnails[photo.RecordID]
		}
	}
	photos := multimodalCandidates(req, cfg, top)
	if len(photos) == 0 {
		return false, "vl", photoGateError("photo abstention requires multimodal scoring and a thumbnail")
	}
	deadline, ok := computeRerankDeadline(ctx, req.Budget, cfg.RerankMultimodalTimeoutMS, started, time.Now())
	if !ok {
		return false, "vl", photoGateError("photo multimodal reranker budget exhausted")
	}
	callCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	margins, _, err := r.callMultimodalReranker(callCtx, cfg, query, photos, cfg.multimodalRequestAspects(query, top))
	if err != nil {
		return false, "vl", photoGateError(err.Error())
	}
	return slices.Max(margins) >= photoAbstentionVLFloor, "vl", nil
}

func photoGateError(message string) *quivrplugin.SearchError {
	return &quivrplugin.SearchError{Code: "reranker_unavailable", Message: message, Retryable: true}
}

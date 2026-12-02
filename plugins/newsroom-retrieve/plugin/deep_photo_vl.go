package plugin

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func (c configuration) deepPhotoVLActive(req *quivrplugin.SearchRequest) bool {
	return c.DeepPhotoVLTopK > 0 && c.multimodalEnabled() && c.RerankVisualMode == "rerank_all" &&
		isImageOnlyScope(req.Scope.Modalities) && strings.TrimSpace(req.Query.Text) != "" &&
		deepRerankActive(req, c)
}

// The incumbent deep page supplies the cutoff length. The photo pool supplies
// all returned IDs, with only its first K candidates eligible for VL ordering.
func (r retriever) rerankDeepPhotoPool(ctx context.Context, req *quivrplugin.SearchRequest, cfg configuration, started time.Time, pool []*recordBundle, limit int) (*quivrplugin.SearchAnswer, error) {
	window := resultPage(pool, cfg.DeepPhotoVLTopK)
	cfg.RerankMultimodalTopK = cfg.DeepPhotoVLTopK
	photos := multimodalCandidates(req, cfg, window)
	if len(photos) == 0 {
		return rankTopBundles(pool, limit), nil
	}
	deadline, ok := computeRerankDeadline(ctx, req.Budget, cfg.RerankTimeoutMS, started, time.Now())
	if !ok {
		return nil, &quivrplugin.SearchError{Code: "reranker_unavailable", Message: "deep photo rerank budget exhausted", Retryable: true}
	}
	callCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	result := <-r.startMultimodalRerank(callCtx, cfg, req.Query.Text, photos, cfg.multimodalRequestAspects(req.Query.Text, window))
	if result.err != nil {
		return nil, &quivrplugin.SearchError{Code: "reranker_unavailable", Message: "deep photo VL rerank did not complete", Retryable: true}
	}

	slices.SortStableFunc(photos, func(a, b *recordBundle) int {
		return cmp.Compare(result.margins[b], result.margins[a])
	})
	// Keep each scored slot's fusion score and leave photos without thumbnails
	// in their original slots. VL margins only order the scored photos.
	slotScores := make([]float64, 0, len(photos))
	for _, b := range window {
		if _, scored := result.margins[b]; scored {
			slotScores = append(slotScores, b.FinalScore)
		}
	}
	next := 0
	for i, b := range window {
		if _, scored := result.margins[b]; scored {
			photo := photos[next]
			photo.FinalScore = slotScores[next]
			appendExplanationTag(photo, "deep_photo_vl")
			window[i] = photo
			next++
		}
	}
	return rankTopBundles(pool, limit), nil
}

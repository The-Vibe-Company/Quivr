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

// The photo pool supplies all returned IDs. Only its first K candidates
// are eligible for VL ordering.
func (r retriever) rerankDeepPhotoPool(ctx context.Context, req *quivrplugin.SearchRequest, cfg configuration, started time.Time, pool []*recordBundle, fullFrame []quivrplugin.Candidate, limit int) (*quivrplugin.SearchAnswer, error) {
	window := resultPage(pool, cfg.DeepPhotoVLTopK)
	cfg.RerankMultimodalTopK = cfg.DeepPhotoVLTopK
	photos := multimodalCandidates(req, cfg, window)
	if len(photos) == 0 {
		return cfg.deepPhotoPage(pool, fullFrame, len(window), limit), nil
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
	return cfg.deepPhotoPage(pool, fullFrame, len(window), limit), nil
}

// deepPhotoPage keeps the fixed VL window and fills from the stable fusion
// order beyond it. The gate uses full-frame evidence only.
func (c configuration) deepPhotoPage(pool []*recordBundle, fullFrame []quivrplugin.Candidate, head, limit int) *quivrplugin.SearchAnswer {
	floor := c.DeepPhotoVLTailCARZFloor
	if !c.DeepPhotoVLPreservePage || floor == nil || head == len(pool) || (limit > 0 && limit <= head) {
		return rankTopBundles(pool, limit)
	}

	full := dedupByRecord(fullFrame)
	c.ModalityCalibration = calibrationCARZStatic
	null := c.newModalityBucket("image", full).cz
	passing := make(map[string]bool, len(full))
	for _, hit := range full {
		if null.z(hit.Score) >= *floor {
			passing[recordKey(hit)] = true
		}
	}
	tail := slices.DeleteFunc(pool[head:], func(bundle *recordBundle) bool {
		return !passing[bundle.RecordID]
	})
	return rankTopBundles(pool[:head+len(tail)], limit)
}

package plugin

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

const (
	photoVLFirstPool = 100
	photoVLFirstRRFK = 60
	legPhotoVLFull   = "photo_vl_full"
	legPhotoVLCrop   = "photo_vl_crop"
	legPhotoVLJoint  = "photo_vl_joint"
	legPhotoVLLex    = "photo_vl_lex"
)

func photoVLFirstActive(req *quivrplugin.SearchRequest, cfg configuration) bool {
	return cfg.PhotoVLFirst && cfg.RerankVisualMode == "rerank_all" && cfg.multimodalEnabled() && deepRerankActive(req, cfg) &&
		isImageOnlyScope(req.Scope.Modalities) && strings.TrimSpace(req.Query.Text) != ""
}

// photoVLFirstSpecs adds an independent record-level pool for reranking.
// The incumbent legs still determine eligibility, using their original depths.
func photoVLFirstSpecs(req *quivrplugin.SearchRequest, cfg configuration, specs []namedRequest, spaces []quivrplugin.SearchSpace, bm25 bool) []namedRequest {
	extra := 3
	if bm25 {
		extra++
	}
	if !photoVLFirstActive(req, cfg) || len(spaces) == 0 || len(specs)+extra > maxRequests {
		return specs
	}
	for _, region := range []struct {
		name   string
		labels []string
	}{
		{legPhotoVLFull, []string{"visual_full", ""}},
		{legPhotoVLCrop, slices.Clone(cropRegionLabels)},
		{legPhotoVLJoint, []string{"joint"}},
	} {
		specs = append(specs, namedRequest{Name: region.name, Req: quivrplugin.CandidateRequest{
			Primitive:  quivrplugin.PrimitiveNearVector,
			QueryText:  req.Query.Text,
			Space:      spaces[0].ID,
			K:          photoVLFirstPool,
			GroupBy:    "record",
			Thumbnails: quivrplugin.MaxCandidateThumbnails,
			Filter: &quivrplugin.CandidateFilter{
				Modalities:   []string{"image"},
				RegionLabels: region.labels,
			},
		}})
	}
	if bm25 {
		specs = append(specs, namedRequest{Name: legPhotoVLLex, Req: quivrplugin.CandidateRequest{
			Primitive:  quivrplugin.PrimitiveBM25,
			QueryText:  req.Query.Text,
			Field:      quivrplugin.FieldSource,
			K:          photoVLFirstPool,
			GroupBy:    "record",
			Thumbnails: quivrplugin.MaxCandidateThumbnails,
		}})
	}
	return specs
}

func fusePhotoVLFirst(legs map[string][]quivrplugin.Candidate) []*recordBundle {
	byRecord := make(map[string]*recordBundle)
	for _, name := range []string{legPhotoVLFull, legPhotoVLCrop, legPhotoVLJoint, legPhotoVLLex} {
		seen := make(map[string]bool, len(legs[name]))
		for _, c := range legs[name] {
			id := recordKey(c)
			if seen[id] {
				continue
			}
			seen[id] = true
			b := byRecord[id]
			if b == nil {
				b = &recordBundle{RecordID: id, BestSeg: c, Explanation: "newsroom+photo_vl_first(rrf)"}
				byRecord[id] = b
			}
			b.Stage1Score += 1.0 / float64(photoVLFirstRRFK+len(seen))
			if b.Thumbnail == nil || len(b.Thumbnail.Data) == 0 {
				b.Thumbnail = c.Thumbnail
			}
		}
	}
	pool := make([]*recordBundle, 0, len(byRecord))
	for _, b := range byRecord {
		pool = append(pool, b)
	}
	sort.Slice(pool, func(i, j int) bool {
		if pool[i].Stage1Score != pool[j].Stage1Score {
			return pool[i].Stage1Score > pool[j].Stage1Score
		}
		return pool[i].RecordID < pool[j].RecordID
	})
	return pool[:min(len(pool), photoVLFirstPool)]
}

func (r retriever) rankPhotoVLFirst(
	ctx context.Context, req *quivrplugin.SearchRequest, cfg configuration, started time.Time,
	legs map[string][]quivrplugin.Candidate, incumbent *quivrplugin.SearchAnswer,
) (*quivrplugin.SearchAnswer, error) {
	// Retain abstentions and short pages produced by the configured eligibility
	// controls. The alternative order applies to complete, confident pages.
	if len(incumbent.Ranking) == 0 || (req.Limit > 0 && len(incumbent.Ranking) < req.Limit) ||
		strings.HasSuffix(incumbent.Ranking[0].Explanation, softAbstentionMarker) {
		return incumbent, nil
	}
	pool := fusePhotoVLFirst(legs)
	if len(pool) < len(incumbent.Ranking) {
		return incumbent, nil
	}
	head := pool[:min(cfg.RerankMultimodalTopK, len(pool))]
	photos := make([]*recordBundle, 0, len(head))
	positions := make([]int, 0, len(head))
	for i, b := range head {
		if b.Thumbnail != nil && len(b.Thumbnail.Data) > 0 {
			photos = append(photos, b)
			positions = append(positions, i)
		}
	}
	if len(photos) == 0 {
		return incumbent, nil
	}

	deadline, ok := computeRerankDeadline(ctx, req.Budget, cfg.RerankMultimodalTimeoutMS, started, time.Now())
	if !ok {
		return photoVLFirstFailure(cfg, incumbent, "budget")
	}
	callCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	sendCaption := false
	cfg.RerankMultimodalSendCaption = &sendCaption
	margins, _, err := r.callMultimodalReranker(callCtx, cfg, req.Query.Text, photos, nil)
	if err != nil {
		reason := "error"
		if errors.Is(err, errMultimodalTimeout) {
			reason = "timeout"
		}
		return photoVLFirstFailure(cfg, incumbent, reason)
	}
	order := make([]int, len(photos))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(i, j int) int { return cmp.Compare(margins[j], margins[i]) })
	for i, position := range positions {
		head[position] = photos[order[i]]
		appendExplanationTag(head[position], "image_only")
	}
	// Publish a monotone rank score across the VL head and EG2 tail.
	for i, b := range pool {
		b.FinalScore = 1.0 / float64(photoVLFirstRRFK+i+1)
	}
	return rankTopBundles(pool, req.Limit), nil
}

func photoVLFirstFailure(cfg configuration, incumbent *quivrplugin.SearchAnswer, reason string) (*quivrplugin.SearchAnswer, error) {
	if !cfg.fallbackOnError() {
		return nil, &quivrplugin.SearchError{Code: "reranker_unavailable", Message: "photo VL rerank failed: " + reason, Retryable: true}
	}
	for i := range incumbent.Ranking {
		incumbent.Ranking[i].Explanation += " [newsroom:photo_vl_fallback=" + reason + "]"
	}
	return incumbent, nil
}

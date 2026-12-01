package plugin

import (
	"slices"
	"sort"
	"strings"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func (c configuration) anchoredPhotoRerank(req *quivrplugin.SearchRequest) bool {
	return c.RerankPhotoRankBound > 0 && c.RerankVisualMode == "rerank_all" &&
		c.multimodalEnabled() && deepRerankActive(req, c) &&
		isImageOnlyScope(req.Scope.Modalities) && strings.TrimSpace(req.Query.Text) != ""
}

type photoAnchor struct {
	bundle *recordBundle
	score  float64
}

// orderAnchoredPhotos ranks the records that passed the deep relevance cutoffs
// in fused Stage-1 order, with a symmetric adjustment from the native VLM
// logit. A pair can invert only within bound positions: its two offsets have
// a combined span of at most bound. Missing scores and flat margins contribute
// zero. Text-reranker score transformations only affect eligibility.
func orderAnchoredPhotos(eligible []*recordBundle, stage1 []photoAnchor, margins map[*recordBundle]float64, bound int) []*recordBundle {
	if len(eligible) == 0 {
		return eligible
	}
	visible := make(map[*recordBundle]bool, len(eligible))
	for _, b := range eligible {
		visible[b] = true
	}
	logits := make([]float64, 0, len(margins))
	for _, margin := range margins {
		logits = append(logits, margin)
	}
	var center float64
	if len(logits) > 0 {
		slices.Sort(logits)
		center = logits[(len(logits)-1)/2]/2 + logits[len(logits)/2]/2
	}
	type adjustedPhoto struct {
		bundle *recordBundle
		key    float64
		offset float64
	}
	ranked := make([]adjustedPhoto, 0, len(eligible))
	scores := make([]float64, 0, len(eligible))
	for _, a := range stage1 {
		if !visible[a.bundle] {
			continue
		}
		offset := 0.0
		if m, ok := margins[a.bundle]; ok {
			offset = max(-1, min(1, m-center)) * float64(bound) / 2
		}
		ranked = append(ranked, adjustedPhoto{bundle: a.bundle, key: offset - float64(len(ranked)), offset: offset})
		scores = append(scores, a.score)
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].key == ranked[j].key {
			return ranked[i].offset > ranked[j].offset
		}
		return ranked[i].key > ranked[j].key
	})
	for i, photo := range ranked {
		// Keep the fused score scale and its order statistics for the returned
		// ranks. The VLM adjustment itself operates in rank positions.
		photo.bundle.FinalScore = scores[i]
		appendExplanationTag(photo.bundle, "photo_anchor")
		eligible[i] = photo.bundle
	}
	return eligible
}

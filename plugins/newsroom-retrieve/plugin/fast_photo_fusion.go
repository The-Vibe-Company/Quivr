package plugin

import (
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

const (
	legFastPhotoFull  = "fast_photo_full"
	legFastPhotoJoint = "fast_photo_joint"
	fastPhotoRRFK     = 10.0
)

func (c configuration) fastPhotoFusionActive(req *quivrplugin.SearchRequest) bool {
	return c.FastPhotoFullFrameRRF &&
		(req.Profile == "" || req.Profile == "default") &&
		isImageOnlyScope(req.Scope.Modalities) && !isImageQuery(req) &&
		req.Query.Mode != "lexical"
}

// Reserve one grouped pool per region so joint hits cannot crowd full-frame
// hits out of the visual candidate window. Keep unlabeled legacy full frames.
func (c configuration) fastPhotoLegs(query string, spaces []quivrplugin.SearchSpace, k, budget int) []namedRequest {
	if len(c.VisualRegions) > 0 && !slices.Contains(c.VisualRegions, "visual_full") {
		return nil
	}
	wantJoint := len(c.VisualRegions) == 0 || slices.Contains(c.VisualRegions, "joint")
	legsPerSpace := 1
	if wantJoint {
		legsPerSpace++
	}
	count := len(spaces) * legsPerSpace
	// Keep the incumbent plan when the request budget cannot cover every space.
	if count > budget {
		return nil
	}
	leg := func(space, name string, labels ...string) namedRequest {
		return namedRequest{Name: name, Req: quivrplugin.CandidateRequest{
			Primitive: quivrplugin.PrimitiveNearVector,
			QueryText: query,
			Space:     space,
			K:         k,
			GroupBy:   "record",
			Filter: &quivrplugin.CandidateFilter{
				Modalities:   []string{"image"},
				RegionLabels: labels,
			},
		}}
	}
	result := make([]namedRequest, 0, count)
	for _, space := range spaces {
		result = append(result, leg(space.ID, legFastPhotoFull, "visual_full", ""))
		if wantJoint {
			result = append(result, leg(space.ID, legFastPhotoJoint, "joint"))
		}
	}
	return result
}

func fuseFastPhoto(prior []*recordBundle, full, joint [][]quivrplugin.Candidate, lexical []quivrplugin.Candidate) []*recordBundle {
	byRecord := make(map[string]*recordBundle, len(prior))
	for _, bundle := range prior {
		bundle.FinalScore = 0
		byRecord[bundle.RecordID] = bundle
	}

	addLeg := func(candidates []quivrplugin.Candidate, weight float64, captionLeg bool) {
		for rank, candidate := range dedupByRecord(candidates) {
			key := recordKey(candidate)
			bundle := byRecord[key]
			if bundle == nil {
				bundle = &recordBundle{RecordID: key, BestSeg: candidate}
				byRecord[key] = bundle
			}
			contribution := weight / (fastPhotoRRFK + float64(rank+1))
			if captionLeg && utf8.RuneCountInString(strings.TrimSpace(candidateBodyText(candidate))) < weakCaptionMaxRunes {
				contribution *= 0.25
			}
			bundle.FinalScore += contribution
		}
	}
	// Rank each space independently. Split the weight across the nonempty
	// pools so their total weight stays bounded when more spaces are served.
	addRegionPools := func(pools [][]quivrplugin.Candidate, weight float64) {
		for _, pool := range pools {
			addLeg(pool, weight/float64(len(pools)), false)
		}
	}
	addRegionPools(full, 1)
	addRegionPools(joint, 0.45)
	addLeg(lexical, 0.60, true)
	for rank, bundle := range prior {
		bundle.FinalScore += 0.75 / (fastPhotoRRFK + float64(rank+1))
	}

	ranked := make([]*recordBundle, 0, len(byRecord))
	for _, bundle := range byRecord {
		bundle.Explanation = "newsroom(fast_photo_full_frame_rrf)"
		ranked = append(ranked, bundle)
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].FinalScore != ranked[j].FinalScore {
			return ranked[i].FinalScore > ranked[j].FinalScore
		}
		return ranked[i].RecordID < ranked[j].RecordID
	})
	return ranked
}

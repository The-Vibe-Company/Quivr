package plugin

import (
	"math"
	"strings"
	"unicode"
)

// blendInfo carries the per-document modality facts the visual-aware blend
// needs: whether the Record is a photo and how long its caption is.
type blendInfo struct {
	IsPhoto      bool
	CaptionRunes int
}

// blendParams configures visualAwareBlend. With PhotoW, RichRunes, ProtectTau
// and Protect all zero it reduces exactly to gatedZBlend.
type blendParams struct {
	W, PhotoW  float64 // text / photo reranker weights (PhotoW 0: use W)
	Lo, Hi     float64 // confidence gate bounds (see confidenceGateWeight)
	RichRunes  int     // caption length at which a photo gets its full weight (0: off)
	ProtectTau float64 // Stage-1 z-score from which a photo is visually protected (0: off)
	Protect    float64 // fraction of a negative reranker z-score removed when protected
}

// visualAwareBlend is the modality-aware generalization of gatedZBlend.
//
// The text-only cross-encoder only sees a photo's caption, so its verdict on a
// photo is worth as much as that caption. Each document i gets its own weight:
//
//	w_i = gate(W)                                   text Records
//	w_i = gate(PhotoW) * min(1, captionRunes/RichRunes)  photos
//
// so a captionless photo (w_i = 0) keeps its Stage-1 (visual) position instead
// of being scored on an empty document. On top, a one-sided protection damps a
// photo's negative reranker z-score by Protect when its Stage-1 z-score is at
// least ProtectTau: strong visual evidence is not crushed by a generic caption,
// while a positive text confirmation is never reduced. It returns the blended
// scores and which documents were protected.
func visualAwareBlend(rawLogits, base []float64, info []blendInfo, p blendParams) ([]float64, []bool) {
	wq := confidenceGateWeight(rawLogits, p.W, p.Lo, p.Hi)
	wPhoto := wq
	if p.PhotoW > 0 {
		wPhoto = confidenceGateWeight(rawLogits, p.PhotoW, p.Lo, p.Hi)
	}
	zr, zb := zScores(rawLogits), zScores(base)
	out := make([]float64, len(rawLogits))
	protected := make([]bool, len(rawLogits))
	for i := range out {
		w, r := wq, zr[i]
		if i < len(info) && info[i].IsPhoto {
			w = wPhoto
			if p.RichRunes > 0 {
				w *= math.Min(1, float64(info[i].CaptionRunes)/float64(p.RichRunes))
			}
			if p.ProtectTau > 0 && p.Protect > 0 && zb[i] >= p.ProtectTau && r < 0 {
				r *= 1 - p.Protect
				protected[i] = true
			}
		}
		out[i] = w*r + (1-w)*zb[i]
	}
	return out, protected
}

// entityAspects returns the query aspects that come from capitalized query
// words (named entities such as "Obama" in "Obama president"), after the same
// folding, elision stripping and stopword filtering as queryAspects.
func entityAspects(query string) map[string]bool {
	out := map[string]bool{}
	for _, word := range strings.FieldsFunc(query, func(r rune) bool {
		return unicode.IsSpace(r) || (unicode.IsPunct(r) && r != '\'' && r != '’' && r != '-')
	}) {
		// Look past a French elision (l'Élysée, d'Obama) for the capital.
		w := word
		if i := strings.IndexAny(w, "'’"); i >= 0 && i <= 3 {
			w = w[i+len(string([]rune(w[i:])[0])):]
		}
		r := []rune(w)
		if len(r) == 0 || !unicode.IsUpper(r[0]) {
			continue
		}
		for _, a := range queryAspects(word) {
			out[a] = true
		}
	}
	return out
}

// entityGatePenalties implements the opt-in entity-binding gate: for a
// multi-aspect query it picks the rarest aspect over the reranked head
// (highest pool IDF among aspects present in some but not all documents),
// preferring capitalized entity aspects when the query has any, and returns a
// penalty of strength for every document with text evidence that lacks it. A
// generic-word-only match ("president") therefore cannot outrank the true
// entity match ("Obama"). Documents without any text evidence (captionless
// photos) are never penalized. Returns nil when the gate does not apply.
func entityGatePenalties(query string, head []*recordBundle, strength float64) []float64 {
	if strength <= 0 || len(head) < 2 {
		return nil
	}
	aspects := queryAspects(query)
	if len(aspects) < 2 {
		return nil
	}
	docSets := make([]map[string]bool, len(head))
	for i, b := range head {
		docSets[i] = bundleTokenSet(b)
	}
	idfs := computePoolIDF(aspects, docSets)
	entities := entityAspects(query)
	pick := func(entityOnly bool) int {
		best := -1
		for i, a := range aspects {
			if entityOnly && !entities[a] {
				continue
			}
			df := 0
			for _, set := range docSets {
				if set[a] {
					df++
				}
			}
			if df == 0 || df == len(docSets) {
				continue
			}
			if best < 0 || idfs[i] > idfs[best] {
				best = i
			}
		}
		return best
	}
	rarest := pick(true)
	if rarest < 0 {
		if len(entities) > 0 {
			// Entities exist but none discriminates within the head.
			return nil
		}
		rarest = pick(false)
	}
	if rarest < 0 {
		return nil
	}
	pen := make([]float64, len(head))
	for i, set := range docSets {
		if len(set) > 0 && !set[aspects[rarest]] {
			pen[i] = strength
		}
	}
	return pen
}

// bundleTokenSet returns the content tokens of the evidence the reranker sees
// for b: the photo surrogate for photos, else title and best passages.
func bundleTokenSet(b *recordBundle) map[string]bool {
	if photo, ok := buildPhotoSurrogate(b, 4000); ok {
		if photo == photoNoCaptionMarker {
			return map[string]bool{}
		}
		return tokenSetOf(photo)
	}
	parts := []string{b.Title, b.LeadPassage}
	if b.HasBestSeg {
		parts = append(parts, b.BestSeg.Title, candidateBodyText(b.BestSeg))
	}
	if b.LeadSeg != nil {
		parts = append(parts, candidateBodyText(*b.LeadSeg))
	}
	return tokenSetOf(strings.Join(parts, " "))
}

// applyRelevanceCutoff is the opt-in calibrated relevance floor. When the
// reranker is confident about the top document (score >= relevance_cutoff_conf)
// it drops reranked documents below relevance_floor (unless visually protected)
// beyond the first relevance_cutoff_min_keep ranks, and once anything was
// dropped also the never-reranked Stage-1 tail after the reranked head. A
// broad query whose documents clear the floor is untouched, and the result is
// never emptied. Scores are in rerank_score_space.
func applyRelevanceCutoff(bundles []*recordBundle, cfg configuration) []*recordBundle {
	if cfg.RelevanceFloor == nil || len(bundles) == 0 || !bundles[0].HasRerankScore || bundles[0].RerankScore < cfg.RelevanceCutoffConf {
		return bundles
	}
	floor := *cfg.RelevanceFloor
	minKeep := max(1, cfg.RelevanceCutoffMinKeep)
	lastScored := -1
	for i, b := range bundles {
		if b.HasRerankScore {
			lastScored = i
		}
	}
	out := make([]*recordBundle, 0, len(bundles))
	dropped := false
	for i, b := range bundles {
		switch {
		case i < minKeep:
		case b.HasRerankScore && b.RerankScore < floor && !b.VisualProtected:
			dropped = true
			continue
		case !b.HasRerankScore && i > lastScored && dropped:
			continue
		}
		out = append(out, b)
	}
	return out
}

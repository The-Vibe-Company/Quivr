package plugin

import (
	"context"
	"math"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

const (
	visualProtectFused      = "fused"
	visualProtectVisualOnly = "visual_only"
)

// blendInfo carries the per-document modality facts the visual-aware blend
// needs: whether the Record is a photo, how long its caption is, and (when
// available) its pure-visual dense cosine score.
type blendInfo struct {
	IsPhoto        bool
	CaptionRunes   int
	VisualScore    float64
	HasVisualScore bool
}

// blendParams configures visualAwareBlend. With PhotoW, RichRunes, ProtectTau
// and Protect all zero it reduces exactly to gatedZBlend.
type blendParams struct {
	W, PhotoW     float64 // text / photo reranker weights (PhotoW 0: use W)
	Lo, Hi        float64 // confidence gate bounds (see confidenceGateWeight)
	RichRunes     int     // caption length at which a photo gets its full weight (0: off)
	ProtectTau    float64 // Stage-1 z-score from which a photo is visually protected (0: off)
	Protect       float64 // fraction of a negative reranker z-score removed when protected
	ProtectSource string  // "fused" (default) or "visual_only"
	// ExtraGate holds further yes/no margins the confidence gate reads besides
	// the blended scores (the VLM's own margins, see vlmGateMargins).
	ExtraGate []float64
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
// photo's negative reranker z-score by Protect when its protection z-score
// (fused Stage-1 zb by default, or pure-visual cosine z-score when
// ProtectSource is "visual_only") is at least ProtectTau: strong visual
// evidence is not crushed by a generic caption, while a positive text
// confirmation is never reduced. It returns the blended scores and which
// documents were protected.
func visualAwareBlend(rawLogits, base []float64, info []blendInfo, p blendParams) ([]float64, []bool) {
	gate := rawLogits
	if len(p.ExtraGate) > 0 {
		gate = append(slices.Clone(rawLogits), p.ExtraGate...)
	}
	wq := confidenceGateWeight(gate, p.W, p.Lo, p.Hi)
	wPhoto := wq
	if p.PhotoW > 0 {
		wPhoto = confidenceGateWeight(gate, p.PhotoW, p.Lo, p.Hi)
	}
	zr, zb := zScores(rawLogits), zScores(base)
	var zVis []float64
	var hasZVis []bool
	if p.ProtectSource == visualProtectVisualOnly && p.ProtectTau > 0 && p.Protect > 0 {
		zVis = make([]float64, len(rawLogits))
		hasZVis = make([]bool, len(rawLogits))
		var visIdx []int
		var visVals []float64
		for i := range rawLogits {
			if i < len(info) && info[i].IsPhoto && info[i].HasVisualScore {
				visIdx = append(visIdx, i)
				visVals = append(visVals, info[i].VisualScore)
			}
		}
		if len(visVals) >= 2 {
			zs := zScores(visVals)
			for j, idx := range visIdx {
				zVis[idx] = zs[j]
				hasZVis[idx] = true
			}
		}
	}
	out := make([]float64, len(rawLogits))
	protected := make([]bool, len(rawLogits))
	for i := range out {
		w, r := wq, zr[i]
		if i < len(info) && info[i].IsPhoto {
			w = wPhoto
			if p.RichRunes > 0 {
				w *= math.Min(1, float64(info[i].CaptionRunes)/float64(p.RichRunes))
			}
			protectZ := zb[i]
			canProtect := true
			if p.ProtectSource == visualProtectVisualOnly {
				if i < len(hasZVis) && hasZVis[i] {
					protectZ = zVis[i]
				} else {
					canProtect = false
				}
			}
			if p.ProtectTau > 0 && p.Protect > 0 && canProtect && protectZ >= p.ProtectTau && r < 0 {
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
	return tokenSetOf(bundleEvidenceText(b))
}

// bundleEvidenceText is the text evidence the reranker sees for b: the photo
// surrogate for photos ("" for a captionless photo), else title and best
// passages.
func bundleEvidenceText(b *recordBundle) string {
	if photo, ok := buildPhotoSurrogate(b, 4000); ok {
		if photo == photoNoCaptionMarker {
			return ""
		}
		return photo
	}
	parts := []string{b.Title, b.LeadPassage}
	if b.HasBestSeg {
		parts = append(parts, b.BestSeg.Title, candidateBodyText(b.BestSeg))
	}
	if b.LeadSeg != nil {
		parts = append(parts, candidateBodyText(*b.LeadSeg))
	}
	return strings.Join(parts, " ")
}

// entityGate returns the configured entity gate penalties of the reranked
// head (nil when the gate does not apply).
func (c configuration) entityGate(query string, head []*recordBundle) []float64 {
	if c.EntityGateMode == entityGateMulti {
		return multiEntityGatePenalties(query, head, c.EntityGateStrength, c.EntityGateProximity)
	}
	return entityGatePenalties(query, head, c.EntityGateStrength)
}

const (
	// multiEntityMaxAspects is how many of the rarest discriminating query
	// terms the multi entity gate requires.
	multiEntityMaxAspects = 2
	// proximityWindow is the largest distance, in content tokens, at which two
	// adjacent query terms still count as the query's phrase.
	proximityWindow = 3
)

// gateTerm is a query content term of the multi entity gate.
type gateTerm struct {
	folded, stem string
	entity       bool
}

// tokenForm is a content token in text order: its folded surface form and
// its light stem.
type tokenForm struct{ folded, stem string }

// contentTokenForms tokenizes like tokenizeContent but keeps each token's
// folded surface form beside its stem, in text order.
func contentTokenForms(text string) []tokenForm {
	raw := strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	out := make([]tokenForm, 0, len(raw))
	for _, tok := range raw {
		folded := foldWord(tok)
		if folded == "" || stopwords[folded] {
			continue
		}
		if len([]rune(folded)) < 2 && !isAllDigits(folded) {
			continue
		}
		out = append(out, tokenForm{folded: folded, stem: frenchLightStem(folded)})
	}
	return out
}

// gateDoc indexes the content tokens of one document's evidence.
type gateDoc struct {
	byFolded, byStem map[string][]int
}

func newGateDoc(text string) gateDoc {
	d := gateDoc{byFolded: map[string][]int{}, byStem: map[string][]int{}}
	for i, t := range contentTokenForms(text) {
		d.byFolded[t.folded] = append(d.byFolded[t.folded], i)
		d.byStem[t.stem] = append(d.byStem[t.stem], i)
	}
	return d
}

func (d gateDoc) empty() bool { return len(d.byFolded) == 0 }

// positions returns where t occurs. Named entities match on their exact
// folded surface form only, so the French light stemmer never conflates a
// name with an unrelated word (an English name losing its final letters, or
// "Marie" stemming like "mars"); other terms also match on their stem.
func (d gateDoc) positions(t gateTerm) []int {
	if t.entity {
		return d.byFolded[t.folded]
	}
	if p := d.byStem[t.stem]; len(p) > 0 {
		return p
	}
	return d.byFolded[t.folded]
}

func near(a, b []int, window int) bool {
	for _, x := range a {
		for _, y := range b {
			if x != y && abs(x-y) <= window {
				return true
			}
		}
	}
	return false
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// queryGateTerms returns the distinct content terms of query in order,
// marking the capitalized ones (named entities) like entityAspects.
func queryGateTerms(query string) []gateTerm {
	entities := map[string]bool{}
	for _, word := range strings.FieldsFunc(query, func(r rune) bool {
		return unicode.IsSpace(r) || (unicode.IsPunct(r) && r != '\'' && r != '’' && r != '-')
	}) {
		w := word
		if i := strings.IndexAny(w, "'’"); i >= 0 && i <= 3 {
			w = w[i+len(string([]rune(w[i:])[0])):]
		}
		if r := []rune(w); len(r) > 0 && unicode.IsUpper(r[0]) {
			for _, t := range contentTokenForms(w) {
				entities[t.folded] = true
			}
		}
	}
	seen := map[string]bool{}
	var out []gateTerm
	for _, t := range contentTokenForms(query) {
		if seen[t.folded] {
			continue
		}
		seen[t.folded] = true
		out = append(out, gateTerm{folded: t.folded, stem: t.stem, entity: entities[t.folded]})
	}
	return out
}

// multiEntityGatePenalties is the "multi" entity gate. It requires the (up
// to) two rarest discriminating query terms over the reranked head, named
// entities first (when the query names entities, only entities are
// required), and penalizes a document with text evidence by strength times
// the share of them it lacks. With proximity > 0 it also checks each pair of
// adjacent query terms that some but not all documents hold within
// proximityWindow tokens (the query's phrase, such as "banque centrale"), and
// adds strength * proximity times the share of the query's pairs a document
// breaks. Captionless photos are never penalized. Returns nil when no
// document is penalized.
func multiEntityGatePenalties(query string, head []*recordBundle, strength, proximity float64) []float64 {
	if strength <= 0 || len(head) < 2 {
		return nil
	}
	terms := queryGateTerms(query)
	if len(terms) < 2 {
		return nil
	}
	docs := make([]gateDoc, len(head))
	for i, b := range head {
		docs[i] = newGateDoc(bundleEvidenceText(b))
	}
	has := func(d gateDoc, t gateTerm) bool { return len(d.positions(t)) > 0 }
	df := make([]int, len(terms))
	hasEntity := false
	for ti, t := range terms {
		hasEntity = hasEntity || t.entity
		for _, d := range docs {
			if has(d, t) {
				df[ti]++
			}
		}
	}
	var picked []int
	for ti, t := range terms {
		if t.entity == hasEntity && df[ti] > 0 && df[ti] < len(docs) {
			picked = append(picked, ti)
		}
	}
	// Rarest first; ties keep query order.
	sort.SliceStable(picked, func(a, b int) bool { return df[picked[a]] < df[picked[b]] })
	if len(picked) > multiEntityMaxAspects {
		picked = picked[:multiEntityMaxAspects]
	}

	type pair struct{ a, b gateTerm }
	var pairs []pair
	if proximity > 0 {
		for i := 0; i+1 < len(terms); i++ {
			pairs = append(pairs, pair{terms[i], terms[i+1]})
		}
	}
	pairOK := make([][]bool, len(pairs))
	discriminating := make([]bool, len(pairs))
	for pi, p := range pairs {
		pairOK[pi] = make([]bool, len(docs))
		ok := 0
		for di, d := range docs {
			if near(d.positions(p.a), d.positions(p.b), proximityWindow) {
				pairOK[pi][di] = true
				ok++
			}
		}
		discriminating[pi] = ok > 0 && ok < len(docs)
	}

	pen := make([]float64, len(head))
	any := false
	for di, d := range docs {
		if d.empty() {
			continue
		}
		if len(picked) > 0 {
			missing := 0
			for _, ti := range picked {
				if !has(d, terms[ti]) {
					missing++
				}
			}
			pen[di] += strength * float64(missing) / float64(len(picked))
		}
		if len(pairs) > 0 {
			broken := 0
			for pi := range pairs {
				if discriminating[pi] && !pairOK[pi][di] {
					broken++
				}
			}
			pen[di] += strength * proximity * float64(broken) / float64(len(pairs))
		}
		any = any || pen[di] > 0
	}
	if !any {
		return nil
	}
	return pen
}

// applyRelevanceCutoff is the opt-in calibrated relevance floor and tail drop
// gap cutoff. When the reranker is confident about the top document
// (score >= relevance_cutoff_conf) it drops reranked documents beyond the first
// relevance_cutoff_min_keep ranks that fall below relevance_floor or trail
// rank1Score by more than tail_drop_gap (unless visually protected, neutral, or
// rescued by a raw VLM margin >= rerank_multimodal_rescue_floor), and once
// anything was dropped also drops the never-reranked Stage-1 tail. A broad
// query whose documents clear the floor and gap is untouched, and the result is
// emptied only when relevance_cutoff_min_keep is 0. Scores are in
// rerank_score_space, so tail_drop_gap is on that scale: with a probability
// endpoint in "prob" space scores lie in [0, 1] and a gap of 1 or more never
// fires, while "prob" also passes through endpoints returning raw logits in
// score, where logit-scale gaps apply. The rescue floor reads raw VLM
// margins, always logits.
func applyRelevanceCutoff(bundles []*recordBundle, cfg configuration) []*recordBundle {
	return applyRelevanceCutoffWithVLM(bundles, cfg, nil, nil)
}

// applyRelevanceCutoffWithVLM is applyRelevanceCutoff with the raw VLM margins
// of the rescue floor and the pinned Records of rerank_visual_mode
// "preserve_rank": pure-visual photos held in their Stage-1 slots without a
// reranker score, which are never dropped as unscored tail.
func applyRelevanceCutoffWithVLM(bundles []*recordBundle, cfg configuration, rawVLM map[*recordBundle]float64, pinned map[*recordBundle]bool) []*recordBundle {
	hasFloor := cfg.RelevanceFloor != nil
	hasGap := cfg.TailDropGap > 0
	if (!hasFloor && !hasGap) || len(bundles) == 0 || !bundles[0].HasRerankScore || bundles[0].RerankScore < cfg.RelevanceCutoffConf {
		return bundles
	}
	// rank1Score is the reranker score of the Record ranked first by the
	// blended final score, not the highest reranker score of the list: the gap
	// is measured from what the user sees first.
	rank1Score := bundles[0].RerankScore
	minKeep := max(0, cfg.RelevanceCutoffMinKeep)
	rescueFloor := cfg.RerankMultimodalRescueFloor
	lastScored := -1
	for i, b := range bundles {
		if b.HasRerankScore {
			lastScored = i
		}
	}
	out := make([]*recordBundle, 0, len(bundles))
	dropped := false
	for i, b := range bundles {
		if i < minKeep {
			out = append(out, b)
			continue
		}
		if b.HasRerankScore {
			rescued := rescueFloor > 0 && rawVLM != nil
			if rescued {
				m, ok := rawVLM[b]
				rescued = ok && m >= rescueFloor
			}
			if !b.VisualProtected && !b.RerankNeutral && !rescued {
				belowFloor := hasFloor && b.RerankScore < *cfg.RelevanceFloor
				beyondGap := hasGap && (rank1Score-b.RerankScore) > cfg.TailDropGap
				if belowFloor || beyondGap {
					dropped = true
					continue
				}
			}
		} else if i > lastScored && dropped && !pinned[b] {
			continue
		}
		out = append(out, b)
	}
	return out
}

// shouldAbstainWithVLM extends shouldAbstain with the opt-in raw VLM rescue
// floor (rerank_multimodal_rescue_floor): when active and raw VLM margins exist,
// a VLM-scored photo passes abstention iff its raw VLM margin >= rescue_floor
// (so maxRawVLM < rescue_floor does not veto abstention even if bridged/mapped
// scores drifted above abstention_logit_floor, while raw VLM >= rescue_floor
// rescues a genuine visual match).
func shouldAbstainWithVLM(bundles []*recordBundle, cfg configuration, rawVLM map[*recordBundle]float64) bool {
	if cfg.AbstentionLogitFloor == nil || len(bundles) == 0 {
		return false
	}
	if !(cfg.RerankMultimodalRescueFloor > 0) || len(rawVLM) == 0 {
		return shouldAbstain(bundles, cfg)
	}
	floor := *cfg.AbstentionLogitFloor
	rescue := cfg.RerankMultimodalRescueFloor
	scored := 0
	for _, b := range bundles {
		if !b.HasRerankScore {
			continue
		}
		scored++
		if b.RerankNeutral {
			return false
		}
		if m, ok := rawVLM[b]; ok && b.MultimodalScored {
			if m >= rescue {
				return false
			}
			continue
		}
		if m, ok := rawVLM[b]; ok && m >= rescue {
			return false
		}
		if b.RerankScore >= floor {
			return false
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

// softAbstentionMarker is a stable suffix on every hit of a soft-abstained page.
const softAbstentionMarker = " [newsroom:low_confidence=abstained]"

type gateCandidate struct {
	bundle *recordBundle
	score  float64
}

func finalizeDeepResults(
	ctx context.Context,
	req *quivrplugin.SearchRequest,
	cfg configuration,
	bundles []*recordBundle,
	rawVLM map[*recordBundle]float64,
	pinned map[*recordBundle]bool,
	fastPage []*recordBundle,
	softPage *quivrplugin.SearchAnswer,
	gateOrder []gateCandidate,
) *quivrplugin.SearchAnswer {
	if shouldAbstainWithVLM(bundles, cfg, rawVLM) {
		if req.Logger() != nil {
			req.Logger().InfoContext(ctx, "newsroom zero-relevance abstention",
				"component", "newsroom.retrieve",
				"candidates", len(bundles),
				"abstention_logit_floor", *cfg.AbstentionLogitFloor,
				"abstention_carz_floor", cfg.AbstentionCARZFloor,
				"rerank_multimodal_rescue_floor", cfg.RerankMultimodalRescueFloor,
				"soft_abstention", softPage != nil)
		}
		if softPage != nil {
			for i := range softPage.Ranking {
				softPage.Ranking[i].Explanation += softAbstentionMarker
			}
			return softPage
		}
		return quivrplugin.Rank()
	}
	var eligible []*recordBundle
	if cfg.TailDropGap > 0 || cfg.RerankMultimodalRescueFloor > 0 || len(pinned) > 0 {
		eligible = applyRelevanceCutoffWithVLM(bundles, cfg, rawVLM, pinned)
	} else {
		eligible = applyRelevanceCutoff(bundles, cfg)
	}
	eligible = fillShortDeepResults(eligible, fastPage, req.Limit, cfg.RelevanceFillMinPrefix)
	if len(gateOrder) > 0 {
		// The cutoff and fill determine membership. Apply the limit after
		// restoring the original order and scores, including any filled hits.
		selected := make(map[*recordBundle]bool, len(eligible))
		for _, b := range eligible {
			selected[b] = true
		}
		ordered := make([]*recordBundle, 0, len(eligible))
		for _, entry := range gateOrder {
			if b := entry.bundle; selected[b] {
				b.FinalScore = entry.score
				appendExplanationTag(b, "fused_order")
				ordered = append(ordered, b)
			}
		}
		eligible = ordered
	}
	return rankTopBundles(eligible, req.Limit)
}

// fillShortDeepResults keeps the eligible deep prefix and fills from the
// returned fast page. Cutoff fill needs at least one surviving deep hit.
func fillShortDeepResults(eligible, fastPage []*recordBundle, limit, minPrefix int) []*recordBundle {
	if len(eligible) < max(1, minPrefix) || len(eligible) >= limit || len(fastPage) == 0 {
		return eligible
	}
	seen := make(map[*recordBundle]bool, len(eligible))
	for _, b := range eligible {
		seen[b] = true
	}
	// Deep scores on the fast-page records may differ from their fast order.
	// Keep the appended scores at or below the previous hit's score.
	ceiling := eligible[len(eligible)-1].FinalScore
	for _, b := range fastPage {
		if seen[b] {
			continue
		}
		ceiling = min(b.FinalScore, ceiling)
		b.FinalScore = ceiling
		appendExplanationTag(b, "cutoff_fill")
		eligible = append(eligible, b)
		if len(eligible) == limit {
			break
		}
	}
	return eligible
}

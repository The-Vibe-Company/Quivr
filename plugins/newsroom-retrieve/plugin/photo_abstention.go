package plugin

import (
	"cmp"
	"math"
	"regexp"
	"slices"
	"strings"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

const photoGateFeatures = 17

// photoAbstentionCascade scores the available Stage-1 evidence before a
// photo-scoped deep search decides whether to abstain, rerank or return fast.
type photoAbstentionCascade struct {
	Low     float64   `json:"low"`
	High    float64   `json:"high"`
	Weights []float64 `json:"weights"`
	Bias    float64   `json:"bias"`
}

func (c *photoAbstentionCascade) validate() error {
	if c == nil {
		return nil
	}
	if !(c.Low >= 0 && c.Low < c.High && c.High <= 1) || len(c.Weights) != photoGateFeatures {
		return quivrplugin.TerminalSearchError("invalid_configuration",
			"photo_abstention_cascade requires 0 <= low < high <= 1 and 17 feature weights")
	}
	return nil
}

type photoGateEvidence struct {
	denseRank, lexicalRank   int
	dense, logBM25, coverage float64
}

// confidence evaluates a linear logit over the frozen dense and lexical
// features and returns the highest probability on the first ten fast results.
func (c *photoAbstentionCascade) confidence(served []quivrplugin.ServedRequest, page []*recordBundle) float64 {
	dense := photoGateRecords(served, quivrplugin.PrimitiveNearVector)
	lexical := photoGateRecords(served, quivrplugin.PrimitiveBM25)
	evidence := make(map[string]photoGateEvidence, len(dense)+len(lexical))
	for i, hit := range dense {
		evidence[hit.RecordID] = photoGateEvidence{denseRank: i + 1, dense: hit.Score}
	}

	terms := make(map[string]bool)
	for _, leg := range served {
		if leg.Round == 1 && leg.Request.Primitive == quivrplugin.PrimitiveBM25 {
			addPhotoGateTerms(terms, leg.Request.QueryText)
		}
	}
	covered := make(map[string]bool)
	for i, hit := range lexical {
		match := make(map[string]bool)
		if len(terms) > 0 {
			addPhotoGateTerms(match, hit.Title+" "+hit.Text+" "+hit.LeadPassage)
		}
		matched := 0
		for term := range match {
			if terms[term] {
				matched++
				covered[term] = true
			}
		}
		item := evidence[hit.RecordID]
		item.lexicalRank = i + 1
		item.logBM25 = math.Log1p(hit.Score)
		item.coverage = float64(matched) / float64(max(1, len(terms)))
		evidence[hit.RecordID] = item
	}

	// Use the robust tail scale when enough distinct records were retrieved.
	mu, sigma := .53, .032
	if len(dense) >= 30 {
		tail := make([]float64, len(dense)-10)
		for i := range tail {
			tail[i] = dense[len(dense)-1-i].Score
		}
		mu = quantileSorted(tail, .5)
		sigma = max(sigma, (quantileSorted(tail, .75)-quantileSorted(tail, .25))/1.349)
	}
	query := [9]float64{
		5: float64(len(covered)) / float64(max(1, len(terms))),
		8: float64(min(len(lexical), 60)) / 60,
	}
	if len(dense) > 0 {
		head := dense[:min(10, len(dense))]
		peak := head[0].Score
		query[0], query[2], query[4] = peak, peak-head[len(head)-1].Score, (peak-mu)/sigma
		if len(head) > 1 {
			query[1] = peak - head[1].Score
		}
		var mean, variance float64
		overlap := 0
		for _, hit := range head {
			mean += hit.Score
			rank := evidence[hit.RecordID].lexicalRank
			if rank > 0 && rank <= 10 {
				overlap++
			}
		}
		mean /= float64(len(head))
		for _, hit := range head {
			delta := hit.Score - mean
			variance += delta * delta
		}
		query[3] = math.Sqrt(variance / float64(len(head)))
		if evidence[head[0].RecordID].lexicalRank == 1 {
			query[6] = 1
		}
		query[7] = float64(overlap) / float64(len(head)+min(len(lexical), 10)-overlap)
	}

	base := c.Bias
	for i, value := range query {
		base += c.Weights[i] * value
	}
	best := math.Inf(-1)
	for i, bundle := range page[:min(10, len(page))] {
		hit := evidence[bundle.RecordID]
		features := [8]float64{0: 1 / float64(i+1), 5: hit.logBM25, 6: hit.coverage}
		if hit.denseRank > 0 {
			features[1] = 1 / float64(hit.denseRank)
			features[3] = hit.dense
			features[4] = (hit.dense - mu) / sigma
		}
		if hit.lexicalRank > 0 {
			features[2] = 1 / float64(hit.lexicalRank)
			if hit.denseRank > 0 {
				features[7] = 1
			}
		}
		logit := base
		for j, value := range features {
			logit += c.Weights[len(query)+j] * value
		}
		best = max(best, logit)
	}
	return 1 / (1 + math.Exp(-best))
}

// Keep the highest score per record and preserve served order across ties.
func photoGateRecords(served []quivrplugin.ServedRequest, primitive string) []*quivrplugin.Candidate {
	positions := make(map[string]int)
	var hits []*quivrplugin.Candidate
	for _, leg := range served {
		if leg.Round != 1 || leg.Request.Primitive != primitive {
			continue
		}
		for i := range leg.Candidates {
			hit := &leg.Candidates[i]
			if position, ok := positions[hit.RecordID]; ok {
				if hit.Score > hits[position].Score {
					hits[position] = hit
				}
			} else {
				positions[hit.RecordID] = len(hits)
				hits = append(hits, hit)
			}
		}
	}
	slices.SortStableFunc(hits, func(a, b *quivrplugin.Candidate) int {
		return cmp.Compare(b.Score, a.Score)
	})
	return hits
}

var photoGateWord = regexp.MustCompile(`[0-9a-zà-ÿ]+`)

func addPhotoGateTerms(terms map[string]bool, text string) {
	for _, token := range photoGateWord.FindAllString(strings.ToLower(text), -1) {
		switch token {
		case "a", "an", "and", "are", "as", "at", "be", "but", "by", "for", "if", "in", "into", "is", "it",
			"no", "not", "of", "on", "or", "such", "that", "the", "their", "then", "there", "these", "they",
			"this", "to", "was", "will", "with":
			continue
		}
		terms[token] = true
	}
}

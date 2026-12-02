package plugin

import (
	"math"
	"strings"
	"unicode"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// routeTextBlend selects the score fusion rule only for an explicitly
// text-scoped deep search. It does not affect the candidate or score requests.
func (c *configuration) routeTextBlend(req *quivrplugin.SearchRequest) {
	if !c.RerankTextLanguageBlend || len(req.Scope.Modalities) != 1 || req.Scope.Modalities[0] != "text" {
		return
	}
	switch textLanguageCue(req.Query.Text) {
	case "en":
		c.RerankRanking, c.RerankWeight = "linear", .50
	case "fr":
		c.RerankRanking, c.RerankWeight = "zscore", .75
	}
}

func textLanguageCue(query string) string {
	var english, french bool
	for word := range strings.FieldsFuncSeq(strings.ToLower(query), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsMark(r)
	}) {
		switch word {
		case "the", "of", "and", "is", "are", "was", "were", "has", "have", "with",
			"from", "by", "for", "that", "which", "their", "its", "into", "during", "does",
			"not", "these", "this":
			english = true
		case "du", "des", "les", "aux", "dans", "avec", "sur", "pour", "une", "est",
			"sont", "chez", "cette", "ces", "dont", "concernant":
			french = true
		}
		if english && french {
			return ""
		}
	}
	switch {
	case english:
		return "en"
	case french:
		return "fr"
	}
	return ""
}

// skipConfidentText uses the primary dense scores deduplicated by record
// and the primary BM25 ranking. Secondary views cannot trigger a bypass.
func (c configuration) skipConfidentText(req *quivrplugin.SearchRequest, dense, lexical []quivrplugin.Candidate, bundles []*recordBundle) bool {
	if c.RerankTextBypassMinDenseMargin <= 0 || len(req.Scope.Modalities) != 1 ||
		req.Scope.Modalities[0] != "text" || len(dense) < 2 || len(lexical) == 0 {
		return false
	}
	gap := dense[0].Score - dense[1].Score
	if !(gap >= c.RerankTextBypassMinDenseMargin) || math.IsInf(gap, 0) ||
		!(lexical[0].Score > 0) || recordKey(dense[0]) != recordKey(lexical[0]) ||
		textLanguageCue(req.Query.Text) != "en" {
		return false
	}
	for _, b := range bundles {
		if b.effectiveModality() != "text" {
			return false
		}
	}
	return true
}

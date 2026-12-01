package plugin

import (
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
	var english, french bool
	for word := range strings.FieldsFuncSeq(strings.ToLower(req.Query.Text), func(r rune) bool {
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
			return
		}
	}
	switch {
	case english:
		c.RerankRanking, c.RerankWeight = "linear", .50
	case french:
		c.RerankRanking, c.RerankWeight = "zscore", .75
	}
}

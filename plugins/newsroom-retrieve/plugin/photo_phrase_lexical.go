package plugin

import (
	"strings"
	"unicode"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

const maxPhotoPhraseTerms = 3

type photoLexicalQuery struct {
	words   []string
	terms   map[string]bool
	minimum int
}

func (c configuration) photoLexicalQuery(req *quivrplugin.SearchRequest) photoLexicalQuery {
	if !c.PhotoPhraseLexical || req == nil || !isImageOnlyScope(req.Scope.Modalities) {
		return photoLexicalQuery{}
	}
	tokens := photoContentWords(req.Query.Text)
	words := tokens[:0]
	terms := make(map[string]bool, len(tokens))
	for _, word := range tokens {
		if !terms[word] {
			terms[word] = true
			words = append(words, word)
		}
	}
	if len(terms) < 2 {
		return photoLexicalQuery{}
	}
	return photoLexicalQuery{
		words: words, terms: terms,
		minimum: max(2, min(maxPhotoPhraseTerms, c.softAndMinimum(len(terms)))),
	}
}

func photoContentWords(text string) []string {
	words := strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r)
	})
	content := words[:0]
	for _, word := range words {
		folded := foldWord(word)
		if folded == "" || stopwords[folded] || (shortFunctionWord(folded) && word != strings.ToUpper(word)) {
			continue
		}
		content = append(content, folded)
	}
	return content
}

// Keep the OR pool so a caption with sparse lexical evidence can still be a
// visual hit. The score bands reserve the strongest lexical evidence for
// phrases, then multi-term matches. BM25 breaks ties within each band.
func (q photoLexicalQuery) score(c quivrplugin.Candidate, bm25 float64, spec fusionSpec) float64 {
	quality := q.quality(c)
	scale := 1.0
	if spec.Mode == fusionRRF {
		scale = normalizeLegScore(0, 1, legStats{}, spec)
	}
	return scale * (0.85*quality + 0.15*clamp01(bm25/scale))
}

func (q photoLexicalQuery) quality(c quivrplugin.Candidate) float64 {
	matched := make(map[string]bool, len(q.terms))
	for _, field := range []string{c.Title, c.Text, c.PassageText, c.LeadPassage} {
		for _, sentence := range strings.FieldsFunc(field, func(r rune) bool {
			return r == '.' || r == '!' || r == '?' || r == '\n' || r == '\r'
		}) {
			words := photoContentWords(sentence)
			if orderedPhotoPhrase(q.words, words, min(maxPhotoPhraseTerms, len(q.terms))) {
				return 1
			}
			for _, word := range words {
				if q.terms[word] {
					matched[word] = true
				}
			}
		}
	}
	if len(matched) >= q.minimum {
		return 0.65
	}
	return 0.15
}

// Test consecutive query words in caption order, allowing one intervening
// content word. A phrase must fit inside one sentence or title.
func orderedPhotoPhrase(query, caption []string, size int) bool {
	for start := 0; start+size <= len(query); start++ {
		for i, word := range caption {
			if word != query[start] {
				continue
			}
			matched := 1
			for _, next := range caption[i+1 : min(len(caption), i+size+1)] {
				if next == query[start+matched] {
					matched++
					if matched == size {
						return true
					}
				}
			}
		}
	}
	return false
}

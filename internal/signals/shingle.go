package signals

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// shingleSize is the word n-gram length behind the relay signal.
const shingleSize = 5

// FNV-1a, 64 bit, written inline so hashing allocates nothing. The hash is
// fixed by the algorithm, never seeded, so sets are comparable across runs.
const (
	fnvOffset64 = 14695981039346656037
	fnvPrime64  = 1099511628211
)

var ligatures = strings.NewReplacer("œ", "oe", "Œ", "oe", "æ", "ae", "Æ", "ae", "ß", "ss")

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) }

func isSeparator(r rune) bool { return !isWordRune(r) }

// foldTokens splits text into words after NFKD folding: compatibility forms
// (ﬁ, full-width letters) expand, ligatures open, combining marks (accents,
// Arabic vowel signs) and tatweel drop, and letters lowercase.
func foldTokens(text string) []string {
	return strings.FieldsFunc(foldText(text), isSeparator)
}

func foldText(text string) string {
	return strings.Map(func(r rune) rune {
		if r == 'ـ' || unicode.Is(unicode.Mn, r) {
			return -1
		}
		return unicode.ToLower(r)
	}, norm.NFKD.String(ligatures.Replace(text)))
}

// shingles returns the sorted, de-duplicated hashes of the word 5-grams of
// title and lead. A text of fewer than five words yields one shingle covering
// all of it, so two identical short texts still match.
func shingles(title, lead string) []uint64 {
	words := foldTokens(title + "\n" + lead)
	if len(words) == 0 {
		return nil
	}
	n := min(shingleSize, len(words))
	out := make([]uint64, 0, len(words)-n+1)
	for i := 0; i+n <= len(words); i++ {
		h := uint64(fnvOffset64)
		for j, w := range words[i : i+n] {
			if j > 0 {
				h = (h ^ ' ') * fnvPrime64
			}
			for k := 0; k < len(w); k++ {
				h = (h ^ uint64(w[k])) * fnvPrime64
			}
		}
		out = append(out, h)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// intersectCount counts the common elements of two sorted, de-duplicated sets.
func intersectCount(a, b []uint64) int {
	n := 0
	for i, j := 0, 0; i < len(a) && j < len(b); {
		switch {
		case a[i] < b[j]:
			i++
		case a[i] > b[j]:
			j++
		default:
			n++
			i++
			j++
		}
	}
	return n
}

// containment is the directional share |new ∩ old| / |new|: how much of the new
// record's text already exists in the old one. It is 0 for an empty new set.
func containment(newSet, oldSet []uint64) float64 {
	if len(newSet) == 0 {
		return 0
	}
	return float64(intersectCount(newSet, oldSet)) / float64(len(newSet))
}

// anchors returns the sorted, de-duplicated hashes of the capitalized tokens
// (two letters or more, so "NATO" and "Paris" count, "A" does not) and the
// numbers (any token holding a digit) of title and lead. Numbers keep their
// digits only in ASCII form, so Arabic-Indic and ASCII digits agree.
func anchors(title, lead string) []uint64 {
	var out []uint64
	collect := func(text string) {
		for _, tok := range strings.FieldsFunc(text, isSeparator) {
			first, _ := utf8.DecodeRuneInString(tok)
			switch {
			case hasDigit(tok):
				out = append(out, hashString(asciiDigits(foldText(tok))))
			case unicode.IsUpper(first) && utf8.RuneCountInString(tok) >= 2:
				out = append(out, hashString(foldText(tok)))
			}
		}
	}
	collect(title)
	collect(lead)
	slices.Sort(out)
	return slices.Compact(out)
}

func hasDigit(s string) bool {
	return strings.ContainsFunc(s, unicode.IsDigit)
}

// asciiDigits maps Arabic-Indic (U+0660..) and Extended Arabic-Indic
// (U+06F0..) digits to ASCII. Other scripts' digits are left unchanged.
func asciiDigits(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= '٠' && r <= '٩':
			return '0' + (r - '٠')
		case r >= '۰' && r <= '۹':
			return '0' + (r - '۰')
		}
		return r
	}, s)
}

func hashString(s string) uint64 {
	h := uint64(fnvOffset64)
	for i := 0; i < len(s); i++ {
		h = (h ^ uint64(s[i])) * fnvPrime64
	}
	return h
}

// jaccard is |a ∩ b| / |a ∪ b| over sorted, de-duplicated sets; 0 when both
// are empty.
func jaccard(a, b []uint64) float64 {
	inter := intersectCount(a, b)
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

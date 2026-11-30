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

// quoteMarks lists the balanced quote styles stripped before relay shingling:
// straight double quotes, French guillemets, English curly quotes and the German
// low-high pair (which may close with either curly mark). Single quotes are not
// listed: they double as apostrophes, so they cannot be paired reliably.
var quoteMarks = [...]struct {
	open    rune
	closers string
}{
	{'"', `"`},
	{'«', "»"},
	{'“', "”"},
	{'„', "“”"},
}

const quoteOpeners = "\"«“„"

// stripQuotes replaces every balanced quoted span (see quoteSpans), marks
// included, with one space.
func stripQuotes(text string) string {
	spans := quoteSpans(text)
	if len(spans) == 0 {
		return text
	}
	var out strings.Builder
	out.Grow(len(text))
	last := 0
	for _, sp := range spans {
		out.WriteString(text[last:sp.Start])
		out.WriteByte(' ')
		last = sp.End
	}
	out.WriteString(text[last:])
	return out.String()
}

// quoteSpans returns the byte spans of the balanced quoted spans of text,
// marks included, in text order. An opening mark with no closing mark after it
// is plain text, so a stray quote character never swallows the rest of the
// article. The closer is the next matching mark (spans do not nest), and one
// failed search settles all later openers of the same style, so the scan is
// linear.
func quoteSpans(text string) []Span {
	if !strings.ContainsAny(text, quoteOpeners) {
		return nil
	}
	var spans []Span
	var unclosed [len(quoteMarks)]bool
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		for k := range quoteMarks {
			if r != quoteMarks[k].open || unclosed[k] {
				continue
			}
			rest := text[i+size:]
			j := strings.IndexAny(rest, quoteMarks[k].closers)
			if j < 0 {
				unclosed[k] = true
				break
			}
			_, closeSize := utf8.DecodeRuneInString(rest[j:])
			spans = append(spans, Span{i, i + size + j + closeSize})
			size += j + closeSize
			break
		}
		i += size
	}
	return spans
}

// relayShingles is the shingle set behind the relay signal. With strip set it
// leaves out quoted spans (c5q), so two outlets that quote the same statement
// in their own words do not read as a relay. A text made only of quotes keeps
// its quotes: with nothing else to compare, dropping them would hide a copy.
func relayShingles(title, lead string, strip bool) []uint64 {
	if strip {
		if set := shingles(stripQuotes(title), stripQuotes(lead)); set != nil {
			return set
		}
	}
	return shingles(title, lead)
}

// sentenceCoverage is the directional share of in's sentences whose best cosine
// against any sentence of old reaches tau (cov at tau). A sentence with an
// empty, zero or mismatched vector is never covered but still counts in the
// denominator. It is 0 when either side has no sentences. The result depends
// only on the two sets, not on the order of their sentences.
func sentenceCoverage(in, old [][]float32, tau float64) float64 {
	if len(in) == 0 || len(old) == 0 {
		return 0
	}
	oldNorms := make([]float64, len(old))
	for j, v := range old {
		oldNorms[j] = vecNorm(v)
	}
	covered := 0
	for _, s := range in {
		sNorm := vecNorm(s)
		if sNorm == 0 {
			continue
		}
		for j, o := range old {
			if oldNorms[j] != 0 && len(o) == len(s) && cosineNorms(s, sNorm, o, oldNorms[j]) >= tau {
				covered++
				break
			}
		}
	}
	return float64(covered) / float64(len(in))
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

// anchorSet holds the anchors of one record. base has the capitalized tokens
// (two letters or more, so "NATO" and "Paris" count, "A" does not) and the
// numbers (any token holding a digit); numbers keep their digits only in ASCII
// form, so Arabic-Indic and ASCII digits agree. arabic has the Arabic content
// words in their arabicKey form. Both are sorted and de-duplicated.
type anchorSet struct {
	base, arabic []uint64
}

// anchors collects the anchorSet of title and lead.
func anchors(title, lead string) anchorSet {
	var out anchorSet
	collect := func(text string) {
		for _, tok := range strings.FieldsFunc(text, isSeparator) {
			first, _ := utf8.DecodeRuneInString(tok)
			switch {
			case hasDigit(tok):
				out.base = append(out.base, hashString(asciiDigits(foldText(tok))))
			case unicode.IsUpper(first) && utf8.RuneCountInString(tok) >= 2:
				out.base = append(out.base, hashString(foldText(tok)))
			case isArabicRune(first):
				if key := arabicKey(tok); key != "" {
					out.arabic = append(out.arabic, hashString(key))
				}
			}
		}
	}
	collect(title)
	collect(lead)
	slices.Sort(out.base)
	slices.Sort(out.arabic)
	out.base, out.arabic = slices.Compact(out.base), slices.Compact(out.arabic)
	return out
}

// anchorOverlap is the Jaccard index of two anchor sets, and false when they
// cannot be compared. Arabic words take part only when both sides have some:
// an Arabic record against a Latin-script one is compared on numbers and
// capitalized tokens alone, exactly as if Arabic had no anchors, so its
// untranslated words never dilute the overlap.
func anchorOverlap(a, b anchorSet) (float64, bool) {
	if len(a.arabic) > 0 && len(b.arabic) > 0 {
		inter := intersectCount(a.base, b.base) + intersectCount(a.arabic, b.arabic)
		union := len(a.base) + len(b.base) + len(a.arabic) + len(b.arabic) - inter
		return float64(inter) / float64(union), true
	}
	if len(a.base) == 0 || len(b.base) == 0 {
		return 0, false
	}
	return jaccard(a.base, b.base), true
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

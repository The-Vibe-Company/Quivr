package signals

import (
	"cmp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// AttributionKind says what a SourceAttribution found in the text.
type AttributionKind string

// Attribution kinds.
const (
	// AttributionDirectQuote: a balanced quoted span ("...", «...», “...”,
	// „...“) of two words or more. It carries a speaker and cue when an attribution sits right
	// before or after the quote, else only its QuoteSpan.
	AttributionDirectQuote AttributionKind = "direct_quote"
	// AttributionReported: a speaker named by a reporting cue ("according to
	// X", "X said", "selon X", "laut X", "قال X") with no adjacent quote.
	AttributionReported AttributionKind = "reported"
)

// SourceAttribution is one observable sourcing mark of a record: who the text
// says is speaking, through which cue, and where. It states what the text
// attributes, never whether the source or the statement holds.
//
// Spans are byte offsets into Title + "\n" + LeadText, as for Discrepancy.
// MentionSpan covers SpeakerRaw; QuoteSpan covers the quoted words without
// their marks. Speaker is SpeakerRaw case-folded, with accents, Arabic
// diacritics, letter variants and proclitics normalized (see normalizeArabic),
// so one source compares equal across outlets.
type SourceAttribution struct {
	Kind        AttributionKind `json:"kind"`
	Speaker     string          `json:"speaker,omitempty"`
	SpeakerRaw  string          `json:"speaker_raw,omitempty"`
	Cue         string          `json:"cue,omitempty"`
	CueLanguage string          `json:"cue_language,omitempty"`
	MentionSpan *Span           `json:"mention_span,omitempty"`
	QuoteSpan   *Span           `json:"quote_span,omitempty"`
}

// ExtractAttributions returns the direct quotes and reported attributions of
// a record's title and lead, ordered by position. Cues are matched in English,
// French, Spanish, German and Arabic; speakers are capitalized name runs or a
// short list of generic source nouns (police, ministry, ...) in Latin script,
// and the words after the cue in Arabic. A pronoun is not a speaker. The
// result depends only on the text.
func ExtractAttributions(title, lead string) []SourceAttribution {
	out := extractAttributions(title, 0)
	return append(out, extractAttributions(lead, len(title)+1)...)
}

// quotedCount is the number of direct quotes in attributions.
func quotedCount(attrs []SourceAttribution) int {
	n := 0
	for i := range attrs {
		if attrs[i].Kind == AttributionDirectQuote {
			n++
		}
	}
	return n
}

// maxSpeakerTokens bounds a speaker run, so a capitalized headline does not
// become one speaker.
const maxSpeakerTokens = 6

// cueDir says where a cue's speaker sits.
type cueDir uint8

const (
	// speakerAfter: "according to X", "selon X", "قال X".
	speakerAfter cueDir = 1 << iota
	// speakerBefore: "X said", "X a déclaré", "der Polizei zufolge".
	speakerBefore
	// speakerAfterPause: "..., said X", "», a déclaré X": the speaker follows
	// the cue only after a comma, dash or closing quote, never mid-sentence
	// ("said Monday").
	speakerAfterPause
)

type cue struct {
	words []string // folded tokens
	lang  string
	dir   cueDir
}

// cues lists the reporting cues, matched on folded tokens (accents dropped,
// lowercase, Arabic letters normalized). A longer cue wins over a shorter one
// at the same token.
var cues = func() []cue {
	var out []cue
	add := func(lang string, dir cueDir, phrases ...string) {
		for _, p := range phrases {
			out = append(out, cue{strings.Fields(cueFold(p)), lang, dir})
		}
	}
	verb := speakerBefore | speakerAfterPause
	add("en", speakerAfter, "according to")
	add("en", verb, "said", "says", "stated", "states", "confirmed", "confirms", "denied", "denies", "told", "tells",
		"announced", "announces", "added", "declared", "declares", "warned", "warns", "explained", "noted", "insisted")
	add("fr", speakerAfter, "selon", "d'après")
	for _, aux := range []string{"a", "ont"} {
		for _, p := range []string{"déclaré", "dit", "affirmé", "confirmé", "démenti", "annoncé", "indiqué", "précisé", "ajouté", "expliqué", "assuré"} {
			add("fr", verb, aux+" "+p)
		}
	}
	add("fr", verb, "déclare", "affirme", "confirme", "dément", "annonce", "indique", "précise", "explique")
	add("es", speakerAfter, "según", "de acuerdo con")
	add("es", verb, "dijo", "dijeron", "declaró", "afirmó", "afirmaron", "confirmó", "negó", "anunció", "aseguró",
		"explicó", "señaló", "indicó", "dice", "afirma")
	add("de", speakerAfter, "laut")
	add("de", speakerBefore, "zufolge")
	add("de", verb, "sagte", "sagten", "sagt", "erklärte", "erklärten", "bestätigte", "dementierte", "betonte", "warnte")
	add("ar", speakerAfter, "حسب", "بحسب", "وفقا", "وفقا ل", "نقلا عن", "قال", "قالت", "أعلن", "أعلنت", "أكد", "أكدت",
		"نفى", "نفت", "صرح", "صرحت", "أضاف", "أضافت", "أوضح", "أوضحت", "ذكر", "ذكرت", "أفاد", "أفادت")
	slices.SortStableFunc(out, func(a, b cue) int { return cmp.Compare(len(b.words), len(a.words)) })
	return out
}()

// cueFold folds a cue or token for matching: foldText, then the Arabic letter
// variants. Latin text is only case- and accent-folded.
func cueFold(s string) string {
	return arabicLetters.Replace(foldText(strings.ReplaceAll(s, "'", " ")))
}

// Latin speaker vocabulary, folded.
var (
	// determiners open a speaker run but are left out of it.
	speakerDeterminers = wordSet("the", "a", "an", "le", "la", "les", "l", "un", "une", "el", "los", "las", "una",
		"der", "die", "das", "den", "dem", "des", "ein", "eine", "einem", "einer", "einen")
	// connectors join two name parts ("Ministry of Health", "ministère de
	// l'Intérieur", "Ursula von der Leyen") but never end a run.
	speakerConnectors = wordSet("of", "de", "du", "des", "d", "l", "la", "del", "von", "van", "der", "al", "bin", "ibn", "y")
	// genericSources are the uncapitalized source nouns a speaker may be.
	genericSources = wordSet("police", "officials", "official", "authorities", "witnesses", "spokesperson", "spokesman",
		"spokeswoman", "ministry", "minister", "government", "army", "military", "sources", "mayor", "governor",
		"president", "prosecutors", "residents",
		"autorites", "temoins", "porte", "parole", "ministere", "ministre", "gouvernement", "armee", "maire", "ministra",
		"gouverneur", "prefecture", "parquet", "habitants",
		"policia", "autoridades", "testigos", "portavoz", "ministerio", "ministro", "gobierno", "ejercito", "fuentes",
		"alcalde", "gobernador", "presidente", "fiscalia", "vecinos")
	// notSpeakers are capitalized words that open sentences without naming a
	// source: pronouns, days and time words.
	notSpeakers = wordSet("he", "she", "they", "we", "it", "i", "you", "il", "elle", "ils", "elles", "on", "nous", "je",
		"el", "ella", "ellos", "ellas", "er", "sie", "wir", "es", "ich", "this", "that",
		"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday", "yesterday", "today",
		"lundi", "mardi", "mercredi", "jeudi", "vendredi", "samedi", "dimanche", "hier", "aujourd",
		"lunes", "martes", "miercoles", "jueves", "viernes", "sabado", "domingo", "ayer", "hoy",
		"montag", "dienstag", "mittwoch", "donnerstag", "freitag", "samstag", "sonntag", "gestern", "heute",
		"am", "im", "in", "on", "at", "but", "and", "mais", "et", "pero", "aber", "und", "also", "dann", "then")
	// arabicSpeakerStops end an Arabic speaker run, in arabicStem form.
	arabicSpeakerStops = func() map[string]struct{} {
		out := map[string]struct{}{}
		for _, w := range []string{"أن", "إن", "أنه", "أنها", "إنه", "إنها", "في", "على", "من", "إلى", "عن", "يوم",
			"أمس", "اليوم", "خلال", "بعد", "قبل", "لـ", "ل", "إنّ", "بأن", "لقد", "قد", "مساء", "صباح"} {
			out[arabicStem(normalizeArabic(w))] = struct{}{}
		}
		return out
	}()
)

func wordSet(words ...string) map[string]struct{} {
	out := make(map[string]struct{}, len(words))
	for _, w := range words {
		out[w] = struct{}{}
	}
	return out
}

func has(set map[string]struct{}, w string) bool { _, ok := set[w]; return ok }

// atok is one word of the text with its byte span.
type atok struct {
	start, end int
	fold       string // cueFold form
	upper      bool   // first rune is an uppercase letter
	arabic     bool   // first rune is an Arabic letter
	quoted     bool   // inside a direct quote
}

// attrTokens splits text into words: runs of letters, digits and marks.
// Apostrophes split, so "l'Intérieur" is "l" and "Intérieur" (joined back by
// adjacent).
func attrTokens(text string, quotes []Span) []atok {
	var toks []atok
	q := 0
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if !isWordRune(r) {
			i += size
			continue
		}
		j := i + size
		for j < len(text) {
			r2, s2 := utf8.DecodeRuneInString(text[j:])
			if !isWordRune(r2) {
				break
			}
			j += s2
		}
		for q < len(quotes) && quotes[q].End <= i {
			q++
		}
		toks = append(toks, atok{
			start: i, end: j, fold: cueFold(text[i:j]),
			upper: unicode.IsUpper(r), arabic: isArabicRune(r),
			quoted: q < len(quotes) && quotes[q].Start <= i,
		})
		i = j
	}
	return toks
}

// adjacent reports that only spaces, or one elision apostrophe, separate two
// tokens, so they can belong to one name or cue.
func adjacent(text string, a, b atok) bool {
	gap := text[a.end:b.start]
	if gap == "'" || gap == "’" {
		return true
	}
	return gap != "" && strings.TrimSpace(gap) == ""
}

// pauseBefore reports that the text right before byte i, spaces skipped, ends
// with a comma, a dash or a closing quote.
func pauseBefore(text string, i int) bool {
	s := strings.TrimRightFunc(text[:i], unicode.IsSpace)
	r, _ := utf8.DecodeLastRuneInString(s)
	return strings.ContainsRune(",—–-\"»”“", r)
}

// speakerToken reports whether a Latin token may sit in a speaker run.
func speakerToken(t atok) bool {
	if t.arabic || t.quoted || hasDigit(t.fold) {
		return false
	}
	if t.upper {
		return utf8.RuneCountInString(t.fold) >= 2 && !has(notSpeakers, t.fold) && !has(speakerDeterminers, t.fold)
	}
	return has(genericSources, t.fold)
}

// latinRun returns the speaker token range [i, j) grown from toks[from] in
// direction step (+1 forward, -1 backward), or ok false. Going forward one
// leading determiner is skipped ("according to the ministry"); connectors are
// kept only between two name parts.
func latinRun(text string, toks []atok, from, step int) (i, j int, ok bool) {
	k := from
	role := -1
	if step > 0 && has(speakerDeterminers, toks[k].fold) && k+1 < len(toks) && adjacent(text, toks[k], toks[k+1]) {
		k++
		// "la alcaldesa Ana Ruiz": a lowercase role word after the determiner
		// opens the run, but only if a name follows it.
		if t := toks[k]; !t.upper && !t.arabic && !t.quoted && !speakerToken(t) && !has(speakerConnectors, t.fold) &&
			k+1 < len(toks) && toks[k+1].upper && speakerToken(toks[k+1]) && adjacent(text, t, toks[k+1]) {
			role = k
			k++
		}
	}
	first, last := role, role
	for n := 0; k >= 0 && k < len(toks) && n < maxSpeakerTokens; k, n = k+step, n+1 {
		if n > 0 && !adjacent(text, toks[min(k, k-step)], toks[max(k, k-step)]) {
			break
		}
		if t := toks[k]; speakerToken(t) {
			if first < 0 {
				first = k
			}
			last = k
		} else if first < 0 || t.upper || !has(speakerConnectors, t.fold) {
			break
		}
	}
	if first < 0 {
		return 0, 0, false
	}
	return min(first, last), max(first, last) + 1, true
}

// arabicRun returns the Arabic speaker token range after toks[from].
func arabicRun(text string, toks []atok, from int) (i, j int, ok bool) {
	end := from
	for k := from; k < len(toks) && k-from < 4; k++ {
		t := toks[k]
		if !t.arabic || t.quoted || (k > from && !adjacent(text, toks[k-1], t)) {
			break
		}
		stem := arabicStem(t.fold)
		if has(arabicSpeakerStops, stem) || has(arabicStopwords, stem) || utf8.RuneCountInString(stem) < 2 {
			break
		}
		end = k + 1
	}
	return from, end, end > from
}

// matchCue returns the cue starting at toks[k] and its token count. An
// Arabic cue may carry a و or ف conjunction ("وقال", "فأعلن").
func matchCue(text string, toks []atok, k int) (*cue, int) {
	for c := range cues {
		cu := &cues[c]
		if k+len(cu.words) > len(toks) {
			continue
		}
		ok := true
		for w, word := range cu.words {
			t := toks[k+w]
			if t.quoted || (w > 0 && !adjacent(text, toks[k+w-1], t)) {
				ok = false
				break
			}
			got := t.fold
			if w == 0 && cu.lang == "ar" && got != word && (strings.HasPrefix(got, "و") || strings.HasPrefix(got, "ف")) {
				got = got[len("و"):]
			}
			if got != word {
				ok = false
				break
			}
		}
		if ok {
			return cu, len(cu.words)
		}
	}
	return nil, 0
}

// speakerKey normalizes a speaker run: folded words, Arabic ones stemmed.
func speakerKey(toks []atok) string {
	parts := make([]string, 0, len(toks))
	for _, t := range toks {
		if t.arabic {
			parts = append(parts, arabicStem(t.fold))
		} else {
			parts = append(parts, t.fold)
		}
	}
	return strings.Join(parts, " ")
}

// extractAttributions extracts the attributions of one text whose spans start
// at base in the report text.
func extractAttributions(text string, base int) []SourceAttribution {
	quotes := quoteSpans(text)
	toks := attrTokens(text, quotes)

	type found struct {
		a        SourceAttribution
		lo, hi   int // bytes covered by cue and speaker, in text
		consumed bool
	}
	var attrs []found
	seen := map[Span]bool{}
	for k := 0; k < len(toks); {
		cu, n := matchCue(text, toks, k)
		if cu == nil {
			k++
			continue
		}
		cueLo, cueHi := toks[k].start, toks[k+n-1].end
		i, j, ok := 0, 0, false
		if cu.lang == "ar" {
			i, j, ok = arabicRun(text, toks, k+n)
		} else {
			if cu.dir&speakerBefore != 0 && k > 0 && adjacent(text, toks[k-1], toks[k]) {
				i, j, ok = latinRun(text, toks, k-1, -1)
			}
			if !ok && cu.dir&speakerAfter != 0 && k+n < len(toks) && adjacent(text, toks[k+n-1], toks[k+n]) {
				i, j, ok = latinRun(text, toks, k+n, 1)
			}
			if !ok && cu.dir&speakerAfterPause != 0 && pauseBefore(text, cueLo) &&
				k+n < len(toks) && adjacent(text, toks[k+n-1], toks[k+n]) {
				i, j, ok = latinRun(text, toks, k+n, 1)
			}
		}
		if ok {
			mention := Span{toks[i].start, toks[j-1].end}
			if !seen[mention] {
				seen[mention] = true
				attrs = append(attrs, found{
					a: SourceAttribution{
						Kind: AttributionReported, Speaker: speakerKey(toks[i:j]), SpeakerRaw: text[mention.Start:mention.End],
						Cue: text[cueLo:cueHi], CueLanguage: cu.lang, MentionSpan: &Span{base + mention.Start, base + mention.End},
					},
					lo: min(cueLo, mention.Start), hi: max(cueHi, mention.End),
				})
			}
		}
		k += n
	}

	out := make([]SourceAttribution, 0, len(attrs)+len(quotes))
	for _, q := range quotes {
		inner, ok := quoteInner(text, q)
		if !ok {
			continue
		}
		quote := SourceAttribution{Kind: AttributionDirectQuote, QuoteSpan: &Span{base + inner.Start, base + inner.End}}
		// The nearest unused attribution right after the quote, else right
		// before it, speaks the quote.
		best, bestGap := -1, 0
		for x := range attrs {
			f := &attrs[x]
			if f.consumed {
				continue
			}
			var gap string
			switch {
			case f.lo >= q.End:
				gap = text[q.End:f.lo]
			case f.hi <= q.Start:
				gap = text[f.hi:q.Start]
			default:
				continue
			}
			if !speaksQuote(gap, f.hi <= q.Start) {
				continue
			}
			if best < 0 || len(gap) < bestGap {
				best, bestGap = x, len(gap)
			}
		}
		if best >= 0 {
			f := &attrs[best]
			f.consumed = true
			quote.Speaker, quote.SpeakerRaw, quote.Cue, quote.CueLanguage, quote.MentionSpan =
				f.a.Speaker, f.a.SpeakerRaw, f.a.Cue, f.a.CueLanguage, f.a.MentionSpan
		}
		out = append(out, quote)
	}
	for _, f := range attrs {
		if !f.consumed {
			out = append(out, f.a)
		}
	}
	slices.SortFunc(out, compareAttributions)
	return out
}

// maxQuoteGap bounds the bytes between a quote and the attribution that
// introduces it with a colon ("Reed said in a statement: ...").
const maxQuoteGap = 64

// speaksQuote reports whether gap, the text between an attribution and a
// quote, ties them: only punctuation and spaces, or, for an attribution
// before the quote, a few words of one sentence ending with a colon.
func speaksQuote(gap string, before bool) bool {
	const pause = " \t,:;—–-"
	if strings.Trim(gap, pause) == "" && len(gap) <= 8 {
		return true
	}
	return before && len(gap) <= maxQuoteGap && strings.HasSuffix(strings.TrimRight(gap, " \t"), ":") &&
		!strings.ContainsAny(gap, ".!?؟\n")
}

// quoteInner is the span of a quote without its marks, or false when it holds
// fewer than minQuoteWords words.
func quoteInner(text string, q Span) (Span, bool) {
	_, open := utf8.DecodeRuneInString(text[q.Start:])
	_, closing := utf8.DecodeLastRuneInString(text[:q.End])
	inner := Span{q.Start + open, q.End - closing}
	return inner, len(strings.FieldsFunc(text[inner.Start:inner.End], isSeparator)) >= minQuoteWords
}

// minQuoteWords leaves single-word scare quotes ("so-called "reform"") out of
// the direct quotes.
const minQuoteWords = 2

// attrStart is the first byte an attribution covers.
func attrStart(a *SourceAttribution) int {
	switch {
	case a.MentionSpan != nil && a.QuoteSpan != nil:
		return min(a.MentionSpan.Start, a.QuoteSpan.Start)
	case a.QuoteSpan != nil:
		return a.QuoteSpan.Start
	default:
		return a.MentionSpan.Start
	}
}

// compareAttributions orders by position, then by every other field, so the
// order is total.
func compareAttributions(a, b SourceAttribution) int {
	return cmp.Or(
		cmp.Compare(attrStart(&a), attrStart(&b)),
		compareSpan(a.QuoteSpan, b.QuoteSpan),
		compareSpan(a.MentionSpan, b.MentionSpan),
		strings.Compare(string(a.Kind), string(b.Kind)),
		strings.Compare(a.Speaker, b.Speaker),
		strings.Compare(a.Cue, b.Cue),
	)
}

// compareSpan orders nil first, then by (Start, End).
func compareSpan(a, b *Span) int {
	switch {
	case a == nil || b == nil:
		return cmp.Compare(btoi(a != nil), btoi(b != nil))
	}
	return cmp.Or(cmp.Compare(a.Start, b.Start), cmp.Compare(a.End, b.End))
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

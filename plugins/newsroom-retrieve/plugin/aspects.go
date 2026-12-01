package plugin

import (
	"encoding/json"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Aspect decomposition of "<entity> <descriptor>" photo queries for the VLM
// reranker ("<person> portrait", "<person> <place>").
//
// The multimodal request carries the query's aspects, each tagged "entity" or
// "descriptor", so the endpoint can run a second, identity-strict pass on its
// top candidates with the entity alone (POST /v1/rerank-multimodal `aspects`,
// gated server-side by MM_ASPECT_VERIFY). A photo that matches only the
// descriptor then sinks. The derivation is language-neutral: it uses the
// shared stopword list and folding, the query's own casing, and the casing and
// document frequency of the query words in the Stage-1 evidence of the VLM
// candidates. There are no name lists or per-language lexicons.
//
// The selection logic overlaps with the entity gates of visual_rerank.go
// (entityAspects and the rarest-aspect pick of multiEntityGatePenalties). They
// work on stems for a penalty, while this works on surface spans for a
// request field. Merging the two is left to a later cleanup.
const (
	aspectRoleEntity     = "entity"
	aspectRoleDescriptor = "descriptor"
	// maxMultimodalEntityAspects bounds the entity spans per query.
	maxMultimodalEntityAspects = 2
	// maxMultimodalAspects and maxMultimodalAspectsBytes bound the encoded
	// field. Descriptors are dropped from the end to fit.
	maxMultimodalAspects      = 8
	maxMultimodalAspectsBytes = 512
	// maxMultimodalAspectTextBytes mirrors the endpoint's bound on one aspect.
	// It rejects the whole request when the bound is exceeded, so a longer
	// descriptor is cut and a longer entity drops the field.
	maxMultimodalAspectTextBytes = 256
	// maxNameParticles bounds a run of particles inside or before a name
	// ("de", "von der", "Le"; see nameParticle).
	maxNameParticles = 2
)

// multimodalAspect is one element of the request's `aspects` field.
type multimodalAspect struct {
	Text string `json:"text"`
	Role string `json:"role"`
}

// aspectWord is one query word with what aspect derivation needs.
type aspectWord struct {
	text    string   // surface form, French elision stripped
	stems   []string // content stems (empty for stopwords and 1-rune words)
	forms   []string // stems of every sub-token, stopwords included (phrase matching)
	capital bool     // first letter (after any elision) is upper case
}

func (w aspectWord) content() bool { return len(w.stems) > 0 }

// aspectSegment is a contiguous run of query words with one role.
type aspectSegment struct {
	words  []aspectWord
	entity bool
	df     int // candidates whose evidence holds every content stem
}

func (s aspectSegment) text() string {
	parts := make([]string, len(s.words))
	for i, w := range s.words {
		parts[i] = w.text
	}
	return strings.Join(parts, " ")
}

func (s aspectSegment) hasContent() bool {
	for _, w := range s.words {
		if w.content() {
			return true
		}
	}
	return false
}

// aspectEvidence indexes the Stage-1 evidence (the text the reranker sees) of
// the VLM candidates.
type aspectEvidence struct {
	sets []map[string]bool // content stems per candidate
	seqs [][]string        // stem of every word per candidate, in order
	// Non-sentence-initial occurrences per stem, written capitalized or in
	// lower case. A name is written capitalized mid-sentence in any language
	// that capitalizes names; a common noun is not.
	capital, lower map[string]int
}

func newAspectEvidence(photos []*recordBundle) aspectEvidence {
	ev := aspectEvidence{capital: map[string]int{}, lower: map[string]int{}}
	for _, b := range photos {
		text := bundleEvidenceText(b)
		ev.sets = append(ev.sets, tokenSetOf(text))
		ev.seqs = append(ev.seqs, ev.scan(text))
	}
	return ev
}

// scan returns the stem of every word of text and counts the casing of the
// content words that do not start a sentence, a line or a bracketed label.
func (ev *aspectEvidence) scan(text string) []string {
	return ev.scanUsing(text, frenchLightStem)
}

func (ev *aspectEvidence) scanUsing(text string, normalize func(string) string) []string {
	var seq []string
	sentenceStart := true
	start := -1
	flush := func(end int) {
		if start < 0 {
			return
		}
		word := text[start:end]
		start = -1
		folded := foldWord(word)
		if folded == "" {
			return
		}
		stem := normalize(folded)
		seq = append(seq, stem)
		initial := sentenceStart
		sentenceStart = false
		if initial || stopwords[folded] || (utf8.RuneCountInString(folded) < 2 && !isAllDigits(folded)) {
			return
		}
		r, _ := utf8.DecodeRuneInString(word)
		switch {
		case unicode.IsUpper(r):
			ev.capital[stem]++
		case unicode.IsLower(r):
			ev.lower[stem]++
		}
	}
	for i, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if start < 0 {
				start = i
			}
			continue
		}
		flush(i)
		switch r {
		case '.', '!', '?', ':', ';', ']', '\n', '¡', '¿', '。':
			sentenceStart = true
		}
	}
	flush(len(text))
	return seq
}

// nameLike reports whether every content stem is mostly written capitalized
// mid-sentence in the evidence.
func (ev aspectEvidence) nameLike(stems []string) bool {
	for _, s := range stems {
		if ev.capital[s] <= ev.lower[s] {
			return false
		}
	}
	return len(stems) > 0
}

// mostlyLower reports whether some content stem is written in lower case
// mid-sentence more often than capitalized in the evidence.
func (ev aspectEvidence) mostlyLower(stems []string) bool {
	for _, s := range stems {
		if ev.lower[s] > ev.capital[s] {
			return true
		}
	}
	return false
}

// df counts the candidates whose evidence holds every stem.
func (ev aspectEvidence) df(stems []string) int {
	n := 0
	for _, set := range ev.sets {
		all := true
		for _, s := range stems {
			if !set[s] {
				all = false
				break
			}
		}
		if all {
			n++
		}
	}
	return n
}

// holds reports whether candidate d's evidence holds every stem.
func (ev aspectEvidence) holds(d int, stems []string) bool {
	for _, s := range stems {
		if !ev.sets[d][s] {
			return false
		}
	}
	return true
}

// phraseAt reports whether candidate d's evidence holds forms as consecutive
// words.
func (ev aspectEvidence) phraseAt(d int, forms []string) bool {
	seq := ev.seqs[d]
next:
	for i := 0; len(forms) > 0 && i+len(forms) <= len(seq); i++ {
		for j, f := range forms {
			if seq[i+j] != f {
				continue next
			}
		}
		return true
	}
	return false
}

// phraseDF counts the candidates whose evidence holds forms as consecutive
// words.
func (ev aspectEvidence) phraseDF(forms []string) int {
	n := 0
	for d := range ev.seqs {
		if ev.phraseAt(d, forms) {
			n++
		}
	}
	return n
}

// splitAspectWords splits a query into words on spaces and punctuation, but
// keeps apostrophes and hyphens inside words, as entityAspects does.
func splitAspectWords(query string) []aspectWord {
	raw := strings.FieldsFunc(query, func(r rune) bool {
		return unicode.IsSpace(r) || (unicode.IsPunct(r) && r != '\'' && r != '’' && r != '-')
	})
	out := make([]aspectWord, 0, len(raw))
	for _, word := range raw {
		word = strings.Trim(word, "'’-")
		if word == "" {
			continue
		}
		text := stripElision(word)
		r, _ := utf8.DecodeRuneInString(text)
		w := aspectWord{text: text, capital: unicode.IsUpper(r)}
		if !shortFunctionWord(text) {
			w.stems = queryAspects(word)
		}
		for _, tok := range strings.FieldsFunc(word, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
			if folded := foldWord(tok); folded != "" {
				w.forms = append(w.forms, frenchLightStem(folded))
			}
		}
		out = append(out, w)
	}
	return out
}

// shortFunctionWord reports a lower-case word of at most two letters ("of",
// "in", "à", "en", "zu"). Across languages these are function words; the
// shared stopword list does not hold all of them, and an aspect needs content.
func shortFunctionWord(word string) bool {
	n := 0
	for _, r := range word {
		if !unicode.IsLower(r) {
			return false
		}
		n++
	}
	return n <= 2
}

// stripElision drops a French-style elided article or pronoun (l', d', qu')
// in front of a word: a lower-case prefix of at most two letters before the
// apostrophe. Capitalized prefixes (O'Neill) are part of the word.
func stripElision(word string) string {
	i := strings.IndexAny(word, "'’")
	if i <= 0 || i > 2 {
		return word
	}
	for _, r := range word[:i] {
		if !unicode.IsLower(r) {
			return word
		}
	}
	_, size := utf8.DecodeRuneInString(word[i:])
	if rest := word[i+size:]; rest != "" {
		return rest
	}
	return word
}

// multimodalAspects derives the entity and descriptor aspects of query for
// the VLM request, using the evidence of photos (the VLM candidates). It
// returns nil unless the query has at least one entity and one descriptor.
//
// Entities are name-like spans (see nameSpan). Names are:
//   - When the query mixes cases, its capitalized words. A capitalized first
//     word may be sentence case. It is a name when it joins the next name, is
//     the only capital, or the evidence writes it capitalized mid-sentence.
//     It is never a name when the evidence mostly writes it in lower case.
//   - When the query is all lower case (or all capitalized), the words the
//     evidence mostly writes capitalized mid-sentence.
//
// At most two spans are entities, the rarest over the candidates. When nothing
// else is left, only the rarest span is an entity and the others become
// descriptors. Every other word is a descriptor.
func multimodalAspects(query string, photos []*recordBundle) []multimodalAspect {
	words := splitAspectWords(query)
	content, capitals := 0, 0
	for _, w := range words {
		if w.content() {
			content++
			if w.capital {
				capitals++
			}
		}
	}
	if content < 2 {
		return nil
	}
	ev := newAspectEvidence(photos)
	name := make([]bool, len(words))
	if capitals > 0 && capitals < content {
		for i, w := range words {
			name[i] = w.content() && w.capital
		}
		// The next word continues a name: a name, or a capitalized stopword
		// starting one ("Macron Le Pen").
		joinsNext := len(words) > 1 && (name[1] || (words[1].capital && !words[1].content()))
		if name[0] && (ev.mostlyLower(words[0].stems) ||
			(capitals > 1 && !joinsNext && !ev.nameLike(words[0].stems))) {
			name[0] = false
		}
	} else {
		for i, w := range words {
			name[i] = w.content() && ev.nameLike(w.stems)
		}
	}

	var segs []aspectSegment
	descStart := -1
	flush := func(end int) {
		if descStart >= 0 {
			segs = append(segs, aspectSegment{words: words[descStart:end]})
			descStart = -1
		}
	}
	for i := 0; i < len(words); {
		if end := nameSpan(words, name, i, ev); end > i {
			flush(i)
			var stems []string
			for k := i; k < end; k++ {
				if name[k] { // particles do not count towards rarity
					stems = append(stems, words[k].stems...)
				}
			}
			segs = append(segs, aspectSegment{words: words[i:end], entity: true, df: ev.df(stems)})
			i = end
			continue
		}
		if descStart < 0 {
			descStart = i
		}
		i++
	}
	flush(len(words))

	var entities []int
	descriptors := 0
	for k, s := range segs {
		if s.entity {
			entities = append(entities, k)
		} else if s.hasContent() {
			descriptors++
		}
	}
	keep := min(maxMultimodalEntityAspects, len(entities))
	if descriptors == 0 {
		keep = min(1, len(entities)-1)
	}
	if keep <= 0 {
		return nil
	}
	// Rarest first; ties keep query order.
	sort.SliceStable(entities, func(a, b int) bool { return segs[entities[a]].df < segs[entities[b]].df })
	for _, k := range entities[keep:] {
		segs[k].entity = false
	}

	var out []multimodalAspect
	for k := 0; k < len(segs); {
		if segs[k].entity {
			out = append(out, multimodalAspect{Text: segs[k].text(), Role: aspectRoleEntity})
			k++
			continue
		}
		var merged []aspectWord
		for ; k < len(segs) && !segs[k].entity; k++ {
			merged = append(merged, segs[k].words...)
		}
		// Trim stopwords off the edges; keep those inside the descriptor.
		for len(merged) > 0 && !merged[0].content() {
			merged = merged[1:]
		}
		for len(merged) > 0 && !merged[len(merged)-1].content() {
			merged = merged[:len(merged)-1]
		}
		if len(merged) > 0 {
			out = append(out, multimodalAspect{Text: aspectSegment{words: merged}.text(), Role: aspectRoleDescriptor})
		}
	}
	return boundMultimodalAspects(out)
}

// nameSpan returns the end (exclusive) of the entity span that starts at word
// i, or i when none starts there.
//
// A span starts at a name, or at a capitalized stopword ("Le" in "Le Pen"). It
// ends at a name. In between it holds names and runs of at most
// maxNameParticles particles (see nameParticle). The longest span that
// joinsName accepts wins, and a lone name always stands.
func nameSpan(words []aspectWord, name []bool, i int, ev aspectEvidence) int {
	if !name[i] && (!words[i].capital || words[i].content()) {
		return i
	}
	var ends []int
	gap := 0
	for k := i; k < len(words); k++ {
		if name[k] {
			gap = 0
			ends = append(ends, k+1)
			continue
		}
		if gap++; gap > maxNameParticles || !nameParticle(words[k]) {
			break
		}
	}
	for e := len(ends) - 1; e >= 0; e-- {
		if ends[e] == i+1 || joinsName(words, name, i, ends[e], ev) {
			return ends[e]
		}
	}
	if name[i] {
		return i + 1
	}
	return i
}

// nameParticle reports whether a non-name word may sit inside a name: a
// stopword or a lower-case word of at most three letters ("de", "von", "der",
// "bin"). Longer words ("meets", "visits") never do.
func nameParticle(w aspectWord) bool {
	if !w.content() {
		return true
	}
	n := 0
	for _, r := range w.text {
		if !unicode.IsLower(r) {
			return false
		}
		n++
	}
	return n <= 3
}

// joinsName reports whether words[i:end], which ends at a name, is one name.
//
// Adjacent names join when some candidate's evidence holds them as
// consecutive words, so a full name stays one span while "<person> <place>"
// splits. A span with particles must be the dominant context of its parts,
// both ways, because "<person> in <place>" and "<first> de <last>" have the
// same shape:
//   - Backward, on independent evidence: the last particle run with the
//     following name ("de Gaulle", "in Paris") must be that name's dominant
//     context in the candidates that hold it but not the span's earlier
//     names. The candidates were retrieved for this very query and tend to
//     repeat its phrase, so those that do are no evidence.
//   - Forward: the whole span must be the dominant context of its earlier
//     names. A first name is nearly always followed by the rest of the name,
//     while a person appears in many places.
//
// Without independent candidates the evidence cannot tell a name from a
// phrase. The span then joins only when nothing else is left in the query,
// which yields no aspects (and no verification) rather than a split name.
func joinsName(words []aspectWord, name []bool, i, end int, ev aspectEvidence) bool {
	var forms []string
	last := -1 // the last particle
	for k := i; k < end; k++ {
		forms = append(forms, words[k].forms...)
		if !name[k] {
			last = k
		}
	}
	if ev.phraseDF(forms) == 0 {
		return false
	}
	if last < 0 {
		return true
	}
	run := last
	for run > i && !name[run-1] {
		run--
	}
	var tail, before []string
	for k := run; k <= last+1; k++ {
		tail = append(tail, words[k].forms...)
	}
	for k := i; k < run; k++ {
		if name[k] {
			before = append(before, words[k].stems...)
		}
	}
	independent, held := 0, 0
	for d := range ev.seqs {
		if !ev.holds(d, words[last+1].stems) || (len(before) > 0 && ev.holds(d, before)) {
			continue
		}
		independent++
		if ev.phraseAt(d, tail) {
			held++
		}
	}
	if len(before) > 0 {
		withBefore, whole := 0, 0
		for d := range ev.seqs {
			if ev.holds(d, before) {
				withBefore++
				if ev.phraseAt(d, forms) {
					whole++
				}
			}
		}
		if 2*whole <= withBefore {
			return false
		}
	}
	if independent > 0 {
		return 2*held > independent
	}
	for k, w := range words {
		if (k < i || k >= end) && w.content() {
			return false
		}
	}
	return true
}

// boundMultimodalAspects cuts descriptors to maxMultimodalAspectTextBytes,
// then drops descriptors from the end until the field has at most
// maxMultimodalAspects elements and encodes to at most
// maxMultimodalAspectsBytes. It returns nil when an entity is too long, or
// when no descriptor or no entity survives.
func boundMultimodalAspects(aspects []multimodalAspect) []multimodalAspect {
	aspects = append([]multimodalAspect(nil), aspects...)
	for i, a := range aspects {
		if len(a.Text) <= maxMultimodalAspectTextBytes {
			continue
		}
		if a.Role == aspectRoleEntity {
			return nil
		}
		aspects[i].Text = strings.TrimSpace(truncateUTF8Bytes(a.Text, maxMultimodalAspectTextBytes))
	}
	for {
		entities, descriptors, last := 0, 0, -1
		for i, a := range aspects {
			if a.Role == aspectRoleEntity {
				entities++
			} else {
				descriptors++
				last = i
			}
		}
		if entities == 0 || descriptors == 0 {
			return nil
		}
		if len(aspects) <= maxMultimodalAspects {
			if raw, err := json.Marshal(aspects); err == nil && len(raw) <= maxMultimodalAspectsBytes {
				return aspects
			}
		}
		aspects = append(aspects[:last], aspects[last+1:]...)
	}
}

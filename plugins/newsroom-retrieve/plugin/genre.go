package plugin

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	genreLeadHeadMaxBytes   = 240
	genreLeadHeadMaxTokens  = 16
	genreShortLeadWordLimit = 40
	maxGenrePhrases         = 200
	maxGenrePhraseBytes     = 128
)

// genreFeatures holds the language-neutral structural listiness signals of a
// text document, ported from the structural side of internal/signals/noise.go.
type genreFeatures struct {
	TitleSeparators  float64 // min(count of |, ;, • in title, 3) / 3
	TimestampDensity float64 // min(clock markers H:MM / HhMM in lead, 5) / 5
	BulletDensity    float64 // share of bulleted/numbered non-empty lines (0 below 3 lines)
	ShortLead        float64 // 1 when lead has >0 and <40 words, else 0
	PhraseMatch      float64 // 1 when a configured phrase starts in first 2 words, 0.5 later, else 0
}

// extractGenreFeatures computes the structural features of (title, lead) plus
// optional operator-configured phrase matches. It has no hardcoded phrases and
// no language-specific branches.
func extractGenreFeatures(title, lead string, phrases [][]string) genreFeatures {
	var f genreFeatures
	seps := strings.Count(title, "|") + strings.Count(title, ";") + strings.Count(title, "•")
	f.TitleSeparators = float64(min(seps, 3)) / 3.0
	f.TimestampDensity = float64(min(genreClockMarkers(lead), 5)) / 5.0
	f.BulletDensity = genreBulletDensity(lead)
	if words := genreWordCount(lead); words > 0 && words < genreShortLeadWordLimit {
		f.ShortLead = 1.0
	}
	if len(phrases) > 0 {
		titleScore := genrePhraseScore(genreFoldTokens(title), phrases)
		headTokens := genreFoldTokens(genreLeadHead(lead))
		if len(headTokens) > genreLeadHeadMaxTokens {
			headTokens = headTokens[:genreLeadHeadMaxTokens]
		}
		leadScore := genrePhraseScore(headTokens, phrases)
		f.PhraseMatch = max(titleScore, leadScore)
	}
	return f
}

// listinessScore combines structural features into a single listiness score in
// [0, 1]. ShortLead alone never triggers a penalty so brief breaking dispatches
// stay unaffected; it only reinforces an existing structural or phrase signal.
func (f genreFeatures) listinessScore() float64 {
	raw := 0.85*f.TitleSeparators + 0.90*f.TimestampDensity + 0.85*f.BulletDensity + 1.0*f.PhraseMatch
	if raw > 0 && f.ShortLead > 0 {
		raw += 0.15
	}
	return clamp01(raw)
}

// compileGenrePhrases folds operator-supplied genre_phrases into token
// sequences once per query.
func compileGenrePhrases(raw []string) [][]string {
	if len(raw) == 0 {
		return nil
	}
	out := make([][]string, 0, len(raw))
	for _, p := range raw {
		if toks := genreFoldTokens(p); len(toks) > 0 {
			out = append(out, toks)
		}
	}
	return out
}

// extractGenreTitleAndLead returns the headline and the full opening lead text
// (unclipped, so multi-line bullets and clock schedules remain visible) for a
// text bundle.
func extractGenreTitleAndLead(b *recordBundle) (title, lead string) {
	if b == nil {
		return "", ""
	}
	title = strings.TrimSpace(b.Title)
	if title == "" && b.HasBestSeg {
		title = strings.TrimSpace(b.BestSeg.Title)
	}
	switch {
	case b.LeadSeg != nil:
		t, body := extractOpeningParts(*b.LeadSeg, title)
		if title == "" {
			title = t
		}
		lead = body
	case b.HasBestSeg && isLeadSegment(b.BestSeg):
		t, body := extractOpeningParts(b.BestSeg, title)
		if title == "" {
			title = t
		}
		lead = body
	case strings.TrimSpace(b.LeadPassage) != "":
		lead = stripLeadingTitle(title, b.LeadPassage)
	case b.HasBestSeg:
		lead = stripLeadingTitle(title, candidateBodyText(b.BestSeg))
	}
	return title, lead
}

// documentListiness returns the structural listiness in [0, 1] of b. Photos
// always score 0 because the genre prior applies to text documents only.
func documentListiness(b *recordBundle, phrases [][]string) float64 {
	if b == nil || isPhotoBundle(b) {
		return 0
	}
	title, lead := extractGenreTitleAndLead(b)
	return extractGenreFeatures(title, lead, phrases).listinessScore()
}

// applyGenrePrior applies the opt-in post-blend structural genre prior to text
// documents in head:
//
//	final -= w * scale * listiness * (1 - aspect_coverage(best_passage))
//
// The weight is in z units: under the zscore blend (rerank_ranking "zscore")
// final scores are z-scores and scale is 1; under the other rankings (rrf,
// linear, rerank_only) scale is the standard deviation of the head's final
// scores, so the penalty has the same relative strength on their scales (a
// flat head keeps the unit scale, so the prior can still break the tie).
// When genre_prior_weight is 0 (default) or the query has no aspects, head is
// untouched. Photo Records are never penalized.
func applyGenrePrior(query string, head []*recordBundle, cfg configuration) {
	if !(cfg.GenrePriorWeight > 0) || len(head) == 0 {
		return
	}
	aspects := queryAspects(query)
	if len(aspects) == 0 {
		return
	}
	phrases := compileGenrePhrases(cfg.GenrePhrases)
	textIdx := make([]int, 0, len(head))
	passageSets := make([]map[string]bool, 0, len(head))
	for i, b := range head {
		if isPhotoBundle(b) {
			continue
		}
		bestText := ""
		if b.HasBestSeg {
			bestText = candidateBodyText(b.BestSeg)
		}
		if strings.TrimSpace(bestText) == "" {
			bestText = b.LeadPassage
		}
		textIdx = append(textIdx, i)
		passageSets = append(passageSets, tokenSetOf(bestText))
	}
	if len(textIdx) == 0 {
		return
	}
	scale := 1.0
	if cfg.RerankRanking != "zscore" {
		finals := make([]float64, len(head))
		for i, b := range head {
			finals[i] = b.FinalScore
		}
		if _, sd := meanSD(finals); sd > 1e-9 {
			scale = sd
		}
	}
	idfs := computePoolIDF(aspects, passageSets)
	for pos, i := range textIdx {
		b := head[i]
		listiness := documentListiness(b, phrases)
		if !(listiness > 0) {
			continue
		}
		coverage := scoreAspectCoverage(aspects, idfs, passageSets[pos])
		b.FinalScore -= cfg.GenrePriorWeight * scale * listiness * (1.0 - coverage)
	}
}

func genreLeadHead(lead string) string {
	if len(lead) <= genreLeadHeadMaxBytes {
		return lead
	}
	cut := genreLeadHeadMaxBytes
	for cut > 0 && !utf8.RuneStart(lead[cut]) {
		cut--
	}
	return lead[:cut]
}

// genreFoldTokens splits s on non-alphanumeric separators and folds each token
// with foldWord without removing stopwords or applying language-specific stems.
func genreFoldTokens(s string) []string {
	raw := strings.FieldsFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	out := make([]string, 0, len(raw))
	for _, tok := range raw {
		if f := foldWord(tok); f != "" {
			out = append(out, f)
		}
	}
	return out
}

func genreWordCount(s string) int {
	n := 0
	inWord := false
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if !inWord {
				n++
				inWord = true
			}
		} else {
			inWord = false
		}
	}
	return n
}

// genrePhraseScore returns 1 when a phrase starts within the first two words,
// 0.5 when one starts later, and 0 when none matches.
func genrePhraseScore(words []string, list [][]string) float64 {
	first := -1
	for _, p := range list {
		if len(p) == 0 {
			continue
		}
		for i := 0; i+len(p) <= len(words) && (first < 0 || i < first); i++ {
			if genreEqualWords(words[i:i+len(p)], p) {
				first = i
				break
			}
		}
	}
	switch {
	case first < 0:
		return 0
	case first <= 1:
		return 1
	default:
		return 0.5
	}
}

func genreEqualWords(a, b []string) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// genreClockMarkers counts H:MM and HhMM markers ("08:30", "9h15") that are
// not part of a longer digit run. Hours run 0-23, minutes 00-59.
func genreClockMarkers(s string) int {
	count := 0
	for i := 0; i < len(s); i++ {
		if !genreIsASCIIDigit(s[i]) || (i > 0 && genreIsASCIIDigit(s[i-1])) {
			continue
		}
		j := i + 1
		if j < len(s) && genreIsASCIIDigit(s[j]) {
			j++
		}
		hour := genreAtoi(s[i:j])
		if j+2 >= len(s) || (s[j] != ':' && s[j] != 'h' && s[j] != 'H') ||
			!genreIsASCIIDigit(s[j+1]) || !genreIsASCIIDigit(s[j+2]) ||
			(j+3 < len(s) && genreIsASCIIDigit(s[j+3])) {
			continue
		}
		if hour < 24 && genreAtoi(s[j+1:j+3]) < 60 {
			count++
			i = j + 2
		}
	}
	return count
}

func genreIsASCIIDigit(b byte) bool { return b >= '0' && b <= '9' }

func genreAtoi(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		n = n*10 + int(s[i]-'0')
	}
	return n
}

// genreBulletDensity is the share of bulleted or numbered lines among the
// non-empty lines of lead; 0 when there are fewer than three non-empty lines.
func genreBulletDensity(lead string) float64 {
	lines, bullets := 0, 0
	for line := range strings.SplitSeq(lead, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lines++
		if genreIsBullet(line) {
			bullets++
		}
	}
	if lines < 3 {
		return 0
	}
	return float64(bullets) / float64(lines)
}

func genreIsBullet(line string) bool {
	r, size := utf8.DecodeRuneInString(line)
	rest := line[size:]
	if strings.ContainsRune("-*•–—·▪‣◦", r) {
		if rest == "" {
			return false
		}
		nextR, _ := utf8.DecodeRuneInString(rest)
		return unicode.IsSpace(nextR)
	}
	if !unicode.IsDigit(r) {
		return false
	}
	// "1. item" or "12) item"
	i := 0
	for i < len(line) && genreIsASCIIDigit(line[i]) && i < 3 {
		i++
	}
	if i == 0 || i+1 >= len(line) || (line[i] != '.' && line[i] != ')') {
		return false
	}
	nextR, _ := utf8.DecodeRuneInString(line[i+1:])
	return unicode.IsSpace(nextR)
}

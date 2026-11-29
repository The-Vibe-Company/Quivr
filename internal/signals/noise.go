package signals

import (
	"fmt"
	"math"
	"strings"
	"unicode"
	"unicode/utf8"
)

// NoiseType is the structural editorial class of a record: what kind of
// document it is, never whether it is accurate.
type NoiseType string

// Noise classes.
const (
	NoiseSubstantive  NoiseType = "substantive"
	NoiseAgenda       NoiseType = "agenda"
	NoiseDailyRoundup NoiseType = "daily_roundup"
	NoiseServiceNote  NoiseType = "service_note"
)

const (
	noiseClassCount    = 3
	leadHeadMaxBytes   = 240
	leadHeadMaxTokens  = 16
	shortLeadWordLimit = 40
)

// Noise feature indexes, for authoring NoiseWeights.Features.
const (
	// FeatureTitleRoundup, FeatureTitleAgenda and FeatureTitleService are 1
	// when the folded title opens with (within its first two words) a phrase of
	// the class, 0.5 when the phrase appears later, else 0.
	FeatureTitleRoundup = iota
	FeatureTitleAgenda
	FeatureTitleService
	// FeatureLeadService is the same match for service phrases in the first
	// words of the lead ("Correction: ...", "An earlier version of this ...").
	FeatureLeadService
	// FeatureTimestampDensity is min(clock markers, 5) / 5, counting "08:30"
	// and "9h15" style markers in the lead.
	FeatureTimestampDensity
	// FeatureBulletDensity is the share of bulleted or numbered lines among the
	// non-empty lines of the lead, 0 below three lines.
	FeatureBulletDensity
	// FeatureShortLead is 1 when the lead has fewer than 40 words.
	FeatureShortLead
	// FeatureTitleSeparators is min(|, ; and • in the title, 3) / 3, the shape
	// of a headline list.
	FeatureTitleSeparators
	// NoiseFeatureCount is the length of a feature vector.
	NoiseFeatureCount
)

// NoiseWeights is a linear scorer for one class: Bias + Features·f + Vector·v.
// Vector is optional; when set its length must equal the record vector's.
type NoiseWeights struct {
	Bias     float64
	Features [NoiseFeatureCount]float64
	Vector   []float32
}

// NoiseConfig configures the classifier. A nil class weights pointer selects
// the built-in weights for that class.
type NoiseConfig struct {
	// Enabled false skips classification: every record is substantive.
	Enabled bool
	// Threshold is the minimum score for a non-substantive class.
	Threshold    float64
	Agenda       *NoiseWeights
	DailyRoundup *NoiseWeights
	ServiceNote  *NoiseWeights
}

// DefaultNoiseConfig enables the classifier with the built-in weights.
func DefaultNoiseConfig() NoiseConfig { return NoiseConfig{Enabled: true, Threshold: 1.0} }

// defaultNoiseWeights are hand-set, structural and language-neutral apart from
// the phrase lists below. A title phrase at the head of the title passes the
// default threshold alone; a later phrase needs structural support.
func defaultNoiseWeights(class NoiseType) NoiseWeights {
	var w NoiseWeights
	switch class {
	case NoiseAgenda:
		w.Features[FeatureTitleAgenda] = 1.2
		w.Features[FeatureTimestampDensity] = 0.8
		w.Features[FeatureBulletDensity] = 0.3
	case NoiseDailyRoundup:
		w.Features[FeatureTitleRoundup] = 1.2
		w.Features[FeatureTimestampDensity] = 1.0
		w.Features[FeatureBulletDensity] = 0.6
		w.Features[FeatureTitleSeparators] = 0.4
	case NoiseServiceNote:
		w.Features[FeatureTitleService] = 1.2
		w.Features[FeatureLeadService] = 1.0
		w.Features[FeatureShortLead] = 0.2
	}
	return w
}

func (c NoiseConfig) validate() error {
	if !(c.Threshold > 0) || math.IsInf(c.Threshold, 0) {
		return invalidConfig("Noise.Threshold must be a positive number, got %v", c.Threshold)
	}
	named := [noiseClassCount]struct {
		name string
		w    *NoiseWeights
	}{{"Agenda", c.Agenda}, {"DailyRoundup", c.DailyRoundup}, {"ServiceNote", c.ServiceNote}}
	for _, n := range named {
		if n.w == nil {
			continue
		}
		if !finite(n.w.Bias) || !allFinite(n.w.Features[:]) {
			return invalidConfig("Noise.%s weights must be finite", n.name)
		}
		for _, x := range n.w.Vector {
			if !finite(float64(x)) {
				return invalidConfig("Noise.%s vector weights must be finite", n.name)
			}
		}
	}
	return nil
}

func finite(x float64) bool { return !math.IsNaN(x) && !math.IsInf(x, 0) }

func allFinite(xs []float64) bool {
	for _, x := range xs {
		if !finite(x) {
			return false
		}
	}
	return true
}

// ClassifyNoise returns the structural class of a record and its score. It
// reads Title, LeadText and Vector only.
func ClassifyNoise(rec Record, cfg NoiseConfig) (NoiseType, float64, error) {
	if err := cfg.validate(); err != nil {
		return "", 0, err
	}
	return classifyNoise(&rec, cfg)
}

func classifyNoise(rec *Record, cfg NoiseConfig) (NoiseType, float64, error) {
	if !cfg.Enabled {
		return NoiseSubstantive, 0, nil
	}
	f := NoiseFeatures(rec.Title, rec.LeadText)
	classes := [noiseClassCount]struct {
		kind NoiseType
		w    *NoiseWeights
	}{{NoiseAgenda, cfg.Agenda}, {NoiseDailyRoundup, cfg.DailyRoundup}, {NoiseServiceNote, cfg.ServiceNote}}

	best, bestScore := NoiseSubstantive, math.Inf(-1)
	for _, c := range classes {
		w := c.w
		if w == nil {
			d := defaultNoiseWeights(c.kind)
			w = &d
		}
		if len(w.Vector) > 0 && len(w.Vector) != len(rec.Vector) {
			return "", 0, fmt.Errorf("%w: %s noise weights expect a %d-dimension vector, record %q has %d",
				ErrInvalidRecord, c.kind, len(w.Vector), rec.ID, len(rec.Vector))
		}
		// Fixed accumulation order; float64() around products forbids FMA.
		s := w.Bias
		for i, x := range f {
			s += float64(w.Features[i] * x)
		}
		for i, x := range w.Vector {
			s += float64(float64(x) * float64(rec.Vector[i]))
		}
		if s > bestScore {
			best, bestScore = c.kind, s
		}
	}
	if bestScore >= cfg.Threshold {
		return best, bestScore, nil
	}
	return NoiseSubstantive, bestScore, nil
}

// NoiseFeatures computes the structural feature vector the built-in weights
// read. It is exported so custom NoiseWeights can be fitted offline on the same
// features.
func NoiseFeatures(title, lead string) [NoiseFeatureCount]float64 {
	var f [NoiseFeatureCount]float64
	titleWords := foldTokens(title)
	f[FeatureTitleRoundup] = phraseScore(titleWords, roundupPhrases)
	f[FeatureTitleAgenda] = phraseScore(titleWords, agendaPhrases)
	f[FeatureTitleService] = phraseScore(titleWords, servicePhrases)
	head := foldTokens(leadHead(lead))
	f[FeatureLeadService] = phraseScore(head[:min(leadHeadMaxTokens, len(head))], servicePhrases)
	f[FeatureTimestampDensity] = float64(min(clockMarkers(lead), 5)) / 5
	f[FeatureBulletDensity] = bulletDensity(lead)
	if len(strings.FieldsFunc(lead, isSeparator)) < shortLeadWordLimit {
		f[FeatureShortLead] = 1
	}
	seps := strings.Count(title, "|") + strings.Count(title, ";") + strings.Count(title, "•")
	f[FeatureTitleSeparators] = float64(min(seps, 3)) / 3
	return f
}

// leadHead is the first leadHeadMaxBytes of lead, cut on a rune boundary.
func leadHead(lead string) string {
	if len(lead) <= leadHeadMaxBytes {
		return lead
	}
	cut := leadHeadMaxBytes
	for cut > 0 && !utf8.RuneStart(lead[cut]) {
		cut--
	}
	return lead[:cut]
}

// phrase lists are folded with the same function as the text they match, so
// accents, Arabic hamza forms and apostrophes need no special care. Phrases
// are kept specific: bare words such as "programme" or "schedule" also open
// substantive headlines.
var (
	roundupPhrases = phrases(
		// en
		"daily roundup", "news roundup", "roundup", "round up", "news digest", "daily digest",
		"morning briefing", "evening briefing", "daily briefing", "newsletter", "top stories",
		"news in brief", "today's headlines",
		// fr
		"revue de presse", "en bref", "l'essentiel", "à la une", "résumé de la journée",
		"les titres du jour", "l'essentiel de l'actualité",
		// es
		"resumen del día", "resumen de noticias", "revista de prensa", "titulares del día",
		"lo esencial", "noticias del día", "boletín de noticias",
		// ar
		"موجز الأخبار", "نشرة الأخبار", "ملخص الأخبار", "أبرز الأخبار", "عناوين اليوم",
	)
	agendaPhrases = phrases(
		// en
		"agenda", "week ahead", "day ahead", "what to watch", "what's on", "upcoming events",
		"events calendar", "diary",
		// fr
		"à suivre", "la semaine à venir", "au programme", "programme du jour", "ce qu'il faut suivre",
		// es
		"agenda del día", "agenda de la semana", "lo que hay que seguir", "a seguir",
		"programación del día",
		// ar
		"جدول أعمال", "أجندة", "جدول الفعاليات", "مواعيد اليوم",
	)
	servicePhrases = phrases(
		// en
		"correction", "corrections", "clarification", "editor's note", "note to editors",
		"note to readers", "notice to readers", "notice to subscribers", "service notice",
		"service interruption", "scheduled maintenance", "retraction",
		"an earlier version of this", "this article has been corrected",
		// fr
		"rectificatif", "erratum", "note aux rédactions", "avis aux lecteurs", "avis à nos lecteurs",
		"interruption de service", "maintenance programmée", "cet article a été corrigé",
		"une version précédente de cet",
		// es
		"corrección", "fe de erratas", "aclaración", "nota de la redacción", "nota a los lectores",
		"aviso a los lectores", "aviso a suscriptores", "interrupción del servicio",
		"mantenimiento programado", "una versión anterior de este",
		// ar
		"تصحيح", "تصويب", "توضيح", "ملاحظة للمحررين", "إلى المحررين", "إشعار للقراء", "تنويه",
		"إشعار خدمة", "صيانة مجدولة", "انقطاع الخدمة",
	)
)

func phrases(raw ...string) [][]string {
	out := make([][]string, 0, len(raw))
	for _, p := range raw {
		out = append(out, foldTokens(p))
	}
	return out
}

// phraseScore is 1 when a phrase starts within the first two words, 0.5 when
// one starts later, 0 when none matches. The earliest match decides.
func phraseScore(words []string, list [][]string) float64 {
	first := -1
	for _, p := range list {
		for i := 0; i+len(p) <= len(words) && (first < 0 || i < first); i++ {
			if equalWords(words[i:i+len(p)], p) {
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
	}
	return 0.5
}

func equalWords(a, b []string) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// clockMarkers counts H:MM and HhMM markers ("08:30", "9h15") that are not part
// of a longer digit run. Hours run 0-23, minutes 00-59.
func clockMarkers(s string) int {
	count := 0
	for i := 0; i < len(s); i++ {
		if !isASCIIDigit(s[i]) || (i > 0 && isASCIIDigit(s[i-1])) {
			continue
		}
		j := i + 1
		if j < len(s) && isASCIIDigit(s[j]) {
			j++
		}
		hour := atoi(s[i:j])
		if j+2 >= len(s) || (s[j] != ':' && s[j] != 'h' && s[j] != 'H') ||
			!isASCIIDigit(s[j+1]) || !isASCIIDigit(s[j+2]) ||
			(j+3 < len(s) && isASCIIDigit(s[j+3])) {
			continue
		}
		if hour < 24 && atoi(s[j+1:j+3]) < 60 {
			count++
			i = j + 2
		}
	}
	return count
}

func isASCIIDigit(b byte) bool { return b >= '0' && b <= '9' }

func atoi(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		n = n*10 + int(s[i]-'0')
	}
	return n
}

// bulletDensity is the share of bulleted or numbered lines among the non-empty
// lines of lead; 0 when there are fewer than three lines.
func bulletDensity(lead string) float64 {
	lines, bullets := 0, 0
	for line := range strings.SplitSeq(lead, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lines++
		if isBullet(line) {
			bullets++
		}
	}
	if lines < 3 {
		return 0
	}
	return float64(bullets) / float64(lines)
}

func isBullet(line string) bool {
	r, size := utf8.DecodeRuneInString(line)
	rest := line[size:]
	if strings.ContainsRune("-*•–—·▪‣◦", r) {
		return rest != "" && unicode.IsSpace(rune(rest[0]))
	}
	if !unicode.IsDigit(r) {
		return false
	}
	// "1. item" or "12) item"
	i := 0
	for i < len(line) && isASCIIDigit(line[i]) && i < 3 {
		i++
	}
	return i > 0 && i+1 < len(line) && (line[i] == '.' || line[i] == ')') && unicode.IsSpace(rune(line[i+1]))
}

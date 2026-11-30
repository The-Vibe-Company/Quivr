package signals

// Slot discrepancy: observable numeric and date differences between two texts.
//
// ExtractSlots finds quantities (counts, percentages, currency amounts, with
// scale words and approximation bounds) and calendar dates / times of day in
// one text, each with its exact byte span. DetectDiscrepancies aligns the slots
// of two texts by their value-masked local context and reports the aligned
// pairs whose value intervals are disjoint.
//
// The output is a fact about two strings: where they say different values
// about the same thing. It never says which text is right, true or credible,
// and carries no field that could. Pure Go, CPU only, deterministic: no map
// iteration reaches the output, and equal inputs give byte-identical results.
//
// Interval semantics (closed bounds; strict versus inclusive wording such as
// "more than 20" versus "at least 20" is not distinguished):
//
//	exact        v                          -> [v, v]  (scaled values: v ± RoundingTolerance)
//	lower bound  at least, more than, over  -> [v, +Inf)
//	upper bound  at most, fewer than, under -> (-Inf, v]
//	range        between X and Y, X-Y       -> [X, Y]
//	approximate  about, around, environ     -> [(1-f)v, (1+f)v], f = ApproxFraction
//
// Dates compare as calendar days; a date written without a year ("14 March")
// is compared with another date by month and day only. Times of day compare
// as minutes since midnight and ignore time zones.
//
// Known limits: negative numbers need an explicit '-' or '−' directly before
// the digits; a lone "1.234" is read as a thousands group unless a scale word
// follows ("1.234 million" is a decimal); numeric dates other than ISO
// YYYY-MM-DD and DD.MM.YYYY are skipped because DD/MM and MM/DD cannot be told
// apart; a 4-digit number from 1900 to 2100 right after a month is read as a
// year.

import (
	"cmp"
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Slot and discrepancy kinds.
const (
	// KindNumeric is a quantity: a count, percentage or currency amount.
	KindNumeric = "numeric"
	// KindDate is a calendar date or a time of day.
	KindDate = "date"
)

// Slot units. Slots are only compared when their units are equal, so a
// percentage never meets a count and a dollar amount never meets a euro amount
// (no currency conversion is attempted).
const (
	UnitCount   = "count"
	UnitPercent = "percent"
	// UnitCurrencyPrefix is followed by an ISO 4217 code, e.g. "currency:EUR".
	UnitCurrencyPrefix = "currency:"
	UnitDate           = "date"
	UnitTime           = "time"
)

// Bounds say how a slot's interval was derived.
const (
	BoundExact       = "exact"
	BoundLower       = "lower"
	BoundUpper       = "upper"
	BoundRange       = "range"
	BoundApproximate = "approximate"
)

// maxSlotsPerText bounds the pairing work; slots beyond it, in text order, are
// ignored.
const maxSlotsPerText = 256

// Span is a half-open byte range [Start, End) of the analysed text, so
// text[Span.Start:Span.End] is the covered substring.
type Span struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// Interval is a closed range of values. Low may be -Inf and High +Inf. For
// dates the values are days since 1970-01-01 (or the day of a leap year when
// the year is unknown); for times of day, minutes since midnight. In JSON an
// unbounded side is null ({"low":20,"high":null} is "more than 20"), because
// JSON has no infinity.
type Interval struct {
	Low  float64 `json:"low"`
	High float64 `json:"high"`
}

type intervalJSON struct {
	Low  *float64 `json:"low"`
	High *float64 `json:"high"`
}

// MarshalJSON writes an infinite bound as null.
func (iv Interval) MarshalJSON() ([]byte, error) {
	finite := func(v float64) *float64 {
		if math.IsInf(v, 0) {
			return nil
		}
		return &v
	}
	return json.Marshal(intervalJSON{finite(iv.Low), finite(iv.High)})
}

// UnmarshalJSON reads a null low bound as -Inf and a null high bound as +Inf.
func (iv *Interval) UnmarshalJSON(data []byte) error {
	var raw intervalJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*iv = Interval{Low: math.Inf(-1), High: math.Inf(1)}
	if raw.Low != nil {
		iv.Low = *raw.Low
	}
	if raw.High != nil {
		iv.High = *raw.High
	}
	return nil
}

// Slot is one numeric or date mention.
type Slot struct {
	// Kind is KindNumeric or KindDate (dates and times of day).
	Kind string
	// Unit is UnitCount, UnitPercent, UnitCurrencyPrefix+code, UnitDate or
	// UnitTime.
	Unit string
	// Span covers the whole mention, qualifier included ("more than 20").
	Span Span
	// Raw is the value as written, without its qualifier ("20", "$2.5 million",
	// "14 March").
	Raw string
	// Bound says how Interval was derived.
	Bound string
	// Interval is the range of values the mention allows.
	Interval Interval

	hasYear bool // dates: a year was written
	ord     int  // dates: day of the year in a leap year, for year-less compare
}

// Discrepancy is one aligned pair of slots with disjoint intervals. It holds
// only observable facts: where each text says it, what it says and how similar
// the surrounding words are. It deliberately has no field that ranks the two
// sides.
// The JSON names are part of the SignalReport wire contract.
type Discrepancy struct {
	// Kind is KindNumeric or KindDate.
	Kind string `json:"kind"`
	// Unit is the shared slot unit.
	Unit string `json:"unit"`
	// SpanA and SpanB are the byte spans in the first and second text.
	SpanA Span `json:"span_a"`
	SpanB Span `json:"span_b"`
	// RawA and RawB are the values as written.
	RawA string `json:"raw_a"`
	RawB string `json:"raw_b"`
	// IntervalA and IntervalB are the parsed value ranges.
	IntervalA Interval `json:"interval_a"`
	IntervalB Interval `json:"interval_b"`
	// ContextSimilarity is the Jaccard similarity of the value-masked context
	// windows that aligned the two slots, in [0, 1].
	ContextSimilarity float64 `json:"context_similarity"`
}

// DiscrepancyConfig tunes extraction and alignment. The zero value selects the
// defaults of DefaultDiscrepancyConfig for every field.
type DiscrepancyConfig struct {
	// ContextThreshold is the minimum context Jaccard similarity for two slots
	// to be paired. <= 0 selects 0.35.
	ContextThreshold float64
	// Window is the context radius in runes around a slot. <= 0 selects 45.
	Window int
	// ApproxFraction is the relative half-width of an approximate quantity.
	// <= 0 selects 0.15.
	ApproxFraction float64
	// RoundingTolerance is the relative half-width given to exact values
	// written with a scale word ("2.5 million"). 0 selects 0.005; a negative
	// value disables it.
	RoundingTolerance float64
}

// DefaultDiscrepancyConfig returns the documented defaults.
func DefaultDiscrepancyConfig() DiscrepancyConfig {
	return DiscrepancyConfig{ContextThreshold: 0.35, Window: 45, ApproxFraction: 0.15, RoundingTolerance: 0.005}
}

func (c DiscrepancyConfig) withDefaults() DiscrepancyConfig {
	d := DefaultDiscrepancyConfig()
	if c.ContextThreshold > 0 {
		d.ContextThreshold = c.ContextThreshold
	}
	if c.Window > 0 {
		d.Window = c.Window
	}
	if c.ApproxFraction > 0 {
		d.ApproxFraction = c.ApproxFraction
	}
	switch {
	case c.RoundingTolerance > 0:
		d.RoundingTolerance = c.RoundingTolerance
	case c.RoundingTolerance < 0:
		d.RoundingTolerance = 0
	}
	return d
}

// DetectDiscrepancies reports the slot pairs of a and b that talk about the
// same thing and disagree on the value. Slots are aligned by mutual-best
// Jaccard similarity of their value-masked context windows, among slots of the
// same unit, above cfg.ContextThreshold. A pair is reported only when its
// intervals are disjoint, so "more than 20" and "23", or "about 100" and "108",
// are not discrepancies. The result is sorted by (SpanA.Start, SpanB.Start,
// Kind) and is nil when there is none.
func DetectDiscrepancies(a, b string, cfg DiscrepancyConfig) []Discrepancy {
	cfg = cfg.withDefaults()
	sa, sb := extractSlots(a, cfg), extractSlots(b, cfg)
	if len(sa) == 0 || len(sb) == 0 {
		return nil
	}
	ca, cb := slotContexts(a, sa, cfg.Window), slotContexts(b, sb, cfg.Window)

	sim := make([]float64, len(sa)*len(sb))
	bestForA := make([]int, len(sa))
	bestForB := make([]int, len(sb))
	for i := range bestForA {
		bestForA[i] = -1
	}
	for j := range bestForB {
		bestForB[j] = -1
	}
	for i := range sa {
		for j := range sb {
			if sa[i].Unit != sb[j].Unit {
				continue
			}
			s := tokenJaccard(ca[i], cb[j])
			sim[i*len(sb)+j] = s
			// Strict > keeps the lowest index on ties: deterministic.
			if bestForA[i] < 0 || s > sim[i*len(sb)+bestForA[i]] {
				bestForA[i] = j
			}
			if bestForB[j] < 0 || s > sim[bestForB[j]*len(sb)+j] {
				bestForB[j] = i
			}
		}
	}

	var out []Discrepancy
	for i, j := range bestForA {
		if j < 0 || bestForB[j] != i {
			continue
		}
		s := sim[i*len(sb)+j]
		if s < cfg.ContextThreshold || !slotsDisjoint(sa[i], sb[j]) {
			continue
		}
		out = append(out, Discrepancy{
			Kind:              sa[i].Kind,
			Unit:              sa[i].Unit,
			SpanA:             sa[i].Span,
			SpanB:             sb[j].Span,
			RawA:              sa[i].Raw,
			RawB:              sb[j].Raw,
			IntervalA:         sa[i].Interval,
			IntervalB:         sb[j].Interval,
			ContextSimilarity: s,
		})
	}
	slices.SortFunc(out, func(x, y Discrepancy) int {
		return cmp.Or(cmp.Compare(x.SpanA.Start, y.SpanA.Start), cmp.Compare(x.SpanB.Start, y.SpanB.Start), cmp.Compare(x.Kind, y.Kind))
	})
	return out
}

// slotsDisjoint is max(a.Low, b.Low) > min(a.High, b.High), except that dates
// without a year on either side compare by month and day.
func slotsDisjoint(a, b Slot) bool {
	if a.Unit == UnitDate && !(a.hasYear && b.hasYear) {
		return a.ord != b.ord
	}
	return math.Max(a.Interval.Low, b.Interval.Low) > math.Min(a.Interval.High, b.Interval.High)
}

// ---------------------------------------------------------------------------
// Context windows

var slotPlaceholders = map[string]string{
	UnitCount:   " zznumzz ",
	UnitPercent: " zzpctzz ",
	UnitDate:    " zzdatezz ",
	UnitTime:    " zztimezz ",
}

func slotPlaceholder(unit string) string {
	if p, ok := slotPlaceholders[unit]; ok {
		return p
	}
	return " zzcurzz "
}

// slotContexts returns, per slot, the sorted de-duplicated folded tokens of
// the ±window rune neighbourhood of the slot with the slot itself removed and
// every other slot replaced by a unit placeholder.
func slotContexts(text string, slots []Slot, window int) [][]string {
	out := make([][]string, len(slots))
	var sb strings.Builder
	for i, s := range slots {
		ws, we := s.Span.Start, s.Span.End
		for n := 0; n < window && ws > 0; n++ {
			_, sz := utf8.DecodeLastRuneInString(text[:ws])
			ws -= sz
		}
		for n := 0; n < window && we < len(text); n++ {
			_, sz := utf8.DecodeRuneInString(text[we:])
			we += sz
		}
		sb.Reset()
		pos := ws
		for j, o := range slots {
			if j == i || o.Span.End <= ws || o.Span.Start >= we {
				continue
			}
			sb.WriteString(text[pos:max(pos, o.Span.Start)])
			sb.WriteString(slotPlaceholder(o.Unit))
			pos = max(pos, o.Span.End)
		}
		// The slot's own span splits the window; keep the two halves apart.
		if pos < s.Span.Start {
			sb.WriteString(text[pos:s.Span.Start])
		}
		sb.WriteByte(' ')
		if pos < s.Span.End {
			pos = s.Span.End
		}
		if pos < we {
			sb.WriteString(text[pos:we])
		}
		toks := foldTokens(sb.String())
		slices.Sort(toks)
		out[i] = slices.Compact(toks)
	}
	return out
}

// tokenJaccard is |a ∩ b| / |a ∪ b| over sorted de-duplicated token lists; 0
// when both are empty.
func tokenJaccard(a, b []string) float64 {
	inter, i, j := 0, 0, 0
	for i < len(a) && j < len(b) {
		switch c := strings.Compare(a[i], b[j]); {
		case c == 0:
			inter++
			i++
			j++
		case c < 0:
			i++
		default:
			j++
		}
	}
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

// ---------------------------------------------------------------------------
// Extraction

// ExtractSlots returns the numeric and date slots of text, sorted by span and
// non-overlapping. Dates and times are recognised first, so the digits of
// "14 March" are never also a count.
func ExtractSlots(text string, cfg DiscrepancyConfig) []Slot {
	return extractSlots(text, cfg.withDefaults())
}

// extractSlots is ExtractSlots for a config whose defaults are already applied
// (defaulting twice would turn a disabled tolerance back on).
func extractSlots(text string, cfg DiscrepancyConfig) []Slot {
	covered := make([]bool, len(text)+1)
	slots := extractDates(text, covered)
	slots = extractQuantities(text, covered, cfg, slots)
	slices.SortFunc(slots, func(x, y Slot) int { return cmp.Compare(x.Span.Start, y.Span.Start) })
	if len(slots) > maxSlotsPerText {
		slots = slots[:maxSlotsPerText]
	}
	return slots
}

func markCovered(covered []bool, start, end int) {
	for k := start; k < end; k++ {
		covered[k] = true
	}
}

func runeAt(s string, i int) rune {
	if i < 0 || i >= len(s) {
		return -1
	}
	r, _ := utf8.DecodeRuneInString(s[i:])
	return r
}

func runeBefore(s string, i int) rune {
	if i <= 0 {
		return -1
	}
	r, _ := utf8.DecodeLastRuneInString(s[:i])
	return r
}

func wordRune(r rune) bool { return r >= 0 && isWordRune(r) }

func skipSpace(s string, i int) int {
	for i < len(s) {
		r, sz := utf8.DecodeRuneInString(s[i:])
		if !unicode.IsSpace(r) {
			break
		}
		i += sz
	}
	return i
}

// slotDigit maps ASCII, Arabic-Indic, extended Arabic-Indic and full-width
// digits to their value.
func slotDigit(r rune) (int, bool) {
	switch {
	case r >= '0' && r <= '9':
		return int(r - '0'), true
	case r >= '٠' && r <= '٩':
		return int(r - '٠'), true
	case r >= '۰' && r <= '۹':
		return int(r - '۰'), true
	case r >= '０' && r <= '９':
		return int(r - '０'), true
	}
	return 0, false
}

// digitRun reads consecutive digits from i and returns them as ASCII.
func digitRun(s string, i int) (string, int) {
	var buf [24]byte
	n := 0
	var long []byte
	for i < len(s) {
		r, sz := utf8.DecodeRuneInString(s[i:])
		d, ok := slotDigit(r)
		if !ok {
			break
		}
		switch {
		case long != nil:
			long = append(long, byte('0'+d))
		case n < len(buf):
			buf[n] = byte('0' + d)
			n++
		default:
			long = append(append(long, buf[:n]...), byte('0'+d))
		}
		i += sz
	}
	if long != nil {
		return string(long), i
	}
	return string(buf[:n]), i
}

// digitsN reads between lo and hi digits that are not followed by another
// digit and returns their value.
func digitsN(s string, i, lo, hi int) (val, end int, ok bool) {
	d, end := digitRun(s, i)
	if len(d) < lo || len(d) > hi {
		return 0, i, false
	}
	v, _ := strconv.Atoi(d)
	return v, end, true
}

// matchPrefixFold matches phrase (lower case; a space matches one or more
// white-space runes) case-insensitively at s[i:]. A phrase ending in a letter
// must end at a word boundary.
func matchPrefixFold(s string, i int, phrase string) (int, bool) {
	for p := 0; p < len(phrase); {
		pr, psz := utf8.DecodeRuneInString(phrase[p:])
		p += psz
		if pr == ' ' {
			j := skipSpace(s, i)
			if j == i {
				return 0, false
			}
			i = j
			continue
		}
		if i >= len(s) {
			return 0, false
		}
		r, sz := utf8.DecodeRuneInString(s[i:])
		if unicode.ToLower(r) != pr {
			return 0, false
		}
		i += sz
	}
	if last, _ := utf8.DecodeLastRuneInString(phrase); unicode.IsLetter(last) && wordRune(runeAt(s, i)) {
		return 0, false
	}
	return i, true
}

// matchSuffixFold is matchPrefixFold backwards: phrase must end exactly at
// s[:end]. It returns where the phrase starts.
func matchSuffixFold(s string, end int, phrase string) (int, bool) {
	i := end
	for p := len(phrase); p > 0; {
		pr, psz := utf8.DecodeLastRuneInString(phrase[:p])
		p -= psz
		if pr == ' ' {
			n := 0
			for i > 0 {
				r, sz := utf8.DecodeLastRuneInString(s[:i])
				if !unicode.IsSpace(r) {
					break
				}
				i -= sz
				n++
			}
			if n == 0 {
				return 0, false
			}
			continue
		}
		if i == 0 {
			return 0, false
		}
		r, sz := utf8.DecodeLastRuneInString(s[:i])
		if unicode.ToLower(r) != pr {
			return 0, false
		}
		i -= sz
	}
	if first, _ := utf8.DecodeRuneInString(phrase); unicode.IsLetter(first) && wordRune(runeBefore(s, i)) {
		return 0, false
	}
	return i, true
}

// ---- dates and times ------------------------------------------------------

type monthName struct {
	month int
	// abbr names are also ordinary words (may, mar, sep, ...): they only count
	// when capitalised.
	abbr bool
}

var monthNames = buildMonthNames()

func buildMonthNames() map[string]monthName {
	m := map[string]monthName{}
	add := func(month int, abbr bool, names ...string) {
		for _, n := range names {
			m[n] = monthName{month, abbr}
		}
	}
	full := [12][]string{
		{"january", "janvier", "enero", "januar"},
		{"february", "fevrier", "febrero", "februar"},
		{"march", "mars", "marzo", "marz", "maerz"},
		{"april", "avril", "abril"},
		{"may", "mai", "mayo"},
		{"june", "juin", "junio", "juni"},
		{"july", "juillet", "julio", "juli"},
		{"august", "aout", "agosto"},
		{"september", "septembre", "septiembre", "setiembre"},
		{"october", "octobre", "octubre", "oktober"},
		{"november", "novembre", "noviembre"},
		{"december", "decembre", "diciembre", "dezember"},
	}
	short := [12][]string{
		{"jan", "janv", "ene"},
		{"feb", "fevr"},
		{"mar", "mrz"},
		{"apr", "avr", "abr"},
		{"may"},
		{"jun"},
		{"jul", "juil"},
		{"aug", "ago"},
		{"sep", "sept"},
		{"oct", "okt"},
		{"nov"},
		{"dec", "dez", "dic"},
	}
	for i := range full {
		add(i+1, false, full[i]...)
	}
	for i := range short {
		add(i+1, true, short[i]...)
	}
	// "may" is a word first: capitalisation is required in every form.
	m["may"] = monthName{5, true}
	return m
}

// lookupMonth reads a month name at s[i:] and returns its number and end.
func lookupMonth(s string, i int) (month, end int, ok bool) {
	j := i
	for j < len(s) {
		r, sz := utf8.DecodeRuneInString(s[j:])
		if !unicode.IsLetter(r) && !unicode.IsMark(r) {
			break
		}
		j += sz
	}
	if n := j - i; n < 3 || n > 12 {
		return 0, i, false
	}
	m, ok := monthNames[foldText(s[i:j])]
	if !ok {
		return 0, i, false
	}
	if m.abbr {
		if r, _ := utf8.DecodeRuneInString(s[i:]); !unicode.IsUpper(r) {
			return 0, i, false
		}
	}
	return m.month, j, true
}

func daysIn(year, month int) int {
	return time.Date(year, time.Month(month)+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

func dateSlot(text string, start, end, year, month, day int) (Slot, bool) {
	ref := year
	if year == 0 {
		ref = 2000 // a leap year, so 29 February stays valid
	}
	if month < 1 || month > 12 || day < 1 || day > daysIn(ref, month) {
		return Slot{}, false
	}
	t := time.Date(ref, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	s := Slot{
		Kind: KindDate, Unit: UnitDate, Span: Span{start, end}, Raw: text[start:end], Bound: BoundExact,
		hasYear: year != 0, ord: time.Date(2000, time.Month(month), day, 0, 0, 0, 0, time.UTC).YearDay(),
	}
	if year != 0 {
		d := float64(t.Unix() / 86400)
		s.Interval = Interval{d, d}
	} else {
		d := float64(s.ord)
		s.Interval = Interval{d, d}
	}
	return s, true
}

func timeSlot(text string, start, end int, minutes float64) Slot {
	return Slot{
		Kind: KindDate, Unit: UnitTime, Span: Span{start, end}, Raw: text[start:end], Bound: BoundExact,
		Interval: Interval{minutes, minutes},
	}
}

var (
	ordinalSuffixes = []string{"st", "nd", "rd", "th", "er", "º"}
	dateConnectors  = []string{"of", "de", "del"}
	midnightWords   = []string{"midnight", "minuit", "medianoche", "mitternacht"}
	noonWords       = []string{"noon", "midi", "mediodía", "mediodia", "mittag"}
)

func extractDates(text string, covered []bool) []Slot {
	var out []Slot
	for i := 0; i < len(text); {
		r, sz := utf8.DecodeRuneInString(text[i:])
		next := i + sz
		var s Slot
		var ok bool
		prev := runeBefore(text, i)
		switch {
		case wordRune(prev) && !(prev == 'T' && isDigitRune(r)):
			// Inside a word: only an ISO "T" separator may precede a time.
		case isDigitRune(r) && !(prev == ':' || prev == '.' || prev == ','):
			if s, ok = parseISODate(text, i); !ok {
				if s, ok = parseDottedDate(text, i); !ok {
					if s, ok = parseClockTime(text, i); !ok {
						s, ok = parseDayMonth(text, i)
					}
				}
			}
		case unicode.IsLetter(r):
			if s, ok = parseMonthDay(text, i); !ok {
				s, ok = parseTimeWord(text, i)
			}
		}
		if ok {
			out = append(out, s)
			markCovered(covered, s.Span.Start, s.Span.End)
			next = s.Span.End
		}
		i = next
	}
	return out
}

func isDigitRune(r rune) bool {
	_, ok := slotDigit(r)
	return ok
}

// parseISODate reads YYYY-MM-DD (also with '/').
func parseISODate(text string, i int) (Slot, bool) {
	y, j, ok := digitsN(text, i, 4, 4)
	if !ok {
		return Slot{}, false
	}
	sep := runeAt(text, j)
	if sep != '-' && sep != '/' {
		return Slot{}, false
	}
	lo := 1
	if sep == '-' {
		lo = 2
	}
	m, j, ok := digitsN(text, j+1, lo, 2)
	if !ok || runeAt(text, j) != sep {
		return Slot{}, false
	}
	d, j, ok := digitsN(text, j+1, lo, 2)
	if !ok || y < 1000 {
		return Slot{}, false
	}
	return dateSlot(text, i, j, y, m, d)
}

// parseDottedDate reads DD.MM.YYYY.
func parseDottedDate(text string, i int) (Slot, bool) {
	d, j, ok := digitsN(text, i, 1, 2)
	if !ok || runeAt(text, j) != '.' {
		return Slot{}, false
	}
	m, j, ok := digitsN(text, j+1, 1, 2)
	if !ok || runeAt(text, j) != '.' {
		return Slot{}, false
	}
	y, j, ok := digitsN(text, j+1, 4, 4)
	if !ok || y < 1000 {
		return Slot{}, false
	}
	return dateSlot(text, i, j, y, m, d)
}

// ordinalAfterDay consumes an optional ordinal suffix ("th", "er") or a
// German day dot after the day digits at i.
func ordinalAfterDay(text string, i int) int {
	if runeAt(text, i) == '.' && unicode.IsSpace(runeAt(text, i+1)) {
		return i + 1
	}
	for _, suf := range ordinalSuffixes {
		if end, ok := matchPrefixFold(text, i, suf); ok {
			return end
		}
	}
	return i
}

// yearAfter reads an optional ", 2026", " de 2026" or " 2026" after a month.
func yearAfter(text string, i int) (year, end int) {
	j := i
	if runeAt(text, j) == ',' {
		j++
	}
	k := skipSpace(text, j)
	if k == j {
		return 0, i
	}
	for _, c := range dateConnectors {
		if e, ok := matchPrefixFold(text, k, c); ok {
			if k2 := skipSpace(text, e); k2 > e {
				k = k2
			}
			break
		}
	}
	y, e, ok := digitsN(text, k, 4, 4)
	if !ok || y < 1900 || y > 2100 {
		return 0, i
	}
	return y, e
}

// parseDayMonth reads "14 March [2026]", "14th of March", "14 de marzo de
// 2026", "14. März 2026", "1er mars".
func parseDayMonth(text string, i int) (Slot, bool) {
	d, j, ok := digitsN(text, i, 1, 2)
	if !ok {
		return Slot{}, false
	}
	j = ordinalAfterDay(text, j)
	k := skipSpace(text, j)
	if k == j {
		return Slot{}, false
	}
	for _, c := range dateConnectors {
		if e, ok := matchPrefixFold(text, k, c); ok {
			if k2 := skipSpace(text, e); k2 > e {
				k = k2
			}
			break
		}
	}
	m, e, ok := lookupMonth(text, k)
	if !ok {
		return Slot{}, false
	}
	y, e2 := yearAfter(text, e)
	return dateSlot(text, i, e2, y, m, d)
}

// parseMonthDay reads "March 14[, 2026]"; the month must be capitalised.
func parseMonthDay(text string, i int) (Slot, bool) {
	if r, _ := utf8.DecodeRuneInString(text[i:]); !unicode.IsUpper(r) {
		return Slot{}, false
	}
	m, j, ok := lookupMonth(text, i)
	if !ok {
		return Slot{}, false
	}
	k := skipSpace(text, j)
	if k == j {
		return Slot{}, false
	}
	d, e, ok := digitsN(text, k, 1, 2)
	if !ok {
		return Slot{}, false
	}
	if runeAt(text, e) == ':' && isDigitRune(runeAt(text, e+1)) {
		return Slot{}, false // "March 14:30" is not a date
	}
	for _, suf := range ordinalSuffixes[:4] {
		if e2, ok := matchPrefixFold(text, e, suf); ok {
			e = e2
			break
		}
	}
	y, e2 := yearAfter(text, e)
	return dateSlot(text, i, e2, y, m, d)
}

// parseClockTime reads HH:MM[:SS], 14h30, "14 h 30" and "3 pm", with an
// optional am/pm marker.
func parseClockTime(text string, i int) (Slot, bool) {
	h, j, ok := digitsN(text, i, 1, 2)
	if !ok {
		return Slot{}, false
	}
	var mins, secs int
	needMeridiem := false
	end := j
	switch r := runeAt(text, j); {
	case r == ':':
		m, k, ok := digitsN(text, j+1, 2, 2)
		if !ok {
			return Slot{}, false
		}
		mins, end = m, k
		if runeAt(text, k) == ':' {
			if s, k2, ok := digitsN(text, k+1, 2, 2); ok {
				secs, end = s, k2
			}
		}
	default:
		k := skipSpace(text, j)
		if hr := runeAt(text, k); hr == 'h' || hr == 'H' {
			m, k2, ok := digitsN(text, skipSpace(text, k+1), 2, 2)
			if !ok {
				return Slot{}, false
			}
			mins, end = m, k2
		} else {
			needMeridiem = true
		}
	}
	pm := -1
	k := skipSpace(text, end)
	for _, mer := range []struct {
		text string
		pm   int
	}{{"a.m.", 0}, {"p.m.", 1}, {"am", 0}, {"pm", 1}} {
		if e, ok := matchPrefixFold(text, k, mer.text); ok {
			pm, end = mer.pm, e
			break
		}
	}
	if needMeridiem && pm < 0 {
		return Slot{}, false
	}
	if mins > 59 || secs > 59 {
		return Slot{}, false
	}
	if pm >= 0 {
		if h < 1 || h > 12 {
			return Slot{}, false
		}
		h = h%12 + 12*pm
	} else if h > 23 {
		return Slot{}, false
	}
	return timeSlot(text, i, end, float64(h*60+mins)+float64(secs)/60), true
}

// parseTimeWord reads midnight / noon in English, French, Spanish and German.
func parseTimeWord(text string, i int) (Slot, bool) {
	for _, w := range midnightWords {
		if e, ok := matchPrefixFold(text, i, w); ok {
			return timeSlot(text, i, e, 0), true
		}
	}
	for _, w := range noonWords {
		if e, ok := matchPrefixFold(text, i, w); ok {
			return timeSlot(text, i, e, 12*60), true
		}
	}
	return Slot{}, false
}

// ---- quantities -----------------------------------------------------------

type scaleWord struct {
	text string
	exp  int
}

type qualWord struct {
	text  string
	bound string
}

// longestFirst sorts phrases so the longest match wins.
func longestFirst[T any](xs []T, text func(T) string) []T {
	slices.SortStableFunc(xs, func(a, b T) int {
		return cmp.Compare(utf8.RuneCountInString(text(b)), utf8.RuneCountInString(text(a)))
	})
	return xs
}

var scaleWords = longestFirst([]scaleWord{
	{"k", 3}, {"thousand", 3}, {"thousands", 3}, {"mil", 3}, {"mille", 3}, {"tausend", 3}, {"ألف", 3},
	{"m", 6}, {"mn", 6}, {"mio", 6}, {"mio.", 6}, {"million", 6}, {"millions", 6}, {"millón", 6}, {"millon", 6},
	{"millones", 6}, {"millionen", 6}, {"مليون", 6},
	{"bn", 9}, {"billion", 9}, {"billions", 9}, {"milliard", 9}, {"milliards", 9}, {"milliarde", 9},
	{"milliarden", 9}, {"mrd", 9}, {"mrd.", 9}, {"mil millones", 9}, {"مليار", 9},
	{"trillion", 12}, {"trillions", 12},
}, func(s scaleWord) string { return s.text })

var prefixQualifiers = longestFirst([]qualWord{
	{"at least", BoundLower}, {"no less than", BoundLower}, {"not less than", BoundLower},
	{"more than", BoundLower}, {"greater than", BoundLower}, {"in excess of", BoundLower},
	{"upwards of", BoundLower}, {"over", BoundLower}, {"exceeding", BoundLower}, {"above", BoundLower},
	{"au moins", BoundLower}, {"plus de", BoundLower}, {"supérieur à", BoundLower}, {"superieur a", BoundLower},
	{"más de", BoundLower}, {"mas de", BoundLower}, {"al menos", BoundLower}, {"por lo menos", BoundLower},
	{"mehr als", BoundLower}, {"mindestens", BoundLower}, {"über", BoundLower}, {"uber", BoundLower},
	{"ueber", BoundLower}, {"أكثر من", BoundLower}, {"اكثر من", BoundLower}, {"≥", BoundLower},
	{"at most", BoundUpper}, {"no more than", BoundUpper}, {"not more than", BoundUpper},
	{"fewer than", BoundUpper}, {"less than", BoundUpper}, {"under", BoundUpper}, {"below", BoundUpper},
	{"up to", BoundUpper}, {"maximum of", BoundUpper}, {"moins de", BoundUpper}, {"au plus", BoundUpper},
	{"menos de", BoundUpper}, {"como máximo", BoundUpper}, {"hasta", BoundUpper}, {"weniger als", BoundUpper},
	{"unter", BoundUpper}, {"höchstens", BoundUpper}, {"bis zu", BoundUpper}, {"أقل من", BoundUpper},
	{"اقل من", BoundUpper}, {"≤", BoundUpper},
	{"about", BoundApproximate}, {"around", BoundApproximate}, {"nearly", BoundApproximate},
	{"almost", BoundApproximate}, {"approximately", BoundApproximate}, {"approx.", BoundApproximate},
	{"approx", BoundApproximate}, {"roughly", BoundApproximate}, {"circa", BoundApproximate},
	{"ca.", BoundApproximate}, {"environ", BoundApproximate}, {"près de", BoundApproximate},
	{"pres de", BoundApproximate}, {"presque", BoundApproximate}, {"cerca de", BoundApproximate},
	{"aproximadamente", BoundApproximate}, {"alrededor de", BoundApproximate}, {"casi", BoundApproximate},
	{"rund", BoundApproximate}, {"etwa", BoundApproximate}, {"ungefähr", BoundApproximate},
	{"ungefahr", BoundApproximate}, {"نحو", BoundApproximate}, {"حوالي", BoundApproximate},
	{"تقريبا", BoundApproximate}, {"≈", BoundApproximate}, {"~", BoundApproximate},
	{"between", BoundRange}, {"entre", BoundRange}, {"zwischen", BoundRange}, {"بين", BoundRange},
}, func(q qualWord) string { return q.text })

var suffixQualifiers = longestFirst([]qualWord{
	{"or more", BoundLower}, {"or over", BoundLower}, {"and over", BoundLower}, {"and more", BoundLower},
	{"ou plus", BoundLower}, {"o más", BoundLower}, {"o mas", BoundLower}, {"oder mehr", BoundLower},
	{"أو أكثر", BoundLower},
	{"or fewer", BoundUpper}, {"or less", BoundUpper}, {"ou moins", BoundUpper}, {"o menos", BoundUpper},
	{"oder weniger", BoundUpper}, {"أو أقل", BoundUpper},
}, func(q qualWord) string { return q.text })

var percentWords = longestFirst([]string{
	"percent", "per cent", "pour cent", "pourcent", "por ciento", "prozent",
}, func(s string) string { return s })

var currencyWords = longestFirst([]qualWord{
	{"dollars", "USD"}, {"dollar", "USD"}, {"usd", "USD"}, {"دولار", "USD"},
	{"euros", "EUR"}, {"euro", "EUR"}, {"eur", "EUR"}, {"يورو", "EUR"},
	{"pounds", "GBP"}, {"gbp", "GBP"}, {"yen", "JPY"}, {"jpy", "JPY"},
}, func(q qualWord) string { return q.text })

// rangeWords join two numbers without "between"; andWords only after one.
var (
	rangeWords = []string{"to", "à", "bis", "hasta", "till", "until"}
	andWords   = []string{"and", "et", "y", "und", "و"}
)

func currencyCode(r rune) string {
	switch r {
	case '$':
		return "USD"
	case '€':
		return "EUR"
	case '£':
		return "GBP"
	case '¥':
		return "JPY"
	}
	return ""
}

// quantity is one parsed number with its scale and unit, before bounds.
type quantity struct {
	start, end int // core span: sign/currency symbol .. unit
	mant       string
	neg        bool
	exp        int
	unit       string // "" when none was written
}

func (q quantity) scaled() bool { return q.exp != 0 }

func (q quantity) value() float64 {
	s := q.mant
	if q.exp != 0 {
		s += "e" + strconv.Itoa(q.exp)
	}
	v, _ := strconv.ParseFloat(s, 64)
	if q.neg {
		v = -v
	}
	return v
}

func (q quantity) unitOrCount() string {
	if q.unit == "" {
		return UnitCount
	}
	return q.unit
}

type scannedNumber struct {
	mant, alt string // alt: the decimal reading of an ambiguous lone separator
	end       int
}

func isNumSep(r rune) bool {
	switch r {
	case '.', ',', ' ', ' ', ' ', '٫', '٬':
		return true
	}
	return false
}

// scanNumber reads a number with digit groups and a decimal mark from i.
func scanNumber(text string, i int) (scannedNumber, bool) {
	first, j := digitRun(text, i)
	if first == "" {
		return scannedNumber{}, false
	}
	parts := []string{first}
	var seps []rune
	ends := []int{j}
	for {
		r, sz := utf8.DecodeRuneInString(text[j:])
		if j >= len(text) || !isNumSep(r) {
			break
		}
		d, k := digitRun(text, j+sz)
		if d == "" {
			break
		}
		parts, seps, ends, j = append(parts, d), append(seps, r), append(ends, k), k
	}
	// Space-like group marks need exactly three digits after a 1-3 digit head.
	n := len(parts)
	for p := 1; p < len(parts); p++ {
		if r := seps[p-1]; r == ' ' || r == ' ' || r == ' ' {
			if len(parts[p]) != 3 || len(parts[0]) > 3 {
				n = p
				break
			}
		}
	}
	parts, seps = parts[:n], seps[:n-1]
	one := func(mant string) (scannedNumber, bool) { return scannedNumber{mant: mant, end: ends[n-1]}, true }
	if n == 1 {
		return one(parts[0])
	}
	// Find the decimal mark: the last separator when it is a decimal-only mark,
	// when its kind is unique, or when a group mark precedes it.
	dec := -1
	var dots []int // indices of '.' / ',' separators
	groups := 0    // space-like and Arabic group marks
	for k, r := range seps {
		switch r {
		case '.', ',':
			dots = append(dots, k)
		case '٫':
			dec = k
		default:
			groups++
		}
	}
	ambiguous := false
	switch {
	case dec >= 0:
		if dec != len(seps)-1 || len(dots) > 0 {
			return scannedNumber{}, false
		}
	case len(dots) == 1 && len(seps) == 1:
		// A lone "." or ",": thousands group (1,234 / 1.234) when exactly
		// three digits follow a 1-3 digit head, otherwise a decimal mark.
		if len(parts[1]) == 3 && len(parts[0]) <= 3 && parts[0] != "0" {
			ambiguous = true
		} else {
			dec = 0
		}
	case len(dots) > 0:
		last := dots[len(dots)-1]
		sameAsLast := 0
		for _, k := range dots {
			if seps[k] == seps[last] {
				sameAsLast++
			}
		}
		switch {
		case last != len(seps)-1:
			return scannedNumber{}, false
		case sameAsLast == 1 && (sameAsLast < len(dots) || groups > 0):
			dec = last // "1.234,5", "1 234,5"
		case sameAsLast == len(dots) && groups == 0 && len(dots) > 1:
			// "1.234.567": all groups.
		default:
			return scannedNumber{}, false
		}
	}
	// Every group mark must be followed by three digits (the decimal part
	// excepted) under a head of at most three digits.
	for k := range seps {
		if k == dec {
			continue
		}
		if len(parts[k+1]) != 3 {
			return scannedNumber{}, false
		}
	}
	if dec >= 0 || ambiguous || len(seps) > 0 {
		if len(parts[0]) > 3 && (len(seps) > 1 || ambiguous) && dec != 0 {
			return scannedNumber{}, false
		}
	}
	var sb strings.Builder
	for k, p := range parts {
		if dec >= 0 && k == dec+1 {
			sb.WriteByte('.')
		}
		sb.WriteString(p)
	}
	res := scannedNumber{mant: sb.String(), end: ends[n-1]}
	if ambiguous {
		res.alt = parts[0] + "." + parts[1]
	}
	return res, true
}

// parseQuantity reads [-][currency] number [scale] [unit] at i.
func parseQuantity(text string, i int) (quantity, bool) {
	q := quantity{start: i}
	j := i
	cur := ""
	if r := runeAt(text, j); currencyCode(r) != "" {
		cur = currencyCode(r)
		j += utf8.RuneLen(r)
		j = skipSpace(text, j)
	} else if r == '-' || r == '−' {
		q.neg = true
		j += utf8.RuneLen(r)
	}
	num, ok := scanNumber(text, j)
	if !ok {
		return quantity{}, false
	}
	q.mant, q.end = num.mant, num.end
	// Scale word, optionally after a single space.
	k := q.end
	if r := runeAt(text, k); r == ' ' || r == ' ' {
		k += utf8.RuneLen(r)
	}
	for _, sw := range scaleWords {
		if e, ok := matchPrefixFold(text, k, sw.text); ok {
			q.exp, q.end = sw.exp, e
			if num.alt != "" {
				q.mant = num.alt // "1.234 million" is a decimal
			}
			break
		}
	}
	// Unit suffix.
	switch {
	case cur != "":
		q.unit = UnitCurrencyPrefix + cur
	default:
		k = q.end
		if r := runeAt(text, k); r == ' ' || r == ' ' {
			k += utf8.RuneLen(r)
		}
		if r := runeAt(text, k); r == '%' || r == '٪' {
			q.unit, q.end = UnitPercent, k+utf8.RuneLen(r)
		} else if c := currencyCode(r); c != "" {
			q.unit, q.end = UnitCurrencyPrefix+c, k+utf8.RuneLen(r)
		} else {
			for _, w := range percentWords {
				if e, ok := matchPrefixFold(text, k, w); ok {
					q.unit, q.end = UnitPercent, e
					break
				}
			}
			if q.unit == "" {
				// "2 milliards d'euros", "5 million of dollars".
				for _, link := range []string{"d'", "d’", "de ", "of "} {
					if e, ok := matchPrefixFold(text, k, link); ok {
						k = e
						break
					}
				}
				for _, w := range currencyWords {
					if e, ok := matchPrefixFold(text, k, w.text); ok {
						q.unit, q.end = UnitCurrencyPrefix+w.bound, e
						break
					}
				}
			}
		}
	}
	return q, true
}

// matchPrefixQualifier finds a qualifier phrase ending right before start.
func matchPrefixQualifier(text string, start int) (qualWord, int, bool) {
	te := start
	for te > 0 {
		r, sz := utf8.DecodeLastRuneInString(text[:te])
		if !unicode.IsSpace(r) {
			break
		}
		te -= sz
	}
	for _, q := range prefixQualifiers {
		from, ok := matchSuffixFold(text, te, q.text)
		if !ok {
			continue
		}
		if last, _ := utf8.DecodeLastRuneInString(q.text); unicode.IsLetter(last) && te == start {
			continue // a word glued to the number is not a qualifier
		}
		return q, from, true
	}
	return qualWord{}, 0, false
}

// matchSuffixQualifier finds "or more", "+", ... right after end.
func matchSuffixQualifier(text string, end int) (qualWord, int, bool) {
	if runeAt(text, end) == '+' {
		return qualWord{"+", BoundLower}, end + 1, true
	}
	k := skipSpace(text, end)
	if k == end {
		return qualWord{}, 0, false
	}
	for _, q := range suffixQualifiers {
		if e, ok := matchPrefixFold(text, k, q.text); ok {
			return q, e, true
		}
	}
	return qualWord{}, 0, false
}

// matchConnector finds the word or dash joining the two ends of a range.
func matchConnector(text string, end int, between bool) (int, bool) {
	r := runeAt(text, end)
	if r == '-' && !unicode.IsSpace(runeAt(text, end+1)) {
		return end + 1, true
	}
	k := skipSpace(text, end)
	if r := runeAt(text, k); r == '–' || r == '—' {
		return skipSpace(text, k+utf8.RuneLen(r)), true
	}
	if k == end {
		return 0, false
	}
	words := rangeWords
	if between {
		words = slices.Concat(rangeWords, andWords)
	}
	for _, w := range words {
		if e, ok := matchPrefixFold(text, k, w); ok {
			if k2 := skipSpace(text, e); k2 > e {
				return k2, true
			}
		}
	}
	return 0, false
}

func extractQuantities(text string, covered []bool, cfg DiscrepancyConfig, out []Slot) []Slot {
	for i := 0; i < len(text); {
		r, sz := utf8.DecodeRuneInString(text[i:])
		if covered[i] || !quantityStart(text, i, r) {
			i += sz
			continue
		}
		q, ok := parseQuantity(text, i)
		if !ok || covered[q.end-1] {
			i += sz
			continue
		}
		s := buildQuantitySlot(text, q, covered, cfg)
		out = append(out, s)
		i = max(s.Span.End, i+sz)
	}
	return out
}

// quantityStart says whether a quantity may start at text[i] (rune r).
func quantityStart(text string, i int, r rune) bool {
	prev := runeBefore(text, i)
	switch {
	case isDigitRune(r):
		if wordRune(prev) {
			return false // identifier such as B52, H5N1
		}
		if (prev == '.' || prev == ',') && isDigitRune(runeBefore(text, i-1)) {
			return false // tail of a malformed number such as 1.2.3
		}
		if prev == '-' && unicode.IsLetter(runeBefore(text, i-1)) {
			return false // COVID-19, F-16
		}
		return true
	case currencyCode(r) != "":
		return !isDigitRune(prev) // "50$" is a suffix, not a prefix
	case r == '-' || r == '−':
		return isDigitRune(runeAt(text, i+utf8.RuneLen(r))) && !wordRune(prev) && prev != '-' && prev != '−'
	}
	return false
}

func buildQuantitySlot(text string, q quantity, covered []bool, cfg DiscrepancyConfig) Slot {
	qual, qualFrom, hasQual := matchPrefixQualifier(text, q.start)
	between := hasQual && qual.bound == BoundRange
	span, raw := Span{q.start, q.end}, Span{q.start, q.end}
	unit, bound := q.unitOrCount(), BoundExact
	var lo, hi float64

	if q2, ok := rangeEnd(text, q, between, covered); ok {
		if q.exp == 0 && q2.exp != 0 && rawMantissa(q) < rawMantissa(q2) {
			q.exp = q2.exp // "2 to 3 million"
		}
		unit = cmp.Or(q.unit, q2.unit, UnitCount)
		lo, hi = q.value(), q2.value()
		if lo > hi {
			lo, hi = hi, lo
		}
		bound = BoundRange
		raw.End, span.End = q2.end, q2.end
		if between {
			span.Start = qualFrom
		}
	} else {
		v := q.value()
		switch {
		case hasQual && !between:
			bound, span.Start = qual.bound, qualFrom
		case !hasQual:
			if sq, e, ok := matchSuffixQualifier(text, q.end); ok {
				bound, span.End = sq.bound, e
			}
		}
		lo, hi = v, v
		switch bound {
		case BoundLower:
			hi = math.Inf(1)
		case BoundUpper:
			lo = math.Inf(-1)
		case BoundApproximate:
			lo, hi = v*(1-cfg.ApproxFraction), v*(1+cfg.ApproxFraction)
		default:
			if q.scaled() {
				lo, hi = v*(1-cfg.RoundingTolerance), v*(1+cfg.RoundingTolerance)
			}
		}
		if lo > hi {
			lo, hi = hi, lo
		}
	}
	return Slot{
		Kind: KindNumeric, Unit: unit, Span: span, Raw: text[raw.Start:raw.End],
		Bound: bound, Interval: Interval{lo, hi},
	}
}

// rangeEnd parses the second number of "X-Y", "X to Y" or, after "between",
// "X and Y". Both numbers must agree on the unit when both write one.
func rangeEnd(text string, q quantity, between bool, covered []bool) (quantity, bool) {
	e, ok := matchConnector(text, q.end, between)
	if !ok || covered[min(e, len(text))] {
		return quantity{}, false
	}
	q2, ok := parseQuantity(text, e)
	if !ok || covered[q2.end-1] || (q.unit != "" && q2.unit != "" && q.unit != q2.unit) {
		return quantity{}, false
	}
	return q2, true
}

// rawMantissa is the number as written, before any scale word.
func rawMantissa(q quantity) float64 {
	v, _ := strconv.ParseFloat(q.mant, 64)
	return v
}

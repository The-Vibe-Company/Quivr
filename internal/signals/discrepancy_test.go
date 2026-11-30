package signals

import (
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestExtractSlotsSpansAndIntervals(t *testing.T) {
	inf := math.Inf(1)
	cases := []struct {
		name, text  string
		raw, span   string // substring covered by Raw and by Span
		unit, bound string
		lo, hi      float64
	}{
		{"exact", "12 people injured", "12", "12", UnitCount, BoundExact, 12, 12},
		{"lower en", "more than 20 injured", "20", "more than 20", UnitCount, BoundLower, 20, inf},
		{"lower fr", "au moins 20 blessés", "20", "au moins 20", UnitCount, BoundLower, 20, inf},
		{"lower es", "más de 20 heridos", "20", "más de 20", UnitCount, BoundLower, 20, inf},
		{"lower de", "über 20 Verletzte", "20", "über 20", UnitCount, BoundLower, 20, inf},
		{"lower ar", "أكثر من ٢٠ جريحا", "٢٠", "أكثر من ٢٠", UnitCount, BoundLower, 20, inf},
		{"lower plus sign", "20+ injured", "20", "20+", UnitCount, BoundLower, 20, inf},
		{"lower or more", "20 or more injured", "20", "20 or more", UnitCount, BoundLower, 20, inf},
		{"upper en", "fewer than 10 injured", "10", "fewer than 10", UnitCount, BoundUpper, math.Inf(-1), 10},
		{"upper fr", "moins de 10 blessés", "10", "moins de 10", UnitCount, BoundUpper, math.Inf(-1), 10},
		{"upper es", "menos de 10 heridos", "10", "menos de 10", UnitCount, BoundUpper, math.Inf(-1), 10},
		{"upper de", "unter 10 Verletzte", "10", "unter 10", UnitCount, BoundUpper, math.Inf(-1), 10},
		{"upper ar", "أقل من 10 جرحى", "10", "أقل من 10", UnitCount, BoundUpper, math.Inf(-1), 10},
		{"approx en", "about 100 protesters", "100", "about 100", UnitCount, BoundApproximate, 85, 115},
		{"approx fr", "environ 100 manifestants", "100", "environ 100", UnitCount, BoundApproximate, 85, 115},
		{"approx fr près", "près de 100 manifestants", "100", "près de 100", UnitCount, BoundApproximate, 85, 115},
		{"approx es", "cerca de 100 manifestantes", "100", "cerca de 100", UnitCount, BoundApproximate, 85, 115},
		{"approx de", "rund 100 Demonstranten", "100", "rund 100", UnitCount, BoundApproximate, 85, 115},
		{"range between", "between 10 and 15 injured", "10 and 15", "between 10 and 15", UnitCount, BoundRange, 10, 15},
		{"range entre", "entre 10 et 15 blessés", "10 et 15", "entre 10 et 15", UnitCount, BoundRange, 10, 15},
		{"range zwischen", "zwischen 10 und 15 Verletzte", "10 und 15", "zwischen 10 und 15", UnitCount, BoundRange, 10, 15},
		{"range dash", "10-15 injured", "10-15", "10-15", UnitCount, BoundRange, 10, 15},
		{"range inherits scale", "2 to 3 million people", "2 to 3 million", "2 to 3 million", UnitCount, BoundRange, 2e6, 3e6},
		{"range inherits percent", "10-15% of voters", "10-15%", "10-15%", UnitPercent, BoundRange, 10, 15},
		{"scaled", "2.5 million people", "2.5 million", "2.5 million", UnitCount, BoundExact, 2.5e6 * 0.995, 2.5e6 * 1.005},
		{"scale k", "3k users", "3k", "3k", UnitCount, BoundExact, 3e3 * 0.995, 3e3 * 1.005},
		{"scale milliard", "2 milliards d'euros", "2 milliards d'euros", "2 milliards d'euros", "currency:EUR", BoundExact, 2e9 * 0.995, 2e9 * 1.005},
		{"percent", "15% of voters", "15%", "15%", UnitPercent, BoundExact, 15, 15},
		{"percent word fr", "15 pour cent des électeurs", "15 pour cent", "15 pour cent", UnitPercent, BoundExact, 15, 15},
		{"currency prefix", "over $5 million in damage", "$5 million", "over $5 million", "currency:USD", BoundLower, 5e6, inf},
		{"currency suffix", "50€ per ticket", "50€", "50€", "currency:EUR", BoundExact, 50, 50},
		{"thousands comma", "1,234 people", "1,234", "1,234", UnitCount, BoundExact, 1234, 1234},
		{"thousands dot de", "1.234 Verletzte", "1.234", "1.234", UnitCount, BoundExact, 1234, 1234},
		{"decimal comma fr", "2,5 millions de personnes", "2,5 millions", "2,5 millions", UnitCount, BoundExact, 2.5e6 * 0.995, 2.5e6 * 1.005},
		{"nbsp group fr", "1 234 personnes", "1 234", "1 234", UnitCount, BoundExact, 1234, 1234},
		{"mixed separators", "1.234,5 euros", "1.234,5 euros", "1.234,5 euros", "currency:EUR", BoundExact, 1234.5, 1234.5},
		{"arabic digits", "٣٤ جريحا", "٣٤", "٣٤", UnitCount, BoundExact, 34, 34},
		{"decimal dot with scale", "1.234 million", "1.234 million", "1.234 million", UnitCount, BoundExact, 1.234e6 * 0.995, 1.234e6 * 1.005},
		{"negative", "fell to -5 degrees", "-5", "-5", UnitCount, BoundExact, -5, -5},
		{"date iso", "signed on 2026-03-14.", "2026-03-14", "2026-03-14", UnitDate, BoundExact, 20526, 20526},
		{"date day month year", "signed on 14 March 2026.", "14 March 2026", "14 March 2026", UnitDate, BoundExact, 20526, 20526},
		{"date month day year", "signed on March 14, 2026.", "March 14, 2026", "March 14, 2026", UnitDate, BoundExact, 20526, 20526},
		{"date fr", "signé le 14 mars 2026", "14 mars 2026", "14 mars 2026", UnitDate, BoundExact, 20526, 20526},
		{"date fr ordinal", "signé le 1er mars 2026", "1er mars 2026", "1er mars 2026", UnitDate, BoundExact, 20513, 20513},
		{"date es", "firmado el 14 de marzo de 2026", "14 de marzo de 2026", "14 de marzo de 2026", UnitDate, BoundExact, 20526, 20526},
		{"date de", "unterzeichnet am 14. März 2026", "14. März 2026", "14. März 2026", UnitDate, BoundExact, 20526, 20526},
		{"date dotted", "unterzeichnet am 14.03.2026", "14.03.2026", "14.03.2026", UnitDate, BoundExact, 20526, 20526},
		{"date no year", "signed on 14 March", "14 March", "14 March", UnitDate, BoundExact, 74, 74},
		{"time", "at 10:30 sharp", "10:30", "10:30", UnitTime, BoundExact, 630, 630},
		{"time pm", "at 3 pm sharp", "3 pm", "3 pm", UnitTime, BoundExact, 900, 900},
		{"time fr", "à 14h30 précises", "14h30", "14h30", UnitTime, BoundExact, 870, 870},
		{"midnight", "at midnight", "midnight", "midnight", UnitTime, BoundExact, 0, 0},
		{"minuit", "à minuit", "minuit", "minuit", UnitTime, BoundExact, 0, 0},
		{"noon", "at noon", "noon", "noon", UnitTime, BoundExact, 720, 720},
		{"midi", "à midi", "midi", "midi", UnitTime, BoundExact, 720, 720},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractSlots(tc.text, DiscrepancyConfig{})
			if len(got) != 1 {
				t.Fatalf("ExtractSlots(%q) = %+v, want exactly one slot", tc.text, got)
			}
			s := got[0]
			if s.Raw != tc.raw || tc.text[s.Span.Start:s.Span.End] != tc.span {
				t.Errorf("raw %q span %q, want raw %q span %q", s.Raw, tc.text[s.Span.Start:s.Span.End], tc.raw, tc.span)
			}
			if s.Unit != tc.unit || s.Bound != tc.bound {
				t.Errorf("unit %q bound %q, want %q %q", s.Unit, s.Bound, tc.unit, tc.bound)
			}
			if !closeTo(s.Interval.Low, tc.lo) || !closeTo(s.Interval.High, tc.hi) {
				t.Errorf("interval %v, want [%v, %v]", s.Interval, tc.lo, tc.hi)
			}
		})
	}
}

func closeTo(a, b float64) bool {
	if math.IsInf(a, 0) || math.IsInf(b, 0) {
		return a == b
	}
	return math.Abs(a-b) <= 1e-9*math.Max(1, math.Abs(b))
}

func TestExtractSlotsSkipsNonQuantities(t *testing.T) {
	for _, text := range []string{
		"the B52 and H5N1 strains",
		"COVID-19 and the F-16",
		"version 1.2.3 shipped",
		"no digits here",
		"",
	} {
		for _, s := range ExtractSlots(text, DiscrepancyConfig{}) {
			t.Errorf("ExtractSlots(%q) found %q", text, s.Raw)
		}
	}
}

func TestExtractSlotsDatesAreNotCounts(t *testing.T) {
	text := "On 14 March 2026 at 10:30, 12 people were hurt."
	got := ExtractSlots(text, DiscrepancyConfig{})
	var raws []string
	for _, s := range got {
		raws = append(raws, s.Raw)
	}
	want := []string{"14 March 2026", "10:30", "12"}
	if !slices.Equal(raws, want) {
		t.Fatalf("slots %q, want %q", raws, want)
	}
}

func TestDetectDiscrepancies(t *testing.T) {
	cases := []struct {
		name, a, b string
		want       []string // "kind unit rawA rawB" per discrepancy
	}{
		// Approximation containment: intervals overlap, so no discrepancy.
		{"lower bound contains exact", "more than 20 people injured", "23 people injured", nil},
		{"approx contains exact", "about 100 protesters marched", "108 protesters marched", nil},
		{"approx fr contains exact", "environ 100 manifestants dans la rue", "108 manifestants dans la rue", nil},
		{"range contains exact", "between 10 and 15 people injured", "12 people injured", nil},
		{"range fr contains exact", "entre 10 et 15 blessés graves", "12 blessés graves", nil},
		{"same value", "12 people injured", "12 people injured", nil},
		{"rounding tolerance", "2.5 million people displaced", "2,510,000 people displaced", nil},
		{"scale written two ways", "2.5 million people displaced", "2,500,000 people displaced", nil},
		// True discrepancies.
		{"count", "12 people injured", "41 people injured", []string{"numeric count 12 41"}},
		{"scaled", "2.5 million people displaced", "4.1 million people displaced", []string{"numeric count 2.5 million 4.1 million"}},
		{"percent", "15% of voters", "32% of voters", []string{"numeric percent 15% 32%"}},
		{"lower bound vs smaller exact", "more than 50 people injured", "41 people injured", []string{"numeric count 50 41"}},
		{"disjoint bounds", "fewer than 10 people injured", "at least 20 people injured", []string{"numeric count 10 20"}},
		{"approx vs far exact", "about 100 protesters marched", "150 protesters marched", []string{"numeric count 100 150"}},
		{"range vs outside exact", "between 10 and 15 people injured", "20 people injured", []string{"numeric count 10 and 15 20"}},
		{"currency", "damage of $5 million reported", "damage of $9 million reported", []string{"numeric currency:USD $5 million $9 million"}},
		// Unit mismatch: never compared.
		{"percent vs million", "15% of the budget", "15 million of the budget", nil},
		{"percent vs count", "15% of voters", "32 of voters", nil},
		{"dollar vs euro", "damage of $5 million", "damage of 9 million euros", nil},
		// Dates.
		{"date", "The treaty was signed on 14 March", "The treaty was signed on 19 March", []string{"date date 14 March 19 March"}},
		{"same date two formats", "The treaty was signed on 14 March 2026", "The treaty was signed on 2026-03-14", nil},
		{"same date fr and en", "The treaty was signed on 14 March 2026", "The treaty was signed on 14 mars 2026", nil},
		{"year-less date vs full date", "The treaty was signed on 14 March", "The treaty was signed on 2026-03-14", nil},
		{"different years", "The treaty was signed on 14 March 2025", "The treaty was signed on 14 March 2026", []string{"date date 14 March 2025 14 March 2026"}},
		{"time", "The vote started at 10:30 sharp", "The vote started at 11:45 sharp", []string{"date time 10:30 11:45"}},
		{"midnight vs noon", "The deadline expires at midnight tonight", "The deadline expires at noon tonight", []string{"date time midnight noon"}},
		// Multilingual.
		{"fr", "Le bilan fait état de 12 blessés dans l'attaque", "Le bilan fait état de 41 blessés dans l'attaque", []string{"numeric count 12 41"}},
		{"es", "El balance indica 12 heridos en el ataque", "El balance indica 41 heridos en el ataque", []string{"numeric count 12 41"}},
		{"de", "Die Bilanz nennt 12 Verletzte bei dem Anschlag", "Die Bilanz nennt 41 Verletzte bei dem Anschlag", []string{"numeric count 12 41"}},
		{"ar digits", "أعلنت الحصيلة عن ١٢ جريحا في الهجوم", "أعلنت الحصيلة عن 41 جريحا في الهجوم", []string{"numeric count ١٢ 41"}},
		{"fr vs en", "Le traité a été signé le 14 mars 2026", "Le traité a été signé le 19 mars 2026", []string{"date date 14 mars 2026 19 mars 2026"}},
		// Alignment.
		{"unrelated contexts are not paired", "12 people injured in the blast", "41 sheep graze on the hill", nil},
		{"no context no pairing", "12", "41", nil},
		{
			"two slots aligned by context",
			"Police said 12 people were injured and 3 officers were arrested near the station",
			"Police said 12 people were injured and 5 officers were arrested near the station",
			[]string{"numeric count 3 5"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DetectDiscrepancies(tc.a, tc.b, DiscrepancyConfig{})
			var lines []string
			for _, d := range got {
				lines = append(lines, d.Kind+" "+d.Unit+" "+d.RawA+" "+d.RawB)
				if d.ContextSimilarity < 0.35 || d.ContextSimilarity > 1 {
					t.Errorf("ContextSimilarity %v outside [0.35, 1]", d.ContextSimilarity)
				}
			}
			if !slices.Equal(lines, tc.want) {
				t.Errorf("DetectDiscrepancies =\n  %q\nwant\n  %q", lines, tc.want)
			}
		})
	}
}

func TestDetectDiscrepanciesReportsExactSpans(t *testing.T) {
	a := "Officials said more than 50 people were injured on 14 March."
	b := "Officials said 41 people were injured on 14 March."
	got := DetectDiscrepancies(a, b, DiscrepancyConfig{})
	if len(got) != 1 {
		t.Fatalf("got %+v, want one discrepancy", got)
	}
	d := got[0]
	if a[d.SpanA.Start:d.SpanA.End] != "more than 50" || b[d.SpanB.Start:d.SpanB.End] != "41" {
		t.Errorf("spans cover %q and %q", a[d.SpanA.Start:d.SpanA.End], b[d.SpanB.Start:d.SpanB.End])
	}
	if d.RawA != "50" || d.RawB != "41" || d.Kind != KindNumeric || d.Unit != UnitCount {
		t.Errorf("unexpected discrepancy %+v", d)
	}
	if want := (Interval{50, math.Inf(1)}); d.IntervalA != want || d.IntervalB != (Interval{41, 41}) {
		t.Errorf("intervals %v %v", d.IntervalA, d.IntervalB)
	}
}

func TestDetectDiscrepanciesConfig(t *testing.T) {
	a, b := "12 people injured in the blast near the central station", "41 soldiers wounded near the airport yesterday morning"
	if got := DetectDiscrepancies(a, b, DiscrepancyConfig{}); len(got) != 0 {
		t.Fatalf("default threshold paired dissimilar contexts: %+v", got)
	}
	got := DetectDiscrepancies(a, b, DiscrepancyConfig{ContextThreshold: 0.1})
	if len(got) != 1 {
		t.Fatalf("lower threshold: got %+v, want one discrepancy", got)
	}
	// A narrow window keeps only the words next to the slot.
	c, d := "12 people injured", "41 peasants arrested"
	if got := DetectDiscrepancies(c, d, DiscrepancyConfig{}); len(got) != 0 {
		t.Errorf("default window paired unrelated words: %+v", got)
	}
	if got := DetectDiscrepancies(c, d, DiscrepancyConfig{Window: 3}); len(got) != 1 {
		t.Errorf("window of 3 runes should align on the shared prefix: %+v", got)
	}
	// Disabling the rounding tolerance makes 2.5 million and 2,520,000 differ.
	got = DetectDiscrepancies("2.5 million people displaced", "2,510,000 people displaced", DiscrepancyConfig{RoundingTolerance: -1})
	if len(got) != 1 {
		t.Errorf("exact scaled values should differ without tolerance: %+v", got)
	}
}

func TestDetectDiscrepanciesOrderAndDeterminism(t *testing.T) {
	a := "Report one: 12 people injured. Report two: 8 buses burned. Signed on 14 March, 30% of shops closed."
	b := "Report one: 41 people injured. Report two: 3 buses burned. Signed on 19 March, 55% of shops closed."
	first := DetectDiscrepancies(a, b, DiscrepancyConfig{})
	if len(first) != 4 {
		t.Fatalf("got %d discrepancies, want 4: %+v", len(first), first)
	}
	if !slices.IsSortedFunc(first, func(x, y Discrepancy) int { return x.SpanA.Start - y.SpanA.Start }) {
		t.Errorf("result not sorted by SpanA.Start: %+v", first)
	}
	for i := 0; i < 50; i++ {
		if got := DetectDiscrepancies(a, b, DiscrepancyConfig{}); !reflect.DeepEqual(got, first) {
			t.Fatalf("run %d differs:\n%+v\n%+v", i, got, first)
		}
	}
}

// E42: the output carries observable facts only.
func TestDiscrepancyHasNoVerdictFields(t *testing.T) {
	for _, typ := range []reflect.Type{reflect.TypeFor[Discrepancy](), reflect.TypeFor[Slot](), reflect.TypeFor[DiscrepancyConfig]()} {
		for i := range typ.NumField() {
			name := strings.ToLower(typ.Field(i).Name)
			for _, banned := range []string{"truth", "credib", "veracity", "winner", "correct", "trust", "reliab"} {
				if strings.Contains(name, banned) {
					t.Errorf("%s.%s names a verdict", typ.Name(), typ.Field(i).Name)
				}
			}
		}
	}
}

func TestExtractSlotsCapsWork(t *testing.T) {
	text := strings.Repeat("7 apples ", maxSlotsPerText*2)
	if got := ExtractSlots(text, DiscrepancyConfig{}); len(got) != maxSlotsPerText {
		t.Errorf("got %d slots, want the cap %d", len(got), maxSlotsPerText)
	}
}

const benchA = "Officials said more than 50 people were injured and about 100 protesters marched on 14 March 2026 at 10:30, " +
	"while 15% of shops closed and damage reached $5 million near the central station. Le bilan fait état de 12 blessés."
const benchB = "Officials said 41 people were injured and 108 protesters marched on 2026-03-19 at 11:45, " +
	"while 32% of shops closed and damage reached $9 million near the central station. Le bilan fait état de 12 blessés."

// BenchmarkDetectDiscrepancies tracks the per-pair cost; the budget is well
// under 1 ms for texts of this size.
func BenchmarkDetectDiscrepancies(b *testing.B) {
	b.ReportAllocs()
	for range b.N {
		if len(DetectDiscrepancies(benchA, benchB, DiscrepancyConfig{})) == 0 {
			b.Fatal("no discrepancy")
		}
	}
}

// FuzzDetectDiscrepancies checks the structural contract on arbitrary input:
// no panic, slots sorted and disjoint inside the text, and the spans of every
// discrepancy valid in their own text.
func FuzzDetectDiscrepancies(f *testing.F) {
	for _, s := range []string{benchA, benchB, "", "\xff12 345,6 ٫7", "March 14, 2026 at 3 pm", "between 10 and", "$-5 to ~7%"} {
		f.Add(s, benchB)
	}
	f.Fuzz(func(t *testing.T, a, b string) {
		for _, text := range []string{a, b} {
			prev := 0
			for _, s := range ExtractSlots(text, DiscrepancyConfig{}) {
				if s.Span.Start < prev || s.Span.End <= s.Span.Start || s.Span.End > len(text) {
					t.Fatalf("bad span %+v in %q (previous end %d)", s.Span, text, prev)
				}
				prev = s.Span.End
			}
		}
		for _, d := range DetectDiscrepancies(a, b, DiscrepancyConfig{}) {
			if d.SpanA.End > len(a) || d.SpanB.End > len(b) || d.ContextSimilarity < 0 || d.ContextSimilarity > 1 {
				t.Fatalf("bad discrepancy %+v", d)
			}
		}
	})
}

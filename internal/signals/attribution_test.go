package signals

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

// describe renders an attribution through its spans, so a row checks that
// MentionSpan and QuoteSpan cover the right bytes of Title + "\n" + LeadText.
func describe(text string, a SourceAttribution) string {
	s := string(a.Kind)
	if a.MentionSpan != nil {
		if got := text[a.MentionSpan.Start:a.MentionSpan.End]; got != a.SpeakerRaw {
			s += fmt.Sprintf(" [mention span %q != speaker_raw %q]", got, a.SpeakerRaw)
		}
		s += fmt.Sprintf(" %s=%q %s:%s", a.Speaker, a.SpeakerRaw, a.CueLanguage, a.Cue)
	}
	if a.QuoteSpan != nil {
		s += fmt.Sprintf(" quote=%q", text[a.QuoteSpan.Start:a.QuoteSpan.End])
	}
	return s
}

// TestExtractAttributions owns the cue, speaker and quote rules in the five
// languages, with the spans each attribution reports.
func TestExtractAttributions(t *testing.T) {
	for _, tc := range []struct {
		name, title, lead string
		want              []string
	}{
		{
			name: "en quote spoken after it, reported source, generic noun",
			lead: `"We will rebuild every bridge," Governor Reed said on Monday. According to the Interior Ministry, 40 families left. Police said the road was closed.`,
			want: []string{
				`direct_quote governor reed="Governor Reed" en:said quote="We will rebuild every bridge,"`,
				`reported interior ministry="Interior Ministry" en:According to`,
				`reported police="Police" en:said`,
			},
		},
		{
			name:  "en quote introduced by a colon, title offsets",
			title: "Shelters stay open",
			lead:  `Reed said in a statement: "The shelters stay open tonight." The minister told reporters the plan was ready.`,
			want: []string{
				`direct_quote reed="Reed" en:said quote="The shelters stay open tonight."`,
				`reported minister="minister" en:told`,
			},
		},
		{
			name: "fr guillemets, inverted verb, elision",
			lead: `« Nous rouvrirons les routes », a déclaré le ministre de l'Intérieur. Selon la préfecture, 12 familles ont été évacuées.`,
			want: []string{
				`direct_quote ministre de l interieur="ministre de l'Intérieur" fr:a déclaré quote=" Nous rouvrirons les routes "`,
				`reported prefecture="préfecture" fr:Selon`,
			},
		},
		{
			name: "es según and a role word before a name",
			lead: `Según fuentes policiales, el puente cayó. "Trabajamos sin descanso", dijo la alcaldesa Ana Ruiz.`,
			want: []string{
				`reported fuentes="fuentes" es:Según`,
				`direct_quote alcaldesa ana ruiz="alcaldesa Ana Ruiz" es:dijo quote="Trabajamos sin descanso"`,
			},
		},
		{
			name: "de laut and low-high quotes",
			lead: `Laut Polizei wurden 40 Familien evakuiert. „Wir bauen alles wieder auf“, sagte Bürgermeister Klaus Weber.`,
			want: []string{
				`reported polizei="Polizei" de:Laut`,
				`direct_quote burgermeister klaus weber="Bürgermeister Klaus Weber" de:sagte quote="Wir bauen alles wieder auf"`,
			},
		},
		{
			name: "ar verb first with a conjunction, حسب, normalized speaker",
			lead: `وقال وزير الداخلية في بيان: «سنعيد فتح الطرق خلال يومين». وحسب مصادر محلية، غادرت 40 عائلة. وأعلنت الوزارة أن الطريق مغلق.`,
			want: []string{
				`direct_quote وزير داخليه="وزير الداخلية" ar:وقال quote="سنعيد فتح الطرق خلال يومين"`,
				`reported مصادر محليه="مصادر محلية" ar:وحسب`,
				`reported وزاره="الوزارة" ar:وأعلنت`,
			},
		},
		{
			name: "no speaker: pronoun, time word, mid-sentence said, scare quote, unclosed quote",
			lead: `He said nothing. Am Montag sagte der Minister nichts. The report said Monday the so-called "reform" stalled. "Unclosed words here`,
			want: nil,
		},
		{
			name: "an unattributed quote still counts",
			lead: `Officials said the plan was "already under way" in Northvale.`,
			want: []string{
				`reported officials="Officials" en:said`,
				`direct_quote quote="already under way"`,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := tc.title + "\n" + tc.lead
			var got []string
			for _, a := range ExtractAttributions(tc.title, tc.lead) {
				got = append(got, describe(text, a))
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("ExtractAttributions =\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(tc.want, "\n  "))
			}
		})
	}
}

// TestArabicAnchorKeys owns the Arabic normalization behind anchors: every
// spelling of a group (tashkeel, tatweel, alef, teh marbuta and alef maksura
// variants, proclitic chains) gives one key, distinct groups give distinct
// keys, and function words give none.
func TestArabicAnchorKeys(t *testing.T) {
	groups := [][]string{
		{"مجلس", "المجلس", "والمجلس", "بالمجلس", "للمجلس", "فالمجلس", "المَجْلِس"},
		{"بيروت", "ببيروت", "وبيروت", "لبيروت", "البيروت"},
		{"وزارة", "الوزارة", "والوزارة", "بوزارة", "وزاره"},
		{"الحكومة", "حكومة", "حكومه", "للحكومة", "الحُكُومَةُ", "الحكـــومة"},
		{"إبراهيم", "ابراهيم", "أبراهيم", "إبراهيـم"},
		{"مستشفى", "المستشفى", "مستشفي", "بالمستشفى"},
		{"ٱلمدينة", "المدينة", "مدينة", "بالمدينة"},
		{"فوز"},
		{"بحر"},
	}
	seen := map[string]int{}
	for g, words := range groups {
		want := arabicKey(words[0])
		if want == "" {
			t.Fatalf("%q has no key", words[0])
		}
		if other, dup := seen[want]; dup {
			t.Errorf("groups %v and %v share key %q", groups[other], words, want)
		}
		seen[want] = g
		for _, w := range words[1:] {
			if got := arabicKey(w); got != want {
				t.Errorf("arabicKey(%q) = %q, want %q like %q", w, got, want, words[0])
			}
		}
	}
	for _, w := range []string{"إلى", "الى", "على", "وقال", "أنّ", "في"} {
		if got := arabicKey(w); got != "" {
			t.Errorf("arabicKey(%q) = %q, want no key for a function word", w, got)
		}
	}
}

// TestArabicAnchorsJoinOutlets owns the Arabic anchor overlap in Evaluate: two
// Arabic outlets spelling the same entities differently join on anchors below
// the cosine threshold, other entities do not, and an Arabic record compared
// with an English one scores on its numbers alone.
func TestArabicAnchorsJoinOutlets(t *testing.T) {
	first := doc{id: "ar-a", emitter: "Outlet A", lang: "ar", at: t0, vec: ref(),
		title: "وصول وزير الخارجية إلى بيروت",
		lead:  "التقى الوزير برئيس الحكومة اللبنانية في العاصمة بيروت لبحث المساعدات."}
	same := doc{id: "ar-b", emitter: "Outlet B", lang: "ar", at: t0.Add(time.Hour), vec: vec(0, 0.82),
		title: "وَزِيرُ الخارجيّة يصل الى ببيروت",
		lead:  "وأكدت وزارة الخارجية أن الوزير سيلتقي رئيسَ الحكومةِ اللبنانيه في بيروت لبحث المساعدات."}
	other := same
	other.title, other.lead = "وصول وفد تجاري إلى القاهرة", "يلتقي الوفد رجال أعمال في العاصمة المصرية لبحث الاستثمارات."

	if got := mustEvaluate(t, same.record(), []Neighbor{first.in("")}, DefaultConfig()); got.MatchID != "ar-a" || got.Score <= got.Cosine {
		t.Errorf("same entities: match %q, score %v, cosine %v; want a join on ar-a lifted by anchors", got.MatchID, got.Score, got.Cosine)
	}
	if got := mustEvaluate(t, other.record(), []Neighbor{first.in("")}, DefaultConfig()); got.Relation != RelationBreakingNew {
		t.Errorf("other entities: relation %s, want breaking_new at cosine 0.82", got.Relation)
	}

	en := anchors(wireTitle, wireLead)
	got, ok := anchorOverlap(anchors(arTitle, arLead), en)
	want, _ := anchorOverlap(anchors("", "120"), en)
	if !ok || got != want {
		t.Errorf("Arabic against English overlap = %v, %v; want %v from its number alone", got, ok, want)
	}
}

// TestBuildReportAttributions owns how a report carries attributions: equal to
// ExtractAttributions of the record, byte-stable whatever the neighbor order,
// and absent when Config.Attributions is off.
func TestBuildReportAttributions(t *testing.T) {
	rec, neighbors := floodEvent(conflictingLead + ` "Shelters stay open tonight," Governor Reed said.`)
	got, err := BuildReport(context.Background(), rec, neighbors, DefaultConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := ExtractAttributions(rec.Title, rec.LeadText)
	if len(want) < 2 || got.QuotedCount != 1 || !slices.EqualFunc(got.AttributedSources, want, func(a, b SourceAttribution) bool {
		return describe(slotText(&rec), a) == describe(slotText(&rec), b)
	}) {
		t.Fatalf("report attributions %+v (quoted %d), want %+v with one quote", got.AttributedSources, got.QuotedCount, want)
	}
	js, _ := json.Marshal(got)
	rng := rand.New(rand.NewPCG(3, 4))
	for range 8 {
		rng.Shuffle(len(neighbors), func(i, j int) { neighbors[i], neighbors[j] = neighbors[j], neighbors[i] })
		again, _ := BuildReport(context.Background(), rec, neighbors, DefaultConfig(), nil)
		if b, _ := json.Marshal(again); string(b) != string(js) {
			t.Fatalf("repeated report changed:\n%s\nwant\n%s", b, js)
		}
	}

	cfg := DefaultConfig()
	cfg.Attributions = false
	off, _ := BuildReport(context.Background(), rec, neighbors, cfg, nil)
	if b, _ := json.Marshal(off); strings.Contains(string(b), "attributed_sources") || strings.Contains(string(b), "quoted_count") {
		t.Errorf("attributions off still serialized them: %s", b)
	}
}

// BenchmarkBuildReportWithAttributions is BenchmarkBuildReportWithDiscrepancies
// with quotes and attributions in the record, and fails above 1 ms per record.
func BenchmarkBuildReportWithAttributions(b *testing.B) {
	rec, neighbors := benchFixture()
	neighbors[3].LeadText += " " + benchA
	rec.Title = "Protest near the central station"
	rec.LeadText = benchB + ` "We will keep the station open," Mayor Chen said. According to the Transport Ministry, ` +
		`trains resume at noon. « Les trains repartent », a déclaré la préfecture. وقال وزير النقل: «ستعود القطارات ظهرا».`
	cfg := DefaultConfig()
	ctx := context.Background()
	if r, err := BuildReport(ctx, rec, neighbors, cfg, nil); err != nil || r.QuotedCount != 3 || len(r.AttributedSources) != 5 {
		b.Fatalf("fixture must carry 3 quotes and 5 attributions: %+v, %v", r.AttributedSources, err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := BuildReport(ctx, rec, neighbors, cfg, nil); err != nil {
			b.Fatal(err)
		}
	}
	perDoc := float64(b.Elapsed().Nanoseconds()) / float64(b.N) / 1e6
	b.ReportMetric(perDoc, "ms/doc")
	if perDoc >= 1 {
		b.Fatalf("%.3f ms/doc, want under 1 ms/doc", perDoc)
	}
}

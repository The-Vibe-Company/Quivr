package signals

import (
	"context"
	"encoding/json"
	"math"
	"math/rand/v2"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestSignalReportJSONGolden owns the wire contract: field names, order,
// omission rules and the schema version. A rename or reorder must show up
// here as a deliberate golden change (and a ReportSchemaVersion bump).
func TestSignalReportJSONGolden(t *testing.T) {
	full := SignalReport{
		SchemaVersion: ReportSchemaVersion,
		RecordID:      "r1",
		Signals: Result{
			Relation: RelationWireRelay, EventID: "e1", MatchID: "m1", Cosine: 0.5, Score: 0.75,
			CrossLanguage: true, SameEmitter: false, Containment: 0.25, Ratio: 0.5,
			IndependentEmitters: 3, EarliestRecordID: "m0", DistinctEmittersWindow: 2, Burst: true,
			Noise: NoiseSubstantive, NoiseScore: 1.5,
		},
		Framing: &FramingResult{Tone: ToneContested, Margin: 1.5, Language: "fr", Axes: []AxisScore{
			{ToneSupportive, 0.25, -1}, {ToneCritical, 0.5, 0}, {ToneNeutral, 0.125, -2}, {ToneContested, 0.75, 1.5},
		}},
		FramingStatus: FramingApplied,
	}
	const wantFull = `{"schema_version":1,"record_id":"r1","signals":{"relation":"wire_relay","event_id":"e1","match_id":"m1",` +
		`"cosine":0.5,"score":0.75,"cross_language":true,"same_emitter":false,"containment":0.25,"ratio":0.5,` +
		`"independent_emitters":3,"earliest_record_id":"m0","distinct_emitters_window":2,"burst":true,` +
		`"noise":"substantive","noise_score":1.5},` +
		`"framing":{"tone":"contested","margin":1.5,"language":"fr","axes":[` +
		`{"tone":"supportive","score":0.25,"raw_margin":-1},{"tone":"critical","score":0.5,"raw_margin":0},` +
		`{"tone":"neutral","score":0.125,"raw_margin":-2},{"tone":"contested","score":0.75,"raw_margin":1.5}]},` +
		`"framing_status":"applied"}`

	bare := SignalReport{SchemaVersion: ReportSchemaVersion, RecordID: "r2",
		Signals: Result{Relation: RelationBreakingNew, EventID: "r2", IndependentEmitters: 1, EarliestRecordID: "r2",
			DistinctEmittersWindow: 1, Noise: NoiseAgenda}}
	const wantBare = `{"schema_version":1,"record_id":"r2","signals":{"relation":"breaking_new","event_id":"r2",` +
		`"cosine":0,"score":0,"cross_language":false,"same_emitter":false,"containment":0,"ratio":0,` +
		`"independent_emitters":1,"earliest_record_id":"r2","distinct_emitters_window":1,"burst":false,` +
		`"noise":"agenda","noise_score":0}}`

	// The relay fields are optional: the two reports above stay byte-identical
	// to schema version 1 and only a relay that sets them mentions them.
	rewritten := SignalReport{SchemaVersion: ReportSchemaVersion, RecordID: "r3",
		Signals: Result{
			Relation: RelationRewrittenRelay, EventID: "e1", MatchID: "m1", Cosine: 0.75, Score: 0.875,
			CrossLanguage: true, Containment: 0.125, Ratio: 0.25, RelayKind: RelayKindRewritten, SentenceCoverage: 0.875,
			IndependentEmitters: 2, EarliestRecordID: "m1", DistinctEmittersWindow: 2,
			Noise: NoiseSubstantive, NoiseScore: 0.5,
		}}
	const wantRewritten = `{"schema_version":1,"record_id":"r3","signals":{"relation":"rewritten_relay","event_id":"e1","match_id":"m1",` +
		`"cosine":0.75,"score":0.875,"cross_language":true,"same_emitter":false,"containment":0.125,"ratio":0.25,` +
		`"relay_kind":"rewritten","sentence_coverage":0.875,` +
		`"independent_emitters":2,"earliest_record_id":"m1","distinct_emitters_window":2,"burst":false,` +
		`"noise":"substantive","noise_score":0.5}}`

	// Discrepancies are optional too; an unbounded interval side is null.
	differing := SignalReport{SchemaVersion: ReportSchemaVersion, RecordID: "r4", Signals: bare.Signals,
		ReferenceRecordID: "m0", Discrepancies: []Discrepancy{{
			Kind: KindNumeric, Unit: UnitCount, SpanA: Span{5, 17}, SpanB: Span{9, 11}, RawA: "50", RawB: "41",
			IntervalA: Interval{50, math.Inf(1)}, IntervalB: Interval{41, 41}, ContextSimilarity: 0.5,
		}}}
	const wantDiffering = `{"schema_version":1,"record_id":"r4","signals":{"relation":"breaking_new","event_id":"r2",` +
		`"cosine":0,"score":0,"cross_language":false,"same_emitter":false,"containment":0,"ratio":0,` +
		`"independent_emitters":1,"earliest_record_id":"r2","distinct_emitters_window":1,"burst":false,` +
		`"noise":"agenda","noise_score":0},"reference_record_id":"m0","discrepancies":[{"kind":"numeric","unit":"count",` +
		`"span_a":{"start":5,"end":17},"span_b":{"start":9,"end":11},"raw_a":"50","raw_b":"41",` +
		`"interval_a":{"low":50,"high":null},"interval_b":{"low":41,"high":41},"context_similarity":0.5}]}`

	// Attributions are optional and sit before the lead comparison.
	attributed := SignalReport{SchemaVersion: ReportSchemaVersion, RecordID: "r5", Signals: bare.Signals,
		AttributedSources: []SourceAttribution{
			{Kind: AttributionDirectQuote, Speaker: "governor reed", SpeakerRaw: "Governor Reed", Cue: "said", CueLanguage: "en",
				MentionSpan: &Span{40, 53}, QuoteSpan: &Span{2, 37}},
			{Kind: AttributionDirectQuote, QuoteSpan: &Span{70, 82}},
			{Kind: AttributionReported, Speaker: "police", SpeakerRaw: "police", Cue: "selon", CueLanguage: "fr", MentionSpan: &Span{90, 96}},
		},
		QuotedCount: 2, ReferenceRecordID: "m0"}
	const wantAttributed = `{"schema_version":1,"record_id":"r5","signals":{"relation":"breaking_new","event_id":"r2",` +
		`"cosine":0,"score":0,"cross_language":false,"same_emitter":false,"containment":0,"ratio":0,` +
		`"independent_emitters":1,"earliest_record_id":"r2","distinct_emitters_window":1,"burst":false,` +
		`"noise":"agenda","noise_score":0},"attributed_sources":[` +
		`{"kind":"direct_quote","speaker":"governor reed","speaker_raw":"Governor Reed","cue":"said","cue_language":"en",` +
		`"mention_span":{"start":40,"end":53},"quote_span":{"start":2,"end":37}},` +
		`{"kind":"direct_quote","quote_span":{"start":70,"end":82}},` +
		`{"kind":"reported","speaker":"police","speaker_raw":"police","cue":"selon","cue_language":"fr",` +
		`"mention_span":{"start":90,"end":96}}],"quoted_count":2,"reference_record_id":"m0"}`

	for name, tc := range map[string]struct {
		report SignalReport
		want   string
	}{
		"with match and framing":   {full, wantFull},
		"without match or framing": {bare, wantBare},
		"with a rewritten relay":   {rewritten, wantRewritten},
		"with discrepancies":       {differing, wantDiffering},
		"with attributions":        {attributed, wantAttributed},
	} {
		for run := range 3 {
			got, err := json.Marshal(tc.report)
			if err != nil {
				t.Fatalf("%s: Marshal: %v", name, err)
			}
			if string(got) != tc.want {
				t.Fatalf("%s: run %d JSON =\n%s\nwant\n%s", name, run, got, tc.want)
			}
		}
	}

	for want, report := range map[string]SignalReport{wantFull: full, wantRewritten: rewritten, wantDiffering: differing, wantAttributed: attributed} {
		var back SignalReport
		if err := json.Unmarshal([]byte(want), &back); err != nil || !reflect.DeepEqual(back, report) {
			t.Errorf("round trip = %+v, %v; want the original report", back, err)
		}
	}
}

// TestBuildReport owns the composition: Evaluate output plus optional framing,
// and graceful degradation to the pure CPU report on every framing failure.
func TestBuildReport(t *testing.T) {
	rec := framingRecord()
	neighbors := []Neighbor{{Record: Record{ID: "n1", Title: ownTitle, LeadText: ownLead, Language: "en",
		PublishedAt: t0.Add(-10 * time.Minute), Emitter: "emitter-b", Vector: ref()}}}
	cfg := DefaultConfig()
	want, err := Evaluate(rec, neighbors, cfg)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("no framer is the pure report", func(t *testing.T) {
		got, err := BuildReport(context.Background(), rec, neighbors, cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got.SchemaVersion != ReportSchemaVersion || got.RecordID != "r1" || got.Signals != want || got.Framing != nil || got.FramingStatus != "" {
			t.Errorf("report = %+v, want Evaluate's result and no framing", got)
		}
		js, _ := json.Marshal(got)
		if strings.Contains(string(js), "framing") {
			t.Errorf("JSON mentions framing without a framer: %s", js)
		}
	})

	t.Run("framing applied", func(t *testing.T) {
		stub := newStub(t, answer([4]float64{-1, 2, 0, 1}))
		got, err := BuildReport(context.Background(), rec, neighbors, cfg, newFramer(t, stub.URL))
		if err != nil {
			t.Fatal(err)
		}
		if got.Signals != want || got.FramingStatus != FramingApplied || got.Framing == nil || got.Framing.Tone != ToneCritical {
			t.Errorf("report = %+v, want Evaluate's result and a critical framing", got)
		}
	})

	degraded := map[string]struct {
		respond func(http.ResponseWriter, *http.Request)
		want    FramingStatus
	}{
		"server error":   {status(503), FramingUnavailable},
		"bad token":      {status(401), FramingUnauthorized},
		"refused":        {status(400), FramingRejected},
		"malformed body": {raw(`{"data":[]}`), FramingInvalidAnswer},
	}
	for name, tc := range degraded {
		t.Run("degrades on "+name, func(t *testing.T) {
			stub := newStub(t, tc.respond)
			got, err := BuildReport(context.Background(), rec, neighbors, cfg, newFramer(t, stub.URL))
			if err != nil {
				t.Fatalf("a framing failure must not fail the report: %v", err)
			}
			if got.Signals != want || got.Framing != nil || got.FramingStatus != tc.want {
				t.Errorf("report = %+v, want Evaluate's result, no framing, status %q", got, tc.want)
			}
		})
	}

	t.Run("record with no text is rejected framing, not a failure", func(t *testing.T) {
		stub := newStub(t, answer([4]float64{}))
		empty := rec
		empty.Title, empty.LeadText = "", ""
		got, err := BuildReport(context.Background(), empty, nil, cfg, newFramer(t, stub.URL))
		if err != nil || got.FramingStatus != FramingRejected || got.Framing != nil {
			t.Errorf("report = %+v, err %v; want status rejected and no framing", got, err)
		}
	})

	t.Run("invalid record or config still errors", func(t *testing.T) {
		stub := newStub(t, answer([4]float64{}))
		bad := rec
		bad.ID = ""
		if _, err := BuildReport(context.Background(), bad, nil, cfg, newFramer(t, stub.URL)); err == nil {
			t.Error("invalid record: want an error")
		}
		if stub.method != "" {
			t.Error("an invalid record must not reach the endpoint")
		}
		if _, err := BuildReport(context.Background(), rec, nil, Config{}, nil); err == nil {
			t.Error("invalid config: want an error")
		}
	})
}

// TestReportCarriesOnlyObservableFacts guards the package's hard rule: no truth,
// credibility, accuracy, reliability or bias verdict in any serialized name,
// tone value, attribution or built-in prompt.
func TestReportCarriesOnlyObservableFacts(t *testing.T) {
	forbidden := []string{"truth", "veracity", "credib", "accura", "reliab", "bias", "fake", "false", "misinform", "trust"}
	var texts []string
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, e := range x {
				texts = append(texts, k)
				walk(e)
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		case string:
			texts = append(texts, x)
		}
	}
	stub := newStub(t, answer([4]float64{1, 2, 3, 4}))
	rec, neighbors := floodEvent(conflictingLead + ` "Shelters stay open tonight," Governor Reed said.`)
	report, err := BuildReport(context.Background(), rec, neighbors, DefaultConfig(), newFramer(t, stub.URL))
	if err != nil || report.Framing == nil || len(report.Discrepancies) == 0 || report.QuotedCount == 0 ||
		!slices.ContainsFunc(report.AttributedSources, func(a SourceAttribution) bool { return a.Kind == AttributionReported }) {
		t.Fatalf("BuildReport must carry framing, discrepancies, a quote and a reported source: %+v, %v", report, err)
	}
	js, _ := json.Marshal(report)
	var generic any
	if err := json.Unmarshal(js, &generic); err != nil {
		t.Fatal(err)
	}
	walk(generic)
	texts = append(texts, DefaultFramingInstruction)
	for _, p := range DefaultFramingPrompts() {
		texts = append(texts, p.Supportive, p.Critical, p.Neutral, p.Contested)
	}
	for _, text := range texts {
		for _, word := range forbidden {
			if strings.Contains(strings.ToLower(text), word) {
				t.Errorf("%q contains %q: signals must stay observable facts, never a verdict", text, word)
			}
		}
	}
}

const (
	floodLeadText   = "Rising water forced 40 families out of Northvale overnight on 14 March, and Governor Reed declared a state of emergency."
	conflictingLead = "Rising water forced 12 families out of Northvale overnight on 15 March, as Governor Reed declared an emergency."
	consistentLead  = "Rising water forced more than 20 families out of Northvale overnight on 14 March, as Governor Reed declared an emergency."
)

// floodEvent is an event whose lead (earliest record) is not the incoming
// record's best match, followed by an incoming record from a third emitter
// with the given lead text.
func floodEvent(lead string) (Record, []Neighbor) {
	first := doc{id: "lead", emitter: "Agency A", lang: "en", title: floodTitle, lead: floodLeadText, at: t0, vec: vec(0, 0.9)}
	best := doc{id: "match", emitter: "Daily Ledger", lang: "en", title: "Governor Reed declares emergency in Northvale",
		lead: "Officials in the river basin said shelters opened across the region as the water kept rising.",
		at:   t0.Add(30 * time.Minute), vec: ref()}
	rec := doc{id: "rec", emitter: "Morning Post", lang: "en", title: floodAltT, lead: lead, at: t0.Add(time.Hour), vec: ref()}
	return rec.record(), []Neighbor{best.in("lead"), first.in("")}
}

// TestBuildReportDiscrepancies owns when a report compares slots with the
// event lead, which record that lead is, and the exact discrepancies.
func TestBuildReportDiscrepancies(t *testing.T) {
	report := func(t *testing.T, rec Record, neighbors []Neighbor, cfg Config) SignalReport {
		t.Helper()
		r, err := BuildReport(context.Background(), rec, neighbors, cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	t.Run("conflicting figures and dates against the lead", func(t *testing.T) {
		rec, neighbors := floodEvent(conflictingLead)
		got := report(t, rec, neighbors, DefaultConfig())
		if got.Signals.Relation != RelationIndependentCorroboration || got.Signals.MatchID != "match" {
			t.Fatalf("fixture must corroborate via a non-lead match: %+v", got.Signals)
		}
		js, _ := json.Marshal(got)
		const want = `,"reference_record_id":"lead","discrepancies":[` +
			`{"kind":"numeric","unit":"count","span_a":{"start":73,"end":75},"span_b":{"start":77,"end":79},` +
			`"raw_a":"12","raw_b":"40","interval_a":{"low":12,"high":12},"interval_b":{"low":40,"high":40},` +
			`"context_similarity":0.8666666666666667},` +
			`{"kind":"date","unit":"date","span_a":{"start":115,"end":123},"span_b":{"start":119,"end":127},` +
			`"raw_a":"15 March","raw_b":"14 March","interval_a":{"low":75,"high":75},"interval_b":{"low":74,"high":74},` +
			`"context_similarity":0.6111111111111112}]}`
		if !strings.HasSuffix(string(js), want) {
			t.Fatalf("report JSON =\n%s\nwant suffix\n%s", js, want)
		}
		// Spans index Title + "\n" + LeadText of each side.
		a, b := rec.Title+"\n"+rec.LeadText, neighbors[1].Title+"\n"+neighbors[1].LeadText
		for _, d := range got.Discrepancies {
			if a[d.SpanA.Start:d.SpanA.End] != d.RawA || b[d.SpanB.Start:d.SpanB.End] != d.RawB {
				t.Errorf("spans %+v / %+v do not cover %q / %q", d.SpanA, d.SpanB, d.RawA, d.RawB)
			}
		}

		// Neighbor order never changes the bytes.
		rng := rand.New(rand.NewPCG(1, 2))
		for range 8 {
			rng.Shuffle(len(neighbors), func(i, j int) { neighbors[i], neighbors[j] = neighbors[j], neighbors[i] })
			again, _ := json.Marshal(report(t, rec, neighbors, DefaultConfig()))
			if string(again) != string(js) {
				t.Fatalf("shuffled neighbors changed the report:\n%s\nwant\n%s", again, js)
			}
		}
	})

	t.Run("approximate but consistent figures are compared and agree", func(t *testing.T) {
		rec, neighbors := floodEvent(consistentLead)
		got := report(t, rec, neighbors, DefaultConfig())
		if got.ReferenceRecordID != "lead" || got.Discrepancies != nil {
			t.Errorf("reference %q, discrepancies %+v; want lead and none for more than 20 vs 40", got.ReferenceRecordID, got.Discrepancies)
		}
	})

	skipped := map[string]struct {
		mutate func(rec *Record, neighbors []Neighbor) []Neighbor
		cfg    func(*Config)
		want   Relation
	}{
		"verbatim wire relay": {
			mutate: func(rec *Record, n []Neighbor) []Neighbor {
				n[0].Title, n[0].LeadText = rec.Title, rec.LeadText
				return n
			},
			want: RelationWireRelay,
		},
		"same-emitter repost": {
			mutate: func(rec *Record, n []Neighbor) []Neighbor {
				n[0].Title, n[0].LeadText, n[0].Emitter = rec.Title, rec.LeadText, rec.Emitter
				return n
			},
			want: RelationSameEmitterRepost,
		},
		"breaking news": {
			mutate: func(*Record, []Neighbor) []Neighbor { return nil },
			want:   RelationBreakingNew,
		},
		"discrepancies disabled": {
			mutate: func(_ *Record, n []Neighbor) []Neighbor { return n },
			cfg:    func(c *Config) { c.Discrepancies = false },
			want:   RelationIndependentCorroboration,
		},
	}
	for name, tc := range skipped {
		t.Run("skips "+name, func(t *testing.T) {
			rec, neighbors := floodEvent(conflictingLead)
			neighbors = tc.mutate(&rec, neighbors)
			cfg := DefaultConfig()
			if tc.cfg != nil {
				tc.cfg(&cfg)
			}
			got := report(t, rec, neighbors, cfg)
			if got.Signals.Relation != tc.want || got.ReferenceRecordID != "" || got.Discrepancies != nil {
				t.Errorf("relation %s, reference %q, discrepancies %+v; want %s and no comparison",
					got.Signals.Relation, got.ReferenceRecordID, got.Discrepancies, tc.want)
			}
			if js, _ := json.Marshal(got); strings.Contains(string(js), "discrepancies") || strings.Contains(string(js), "reference_record_id") {
				t.Errorf("JSON mentions the comparison: %s", js)
			}
		})
	}

	t.Run("a same-emitter update is compared", func(t *testing.T) {
		rec, neighbors := floodEvent(conflictingLead)
		rec.Emitter = neighbors[1].Emitter
		neighbors = neighbors[1:]
		got := report(t, rec, neighbors, DefaultConfig())
		if got.Signals.Relation != RelationUpdate || got.ReferenceRecordID != "lead" || len(got.Discrepancies) != 2 {
			t.Errorf("relation %s, reference %q, %d discrepancies; want update against lead with 2",
				got.Signals.Relation, got.ReferenceRecordID, len(got.Discrepancies))
		}
	})
}

// BenchmarkBuildReportWithDiscrepancies is BenchmarkEvaluateSignals through
// BuildReport with numbers and dates in the record and its event lead, and
// fails above 1 ms per record.
func BenchmarkBuildReportWithDiscrepancies(b *testing.B) {
	rec, neighbors := benchFixture()
	neighbors[3].LeadText += " " + benchA // n003 leads evt-3
	// Own wording, so the record corroborates evt-3 instead of relaying it.
	rec.Title, rec.LeadText = "Protest near the central station", benchB
	cfg := DefaultConfig()
	ctx := context.Background()
	if r, err := BuildReport(ctx, rec, neighbors, cfg, nil); err != nil || r.ReferenceRecordID != "n003" || len(r.Discrepancies) == 0 {
		b.Fatalf("fixture must compare with n003 and differ: %+v, %v", r, err)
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

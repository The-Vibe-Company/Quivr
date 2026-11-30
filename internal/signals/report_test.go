package signals

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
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

	for name, tc := range map[string]struct {
		report SignalReport
		want   string
	}{
		"with match and framing":   {full, wantFull},
		"without match or framing": {bare, wantBare},
		"with a rewritten relay":   {rewritten, wantRewritten},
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

	for want, report := range map[string]SignalReport{wantFull: full, wantRewritten: rewritten} {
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
// tone value or built-in prompt.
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
	report, err := BuildReport(context.Background(), framingRecord(), nil, DefaultConfig(), newFramer(t, stub.URL))
	if err != nil || report.Framing == nil {
		t.Fatalf("BuildReport: %+v, %v", report, err)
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

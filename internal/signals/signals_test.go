package signals

import (
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 3, 10, 9, 0, 0, 0, time.UTC)

const (
	wireTitle = "Regional council approves new transit budget"
	wireLead  = "The Riverside regional council voted on Tuesday to approve a transit budget of 120 million for the next five years, funding two new tram lines and the renewal of the bus fleet across the northern districts."
	wireTrim  = "The Riverside regional council voted on Tuesday to approve a transit budget of 120 million for the next five years"
	fullLead  = wireLead + " The vote passed 9 to 4 after a three-hour debate, and construction of the first line is due to begin next spring."
	flashT    = "Council approves transit budget"
	flashLead = "Riverside council approves transit budget, details to follow."
	ownTitle  = "Riverside backs five-year public transport plan"
	ownLead   = "Councillors in Riverside backed a spending plan for public transport on Tuesday, including new tram routes and replacement buses for northern neighbourhoods."

	frTitle = "Le conseil régional de Riverside approuve le budget des transports"
	frLead  = "Le conseil de Riverside a voté mardi un budget de 120 millions pour cinq ans afin de financer deux lignes de tramway."
	esTitle = "El consejo regional de Riverside aprueba el nuevo presupuesto de transporte"
	esLead  = "El consejo de Riverside votó el martes un presupuesto de 120 millones para cinco años destinado a dos nuevas líneas de tranvía."
	arTitle = "مجلس المنطقة يوافق على ميزانية النقل الجديدة"
	arLead  = "صوّت المجلس الإقليمي في ريفرسايد يوم الثلاثاء على ميزانية نقل بقيمة 120 مليونا لخمس سنوات لتمويل خطين جديدين للترام."

	floodTitle = "Floods hit Northvale as Governor Reed declares emergency"
	floodLead  = "Rising water forced 40 families out of Northvale overnight, and Governor Reed declared a state of emergency for the river basin."
	fireTitle  = "Wildfire reaches Eastbrook as Mayor Chen orders curfew"
	fireLead   = "Strong winds pushed the blaze toward Eastbrook overnight, and Mayor Chen ordered a curfew while 25 households were moved to shelters."
	floodAltT  = "Northvale flooding: Governor Reed declares emergency"
	floodAltL  = "About 40 families left Northvale overnight as the river rose; Governor Reed declared an emergency."
)

const dim = 8

// vec returns a unit vector whose cosine with vec(0, 1) is c when axis is 0, and
// 0 with any vector on another axis.
func vec(axis int, c float64) []float32 {
	v := make([]float32, dim)
	v[axis] = float32(c)
	v[(axis+1)%dim] = float32(math.Sqrt(1 - c*c))
	return v
}

func ref() []float32 { return vec(0, 1) }

type doc struct {
	id, emitter, channel, lang, title, lead string
	at                                      time.Time
	vec                                     []float32
}

func (d doc) record() Record {
	return Record{ID: d.id, Title: d.title, LeadText: d.lead, Language: d.lang, PublishedAt: d.at,
		Emitter: d.emitter, Channel: d.channel, Vector: d.vec}
}

func (d doc) in(event string) Neighbor { return Neighbor{Record: d.record(), EventID: event} }

func mustEvaluate(t *testing.T, rec Record, neighbors []Neighbor, cfg Config) Result {
	t.Helper()
	res, err := Evaluate(rec, neighbors, cfg)
	if err != nil {
		t.Fatalf("Evaluate(%s) error: %v", rec.ID, err)
	}
	return res
}

func TestEvaluate(t *testing.T) {
	agencyA := doc{id: "a-app", emitter: "Agency A", channel: "app", lang: "en", title: wireTitle, lead: wireLead, at: t0, vec: ref()}
	agencySocial := doc{id: "a-social", emitter: "Agency A", channel: "social", lang: "en", title: wireTitle, lead: wireTrim, at: t0.Add(5 * time.Minute), vec: ref()}
	otherOwn := doc{id: "b-own", emitter: "Daily Ledger", channel: "web", lang: "en", title: ownTitle, lead: ownLead, at: t0.Add(10 * time.Minute), vec: ref()}
	in := func(d doc, mutate func(*doc)) doc { mutate(&d); return d }

	tests := []struct {
		name      string
		cfg       func(*Config)
		rec       doc
		neighbors []Neighbor
		relation  Relation
		event     string
		match     string
		emitters  int
		earliest  string
		cross     bool
	}{
		{
			name:     "breaking_new without neighbors",
			rec:      in(agencyA, func(d *doc) { d.id = "n1" }),
			relation: RelationBreakingNew, event: "n1", emitters: 1, earliest: "n1",
		},
		{
			name: "breaking_new when the neighbor is below threshold",
			rec:  in(agencyA, func(d *doc) { d.id = "n1"; d.emitter = "Daily Ledger"; d.vec = vec(0, 0.5) }),
			neighbors: []Neighbor{
				in(agencyA, func(d *doc) { d.lead = ownLead }).in(""),
			},
			relation: RelationBreakingNew, event: "n1", emitters: 1, earliest: "n1",
		},
		{
			name: "update: same emitter, flash then full story",
			rec: in(agencyA, func(d *doc) {
				d.id, d.channel, d.lead, d.at, d.vec = "full", "web", fullLead, t0.Add(40*time.Minute), vec(0, 0.92)
			}),
			neighbors: []Neighbor{in(agencyA, func(d *doc) { d.id, d.title, d.lead = "flash", flashT, flashLead }).in("")},
			relation:  RelationUpdate, event: "flash", match: "flash", emitters: 1, earliest: "flash",
		},
		{
			name:      "wire_relay: verbatim copy by another emitter",
			rec:       in(agencyA, func(d *doc) { d.id, d.emitter, d.at = "copy", "Daily Ledger", t0.Add(20*time.Minute) }),
			neighbors: []Neighbor{agencyA.in("")},
			relation:  RelationWireRelay, event: "a-app", match: "a-app", emitters: 2, earliest: "a-app",
		},
		{
			name: "wire_relay: trimmed copy by another emitter",
			rec: in(agencyA, func(d *doc) {
				d.id, d.emitter, d.lead, d.at, d.vec = "trim", "Daily Ledger", wireTrim, t0.Add(20*time.Minute), vec(0, 0.97)
			}),
			neighbors: []Neighbor{agencyA.in("")},
			relation:  RelationWireRelay, event: "a-app", match: "a-app", emitters: 2, earliest: "a-app",
		},
		{
			name:      "same emitter precedence off: a verbatim self-copy reads as a relay",
			cfg:       func(c *Config) { c.SameEmitterPrecedence = false },
			rec:       in(agencyA, func(d *doc) { d.id, d.channel, d.at = "copy", "regional", t0.Add(20*time.Minute) }),
			neighbors: []Neighbor{agencyA.in("")},
			relation:  RelationWireRelay, event: "a-app", match: "a-app", emitters: 1, earliest: "a-app",
		},
		{
			name: "same_emitter_repost: app, social and regional channels count once",
			rec: in(agencyA, func(d *doc) {
				d.id, d.channel, d.emitter, d.at = "a-regional", "regional", " AGENCY A ", t0.Add(30*time.Minute)
			}),
			neighbors: []Neighbor{agencyA.in(""), agencySocial.in("a-app")},
			relation:  RelationSameEmitterRepost, event: "a-app", match: "a-app", emitters: 1, earliest: "a-app",
		},
		{
			name: "same_emitter_repost with one independent emitter in the event",
			rec:  in(agencyA, func(d *doc) { d.id, d.channel, d.at = "a-regional", "regional", t0.Add(30*time.Minute) }),
			neighbors: []Neighbor{
				agencyA.in(""), agencySocial.in("a-app"), otherOwn.in("a-app"),
			},
			relation: RelationSameEmitterRepost, event: "a-app", match: "a-app", emitters: 2, earliest: "a-app",
		},
		{
			name:      "independent_corroboration: same language, own words",
			rec:       in(otherOwn, func(d *doc) { d.id, d.vec = "own", vec(0, 0.93) }),
			neighbors: []Neighbor{agencyA.in("")},
			relation:  RelationIndependentCorroboration, event: "a-app", match: "a-app", emitters: 2, earliest: "a-app",
		},
		{
			name: "independent_corroboration: French against English",
			rec: in(otherOwn, func(d *doc) {
				d.id, d.lang, d.title, d.lead, d.vec = "fr", "fr-FR", frTitle, frLead, vec(0, 0.80)
			}),
			neighbors: []Neighbor{agencyA.in("")},
			relation:  RelationIndependentCorroboration, event: "a-app", match: "a-app", emitters: 2, earliest: "a-app", cross: true,
		},
		{
			name: "independent_corroboration: Spanish against English",
			rec: in(otherOwn, func(d *doc) {
				d.id, d.lang, d.title, d.lead, d.vec = "es", "es", esTitle, esLead, vec(0, 0.80)
			}),
			neighbors: []Neighbor{agencyA.in("")},
			relation:  RelationIndependentCorroboration, event: "a-app", match: "a-app", emitters: 2, earliest: "a-app", cross: true,
		},
		{
			name: "independent_corroboration: Arabic against English",
			rec: in(otherOwn, func(d *doc) {
				d.id, d.lang, d.title, d.lead, d.vec = "ar", "ar", arTitle, arLead, vec(0, 0.80)
			}),
			neighbors: []Neighbor{agencyA.in("")},
			relation:  RelationIndependentCorroboration, event: "a-app", match: "a-app", emitters: 2, earliest: "a-app", cross: true,
		},
		{
			name: "independent_corroboration: English against Arabic",
			rec:  in(otherOwn, func(d *doc) { d.id, d.title, d.lead, d.vec = "en", wireTitle, wireLead, vec(0, 0.80) }),
			neighbors: []Neighbor{
				in(agencyA, func(d *doc) { d.id, d.lang, d.title, d.lead = "ar-first", "ar", arTitle, arLead }).in(""),
			},
			relation: RelationIndependentCorroboration, event: "ar-first", match: "ar-first", emitters: 2, earliest: "ar-first", cross: true,
		},
		{
			name: "language threshold: cosine 0.79 does not join within one language",
			rec:  in(otherOwn, func(d *doc) { d.id, d.vec = "own", vec(0, 0.79) }),
			neighbors: []Neighbor{
				agencyA.in(""),
			},
			relation: RelationBreakingNew, event: "own", emitters: 1, earliest: "own",
		},
		{
			name: "language threshold: the same cosine joins across languages",
			rec:  in(otherOwn, func(d *doc) { d.id, d.lang, d.vec = "own", "fr", vec(0, 0.79) }),
			neighbors: []Neighbor{
				agencyA.in(""),
			},
			relation: RelationIndependentCorroboration, event: "a-app", match: "a-app", emitters: 2, earliest: "a-app", cross: true,
		},
		{
			name: "language threshold: an unknown language takes the stricter threshold",
			rec:  in(otherOwn, func(d *doc) { d.id, d.lang, d.vec = "own", "", vec(0, 0.79) }),
			neighbors: []Neighbor{
				agencyA.in(""),
			},
			relation: RelationBreakingNew, event: "own", emitters: 1, earliest: "own",
		},
		{
			name: "same-day twin: similar template, different names and numbers stay separate",
			rec:  doc{id: "fire", emitter: "Daily Ledger", lang: "en", title: fireTitle, lead: fireLead, at: t0.Add(2 * time.Hour), vec: vec(0, 0.88)},
			neighbors: []Neighbor{
				doc{id: "flood", emitter: "Agency A", lang: "en", title: floodTitle, lead: floodLead, at: t0, vec: ref()}.in(""),
			},
			relation: RelationBreakingNew, event: "fire", emitters: 1, earliest: "fire",
		},
		{
			name: "same-day twin control: the same cosine joins when names and numbers overlap",
			rec:  doc{id: "flood-2", emitter: "Daily Ledger", lang: "en", title: floodAltT, lead: floodAltL, at: t0.Add(2 * time.Hour), vec: vec(0, 0.88)},
			neighbors: []Neighbor{
				doc{id: "flood", emitter: "Agency A", lang: "en", title: floodTitle, lead: floodLead, at: t0, vec: ref()}.in(""),
			},
			relation: RelationIndependentCorroboration, event: "flood", match: "flood", emitters: 2, earliest: "flood",
		},
		{
			name:      "window: a neighbor older than 72h is ignored",
			rec:       in(otherOwn, func(d *doc) { d.id, d.at = "late", t0.Add(72*time.Hour+time.Minute) }),
			neighbors: []Neighbor{agencyA.in("")},
			relation:  RelationBreakingNew, event: "late", emitters: 1, earliest: "late",
		},
		{
			name:      "window: a neighbor 72h old is kept",
			rec:       in(otherOwn, func(d *doc) { d.id, d.vec, d.at = "late", vec(0, 0.93), t0.Add(72*time.Hour) }),
			neighbors: []Neighbor{agencyA.in("")},
			relation:  RelationIndependentCorroboration, event: "a-app", match: "a-app", emitters: 2, earliest: "a-app",
		},
		{
			name:      "chronology: a late arrival published first becomes the earliest record",
			rec:       in(agencyA, func(d *doc) { d.id, d.emitter, d.at = "scoop", "Daily Ledger", t0.Add(-30*time.Minute) }),
			neighbors: []Neighbor{agencyA.in("")},
			relation:  RelationWireRelay, event: "a-app", match: "a-app", emitters: 2, earliest: "scoop",
		},
		{
			name:      "re-evaluating a committed record ignores its own copy",
			rec:       in(agencyA, func(d *doc) { d.id, d.emitter = "copy", "Daily Ledger" }),
			neighbors: []Neighbor{agencyA.in(""), in(agencyA, func(d *doc) { d.id, d.emitter = "copy", "Daily Ledger" }).in("a-app")},
			relation:  RelationWireRelay, event: "a-app", match: "a-app", emitters: 2, earliest: "a-app",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			if tc.cfg != nil {
				tc.cfg(&cfg)
			}
			res := mustEvaluate(t, tc.rec.record(), tc.neighbors, cfg)
			if res.Relation != tc.relation || res.EventID != tc.event || res.MatchID != tc.match ||
				res.IndependentEmitters != tc.emitters || res.EarliestRecordID != tc.earliest || res.CrossLanguage != tc.cross {
				t.Errorf("record %s:\n got relation=%s event=%s match=%s emitters=%d earliest=%s cross=%v (cos=%.3f score=%.3f containment=%.3f ratio=%.3f)\nwant relation=%s event=%s match=%s emitters=%d earliest=%s cross=%v",
					tc.rec.id, res.Relation, res.EventID, res.MatchID, res.IndependentEmitters, res.EarliestRecordID, res.CrossLanguage,
					res.Cosine, res.Score, res.Containment, res.Ratio,
					tc.relation, tc.event, tc.match, tc.emitters, tc.earliest, tc.cross)
			}
		})
	}
}

func TestBurstVelocity(t *testing.T) {
	emitters := []string{"Em 1", "Em 2", "Em 3", "Em 4", "Em 5"}
	// cluster builds one event whose records come from the first n emitters, spaced
	// by step, plus duplicates of the first emitter on other channels that must
	// never count.
	cluster := func(n int, step time.Duration) (Record, []Neighbor) {
		var nbs []Neighbor
		for i := 0; i < n-1; i++ {
			d := doc{id: fmt.Sprintf("r%d", i), emitter: emitters[i], channel: "web", lang: "en", title: wireTitle, lead: wireLead,
				at: t0.Add(time.Duration(i) * step), vec: ref()}
			nbs = append(nbs, d.in("evt"))
		}
		for _, ch := range []string{"app", "social", "regional"} {
			nbs = append(nbs, doc{id: "dup-" + ch, emitter: emitters[0], channel: ch, lang: "en", title: wireTitle, lead: wireLead,
				at: t0.Add(time.Second), vec: ref()}.in("evt"))
		}
		last := doc{id: "last", emitter: emitters[n-1], channel: "web", lang: "en", title: wireTitle, lead: wireLead,
			at: t0.Add(time.Duration(n-1) * step), vec: ref()}
		return last.record(), nbs
	}
	tests := []struct {
		name       string
		emitters   int
		step       time.Duration
		minEmitter int
		window     int
		distinct   int
		burst      bool
	}{
		{"five emitters inside 60 minutes", 5, 15 * time.Minute, 5, 60, 5, true},
		{"the 60 minute span is inclusive", 5, 15 * time.Minute, 5, 60, 5, true},
		{"five emitters spread over 64 minutes", 5, 16 * time.Minute, 5, 60, 4, false},
		{"four emitters and three same-emitter channel copies", 4, 5 * time.Minute, 5, 60, 4, false},
		{"threshold and window are configurable", 3, 20 * time.Minute, 3, 40, 3, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.BurstMinEmitters, cfg.BurstWindowMinutes = tc.minEmitter, tc.window
			rec, nbs := cluster(tc.emitters, tc.step)
			res := mustEvaluate(t, rec, nbs, cfg)
			if res.EventID != "evt" || res.DistinctEmittersWindow != tc.distinct || res.Burst != tc.burst {
				t.Errorf("got event=%s distinct=%d burst=%v, want event=evt distinct=%d burst=%v",
					res.EventID, res.DistinctEmittersWindow, res.Burst, tc.distinct, tc.burst)
			}
			if res.IndependentEmitters != tc.emitters {
				t.Errorf("IndependentEmitters = %d, want %d (channel copies must not count)", res.IndependentEmitters, tc.emitters)
			}
		})
	}
}

func TestClassifyNoise(t *testing.T) {
	prose := strings.Repeat("Negotiators resumed talks in Vienna on Monday and said the process would continue through the week, officials added. ", 4)
	times := "08:30 Markets open\n09:15 Council meets\n10:40 Court hearing\n11:05 Press briefing\n12:20 Match report"
	tests := []struct {
		name        string
		title, lead string
		want        NoiseType
	}{
		{"english agenda", "Agenda: week ahead for council and courts", "Monday: council meets.\nTuesday: court hearing.", NoiseAgenda},
		{"french agenda", "Agenda du jour : les rendez-vous de mardi", "Une journée chargée.", NoiseAgenda},
		{"spanish agenda", "Agenda de la semana: citas políticas", "Lunes y martes.", NoiseAgenda},
		{"arabic agenda", "جدول أعمال القمة هذا الأسبوع", "تبدأ المحادثات يوم الاثنين.", NoiseAgenda},
		{"english roundup", "Morning briefing: markets, weather and transit", prose, NoiseDailyRoundup},
		{"french roundup", "Revue de presse du mardi 10 mars", prose, NoiseDailyRoundup},
		{"spanish roundup", "Resumen del día: lo más leído", prose, NoiseDailyRoundup},
		{"arabic roundup", "موجز الأخبار لهذا الصباح", prose, NoiseDailyRoundup},
		{"timestamped digest without a title phrase", "Tuesday live", times, NoiseDailyRoundup},
		{"four timestamps plus bullets", "Tuesday", "09:00 Opening\n- Markets\n- Weather\n- Transit\n10:00 Midday\n11:00 Close\n12:00 Lunch", NoiseDailyRoundup},
		{"english service note", "Correction: figures in the transit budget story", "The budget is 120 million, not 12 million.", NoiseServiceNote},
		{"french service note", "Rectificatif : date de la réunion", "La réunion a lieu mardi.", NoiseServiceNote},
		{"spanish service note", "Corrección: cifras del presupuesto", "El presupuesto es de 120 millones.", NoiseServiceNote},
		{"arabic service note", "تصحيح: أرقام الميزانية", "الميزانية 120 مليونا.", NoiseServiceNote},
		{"service note announced by the lead", "Transit budget approved", "An earlier version of this article misstated the vote count.", NoiseServiceNote},
		{"substantive: a title word that is also an agenda word", "Programme nucléaire : les négociations reprennent à Vienne", prose, NoiseSubstantive},
		{"substantive: plain report", wireTitle, wireLead, NoiseSubstantive},
		{"substantive: a late phrase alone is not enough", "Council vote ends in a long-awaited correction of the budget", prose, NoiseSubstantive},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, score, err := ClassifyNoise(Record{Title: tc.title, LeadText: tc.lead}, DefaultNoiseConfig())
			if err != nil || got != tc.want {
				t.Errorf("ClassifyNoise(%q) = %s (score %.2f, err %v), want %s", tc.title, got, score, err, tc.want)
			}
		})
	}

	t.Run("disabled classifier is substantive", func(t *testing.T) {
		got, _, err := ClassifyNoise(Record{Title: "Correction: x"}, NoiseConfig{Threshold: 1})
		if err != nil || got != NoiseSubstantive {
			t.Errorf("got %s, %v", got, err)
		}
	})

	t.Run("custom linear weights read the vector", func(t *testing.T) {
		cfg := DefaultNoiseConfig()
		cfg.ServiceNote = &NoiseWeights{Vector: []float32{2, 0}}
		for _, tc := range []struct {
			v    []float32
			want NoiseType
		}{{[]float32{1, 0}, NoiseServiceNote}, {[]float32{0, 1}, NoiseSubstantive}} {
			got, _, err := ClassifyNoise(Record{ID: "x", Title: wireTitle, LeadText: wireLead, Vector: tc.v}, cfg)
			if err != nil || got != tc.want {
				t.Errorf("vector %v: got %s, %v, want %s", tc.v, got, err, tc.want)
			}
		}
		_, _, err := ClassifyNoise(Record{ID: "x", Title: wireTitle, Vector: []float32{1, 0, 0}}, cfg)
		if !errors.Is(err, ErrInvalidRecord) {
			t.Errorf("dimension mismatch: err = %v, want ErrInvalidRecord", err)
		}
	})

	t.Run("Evaluate reports the class", func(t *testing.T) {
		rec := doc{id: "n", emitter: "Agency A", title: "Morning briefing: markets", lead: prose, at: t0, vec: ref()}.record()
		if res := mustEvaluate(t, rec, nil, DefaultConfig()); res.Noise != NoiseDailyRoundup {
			t.Errorf("Noise = %s, want daily_roundup", res.Noise)
		}
	})
}

func TestShingleFolding(t *testing.T) {
	plain := "the cafe near the old harbour offers a final menu of fresh oeuvres"
	folded := "THE CAFÉ near the old harbour offers a ﬁnal menu of fresh Œuvres"
	if got := containment(shingles("", folded), shingles("", plain)); got != 1 {
		t.Errorf("accents, case, ligatures and compatibility forms must fold away: containment = %v, want 1", got)
	}
	if got := containment(shingles("", "a short text"), shingles("", "A short text")); got != 1 {
		t.Errorf("identical texts under five words must match: containment = %v, want 1", got)
	}
	if got := containment(shingles("", plain), shingles("", "completely unrelated words in another order entirely")); got != 0 {
		t.Errorf("unrelated texts: containment = %v, want 0", got)
	}
	// Directional: a trimmed copy is fully contained in the original, not the reverse.
	long, short := shingles(wireTitle, wireLead), shingles(wireTitle, wireTrim)
	if containment(short, long) != 1 || containment(long, short) >= 0.9 {
		t.Errorf("containment must be directional: short in long = %v, long in short = %v", containment(short, long), containment(long, short))
	}
}

func TestEvaluateIsDeterministicUnderNeighborOrder(t *testing.T) {
	// Ties on time and vector make the best match depend on the tie-break, not on
	// the arrival order.
	mk := func(id, emitter string, at time.Time, v []float32) Neighbor {
		return doc{id: id, emitter: emitter, lang: "en", title: wireTitle, lead: wireLead, at: at, vec: v}.in("")
	}
	neighbors := []Neighbor{
		mk("n-a", "Agency A", t0, ref()),
		mk("n-b", "Agency B", t0, ref()),
		mk("n-c", "Agency C", t0.Add(time.Minute), ref()),
		mk("n-d", "Agency D", t0.Add(2*time.Minute), vec(0, 0.95)),
		mk("n-e", "Agency E", t0.Add(3*time.Minute), vec(1, 1)),
		doc{id: "m-1", emitter: "Agency A", lang: "en", title: floodTitle, lead: floodLead, at: t0, vec: vec(2, 1)}.in(""),
		doc{id: "m-2", emitter: "Agency F", lang: "fr", title: frTitle, lead: frLead, at: t0.Add(time.Hour), vec: vec(0, 0.9)}.in("n-a"),
	}
	for i := range 6 {
		neighbors = append(neighbors, mk(fmt.Sprintf("x-%d", i), fmt.Sprintf("Agency X%d", i), t0.Add(time.Duration(i)*time.Minute), vec(4+i%3, 1)))
	}
	rec := doc{id: "rec", emitter: "Daily Ledger", lang: "en", title: ownTitle, lead: ownLead, at: t0.Add(30 * time.Minute), vec: ref()}.record()

	order := slices.Clone(neighbors)
	want := mustEvaluate(t, rec, neighbors, DefaultConfig())
	if want.MatchID != "n-a" {
		t.Fatalf("tie must resolve to the earliest (PublishedAt, ID): MatchID = %s, want n-a", want.MatchID)
	}
	rng := rand.New(rand.NewPCG(7, 11))
	for i := range 200 {
		rng.Shuffle(len(order), func(a, b int) { order[a], order[b] = order[b], order[a] })
		before := slices.Clone(order)
		got := mustEvaluate(t, rec, order, DefaultConfig())
		if got != want {
			t.Fatalf("shuffle %d changed the result:\n got %+v\nwant %+v", i, got, want)
		}
		if !slices.EqualFunc(before, order, func(a, b Neighbor) bool { return a.ID == b.ID }) {
			t.Fatalf("shuffle %d: Evaluate reordered the caller's slice", i)
		}
	}
}

func TestValidation(t *testing.T) {
	good := doc{id: "r", emitter: "Agency A", title: wireTitle, lead: wireLead, at: t0, vec: ref()}.record()
	configs := map[string]func(*Config){
		"zero config":          func(c *Config) { *c = Config{} },
		"window":               func(c *Config) { c.WindowHours = 0 },
		"same-language theta":  func(c *Config) { c.ThetaSameLang = 1.5 },
		"cross-language theta": func(c *Config) { c.ThetaCrossLang = math.NaN() },
		"anchor top-k":         func(c *Config) { c.AnchorTopK = 0 },
		"anchor center":        func(c *Config) { c.AnchorCenter = -0.1 },
		"repost containment":   func(c *Config) { c.RepostContainment = 2 },
		"relay ratio":          func(c *Config) { c.RelayRatio = -1 },
		"burst emitters":       func(c *Config) { c.BurstMinEmitters = 0 },
		"burst window":         func(c *Config) { c.BurstWindowMinutes = 0 },
		"noise threshold":      func(c *Config) { c.Noise.Threshold = 0 },
		"noise weights":        func(c *Config) { c.Noise.Agenda = &NoiseWeights{Bias: math.Inf(1)} },
	}
	for name, mutate := range configs {
		cfg := DefaultConfig()
		mutate(&cfg)
		if _, err := Evaluate(good, nil, cfg); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("%s: err = %v, want ErrInvalidConfig", name, err)
		}
	}
	records := map[string]func(*Record){
		"no ID":        func(r *Record) { r.ID = "" },
		"no timestamp": func(r *Record) { r.PublishedAt = time.Time{} },
		"no emitter":   func(r *Record) { r.Emitter = "  " },
		"NaN vector":   func(r *Record) { r.Vector = []float32{float32(math.NaN())} },
	}
	for name, mutate := range records {
		rec := good
		mutate(&rec)
		if _, err := Evaluate(rec, nil, DefaultConfig()); !errors.Is(err, ErrInvalidRecord) {
			t.Errorf("%s: err = %v, want ErrInvalidRecord", name, err)
		}
	}
	if err := DefaultConfig().Validate(); err != nil {
		t.Errorf("DefaultConfig is invalid: %v", err)
	}
}

// benchFixture builds a realistic in-window set: 256 neighbors with 768-dimension
// vectors and about 60-word leads, spread over eight events.
func benchFixture() (Record, []Neighbor) {
	rng := rand.New(rand.NewPCG(1, 2))
	words := make([]string, 400)
	for i := range words {
		words[i] = fmt.Sprintf("word%d", i)
		if i%7 == 0 {
			words[i] = "Name" + words[i]
		}
	}
	text := func(base []string) string {
		out := slices.Clone(base)
		for range 6 {
			out[rng.IntN(len(out))] = words[rng.IntN(len(words))]
		}
		return strings.Join(out, " ")
	}
	centers := make([][]float32, 8)
	bases := make([][]string, 8)
	for e := range centers {
		centers[e] = make([]float32, 768)
		for i := range centers[e] {
			centers[e][i] = float32(rng.NormFloat64())
		}
		bases[e] = make([]string, 68)
		for i := range bases[e] {
			bases[e][i] = words[rng.IntN(len(words))]
		}
	}
	noisy := func(c []float32) []float32 {
		v := make([]float32, len(c))
		for i := range v {
			v[i] = c[i] + float32(rng.NormFloat64())*0.3
		}
		return v
	}
	neighbors := make([]Neighbor, 256)
	for i := range neighbors {
		e := i % 8
		b := bases[e]
		neighbors[i] = doc{
			id: fmt.Sprintf("n%03d", i), emitter: fmt.Sprintf("Emitter %d", i%23), channel: "web", lang: "en",
			title: strings.Join(b[:8], " "), lead: text(b[8:]), at: t0.Add(time.Duration(i) * time.Minute), vec: noisy(centers[e]),
		}.in(fmt.Sprintf("evt-%d", e))
	}
	b := bases[3]
	rec := doc{
		id: "rec", emitter: "Emitter 99", channel: "web", lang: "en", title: strings.Join(b[:8], " "), lead: text(b[8:]),
		at: t0.Add(300 * time.Minute), vec: noisy(centers[3]),
	}.record()
	return rec, neighbors
}

// BenchmarkEvaluateSignals measures one record against 256 neighbors of 768
// dimensions, single-threaded and CPU-only, and fails above 1 ms per record.
func BenchmarkEvaluateSignals(b *testing.B) {
	rec, neighbors := benchFixture()
	cfg := DefaultConfig()
	if res, err := Evaluate(rec, neighbors, cfg); err != nil || res.EventID != "evt-3" {
		b.Fatalf("fixture must join evt-3: %+v, %v", res, err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Evaluate(rec, neighbors, cfg); err != nil {
			b.Fatal(err)
		}
	}
	perDoc := float64(b.Elapsed().Nanoseconds()) / float64(b.N) / 1e6
	b.ReportMetric(perDoc, "ms/doc")
	if perDoc >= 1 {
		b.Fatalf("%.3f ms/doc, want under 1 ms/doc", perDoc)
	}
}

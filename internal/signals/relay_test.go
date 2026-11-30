package signals

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestStripQuotes(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"no quote is untouched", "plain text, nothing to strip", "plain text, nothing to strip"},
		{"straight quotes", `he said "a b c d e f" today`, "he said   today"},
		{"guillemets", "il a dit « a b c d e f » hier", "il a dit   hier"},
		{"curly quotes", "he said “a b c d e f” today", "he said   today"},
		{"german low-high pair closing with a left mark", "er sagte „a b c d e f“ heute", "er sagte   heute"},
		{"german low-high pair closing with a right mark", "er sagte „a b c d e f” heute", "er sagte   heute"},
		{"several spans", `"a b" mid "c d" end`, "  mid   end"},
		{"unbalanced straight quote stays", `a 5" pipe and more words`, `a 5" pipe and more words`},
		{"unbalanced opener stays and does not swallow the rest", "a « b c d e f g", "a « b c d e f g"},
		{"a closer alone stays", "a b » c", "a b » c"},
		{"an odd straight quote pairs the first two only", `"a" b "c`, `  b "c`},
		{"mixed styles", `« a » and “ b ” and "c"`, "  and   and  "},
		{"apostrophes are not quotes", "the council's 'budget' isn't final", "the council's 'budget' isn't final"},
		{"empty span", `a "" b`, "a   b"},
		{"invalid utf-8 passes through", "a \xff « b » c", "a \xff   c"},
	}
	for _, tc := range tests {
		if got := stripQuotes(tc.in); got != tc.want {
			t.Errorf("%s: stripQuotes(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestStripQuotesIsLinear(t *testing.T) {
	// Thousands of openers with no closer must not rescan the text each time.
	text := strings.Repeat("« word ", 20000)
	start := time.Now()
	if got := stripQuotes(text); got != text {
		t.Fatal("unbalanced openers must stay as they are")
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("stripQuotes took %v on 20000 unbalanced openers", d)
	}
}

func TestRelayShingles(t *testing.T) {
	const quoteOnly = `"the council will fund two new tram lines and renew the bus fleet"`
	if got, want := relayShingles("", quoteOnly, true), shingles("", quoteOnly); !slices.Equal(got, want) {
		t.Error("a text made only of quotes must keep its quotes, or a verbatim copy would read as unrelated")
	}
	const mixed = `Council approves budget. "the council will fund two new tram lines" a spokesperson said`
	if slices.Equal(relayShingles("", mixed, true), relayShingles("", mixed, false)) {
		t.Error("stripping must change the shingles of a text with words outside the quote")
	}
	if !slices.Equal(relayShingles("", mixed, false), shingles("", mixed)) {
		t.Error("with stripping off, relayShingles must equal shingles")
	}
	// A quote never joins the words before and after it into shared 5-grams
	// with a text that does not have the same surroundings.
	a := relayShingles("Budget", `One two three "q1 q2 q3 q4 q5 q6" four five six seven`, true)
	b := relayShingles("Budget", `Eight nine ten "q1 q2 q3 q4 q5 q6" eleven twelve thirteen`, true)
	if got := containment(a, b); got != 0 {
		t.Errorf("only a shared quote in common: containment = %v, want 0", got)
	}
}

// pressQuote is one script of the shared-statement scenario: two outlets that
// each write their own report around the same long verbatim statement.
type pressQuote struct {
	name, lang string
	open, end  string
	quote      string
	titleA     string
	leadA      func(q string) string
	titleB     string
	leadB      func(q string) string
}

func pressQuotes() []pressQuote {
	return []pressQuote{
		{
			name: "straight quotes", lang: "en", open: `"`, end: `"`,
			quote:  "We will fund two new tram lines, renew the bus fleet across the northern districts and keep fares frozen for the next five years without raising local taxes",
			titleA: "Council approves transit budget",
			leadA: func(q string) string {
				return "Riverside council approved its transit budget on Tuesday. A spokesperson said: " + q + ". The vote followed a three-hour debate."
			},
			titleB: "Riverside backs five-year public transport plan",
			leadB: func(q string) string {
				return "Councillors in Riverside backed a spending plan for public transport. " + q + ", the spokesperson for the authority told reporters afterwards."
			},
		},
		{
			name: "guillemets", lang: "fr", open: "« ", end: " »",
			quote:  "Nous financerons deux nouvelles lignes de tramway, renouvellerons la flotte de bus dans les quartiers nord et gèlerons les tarifs pendant cinq ans sans augmenter les impôts locaux",
			titleA: "Le conseil de Riverside adopte le budget des transports",
			leadA: func(q string) string {
				return "Le conseil a voté mardi son budget. Un porte-parole a déclaré : " + q + ". Le vote a suivi un long débat."
			},
			titleB: "Riverside valide un plan de transport sur cinq ans",
			leadB: func(q string) string {
				return "Les élus de Riverside ont validé un plan de dépenses pour les transports. " + q + ", a affirmé la porte-parole de la collectivité à la presse."
			},
		},
		{
			name: "curly quotes", lang: "es", open: "“", end: "”",
			quote:  "Financiaremos dos nuevas líneas de tranvía, renovaremos la flota de autobuses en los distritos del norte y congelaremos las tarifas durante cinco años sin subir los impuestos locales",
			titleA: "El consejo de Riverside aprueba el presupuesto de transporte",
			leadA: func(q string) string {
				return "El consejo votó el martes su presupuesto. Un portavoz afirmó: " + q + ". La votación siguió a un largo debate."
			},
			titleB: "Riverside respalda un plan de transporte a cinco años",
			leadB: func(q string) string {
				return "Los concejales de Riverside apoyaron un plan de gasto para el transporte público. " + q + ", explicó la voz oficial de la corporación a los periodistas."
			},
		},
		{
			name: "german low-high quotes", lang: "de", open: "„", end: "“",
			quote:  "Wir werden zwei neue Straßenbahnlinien finanzieren, die Busflotte in den nördlichen Stadtteilen erneuern und die Fahrpreise fünf Jahre lang einfrieren, ohne die örtlichen Steuern zu erhöhen",
			titleA: "Stadtrat von Riverside beschließt den Verkehrshaushalt",
			leadA: func(q string) string {
				return "Der Rat stimmte am Dienstag über den Haushalt ab. Ein Sprecher sagte: " + q + ". Der Abstimmung ging eine lange Debatte voraus."
			},
			titleB: "Riverside unterstützt Nahverkehrsplan für fünf Jahre",
			leadB: func(q string) string {
				return "Die Ratsmitglieder von Riverside billigten einen Ausgabenplan für den öffentlichen Verkehr. " + q + ", erklärte die Pressestelle der Verwaltung den Reportern."
			},
		},
	}
}

func (p pressQuote) docs() (first, second doc) {
	q := p.open + p.quote + p.end
	first = doc{id: "first", emitter: "Outlet A", lang: p.lang, title: p.titleA, lead: p.leadA(q), at: t0, vec: ref()}
	second = doc{id: "second", emitter: "Outlet B", lang: p.lang, title: p.titleB, lead: p.leadB(q), at: t0.Add(15 * time.Minute), vec: vec(0, 0.95)}
	return first, second
}

func TestSharedPressQuoteIsNotARelay(t *testing.T) {
	for _, p := range pressQuotes() {
		t.Run(p.name, func(t *testing.T) {
			first, second := p.docs()
			neighbors := []Neighbor{first.in("")}

			res := mustEvaluate(t, second.record(), neighbors, DefaultConfig())
			if res.Relation != RelationIndependentCorroboration || res.MatchID != "first" || res.RelayKind != "" {
				t.Errorf("shared quote: relation=%s match=%s kind=%q containment=%.3f, want independent_corroboration against first",
					res.Relation, res.MatchID, res.RelayKind, res.Containment)
			}
			if res.Containment > 0.1 {
				t.Errorf("quote-stripped containment = %.3f, want close to 0", res.Containment)
			}

			// Control: with stripping off, the same pair is the false relay.
			raw := DefaultConfig()
			raw.StripQuotesForRelay = false
			res = mustEvaluate(t, second.record(), neighbors, raw)
			if res.Relation != RelationWireRelay || res.RelayKind != RelayKindVerbatim || res.Containment < 0.3 {
				t.Errorf("control without stripping: relation=%s kind=%q containment=%.3f, want the quote-induced wire_relay",
					res.Relation, res.RelayKind, res.Containment)
			}
		})
	}
}

// TestQuoteStrippingKeepsRealRelays: a copy of the whole article stays a relay
// when it carries a quote, because the words around the quote are copied too.
func TestQuoteStrippingKeepsRealRelays(t *testing.T) {
	for _, p := range pressQuotes() {
		t.Run(p.name, func(t *testing.T) {
			first, _ := p.docs()
			copyDoc := first
			copyDoc.id, copyDoc.emitter, copyDoc.at = "copy", "Outlet C", t0.Add(20*time.Minute)
			res := mustEvaluate(t, copyDoc.record(), []Neighbor{first.in("")}, DefaultConfig())
			if res.Relation != RelationWireRelay || res.RelayKind != RelayKindVerbatim || res.Containment < 0.9 {
				t.Errorf("verbatim copy with a quote: relation=%s kind=%q containment=%.3f, want wire_relay", res.Relation, res.RelayKind, res.Containment)
			}
		})
	}
}

// sentDim is the sentence embedding dimension of these tests.
const sentDim = 16

// sent returns a unit vector on the plane of axes (axis, axis+1) with cosine c
// against the basis vector sent(axis, 1). Even axes only for a neighbor keeps a
// covered sentence far from every other neighbor sentence.
func sent(axis int, c float64) []float32 {
	v := make([]float32, sentDim)
	v[axis] = float32(c)
	v[axis+1] = float32(math.Sqrt(1 - c*c))
	return v
}

// sentencesOf returns n neighbor sentences on axes 0, 2, 4...
func sentencesOf(n int) [][]float32 {
	out := make([][]float32, n)
	for k := range out {
		out[k] = sent(2*k, 1)
	}
	return out
}

// incoming returns n sentences of which the first covered have a counterpart at
// cosine 0.90 in sentencesOf(n) and the rest only at 0.50.
func incoming(n, covered int) [][]float32 {
	out := make([][]float32, n)
	for k := range out {
		c := 0.5
		if k < covered {
			c = 0.9
		}
		out[k] = sent(2*k, c)
	}
	return out
}

func TestRewrittenRelay(t *testing.T) {
	wire := doc{id: "wire", emitter: "Agency A", lang: "en", title: wireTitle, lead: wireLead, at: t0, vec: ref()}
	// A French rewrite: almost no word 5-gram in common, close in meaning.
	rewrite := doc{id: "fr", emitter: "Daily Ledger", lang: "fr-FR", title: frTitle, lead: frLead, at: t0.Add(20 * time.Minute), vec: vec(0, 0.80)}
	// An English paraphrase with the same property.
	paraphrase := doc{id: "own", emitter: "Daily Ledger", lang: "en", title: ownTitle, lead: ownLead, at: t0.Add(20 * time.Minute), vec: vec(0, 0.93)}

	withSentences := func(d doc, in, old [][]float32) (Record, []Neighbor) {
		n := wire.in("")
		n.SentenceEmbeddings = old
		r := d.record()
		r.SentenceEmbeddings = in
		return r, []Neighbor{n}
	}

	tests := []struct {
		name     string
		cfg      func(*Config)
		rec      doc
		in, old  [][]float32
		relation Relation
		kind     RelayKind
		coverage float64
	}{
		{name: "translated relay, every sentence covered", rec: rewrite, in: incoming(6, 6), old: sentencesOf(6),
			relation: RelationRewrittenRelay, kind: RelayKindRewritten, coverage: 1},
		{name: "paraphrased relay, every sentence covered", rec: paraphrase, in: incoming(4, 4), old: sentencesOf(4),
			relation: RelationRewrittenRelay, kind: RelayKindRewritten, coverage: 1},
		{name: "5 of 6 sentences covered reaches 0.82", rec: rewrite, in: incoming(6, 5), old: sentencesOf(6),
			relation: RelationRewrittenRelay, kind: RelayKindRewritten, coverage: 5.0 / 6},
		{name: "4 of 5 sentences covered stays below 0.82", rec: rewrite, in: incoming(5, 4), old: sentencesOf(5),
			relation: RelationIndependentCorroboration, coverage: 0.8},
		{name: "partial overlap, half the sentences covered", rec: paraphrase, in: incoming(6, 3), old: sentencesOf(6),
			relation: RelationIndependentCorroboration, coverage: 0.5},
		{name: "independent report, no sentence covered", rec: paraphrase, in: incoming(6, 0), old: sentencesOf(6),
			relation: RelationIndependentCorroboration, coverage: 0},
		{name: "a single covered sentence", rec: rewrite, in: incoming(1, 1), old: sentencesOf(1),
			relation: RelationRewrittenRelay, kind: RelayKindRewritten, coverage: 1},
		{name: "the coverage threshold is configurable", cfg: func(c *Config) { c.RewrittenCoverage = 0.5 },
			rec: paraphrase, in: incoming(6, 3), old: sentencesOf(6),
			relation: RelationRewrittenRelay, kind: RelayKindRewritten, coverage: 0.5},
		{name: "the sentence cosine is configurable", cfg: func(c *Config) { c.SentenceCosine = 0.95 },
			rec: paraphrase, in: incoming(4, 4), old: sentencesOf(4),
			relation: RelationIndependentCorroboration, coverage: 0},
		{name: "the sentence cosine is inclusive", cfg: func(c *Config) { c.SentenceCosine = 1 },
			rec: paraphrase, in: sentencesOf(4), old: sentencesOf(4),
			relation: RelationRewrittenRelay, kind: RelayKindRewritten, coverage: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			if tc.cfg != nil {
				tc.cfg(&cfg)
			}
			rec, neighbors := withSentences(tc.rec, tc.in, tc.old)
			res := mustEvaluate(t, rec, neighbors, cfg)
			if res.Relation != tc.relation || res.RelayKind != tc.kind || res.MatchID != "wire" ||
				math.Abs(res.SentenceCoverage-tc.coverage) > 1e-12 {
				t.Errorf("relation=%s kind=%q coverage=%v match=%s containment=%.3f\nwant relation=%s kind=%q coverage=%v",
					res.Relation, res.RelayKind, res.SentenceCoverage, res.MatchID, res.Containment, tc.relation, tc.kind, tc.coverage)
			}
		})
	}

	t.Run("without sentence embeddings the same pair is independent_corroboration", func(t *testing.T) {
		for _, d := range []doc{rewrite, paraphrase} {
			res := mustEvaluate(t, d.record(), []Neighbor{wire.in("")}, DefaultConfig())
			if res.Relation != RelationIndependentCorroboration || res.RelayKind != "" || res.SentenceCoverage != 0 {
				t.Errorf("%s: relation=%s kind=%q coverage=%v, want independent_corroboration and no coverage", d.id, res.Relation, res.RelayKind, res.SentenceCoverage)
			}
		}
	})

	t.Run("embeddings on one side only fall back to the legacy rule", func(t *testing.T) {
		rec, neighbors := withSentences(paraphrase, incoming(4, 4), nil)
		if res := mustEvaluate(t, rec, neighbors, DefaultConfig()); res.Relation != RelationIndependentCorroboration || res.SentenceCoverage != 0 {
			t.Errorf("neighbor without embeddings: relation=%s coverage=%v", res.Relation, res.SentenceCoverage)
		}
		rec, neighbors = withSentences(paraphrase, nil, sentencesOf(4))
		if res := mustEvaluate(t, rec, neighbors, DefaultConfig()); res.Relation != RelationIndependentCorroboration || res.SentenceCoverage != 0 {
			t.Errorf("record without embeddings: relation=%s coverage=%v", res.Relation, res.SentenceCoverage)
		}
	})

	t.Run("coverage is directional", func(t *testing.T) {
		// A short rewrite is fully covered by the long original; the original
		// is not covered by the short rewrite.
		long, short := sentencesOf(6), incoming(2, 2)
		if got := sentenceCoverage(short, long, 0.8); got != 1 {
			t.Errorf("short in long = %v, want 1", got)
		}
		if got := sentenceCoverage(sentencesOf(6), incoming(2, 2), 0.8); math.Abs(got-2.0/6) > 1e-12 {
			t.Errorf("long in short = %v, want 2/6", got)
		}
	})
}

// TestThreeWayRelay pins how the three-way rule relates to the legacy ratio.
func TestThreeWayRelay(t *testing.T) {
	wire := doc{id: "wire", emitter: "Agency A", lang: "en", title: wireTitle, lead: wireLead, at: t0, vec: ref()}
	// Shares the first two thirds of the lead word for word and ends differently.
	half := doc{id: "half", emitter: "Daily Ledger", lang: "en", title: "Riverside votes on transit", lead: "The Riverside regional council voted on Tuesday to approve a transit budget of 120 million for the next five years, then adjourned until the autumn session without taking questions from the gallery or from reporters present.", at: t0.Add(10 * time.Minute), vec: vec(0, 0.95)}

	legacy := mustEvaluate(t, half.record(), []Neighbor{wire.in("")}, DefaultConfig())
	if legacy.Relation != RelationWireRelay || legacy.Containment >= 0.5 || legacy.Containment < 0.2 {
		t.Fatalf("fixture: legacy relation=%s containment=%.3f, want a wire_relay through the ratio below 0.5", legacy.Relation, legacy.Containment)
	}

	rec, n := half.record(), wire.in("")
	rec.SentenceEmbeddings, n.SentenceEmbeddings = incoming(6, 1), sentencesOf(6)
	res := mustEvaluate(t, rec, []Neighbor{n}, DefaultConfig())
	if res.Relation != RelationIndependentCorroboration || res.Containment != legacy.Containment {
		t.Errorf("three-way with low coverage: relation=%s containment=%.3f, want independent_corroboration at the same containment", res.Relation, res.Containment)
	}

	// Embeddings on one side only keep the legacy ratio rule, so the same pair
	// is still a wire_relay.
	oneSided, plain := half.record(), wire.in("")
	oneSided.SentenceEmbeddings = incoming(6, 1)
	if res := mustEvaluate(t, oneSided, []Neighbor{plain}, DefaultConfig()); res != legacy {
		t.Errorf("record-only embeddings: %+v, want the legacy result %+v", res, legacy)
	}
	plainRec, withSent := half.record(), wire.in("")
	withSent.SentenceEmbeddings = sentencesOf(6)
	if res := mustEvaluate(t, plainRec, []Neighbor{withSent}, DefaultConfig()); res != legacy {
		t.Errorf("neighbor-only embeddings: %+v, want the legacy result %+v", res, legacy)
	}

	// Containment at VerbatimContainment is verbatim whatever the coverage.
	cfg := DefaultConfig()
	cfg.VerbatimContainment = legacy.Containment
	if res := mustEvaluate(t, rec, []Neighbor{n}, cfg); res.Relation != RelationWireRelay || res.RelayKind != RelayKindVerbatim || res.SentenceCoverage == 0 {
		t.Errorf("containment at the verbatim threshold: relation=%s kind=%q coverage=%v, want wire_relay verbatim with coverage reported", res.Relation, res.RelayKind, res.SentenceCoverage)
	}

	// A verbatim copy is wire_relay in both modes.
	copyDoc := wire
	copyDoc.id, copyDoc.emitter, copyDoc.at = "copy", "Daily Ledger", t0.Add(20*time.Minute)
	for name, withSent := range map[string]bool{"legacy": false, "three-way": true} {
		rec, n := copyDoc.record(), wire.in("")
		if withSent {
			rec.SentenceEmbeddings, n.SentenceEmbeddings = sentencesOf(5), sentencesOf(5)
		}
		res := mustEvaluate(t, rec, []Neighbor{n}, DefaultConfig())
		if res.Relation != RelationWireRelay || res.RelayKind != RelayKindVerbatim || res.Containment != 1 {
			t.Errorf("%s verbatim copy: relation=%s kind=%q containment=%.3f", name, res.Relation, res.RelayKind, res.Containment)
		}
	}

	// A same-emitter match never reaches the sentence rule.
	self := copyDoc
	self.emitter = "Agency A"
	rec, n = self.record(), wire.in("")
	rec.SentenceEmbeddings, n.SentenceEmbeddings = sentencesOf(5), sentencesOf(5)
	if res := mustEvaluate(t, rec, []Neighbor{n}, DefaultConfig()); res.Relation != RelationSameEmitterRepost || res.RelayKind != "" || res.SentenceCoverage != 0 {
		t.Errorf("same emitter: relation=%s kind=%q coverage=%v, want same_emitter_repost and no sentence signal", res.Relation, res.RelayKind, res.SentenceCoverage)
	}
}

func TestSentenceCoverage(t *testing.T) {
	zero := make([]float32, sentDim)
	tests := []struct {
		name    string
		in, old [][]float32
		tau     float64
		want    float64
	}{
		{"no incoming sentence", nil, sentencesOf(2), 0.8, 0},
		{"no neighbor sentence", sentencesOf(2), nil, 0.8, 0},
		{"identical sets", sentencesOf(3), sentencesOf(3), 0.8, 1},
		{"a zero vector is never covered but counts", [][]float32{sent(0, 1), zero}, sentencesOf(2), 0.8, 0.5},
		{"a zero neighbor vector covers nothing", sentencesOf(1), [][]float32{zero}, 0, 0},
		{"mismatched dimension covers nothing", [][]float32{{1, 0}}, sentencesOf(2), 0.8, 0},
		{"empty vector covers nothing", [][]float32{{}}, sentencesOf(2), 0.8, 0},
		{"the best of several neighbor sentences counts", [][]float32{sent(2, 0.9)}, [][]float32{sent(0, 1), sent(6, 1), sent(2, 1)}, 0.8, 1},
		{"opposite direction", [][]float32{{-1, 0}}, [][]float32{{1, 0}}, 0.8, 0},
		{"inclusive at the threshold", [][]float32{{1, 0}}, [][]float32{{1, 0}}, 1, 1},
	}
	for _, tc := range tests {
		if got := sentenceCoverage(tc.in, tc.old, tc.tau); got != tc.want {
			t.Errorf("%s: coverage = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSentenceEmbeddingValidation(t *testing.T) {
	good := doc{id: "r", emitter: "Agency A", title: wireTitle, lead: wireLead, at: t0, vec: ref()}.record()
	for name, bad := range map[string]float32{"NaN": float32(math.NaN()), "Inf": float32(math.Inf(-1))} {
		rec := good
		rec.SentenceEmbeddings = [][]float32{sent(0, 1), {1, bad}}
		if _, err := Evaluate(rec, nil, DefaultConfig()); !errors.Is(err, ErrInvalidRecord) {
			t.Errorf("%s sentence embedding: err = %v, want ErrInvalidRecord", name, err)
		}
	}
	for name, mutate := range map[string]func(*Config){
		"verbatim containment high": func(c *Config) { c.VerbatimContainment = 1.1 },
		"verbatim containment NaN":  func(c *Config) { c.VerbatimContainment = math.NaN() },
		"sentence cosine negative":  func(c *Config) { c.SentenceCosine = -0.1 },
		"rewritten coverage high":   func(c *Config) { c.RewrittenCoverage = 2 },
	} {
		cfg := DefaultConfig()
		mutate(&cfg)
		if _, err := Evaluate(good, nil, cfg); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("%s: err = %v, want ErrInvalidConfig", name, err)
		}
	}
	// Older configs that never set the new fields stay valid and keep the
	// legacy behavior.
	old := DefaultConfig()
	old.StripQuotesForRelay, old.VerbatimContainment, old.SentenceCosine, old.RewrittenCoverage = false, 0, 0, 0
	if err := old.Validate(); err != nil {
		t.Errorf("config without the relay fields: %v", err)
	}
}

func TestDefaultConfigRelayThresholds(t *testing.T) {
	cfg := DefaultConfig()
	if !cfg.StripQuotesForRelay || cfg.VerbatimContainment != 0.50 || cfg.SentenceCosine != 0.80 || cfg.RewrittenCoverage != 0.82 {
		t.Errorf("relay defaults = strip %v verbatim %v cosine %v coverage %v, want true 0.50 0.80 0.82",
			cfg.StripQuotesForRelay, cfg.VerbatimContainment, cfg.SentenceCosine, cfg.RewrittenCoverage)
	}
}

func TestRewrittenRelayIsDeterministicUnderOrders(t *testing.T) {
	// Several neighbors tie on text and vector; only some carry embeddings, and
	// the best match (earliest of the tie) decides.
	mk := func(id, emitter string, at time.Time, v []float32, sents [][]float32) Neighbor {
		n := doc{id: id, emitter: emitter, lang: "en", title: wireTitle, lead: wireLead, at: at, vec: v}.in("")
		n.SentenceEmbeddings = sents
		return n
	}
	neighbors := []Neighbor{
		mk("n-a", "Agency A", t0, ref(), sentencesOf(6)),
		mk("n-b", "Agency B", t0, ref(), sentencesOf(6)),
		mk("n-c", "Agency C", t0.Add(time.Minute), ref(), nil),
		mk("n-d", "Agency D", t0.Add(2*time.Minute), vec(0, 0.95), sentencesOf(3)),
		mk("n-e", "Agency E", t0.Add(3*time.Minute), vec(1, 1), sentencesOf(6)),
	}
	for i := range 6 {
		neighbors = append(neighbors, mk(fmt.Sprintf("x-%d", i), fmt.Sprintf("Agency X%d", i), t0.Add(time.Duration(i)*time.Minute), vec(4+i%3, 1), sentencesOf(2)))
	}
	rec := doc{id: "rec", emitter: "Daily Ledger", lang: "en", title: ownTitle, lead: ownLead, at: t0.Add(30 * time.Minute), vec: ref()}.record()
	rec.SentenceEmbeddings = incoming(6, 6)

	want := mustEvaluate(t, rec, neighbors, DefaultConfig())
	if want.MatchID != "n-a" || want.Relation != RelationRewrittenRelay || want.SentenceCoverage != 1 {
		t.Fatalf("fixture: %+v, want rewritten_relay against n-a with full coverage", want)
	}
	rng := rand.New(rand.NewPCG(3, 5))
	order := slices.Clone(neighbors)
	for i := range 200 {
		rng.Shuffle(len(order), func(a, b int) { order[a], order[b] = order[b], order[a] })
		shuffled := slices.Clone(order)
		for j := range shuffled {
			// The sentence order inside each record must not matter either.
			sents := slices.Clone(shuffled[j].SentenceEmbeddings)
			rng.Shuffle(len(sents), func(a, b int) { sents[a], sents[b] = sents[b], sents[a] })
			shuffled[j].SentenceEmbeddings = sents
		}
		r := rec
		r.SentenceEmbeddings = slices.Clone(rec.SentenceEmbeddings)
		rng.Shuffle(len(r.SentenceEmbeddings), func(a, b int) {
			r.SentenceEmbeddings[a], r.SentenceEmbeddings[b] = r.SentenceEmbeddings[b], r.SentenceEmbeddings[a]
		})
		if got := mustEvaluate(t, r, shuffled, DefaultConfig()); got != want {
			t.Fatalf("shuffle %d changed the result:\n got %+v\nwant %+v", i, got, want)
		}
	}
}

func TestBuildReportCarriesRelayFields(t *testing.T) {
	wire := doc{id: "wire", emitter: "Agency A", lang: "en", title: wireTitle, lead: wireLead, at: t0, vec: ref()}
	n := wire.in("")
	n.SentenceEmbeddings = sentencesOf(4)
	rec := doc{id: "own", emitter: "Daily Ledger", lang: "en", title: ownTitle, lead: ownLead, at: t0.Add(20 * time.Minute), vec: vec(0, 0.93)}.record()
	rec.SentenceEmbeddings = incoming(4, 4)

	report, err := BuildReport(context.Background(), rec, []Neighbor{n}, DefaultConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	js, _ := json.Marshal(report)
	for _, want := range []string{`"relation":"rewritten_relay"`, `"relay_kind":"rewritten"`, `"sentence_coverage":1`} {
		if !strings.Contains(string(js), want) {
			t.Errorf("report JSON lacks %s: %s", want, js)
		}
	}

	// Without sentence embeddings the new fields stay out of the JSON.
	rec.SentenceEmbeddings, n.SentenceEmbeddings = nil, nil
	report, err = BuildReport(context.Background(), rec, []Neighbor{n}, DefaultConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	js, _ = json.Marshal(report)
	if strings.Contains(string(js), "relay_kind") || strings.Contains(string(js), "sentence_coverage") {
		t.Errorf("an independent report without sentence embeddings must not mention the relay fields: %s", js)
	}
}

// benchSentences gives the record and every neighbor 12 random 768-dimension
// sentence embeddings, so the coverage runs its full 12 x 12 comparison.
func benchSentences(rec *Record, neighbors []Neighbor) {
	rng := rand.New(rand.NewPCG(9, 10))
	make12 := func() [][]float32 {
		out := make([][]float32, 12)
		for i := range out {
			out[i] = make([]float32, 768)
			for j := range out[i] {
				out[i][j] = float32(rng.NormFloat64())
			}
		}
		return out
	}
	rec.SentenceEmbeddings = make12()
	for i := range neighbors {
		neighbors[i].SentenceEmbeddings = make12()
	}
}

// BenchmarkEvaluateSignalsSentences is BenchmarkEvaluateSignals with sentence
// embeddings on every record, the worst case for the rewritten-relay check.
func BenchmarkEvaluateSignalsSentences(b *testing.B) {
	rec, neighbors := benchFixture()
	benchSentences(&rec, neighbors)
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

func TestCosineNormsMatchesCosine(t *testing.T) {
	rng := rand.New(rand.NewPCG(21, 22))
	for range 200 {
		a, b := make([]float32, 37), make([]float32, 37)
		for i := range a {
			a[i], b[i] = float32(rng.NormFloat64()), float32(rng.NormFloat64())
		}
		if got, want := cosineNorms(a, vecNorm(a), b, vecNorm(b)), cosine(a, vecNorm(a), b); got != want {
			t.Fatalf("cosineNorms = %v, cosine = %v: the two must agree exactly", got, want)
		}
	}
}

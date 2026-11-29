package signals

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// classifyStub is a /v1/classify server. It records the last request and
// answers with whatever respond writes.
type classifyStub struct {
	*httptest.Server
	header http.Header
	method string
	body   []byte
}

func newStub(t *testing.T, respond func(w http.ResponseWriter, r *http.Request)) *classifyStub {
	t.Helper()
	s := &classifyStub{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.header, s.method = r.Header.Clone(), r.Method
		s.body, _ = io.ReadAll(r.Body)
		respond(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

// answer replies 200 with the raw margins, one entry per axis, in the order given by order.
func answer(margins [4]float64, order ...int) func(http.ResponseWriter, *http.Request) {
	if len(order) == 0 {
		order = []int{0, 1, 2, 3}
	}
	return func(w http.ResponseWriter, _ *http.Request) {
		type entry struct {
			Index     int     `json:"index"`
			Score     float64 `json:"score"`
			RawMargin float64 `json:"raw_margin"`
		}
		var data []entry
		for _, i := range order {
			data = append(data, entry{i, 0.5, margins[i]})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}
}

func raw(body string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }
}

func status(code int) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

func newFramer(t *testing.T, endpoint string, mutate ...func(*FramingConfig)) *Framer {
	t.Helper()
	cfg := DefaultFramingConfig()
	cfg.Endpoint = endpoint
	for _, m := range mutate {
		m(&cfg)
	}
	f, err := NewFramer(cfg)
	if err != nil {
		t.Fatalf("NewFramer: %v", err)
	}
	return f
}

func framingRecord() Record {
	return Record{ID: "r1", Title: wireTitle, LeadText: wireLead, Language: "en", PublishedAt: t0, Emitter: "emitter-a", Channel: "web", Vector: ref()}
}

// TestFrameRequestContract owns the wire contract with /v1/classify: the
// endpoint call, the shared-prefix role order, bearer auth, the language
// prompts, and that nothing but wording leaves the process.
func TestFrameRequestContract(t *testing.T) {
	defaults := DefaultFramingPrompts()
	tests := []struct {
		name     string
		lang     string
		wantLang string
		wantAuth string
	}{
		{"english", "en", "en", "Bearer secret-key"},
		{"region subtag folds to the primary language", "FR-ca", "fr", "Bearer secret-key"},
		{"german", "de", "de", "Bearer secret-key"},
		{"unknown language uses the default", "ja", "en", "Bearer secret-key"},
		{"empty language uses the default", "", "en", "Bearer secret-key"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stub := newStub(t, answer([4]float64{0, 0, 1, 0}))
			f := newFramer(t, stub.URL+"/v1/classify", func(c *FramingConfig) { c.APIKey = "secret-key" })
			rec := framingRecord()
			rec.Language = tc.lang
			got, err := f.Frame(context.Background(), rec)
			if err != nil {
				t.Fatalf("Frame: %v", err)
			}
			if got.Language != tc.wantLang {
				t.Errorf("Language = %q, want %q", got.Language, tc.wantLang)
			}
			if stub.method != http.MethodPost {
				t.Errorf("method = %s, want POST", stub.method)
			}
			if a := stub.header.Get("Authorization"); a != tc.wantAuth {
				t.Errorf("Authorization = %q, want %q", a, tc.wantAuth)
			}
			if ct := stub.header.Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", ct)
			}
			var body map[string]any
			if err := json.Unmarshal(stub.body, &body); err != nil {
				t.Fatalf("request body is not JSON: %v\n%s", err, stub.body)
			}
			keys := make([]string, 0, len(body))
			for k := range body {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			if want := []string{"alerts", "article", "instruction", "role_order"}; !slices.Equal(keys, want) {
				t.Errorf("request keys = %v, want exactly %v (no record ID, emitter, channel or vector)", keys, want)
			}
			if body["role_order"] != "article_first" {
				t.Errorf("role_order = %v, want article_first", body["role_order"])
			}
			if body["article"] != wireTitle+"\n\n"+wireLead {
				t.Errorf("article = %q", body["article"])
			}
			if body["instruction"] != DefaultFramingInstruction {
				t.Errorf("instruction = %q", body["instruction"])
			}
			p := defaults[tc.wantLang]
			want := []any{p.Supportive, p.Critical, p.Neutral, p.Contested}
			if !slices.Equal(body["alerts"].([]any), want) {
				t.Errorf("alerts = %v, want the %s prompts in tone order %v", body["alerts"], tc.wantLang, want)
			}
		})
	}
}

func TestFrameSendsNoAuthorizationWithoutKey(t *testing.T) {
	stub := newStub(t, answer([4]float64{0, 0, 1, 0}))
	if _, err := newFramer(t, stub.URL).Frame(context.Background(), framingRecord()); err != nil {
		t.Fatalf("Frame: %v", err)
	}
	if _, ok := stub.header["Authorization"]; ok {
		t.Errorf("Authorization header sent without an APIKey: %q", stub.header.Get("Authorization"))
	}
}

func TestFrameCustomPromptsAndInstruction(t *testing.T) {
	stub := newStub(t, answer([4]float64{0, 0, 1, 0}))
	custom := map[string]TonePrompts{"it": {Supportive: "s", Critical: "c", Neutral: "n", Contested: "x"}}
	f := newFramer(t, stub.URL, func(c *FramingConfig) {
		c.Prompts, c.DefaultLanguage, c.Instruction = custom, "it", "my rubric"
	})
	custom["it"] = TonePrompts{Supportive: "mutated", Critical: "mutated", Neutral: "mutated", Contested: "mutated"}
	got, err := f.Frame(context.Background(), framingRecord())
	if err != nil {
		t.Fatalf("Frame: %v", err)
	}
	var body classifyRequest
	if err := json.Unmarshal(stub.body, &body); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(body.Alerts, []string{"s", "c", "n", "x"}) || body.Instruction != "my rubric" || got.Language != "it" {
		t.Errorf("request = %+v, language %q; want the configured prompts copied at NewFramer, instruction and default language", body, got.Language)
	}
}

// TestFrameTonePicking owns the tone decision: highest raw margin, ties to
// neutral then to the earlier axis, independent of the answer's entry order.
func TestFrameTonePicking(t *testing.T) {
	tests := []struct {
		name       string
		margins    [4]float64 // supportive, critical, neutral, contested
		order      []int
		wantTone   Tone
		wantMargin float64
	}{
		{"supportive leads", [4]float64{2.5, -1, 0.5, -3}, nil, ToneSupportive, 2},
		{"critical leads", [4]float64{-2, 3, 1, 0}, nil, ToneCritical, 2},
		{"neutral leads", [4]float64{-1, -2, 4, 1}, nil, ToneNeutral, 3},
		{"contested leads", [4]float64{0, 0.25, -1, 1.75}, nil, ToneContested, 1.5},
		{"all equal goes to neutral", [4]float64{1, 1, 1, 1}, nil, ToneNeutral, 0},
		{"neutral wins a tie with the leader", [4]float64{2, 0, 2, 0}, nil, ToneNeutral, 0},
		{"supportive beats critical on a tie", [4]float64{3, 3, 1, 0}, nil, ToneSupportive, 0},
		{"critical beats contested on a tie", [4]float64{0, 3, 1, 3}, nil, ToneCritical, 0},
		{"entry order does not matter", [4]float64{3, 3, 1, 0}, []int{3, 1, 2, 0}, ToneSupportive, 0},
		{"entry order does not matter for a clear lead", [4]float64{-2, 3, 1, 0}, []int{2, 3, 1, 0}, ToneCritical, 2},
		{"all negative", [4]float64{-5, -6, -4, -7}, nil, ToneNeutral, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stub := newStub(t, answer(tc.margins, tc.order...))
			got, err := newFramer(t, stub.URL).Frame(context.Background(), framingRecord())
			if err != nil {
				t.Fatalf("Frame: %v", err)
			}
			if got.Tone != tc.wantTone || got.Margin != tc.wantMargin {
				t.Errorf("Tone, Margin = %s, %v; want %s, %v (margins %v)", got.Tone, got.Margin, tc.wantTone, tc.wantMargin, tc.margins)
			}
			wantOrder := []Tone{ToneSupportive, ToneCritical, ToneNeutral, ToneContested}
			for i, ax := range got.Axes {
				if ax.Tone != wantOrder[i] || ax.RawMargin != tc.margins[i] || ax.Score != 0.5 {
					t.Errorf("Axes[%d] = %+v, want tone %s, raw margin %v, score 0.5", i, ax, wantOrder[i], tc.margins[i])
				}
			}
		})
	}
}

// TestFrameErrors owns the failure classes callers branch on.
func TestFrameErrors(t *testing.T) {
	valid := `{"index":%d,"score":0.5,"raw_margin":1}`
	four := func(mutate func(i int) string) string {
		var parts []string
		for i := range 4 {
			parts = append(parts, mutate(i))
		}
		return `{"data":[` + strings.Join(parts, ",") + `]}`
	}
	okBody := four(func(i int) string { return fmt.Sprintf(valid, i) })
	tests := []struct {
		name    string
		respond func(http.ResponseWriter, *http.Request)
		want    error
	}{
		{"401", status(401), ErrFramingUnauthorized},
		{"403", status(403), ErrFramingUnauthorized},
		{"408", status(408), ErrFramingUnavailable},
		{"429", status(429), ErrFramingUnavailable},
		{"500", status(500), ErrFramingUnavailable},
		{"503", status(503), ErrFramingUnavailable},
		{"400", status(400), ErrFramingRejected},
		{"413", status(413), ErrFramingRejected},
		{"redirect is not followed", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
		}, ErrFramingRejected},
		{"not JSON", raw("<html>"), ErrFramingInvalidAnswer},
		{"empty body", raw(""), ErrFramingInvalidAnswer},
		{"JSON null", raw("null"), ErrFramingInvalidAnswer},
		{"trailing data", raw(four(func(i int) string { return fmt.Sprintf(valid, i) }) + `{}`), ErrFramingInvalidAnswer},
		{"too few entries", raw(`{"data":[{"index":0,"score":0.5,"raw_margin":1}]}`), ErrFramingInvalidAnswer},
		{"too many entries", raw(`{"data":[` + strings.Repeat(fmt.Sprintf(valid, 0)+",", 4) + fmt.Sprintf(valid, 1) + `]}`), ErrFramingInvalidAnswer},
		{"repeated index", raw(four(func(i int) string { return fmt.Sprintf(valid, i%3) })), ErrFramingInvalidAnswer},
		{"index out of range", raw(four(func(i int) string { return fmt.Sprintf(valid, i+1) })), ErrFramingInvalidAnswer},
		{"negative index", raw(four(func(i int) string { return fmt.Sprintf(valid, i-1) })), ErrFramingInvalidAnswer},
		{"fractional index", raw(four(func(i int) string { return fmt.Sprintf(`{"index":%d.5,"score":0.5,"raw_margin":1}`, i) })), ErrFramingInvalidAnswer},
		{"missing raw_margin", raw(four(func(i int) string { return fmt.Sprintf(`{"index":%d,"score":0.5}`, i) })), ErrFramingInvalidAnswer},
		{"missing score", raw(four(func(i int) string { return fmt.Sprintf(`{"index":%d,"raw_margin":1}`, i) })), ErrFramingInvalidAnswer},
		{"score above 1", raw(four(func(i int) string { return fmt.Sprintf(`{"index":%d,"score":1.5,"raw_margin":1}`, i) })), ErrFramingInvalidAnswer},
		{"score below 0", raw(four(func(i int) string { return fmt.Sprintf(`{"index":%d,"score":-0.1,"raw_margin":1}`, i) })), ErrFramingInvalidAnswer},
		{"overflowing margin", raw(four(func(i int) string { return fmt.Sprintf(`{"index":%d,"score":0.5,"raw_margin":1e999}`, i) })), ErrFramingInvalidAnswer},
		{"string margin", raw(four(func(i int) string { return fmt.Sprintf(`{"index":%d,"score":0.5,"raw_margin":"1"}`, i) })), ErrFramingInvalidAnswer},
		{"answer over the size bound", raw(okBody + strings.Repeat(" ", maxFramingResponseBytes)) /* valid JSON that truncation would not break */, ErrFramingInvalidAnswer},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stub := newStub(t, tc.respond)
			_, err := newFramer(t, stub.URL).Frame(context.Background(), framingRecord())
			if !errors.Is(err, tc.want) {
				t.Fatalf("Frame error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestFrameNetworkFailure(t *testing.T) {
	stub := newStub(t, status(200))
	f := newFramer(t, stub.URL)
	stub.Close() // the port now refuses connections
	if _, err := f.Frame(context.Background(), framingRecord()); !errors.Is(err, ErrFramingUnavailable) {
		t.Fatalf("Frame against a closed server: %v, want ErrFramingUnavailable", err)
	}
}

// TestFrameTimeout owns the bound: a server that never answers ends the call at
// the configured Timeout, and a shorter caller context ends it sooner.
func TestFrameTimeout(t *testing.T) {
	hang := func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	t.Run("configured timeout", func(t *testing.T) {
		stub := newStub(t, hang)
		f := newFramer(t, stub.URL, func(c *FramingConfig) { c.Timeout = 25 * time.Millisecond })
		_, err := f.Frame(context.Background(), framingRecord())
		if !errors.Is(err, ErrFramingUnavailable) || !strings.Contains(err.Error(), "timeout") {
			t.Fatalf("Frame error = %v, want ErrFramingUnavailable with a timeout", err)
		}
	})
	t.Run("caller context", func(t *testing.T) {
		stub := newStub(t, hang)
		f := newFramer(t, stub.URL, func(c *FramingConfig) { c.Timeout = MaxFramingTimeout })
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := f.Frame(ctx, framingRecord())
		if !errors.Is(err, ErrFramingUnavailable) || !strings.Contains(err.Error(), "canceled") {
			t.Fatalf("Frame error = %v, want ErrFramingUnavailable with canceled", err)
		}
	})
}

func TestFrameRefusesWhatItCannotFrame(t *testing.T) {
	stub := newStub(t, answer([4]float64{}))
	rec := framingRecord()
	rec.Title, rec.LeadText = " \x00 ", ""
	if _, err := newFramer(t, stub.URL).Frame(context.Background(), rec); !errors.Is(err, ErrInvalidRecord) {
		t.Errorf("empty text: %v, want ErrInvalidRecord", err)
	}
	if stub.method != "" {
		t.Errorf("a record with no text must not reach the endpoint")
	}
	var none *Framer
	if _, err := none.Frame(context.Background(), framingRecord()); !errors.Is(err, ErrFramingDisabled) {
		t.Errorf("nil Framer: %v, want ErrFramingDisabled", err)
	}
}

func TestFrameBoundsTheArticle(t *testing.T) {
	stub := newStub(t, answer([4]float64{0, 0, 1, 0}))
	rec := framingRecord()
	rec.Title = "T\x00\xff"
	rec.LeadText = strings.Repeat("é", maxFramingArticleBytes) // 2 bytes per rune: 32 KiB
	if _, err := newFramer(t, stub.URL).Frame(context.Background(), rec); err != nil {
		t.Fatalf("Frame: %v", err)
	}
	var body classifyRequest
	if err := json.Unmarshal(stub.body, &body); err != nil {
		t.Fatal(err)
	}
	if n := len(body.Article); n == 0 || n > maxFramingArticleBytes || !utf8.ValidString(body.Article) || strings.ContainsRune(body.Article, 0) {
		t.Errorf("article: %d bytes, valid UTF-8 %v, NUL %v; want within %d bytes, valid, no NUL",
			n, utf8.ValidString(body.Article), strings.ContainsRune(body.Article, 0), maxFramingArticleBytes)
	}
}

func TestFramingConfigValidation(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*FramingConfig)
	}{
		{"no endpoint", func(c *FramingConfig) { c.Endpoint = "" }},
		{"not a URL", func(c *FramingConfig) { c.Endpoint = "::" }},
		{"unsupported scheme", func(c *FramingConfig) { c.Endpoint = "ftp://host/v1/classify" }},
		{"no host", func(c *FramingConfig) { c.Endpoint = "http:///v1/classify" }},
		{"zero timeout", func(c *FramingConfig) { c.Timeout = 0 }},
		{"negative timeout", func(c *FramingConfig) { c.Timeout = -time.Second }},
		{"unbounded timeout", func(c *FramingConfig) { c.Timeout = MaxFramingTimeout + 1 }},
		{"long instruction", func(c *FramingConfig) { c.Instruction = strings.Repeat("x", maxFramingInstructionBytes+1) }},
		{"header injection in key", func(c *FramingConfig) { c.APIKey = "k\r\nX-Evil: 1" }},
		{"default language missing", func(c *FramingConfig) { c.DefaultLanguage = "zz" }},
		{"empty prompt", func(c *FramingConfig) {
			p := DefaultFramingPrompts()
			e := p["en"]
			e.Critical = " "
			p["en"] = e
			c.Prompts = p
		}},
		{"oversized prompt", func(c *FramingConfig) {
			p := DefaultFramingPrompts()
			e := p["en"]
			e.Neutral = strings.Repeat("x", maxFramingPromptBytes+1)
			p["en"] = e
			c.Prompts = p
		}},
		{"region tag as prompt key", func(c *FramingConfig) {
			p := DefaultFramingPrompts()
			p["fr-FR"] = p["fr"]
			c.Prompts = p
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultFramingConfig()
			cfg.Endpoint = "https://inference.example/v1/classify"
			tc.mutate(&cfg)
			if _, err := NewFramer(cfg); !errors.Is(err, ErrInvalidConfig) {
				t.Errorf("NewFramer error = %v, want ErrInvalidConfig", err)
			}
		})
	}
	cfg := DefaultFramingConfig()
	if cfg.Enabled() {
		t.Errorf("DefaultFramingConfig must keep framing disabled until an Endpoint is set")
	}
	cfg.Endpoint = "https://inference.example/v1/classify"
	if !cfg.Enabled() || cfg.Validate() != nil {
		t.Errorf("DefaultFramingConfig with an endpoint must be valid and enabled, got %v", cfg.Validate())
	}
}

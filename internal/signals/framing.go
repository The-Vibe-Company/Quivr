package signals

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

// Tone is the observable editorial tone of a record's wording: how the text
// itself speaks about its subject. It is a fact about phrasing. It is never a
// statement about whether the text is right, reliable or biased.
type Tone string

// Tones, in the fixed order used for FramingResult.Axes and for tie-breaks.
const (
	// ToneSupportive: the wording endorses, praises or defends its subject.
	ToneSupportive Tone = "supportive"
	// ToneCritical: the wording objects to, blames or challenges its subject.
	ToneCritical Tone = "critical"
	// ToneNeutral: plain descriptive wording. It also wins every tie.
	ToneNeutral Tone = "neutral"
	// ToneContested: opposing positions are laid out side by side, unresolved.
	ToneContested Tone = "contested"
)

var tones = [...]Tone{ToneSupportive, ToneCritical, ToneNeutral, ToneContested}

const (
	toneCount   = len(tones)
	neutralAxis = 2 // index of ToneNeutral in tones

	// Limits of the /v1/classify contract (deploy/modal/inference_h100_core.py).
	maxFramingArticleBytes     = 16 * 1024
	maxFramingPromptBytes      = 2048
	maxFramingInstructionBytes = 2048
	maxFramingResponseBytes    = 256 * 1024

	// MaxFramingTimeout is the longest per-call deadline a FramingConfig may
	// ask for: framing must stay a bounded, optional side trip.
	MaxFramingTimeout = 30 * time.Second
)

// Framing errors, matched with errors.Is. BuildReport turns each into a
// FramingStatus; direct callers of Framer.Frame get them as is.
var (
	// ErrFramingDisabled: Frame was called on a nil Framer.
	ErrFramingDisabled = errors.New("signals: framing is not configured")
	// ErrFramingUnavailable: timeout, network failure, HTTP 408, 429 or 5xx.
	ErrFramingUnavailable = errors.New("signals: framing endpoint unavailable")
	// ErrFramingUnauthorized: HTTP 401 or 403.
	ErrFramingUnauthorized = errors.New("signals: framing endpoint refused the credential")
	// ErrFramingRejected: another non-200 answer, redirects included.
	ErrFramingRejected = errors.New("signals: framing endpoint refused the request")
	// ErrFramingInvalidAnswer: a 200 whose body is not a valid classify answer.
	ErrFramingInvalidAnswer = errors.New("signals: framing endpoint returned an invalid answer")
)

// TonePrompts describes the four tones in one language, as short statements
// about the article's wording. They are the "alerts" of one /v1/classify call.
type TonePrompts struct {
	Supportive string
	Critical   string
	Neutral    string
	Contested  string
}

func (p TonePrompts) ordered() [toneCount]string {
	return [toneCount]string{p.Supportive, p.Critical, p.Neutral, p.Contested}
}

// FramingConfig configures a Framer. Start from DefaultFramingConfig and set
// Endpoint; the zero value is invalid.
type FramingConfig struct {
	// Endpoint is the full URL of a POST /v1/classify server, http or https.
	Endpoint string
	// APIKey, when set, is sent as "Authorization: Bearer <APIKey>".
	APIKey string
	// Timeout bounds the whole call, in (0, MaxFramingTimeout]. It also
	// applies on top of a shorter caller context.
	Timeout time.Duration
	// Instruction is the shared rubric sent with every call, at most 2048
	// bytes. Empty means DefaultFramingInstruction.
	Instruction string
	// Prompts maps a primary language subtag ("en", "fr") to its tone
	// prompts. DefaultFramingPrompts is a ready starting point; the map is
	// copied by NewFramer.
	Prompts map[string]TonePrompts
	// DefaultLanguage is the Prompts key used when the record's language is
	// empty or has no entry. It must be a key of Prompts.
	DefaultLanguage string
}

// Enabled reports whether an endpoint is configured. A caller that leaves
// framing unset keeps the pure CPU path: do not build a Framer.
func (c FramingConfig) Enabled() bool { return strings.TrimSpace(c.Endpoint) != "" }

// DefaultFramingInstruction is the shared rubric of the default configuration.
const DefaultFramingInstruction = "Given a description of an editorial framing and a news article, " +
	"judge whether the wording of the article matches the framing described"

// DefaultFramingPrompts returns neutral, generic editorial-framing prompts for
// English, French, Spanish and German. They describe only how an article's
// wording treats its subject. They are an uncalibrated starting point: measure
// them on your own corpus before relying on the margins.
func DefaultFramingPrompts() map[string]TonePrompts {
	return map[string]TonePrompts{
		"en": {
			Supportive: "The article presents its subject favourably: its wording endorses, praises or defends the people, decisions or ideas it covers.",
			Critical:   "The article presents its subject unfavourably: its wording objects to, blames or challenges the people, decisions or ideas it covers.",
			Neutral:    "The article reports its subject in a plain descriptive tone, with no wording that endorses or objects to it.",
			Contested:  "The article sets out opposing positions on its subject side by side and leaves the disagreement open.",
		},
		"fr": {
			Supportive: "L'article présente favorablement son sujet : sa formulation approuve, loue ou défend les personnes, décisions ou idées dont il traite.",
			Critical:   "L'article présente défavorablement son sujet : sa formulation s'oppose, reproche ou conteste les personnes, décisions ou idées dont il traite.",
			Neutral:    "L'article rapporte son sujet sur un ton simplement descriptif, sans formulation qui approuve ou s'oppose.",
			Contested:  "L'article expose côte à côte des positions opposées sur son sujet et laisse le désaccord ouvert.",
		},
		"es": {
			Supportive: "El artículo presenta su tema de forma favorable: su redacción apoya, elogia o defiende a las personas, decisiones o ideas de las que trata.",
			Critical:   "El artículo presenta su tema de forma desfavorable: su redacción se opone, reprocha o cuestiona a las personas, decisiones o ideas de las que trata.",
			Neutral:    "El artículo informa sobre su tema con un tono simplemente descriptivo, sin redacción que apoye u objete.",
			Contested:  "El artículo expone posiciones opuestas sobre su tema, una junto a otra, y deja el desacuerdo abierto.",
		},
		"de": {
			Supportive: "Der Artikel stellt sein Thema positiv dar: Seine Wortwahl befürwortet, lobt oder verteidigt die Personen, Entscheidungen oder Ideen, über die er berichtet.",
			Critical:   "Der Artikel stellt sein Thema negativ dar: Seine Wortwahl lehnt die Personen, Entscheidungen oder Ideen, über die er berichtet, ab, macht ihnen Vorwürfe oder stellt sie infrage.",
			Neutral:    "Der Artikel berichtet über sein Thema in einem schlicht beschreibenden Ton, ohne Wortwahl, die befürwortet oder ablehnt.",
			Contested:  "Der Artikel stellt gegensätzliche Positionen zu seinem Thema nebeneinander und lässt den Widerspruch offen.",
		},
	}
}

// DefaultFramingConfig returns the reference configuration with no Endpoint:
// framing stays disabled until one is set.
func DefaultFramingConfig() FramingConfig {
	return FramingConfig{
		Timeout:         3 * time.Second,
		Prompts:         DefaultFramingPrompts(),
		DefaultLanguage: "en",
	}
}

// Validate reports the first invalid field.
func (c FramingConfig) Validate() error {
	u, err := url.Parse(strings.TrimSpace(c.Endpoint))
	switch {
	case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "":
		return invalidConfig("framing Endpoint must be an http or https URL")
	case c.Timeout <= 0 || c.Timeout > MaxFramingTimeout:
		return invalidConfig("framing Timeout must be in (0, %v], got %v", MaxFramingTimeout, c.Timeout)
	case len(c.Instruction) > maxFramingInstructionBytes || strings.ContainsRune(c.Instruction, 0):
		return invalidConfig("framing Instruction must be at most %d bytes without NUL", maxFramingInstructionBytes)
	case strings.ContainsAny(c.APIKey, "\r\n"):
		return invalidConfig("framing APIKey must not contain a line break")
	}
	if _, ok := c.Prompts[c.DefaultLanguage]; !ok {
		return invalidConfig("framing DefaultLanguage %q has no entry in Prompts", c.DefaultLanguage)
	}
	for lang, p := range c.Prompts {
		if lang != primaryLanguage(lang) || lang == "" {
			return invalidConfig("framing Prompts key %q must be a lower-case primary language subtag", lang)
		}
		for i, text := range p.ordered() {
			if strings.TrimSpace(text) == "" || len(text) > maxFramingPromptBytes || strings.ContainsRune(text, 0) || !utf8.ValidString(text) {
				return invalidConfig("framing prompt %s/%s must be 1 to %d bytes of valid text", lang, tones[i], maxFramingPromptBytes)
			}
		}
	}
	return nil
}

// AxisScore is the endpoint's reading of one tone.
type AxisScore struct {
	Tone Tone `json:"tone"`
	// Score is the endpoint's score in [0, 1] for this tone prompt.
	Score float64 `json:"score"`
	// RawMargin is the endpoint's uncalibrated margin; the tone is the axis
	// with the highest one.
	RawMargin float64 `json:"raw_margin"`
}

// FramingResult is the observable tone of one record.
type FramingResult struct {
	// Tone is the axis with the highest RawMargin. Exact ties go to neutral,
	// then to the earlier of supportive, critical, contested.
	Tone Tone `json:"tone"`
	// Margin is the RawMargin of Tone minus the best other axis (0 on a tie,
	// never negative). A small margin means the tone is weakly expressed.
	Margin float64 `json:"margin"`
	// Language is the prompt language used, a key of FramingConfig.Prompts.
	Language string `json:"language"`
	// Axes always holds the four tones in the fixed order supportive,
	// critical, neutral, contested.
	Axes []AxisScore `json:"axes"`
}

// Framer asks a /v1/classify endpoint how a record's wording is framed. All
// four tone prompts go in one request with role_order "article_first", so the
// server prefills the article once and shares its KV cache across the prompts,
// on the reranker weights it already holds: no extra GPU memory.
//
// A Framer is immutable and safe for concurrent use.
type Framer struct {
	endpoint    string
	apiKey      string
	timeout     time.Duration
	instruction string
	prompts     map[string][toneCount]string
	fallback    string
	client      *http.Client
}

// NewFramer validates cfg and returns a Framer. Only call it when
// cfg.Enabled(); a nil *Framer is the "framing off" value BuildReport expects.
func NewFramer(cfg FramingConfig) (*Framer, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	f := &Framer{
		endpoint:    strings.TrimSpace(cfg.Endpoint),
		apiKey:      cfg.APIKey,
		timeout:     cfg.Timeout,
		instruction: cfg.Instruction,
		prompts:     make(map[string][toneCount]string, len(cfg.Prompts)),
		fallback:    cfg.DefaultLanguage,
		client: &http.Client{
			// A redirect would resend the request body elsewhere; treat it
			// as a refusal instead.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	if f.instruction == "" {
		f.instruction = DefaultFramingInstruction
	}
	for lang, p := range cfg.Prompts {
		f.prompts[lang] = p.ordered()
	}
	return f, nil
}

type classifyRequest struct {
	Article     string   `json:"article"`
	Alerts      []string `json:"alerts"`
	Instruction string   `json:"instruction"`
	RoleOrder   string   `json:"role_order"`
}

// Frame returns the tone of rec's title and lead text. It sends one request,
// bounded by the configured Timeout and by ctx, whichever ends first. Nothing
// but that text and the fixed prompts leaves the process: no ID, emitter,
// channel or vector. It returns an error wrapping one of the ErrFraming*
// values, or ErrInvalidRecord when rec has no text.
func (f *Framer) Frame(ctx context.Context, rec Record) (FramingResult, error) {
	if f == nil {
		return FramingResult{}, ErrFramingDisabled
	}
	article := renderFramingArticle(&rec)
	if article == "" {
		return FramingResult{}, fmt.Errorf("%w: record %q has no title or lead text to frame", ErrInvalidRecord, rec.ID)
	}
	lang := primaryLanguage(rec.Language)
	prompts, ok := f.prompts[lang]
	if !ok {
		lang = f.fallback
		prompts = f.prompts[lang]
	}
	body, err := json.Marshal(classifyRequest{Article: article, Alerts: prompts[:], Instruction: f.instruction, RoleOrder: "article_first"})
	if err != nil {
		return FramingResult{}, fmt.Errorf("%w: %v", ErrFramingRejected, err)
	}
	raw, err := f.post(ctx, body)
	if err != nil {
		return FramingResult{}, err
	}
	axes, err := parseFramingAnswer(raw)
	if err != nil {
		return FramingResult{}, err
	}
	tone, margin := pickTone(axes)
	return FramingResult{Tone: tone, Margin: margin, Language: lang, Axes: axes[:]}, nil
}

func (f *Framer) post(ctx context.Context, body []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, f.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrFramingRejected, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if f.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+f.apiKey)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		// The URL is operator configuration, but keep credentials out of
		// error text anyway: report the failure class only.
		return nil, fmt.Errorf("%w: %s", ErrFramingUnavailable, errorClass(ctx, err))
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, fmt.Errorf("%w: HTTP %d", ErrFramingUnauthorized, resp.StatusCode)
	case resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return nil, fmt.Errorf("%w: HTTP %d", ErrFramingUnavailable, resp.StatusCode)
	default:
		return nil, fmt.Errorf("%w: HTTP %d", ErrFramingRejected, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxFramingResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrFramingUnavailable, errorClass(ctx, err))
	}
	if len(raw) > maxFramingResponseBytes {
		return nil, fmt.Errorf("%w: answer over %d bytes", ErrFramingInvalidAnswer, maxFramingResponseBytes)
	}
	return raw, nil
}

func errorClass(ctx context.Context, err error) string {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "timeout"
	case errors.Is(ctx.Err(), context.Canceled):
		return "canceled"
	}
	return fmt.Sprintf("%T", err)
}

// renderFramingArticle is the title, a blank line and the lead text, free of
// NUL and invalid UTF-8, cut to the endpoint's article limit at a rune
// boundary (the endpoint would otherwise refuse it).
func renderFramingArticle(rec *Record) string {
	clean := func(s string) string {
		return strings.TrimSpace(strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", " "), "�"))
	}
	title, lead := clean(rec.Title), clean(rec.LeadText)
	article := title
	if title != "" && lead != "" {
		article += "\n\n"
	}
	article += lead
	if len(article) > maxFramingArticleBytes {
		cut := maxFramingArticleBytes
		for cut > 0 && !utf8.RuneStart(article[cut]) {
			cut--
		}
		article = strings.TrimSpace(article[:cut])
	}
	return article
}

type classifyAnswer struct {
	Data []struct {
		Index     *float64 `json:"index"`
		Score     *float64 `json:"score"`
		RawMargin *float64 `json:"raw_margin"`
	} `json:"data"`
}

// parseFramingAnswer maps the answer to the four axes by "index", whatever the
// order of the entries. It accepts exactly one entry per prompt, each with a
// finite raw_margin and a score in [0, 1].
func parseFramingAnswer(raw []byte) ([toneCount]AxisScore, error) {
	var axes [toneCount]AxisScore
	invalid := func(why string) error { return fmt.Errorf("%w: %s", ErrFramingInvalidAnswer, why) }
	var answer classifyAnswer
	if err := json.Unmarshal(raw, &answer); err != nil {
		return axes, invalid("not JSON of the classify shape")
	}
	if len(answer.Data) != toneCount {
		return axes, invalid(fmt.Sprintf("want %d entries, got %d", toneCount, len(answer.Data)))
	}
	var seen [toneCount]bool
	for _, e := range answer.Data {
		if e.Index == nil || e.Score == nil || e.RawMargin == nil {
			return axes, invalid("entry without index, score or raw_margin")
		}
		i := int(*e.Index)
		if float64(i) != *e.Index || i < 0 || i >= toneCount || seen[i] {
			return axes, invalid("entry index is out of range or repeated")
		}
		if !finite(*e.Score) || !finite(*e.RawMargin) || *e.Score < 0 || *e.Score > 1 {
			return axes, invalid("score or raw_margin is not a bounded finite number")
		}
		seen[i] = true
		axes[i] = AxisScore{Tone: tones[i], Score: *e.Score, RawMargin: *e.RawMargin}
	}
	return axes, nil
}

// pickTone returns the axis with the highest RawMargin and its lead over the
// best other axis. It starts from neutral and replaces it only on a strict
// improvement, so ties go to neutral and then to the earlier axis, whatever
// order the endpoint listed its entries in.
func pickTone(axes [toneCount]AxisScore) (Tone, float64) {
	best := neutralAxis
	for i := range axes {
		if axes[i].RawMargin > axes[best].RawMargin {
			best = i
		}
	}
	runnerUp := math.Inf(-1)
	for i := range axes {
		if i != best {
			runnerUp = math.Max(runnerUp, axes[i].RawMargin)
		}
	}
	return axes[best].Tone, axes[best].RawMargin - runnerUp
}

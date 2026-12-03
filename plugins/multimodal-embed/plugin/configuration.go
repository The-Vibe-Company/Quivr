package plugin

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

const pluginID = "multimodal.embed"

var (
	rePluginID     = regexp.MustCompile(`^[a-z][a-z0-9_-]*(?:\.[a-z][a-z0-9_-]*)*$`)
	reSHA256       = regexp.MustCompile(`^[a-f0-9]{64}$`)
	reRevision     = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._-]{0,31}$`)
	reSemver       = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	reSlugNonAlnum = regexp.MustCompile(`[^a-z0-9]+`)
)

type configuration struct {
	PluginID       string `json:"plugin_id"`
	Format         string `json:"format"`
	BaseURL        string `json:"base_url"`
	Auth           string `json:"auth"`
	Model          string `json:"model"`
	Dimensions     int    `json:"dimensions"`
	SendDimensions bool   `json:"send_dimensions"`
	// EncodingFormat is the OpenAI wire encoding of returned vectors: "" or
	// "float" (JSON numbers) or "base64" (little-endian float32, about 75%
	// fewer bytes, the same values). It is transport only, not vector meaning.
	EncodingFormat     string                  `json:"encoding_format,omitempty"`
	Metric             string                  `json:"metric"`
	Revision           string                  `json:"model_revision"`
	PluginVersion      string                  `json:"plugin_version"`
	QueryPrefix        string                  `json:"query_prefix"`
	DocumentPrefix     string                  `json:"document_prefix"`
	MaxTokens          int                     `json:"max_tokens_per_segment"`
	BodyTokens         int                     `json:"body_tokens"`
	OverlapTokens      int                     `json:"overlap_tokens,omitempty"`
	LeadMaxTokens      int                     `json:"lead_max_tokens,omitempty"`
	IncludeTitleInLead bool                    `json:"include_title_in_lead,omitempty"`
	ContextualAnchor   string                  `json:"contextual_anchor,omitempty"`
	NormalizeWireText  bool                    `json:"normalize_wire_text,omitempty"`
	DualLeadSegment    bool                    `json:"dual_lead_segment,omitempty"`
	MaxChunks          int                     `json:"max_chunks"`
	RebalanceTail      bool                    `json:"rebalance_tail"`
	TailMinFraction    float64                 `json:"tail_min_fraction"`
	TitleSource        string                  `json:"title_source"`
	TitleContextParts  []string                `json:"title_context_parts,omitempty"`
	DocumentTemplate   string                  `json:"document_template"`
	QueryTemplate      string                  `json:"query_template"`
	Tokenizer          *tokenizerConfiguration `json:"tokenizer,omitempty"`
	TokenizerProcesses int                     `json:"tokenizer_processes"`
	// BatchWaitMS collects concurrent document inputs; zero disables collection.
	BatchWaitMS           int      `json:"batch_wait_ms"`
	BatchSize             int      `json:"batch_size"`
	BatchTokens           int      `json:"max_batch_tokens"`
	RequestTimeoutMS      int      `json:"request_timeout_ms"`
	CallBudgetMS          int      `json:"call_budget_ms"`
	MaxConcurrentRequests int      `json:"max_concurrent_requests"`
	MaxRetries            int      `json:"max_retries"`
	InputPrice            *float64 `json:"usd_per_million_tokens,omitempty"`
	// EnableImages also indexes image Blob Parts and encodes image queries in
	// the same space (Plugin API 0.23). The standard OpenAI-compatible
	// installation enables it by default.
	EnableImages bool `json:"enable_images,omitempty"`
	// ImageMaxEdge is the long edge, in pixels, the model resizes an image
	// to: 512 when images are enabled and it is omitted.
	ImageMaxEdge int `json:"image_max_edge,omitempty"`
	// EmitJointImageVector also emits one joint image+editorial-text segment
	// (Region.Label = "joint") per eligible image Blob Part when the Record
	// carries editorial text. Strictly opt-in (default false).
	EmitJointImageVector bool `json:"emit_joint_image_vector,omitempty"`
	// PairedImageVisionReuse requires an inference server with embeddings-paired
	// enabled. It shares one source image between the full and joint outputs.
	PairedImageVisionReuse bool `json:"paired_image_vision_reuse,omitempty"`
	// MarkIngestionWorkload lets a shared inference server distinguish live
	// ingestion from interactive query embedding when both use the live lane.
	MarkIngestionWorkload bool `json:"mark_ingestion_workload,omitempty"`
	// ImageCropMode optionally emits additional pure-visual corner crop
	// segments per eligible image Blob Part for cropped Image-to-Image search.
	// Strictly opt-in (default ""; allowed: "", "none", "quads_70").
	ImageCropMode string `json:"image_crop_mode,omitempty"`
	// QueryTemplateVisual renders a text query whose embed_query targets only
	// image segments (Plugin API 0.24 target_modalities), such as a visual
	// leg filtered on modality image, instead of QueryTemplate. It must
	// contain {query} and may omit {prefix}, so "{query}" sends the raw
	// query. Strictly opt-in (default ""), and it requires enable_images.
	QueryTemplateVisual string `json:"query_template_visual,omitempty"`
}

// Image settings. The bounds match the hosted EmbeddingGemma 2 service: at
// most 32 images and 4 MiB per image in one request, a 16 MiB request body,
// and a resize edge in 64..1024. 512 pixels is the default edge, which the engine-owned thumbnail
// already has.
const (
	defaultImageMaxEdge = 512
	minImageMaxEdge     = 64
	maxImageMaxEdge     = 1024
	maxImageBytes       = 4 << 20
	maxImagesPerRequest = 32
	// maxImageRequestBytes bounds the raw image bytes of one request so its
	// body stays inside the service's 16 MiB multimodal limit. Base64 turns
	// 11 MiB into at most 4*ceil(b/3) per image, under 14.67 MiB plus 86 bytes
	// over 32 images; each item's JSON keys and its bounded joint text, even
	// with every rune escaped, add under 15 KiB, so 32 items stay under
	// 15.2 MiB. 12 MiB would already need 16 MiB for base64 alone.
	// See TestImageRequestBodyFitsServiceLimit.
	maxImageRequestBytes = 11 << 20
	// maxImageRequestBody is the service's multimodal body limit.
	maxImageRequestBody = 16 << 20
)

// maxSegments is the declared max_segments: 256 text passages, plus one
// segment for each of the at most 256 Blob Parts a Version carries when
// images are enabled (expanded up to the contract limit of 1024 when opt-in
// multi-vector joint or crop modes are enabled).
func (c configuration) maxSegments() int {
	if c.EnableImages {
		if c.EmitJointImageVector || c.ImageCropMode == "quads_70" {
			return 1024
		}
		return 512
	}
	return 256
}

// imageMediaTypes are the image Blob Parts the model reads.
var imageMediaTypes = map[string]bool{"image/jpeg": true, "image/png": true, "image/webp": true}

func defaultConfiguration() configuration {
	return configuration{PluginID: pluginID, SendDimensions: true, Metric: "cosine", Revision: "1", PluginVersion: "1.2.0", MaxTokens: 512, BatchSize: 16, BatchWaitMS: 25, BatchTokens: 8192, RequestTimeoutMS: 4000, CallBudgetMS: 30000, MaxRetries: 2, MaxConcurrentRequests: 4, BodyTokens: 512, MaxChunks: 4, RebalanceTail: true, TailMinFraction: 0.25, TitleSource: "title", DocumentTemplate: "{prefix}{text}", QueryTemplate: "{prefix}{query}"}
}

func parseConfiguration(raw []byte) (configuration, error) {
	c := defaultConfiguration()
	input := struct {
		*configuration
		EnableImages json.RawMessage `json:"enable_images"`
	}{configuration: &c}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&input); err != nil {
		return c, fmt.Errorf("configuration must contain only declared fields")
	}
	if dec.Decode(new(any)) != io.EOF {
		return c, fmt.Errorf("configuration must be one JSON object")
	}
	c.EnableImages = c.PluginID == pluginID && c.Format == "openai"
	if len(input.EnableImages) != 0 {
		var enabled *bool
		if err := json.Unmarshal(input.EnableImages, &enabled); err != nil || enabled == nil {
			return c, fmt.Errorf("enable_images must be a boolean")
		}
		c.EnableImages = *enabled
	}
	if len(c.PluginID) > 40 || !rePluginID.MatchString(c.PluginID) {
		return c, fmt.Errorf("plugin_id must be a plugin identifier of at most 40 characters")
	}
	if c.BodyTokens < 8 || c.BodyTokens > 32768 || c.MaxChunks < 1 || c.MaxChunks > 256 || c.TailMinFraction < 0 || c.TailMinFraction > 0.5 {
		return c, fmt.Errorf("invalid packing budget, cap or tail settings")
	}
	if c.OverlapTokens < 0 || c.OverlapTokens > c.BodyTokens/2 {
		return c, fmt.Errorf("overlap_tokens must be between 0 and body_tokens/2")
	}
	if c.LeadMaxTokens < 0 || (c.LeadMaxTokens > 0 && (c.LeadMaxTokens < 32 || c.LeadMaxTokens > c.BodyTokens)) {
		return c, fmt.Errorf("lead_max_tokens must be 0 or between 32 and body_tokens")
	}
	switch c.ContextualAnchor {
	case "", "title_in_text", "title_lead_text", "title_lead_slot":
	default:
		return c, fmt.Errorf("invalid contextual_anchor")
	}
	if c.TitleSource != "title" && c.TitleSource != "none" && c.TitleSource != "inline" {
		return c, fmt.Errorf("invalid title_source")
	}
	if c.ContextualAnchor == "title_lead_slot" && !strings.Contains(c.DocumentTemplate, "{title}") && c.TitleSource != "inline" {
		return c, fmt.Errorf("contextual_anchor title_lead_slot requires {title} in document_template or title_source inline")
	}
	if err := validateTemplate(c.DocumentTemplate, "text", c.DocumentPrefix, "title"); err != nil {
		return c, fmt.Errorf("document_template: %w", err)
	}
	if err := validateTemplate(c.QueryTemplate, "query", c.QueryPrefix); err != nil {
		return c, fmt.Errorf("query_template: %w", err)
	}
	// The visual template may leave out the prefix: an empty prefix argument
	// keeps {prefix} allowed without requiring it.
	if c.QueryTemplateVisual != "" {
		if err := validateTemplate(c.QueryTemplateVisual, "query", ""); err != nil {
			return c, fmt.Errorf("query_template_visual: %w", err)
		}
	}
	if len(c.TitleContextParts) == 0 {
		c.TitleContextParts = nil
	}
	if len(c.TitleContextParts) > 16 {
		return c, fmt.Errorf("too many title_context_parts")
	}
	for _, key := range c.TitleContextParts {
		if key == "" || strings.ContainsRune(key, 0) {
			return c, fmt.Errorf("invalid title context key")
		}
	}
	if c.Tokenizer != nil && (c.Tokenizer.Python == "" || c.Tokenizer.Model == "" || strings.ContainsRune(c.Tokenizer.Python, 0) || strings.ContainsRune(c.Tokenizer.Model, 0) || !reSHA256.MatchString(c.Tokenizer.SHA256)) {
		return c, fmt.Errorf("tokenizer requires python, model and sha256")
	}
	if c.TokenizerProcesses < 0 || c.TokenizerProcesses > 32 {
		return c, fmt.Errorf("tokenizer_processes must be between 0 and 32")
	}
	u, err := url.Parse(c.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return c, fmt.Errorf("base_url must be an HTTP(S) base without credentials, query or fragment")
	}
	if c.Format != "openai" && c.Format != "cohere" {
		return c, fmt.Errorf("format must be openai or cohere")
	}
	switch {
	case c.EncodingFormat == "" || c.EncodingFormat == "float":
	case c.EncodingFormat == "base64" && c.Format == "openai":
	default:
		return c, fmt.Errorf("encoding_format must be float, or base64 with format openai")
	}
	if c.Auth != "bearer" && c.Auth != "api-key" && c.Auth != "none" {
		return c, fmt.Errorf("auth must be bearer, api-key or none")
	}
	if c.Model == "" || len(c.Model) > 256 || c.Revision == "" || !reRevision.MatchString(c.Revision) {
		return c, fmt.Errorf("model and model_revision must be nonempty and bounded")
	}
	if !reSemver.MatchString(c.PluginVersion) {
		return c, fmt.Errorf("plugin_version must be MAJOR.MINOR.PATCH")
	}
	if c.Dimensions < 1 || c.Dimensions > 4096 || (c.Metric != "cosine" && c.Metric != "dot" && c.Metric != "l2") {
		return c, fmt.Errorf("invalid dimensions or metric")
	}
	if c.MaxTokens < 8 || c.MaxTokens > 32768 || c.BatchSize < 1 || c.BatchSize > c.maxBatchSize() || c.BatchTokens < c.MaxTokens || c.BatchTokens > 1048576 {
		return c, fmt.Errorf("invalid segment or batch limits")
	}
	// Without a tokenizer, UTF-8 bytes conservatively count as tokens. The
	// actual expanded title and source input are checked during packing/querying.
	if c.Tokenizer == nil && (len(c.documentInput("", ""))+specialTokens >= c.MaxTokens || len(c.queryInput(""))+specialTokens >= c.MaxTokens ||
		len(c.queryInputFor("", []string{"image"}))+specialTokens >= c.MaxTokens) {
		return c, fmt.Errorf("templates and prefixes leave no text budget")
	}
	if c.RequestTimeoutMS < 100 || c.RequestTimeoutMS > 30000 || c.CallBudgetMS < 100 || c.CallBudgetMS > 90000 || c.MaxRetries < 0 || c.MaxRetries > 5 {
		return c, fmt.Errorf("invalid timeout or retry bounds")
	}
	if c.BatchWaitMS < 0 || c.BatchWaitMS > 100 {
		return c, fmt.Errorf("batch_wait_ms must be between 0 and 100")
	}
	if c.BatchWaitMS >= c.CallBudgetMS {
		return c, fmt.Errorf("batch_wait_ms must be less than call_budget_ms")
	}
	if c.MaxConcurrentRequests < 1 || c.MaxConcurrentRequests > 64 {
		return c, fmt.Errorf("max_concurrent_requests must be between 1 and 64")
	}
	if c.InputPrice != nil && (*c.InputPrice < 0 || *c.InputPrice > 1000000) {
		return c, fmt.Errorf("invalid input price")
	}
	switch c.ImageCropMode {
	case "", "none", "quads_70":
	default:
		return c, fmt.Errorf("image_crop_mode must be empty, none, or quads_70")
	}
	if !c.EnableImages && c.ImageMaxEdge != 0 {
		return c, fmt.Errorf("image_max_edge requires enable_images")
	}
	if c.PairedImageVisionReuse && (!c.EnableImages || !c.EmitJointImageVector || c.Format != "openai") {
		return c, fmt.Errorf("paired_image_vision_reuse requires OpenAI image and joint embedding")
	}
	if c.MarkIngestionWorkload && c.Format != "openai" {
		return c, fmt.Errorf("mark_ingestion_workload requires OpenAI format")
	}
	if !c.EnableImages && c.EmitJointImageVector {
		return c, fmt.Errorf("emit_joint_image_vector requires enable_images")
	}
	if !c.EnableImages && c.ImageCropMode != "" {
		return c, fmt.Errorf("image_crop_mode requires enable_images")
	}
	if !c.EnableImages && c.QueryTemplateVisual != "" {
		return c, fmt.Errorf("query_template_visual requires enable_images")
	}
	if c.EnableImages {
		if c.ImageMaxEdge == 0 {
			c.ImageMaxEdge = defaultImageMaxEdge
		}
		if c.ImageMaxEdge < minImageMaxEdge || c.ImageMaxEdge > maxImageMaxEdge {
			return c, fmt.Errorf("image_max_edge must be between %d and %d", minImageMaxEdge, maxImageMaxEdge)
		}
		if c.Format != "openai" {
			return c, fmt.Errorf("enable_images requires format openai")
		}
	}
	for _, s := range []string{c.Model, c.Revision, c.QueryPrefix, c.DocumentPrefix} {
		if strings.ContainsRune(s, 0) {
			return c, fmt.Errorf("configuration strings must not contain NUL")
		}
	}
	return c, nil
}

func (c configuration) spaceID() string {
	// Endpoint, credentials and execution tuning do not change vector meaning.
	contextParts := c.TitleContextParts
	if len(contextParts) == 0 {
		contextParts = nil
	}
	semantics := []any{c.Format, c.Model, c.Dimensions, c.Metric, c.Revision, c.QueryPrefix, c.DocumentPrefix, c.DocumentTemplate, c.QueryTemplate, c.TitleSource, contextParts, "separate_passages:v1"}
	if c.OverlapTokens > 0 || c.LeadMaxTokens > 0 || c.IncludeTitleInLead || c.ContextualAnchor != "" || c.NormalizeWireText || c.DualLeadSegment {
		semantics = append(semantics, map[string]any{
			"overlap_tokens":        c.OverlapTokens,
			"lead_max_tokens":       c.LeadMaxTokens,
			"include_title_in_lead": c.IncludeTitleInLead,
			"contextual_anchor":     c.ContextualAnchor,
			"normalize_wire_text":   c.NormalizeWireText,
			"dual_lead_segment":     c.DualLeadSegment,
		})
	}
	// Image vectors share the space, so indexing images is a new space; the
	// default edge keeps the shorter identity.
	if c.EnableImages {
		semantics = append(semantics, "multimodal:image:v1")
		if c.ImageMaxEdge != defaultImageMaxEdge {
			semantics = append(semantics, map[string]any{"image_max_edge": c.ImageMaxEdge})
		}
		if c.EmitJointImageVector || c.ImageCropMode == "quads_70" {
			opts := map[string]any{}
			if c.EmitJointImageVector {
				opts["emit_joint_image_vector"] = true
			}
			if c.ImageCropMode == "quads_70" {
				opts["image_crop_mode"] = c.ImageCropMode
			}
			semantics = append(semantics, opts)
		}
		if c.QueryTemplateVisual != "" {
			semantics = append(semantics, map[string]any{"query_template_visual": c.QueryTemplateVisual})
		}
	}
	raw, _ := json.Marshal(semantics)
	sum := sha256.Sum256(raw)
	slug := strings.Trim(reSlugNonAlnum.ReplaceAllString(strings.ToLower(c.Model), "-"), "-")
	if slug == "" {
		slug = "model"
	}
	if slug[0] < 'a' || slug[0] > 'z' {
		slug = "m-" + slug
	}
	owner := c.PluginID
	if owner == "" {
		owner = pluginID
	}
	suffix := fmt.Sprintf("-%d-%s", c.Dimensions, hex.EncodeToString(sum[:8]))
	limit := min(28, 64-len(owner)-1-len(suffix))
	if len(slug) > limit {
		slug = slug[:limit]
	}
	return owner + "." + slug + suffix
}

func (c configuration) maxBatchSize() int {
	if c.Format == "cohere" {
		return 96
	}
	return 128
}

func executionInteger(minimum, maximum, fallback int) map[string]any {
	return map[string]any{"type": "integer", "minimum": minimum, "maximum": maximum, "default": fallback}
}

func (c configuration) manifest(command []string) ([]byte, error) {
	raw, _ := json.Marshal(c)
	var fields map[string]any
	_ = json.Unmarshal(raw, &fields)
	if !c.EnableImages && c.PluginID == pluginID {
		// Only the canonical owner defaults to images for the OpenAI protocol.
		fields["enable_images"] = false
	}
	props := map[string]any{}
	for k, v := range fields {
		props[k] = map[string]any{"const": v}
	}
	// Empty optional context has one semantic identity, while both explicit
	// null/empty arrays and omission remain valid installer input.
	if len(c.TitleContextParts) == 0 {
		props["title_context_parts"] = map[string]any{"enum": []any{nil, []string{}}}
	}
	if c.Tokenizer == nil {
		props["tokenizer"] = map[string]any{"const": nil}
	}
	if c.InputPrice == nil {
		props["usd_per_million_tokens"] = map[string]any{"const": nil}
	}
	// Process-owned execution settings remain valid in existing engine pins,
	// but their values are loaded from the role's local file at startup.
	encodingFormats := []string{"", "float"}
	if c.Format == "openai" {
		encodingFormats = append(encodingFormats, "base64")
	}
	defaults := defaultConfiguration()
	execution := map[string]map[string]any{
		"tokenizer_processes":       executionInteger(0, 32, defaults.TokenizerProcesses),
		"max_concurrent_requests":   executionInteger(1, 64, defaults.MaxConcurrentRequests),
		"batch_size":                executionInteger(1, c.maxBatchSize(), defaults.BatchSize),
		"max_batch_tokens":          executionInteger(c.MaxTokens, 1048576, max(c.MaxTokens, defaults.BatchTokens)),
		"request_timeout_ms":        executionInteger(100, 30000, defaults.RequestTimeoutMS),
		"call_budget_ms":            executionInteger(100, 90000, defaults.CallBudgetMS),
		"batch_wait_ms":             executionInteger(0, 100, defaults.BatchWaitMS),
		"max_retries":               executionInteger(0, 5, defaults.MaxRetries),
		"encoding_format":           {"enum": encodingFormats, "default": defaults.EncodingFormat},
		"paired_image_vision_reuse": {"type": "boolean", "default": defaults.PairedImageVisionReuse},
		"mark_ingestion_workload":   {"type": "boolean", "default": defaults.MarkIngestionWorkload},
	}
	if c.Format != "openai" {
		execution["mark_ingestion_workload"] = map[string]any{"const": false}
	}
	if c.Format != "openai" || !c.EnableImages || !c.EmitJointImageVector {
		execution["paired_image_vision_reuse"] = map[string]any{"const": false}
	}
	keys := make([]string, 0, len(execution))
	for key, schema := range execution {
		schema["readOnly"] = true
		props[key] = schema
		keys = append(keys, key)
	}
	slices.Sort(keys)
	// Keep optional packing fields valid in schema even when serialized with
	// omitempty zero values so explicit default keys pass additionalProperties: false.
	for k, def := range map[string]any{
		"overlap_tokens":        0,
		"lead_max_tokens":       0,
		"include_title_in_lead": false,
		"contextual_anchor":     "",
		"normalize_wire_text":   false,
		"dual_lead_segment":     false,
	} {
		if _, ok := props[k]; !ok {
			props[k] = map[string]any{"const": def}
		}
	}
	schema := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"format", "base_url", "auth", "model", "dimensions"}, "properties": props}
	modalities := []string{"text"}
	pluginAPI := ">=0.18.0 <0.19.0"
	if c.EnableImages {
		modalities = []string{"text", "image"}
		pluginAPI = ">=0.23.0 <0.24.0"
		// The engine sends target_modalities only to a range admitting only
		// Plugin API 0.24 or later.
		if c.QueryTemplateVisual != "" {
			pluginAPI = ">=0.24.0 <0.25.0"
		}
	}
	space := map[string]any{"version": c.Revision, "model": c.Model, "dimensions": c.Dimensions, "metric": c.Metric, "indexes": modalities, "query_modalities": modalities}
	if c.InputPrice != nil {
		space["input_price"] = map[string]any{"usd_per_million_tokens": *c.InputPrice}
	}
	description := "Text passages embedded with a configured hosted or OpenAI-compatible model."
	if c.EnableImages {
		description = "Text passages and images embedded in a shared vector space."
	}
	m := map[string]any{"id": c.PluginID, "version": c.PluginVersion, "description": description, "compatibility": map[string]string{"engine": ">=0.1.0 <0.3.0", "plugin_api": pluginAPI}, "contributions": map[string]any{"ingestion": map[string]any{"paging": true, "spaces": map[string]any{c.spaceID(): space}, "timeout_ms": 120000, "query_timeout_ms": 10000, "limits": map[string]int{"max_segments": c.maxSegments()}}}, "configuration": map[string]any{"schema": schema, "execution_keys": keys}, "secrets": []any{map[string]any{"name": "EMBED_API_KEY", "required": c.Auth != "none", "description": "Provider key from the plugin environment; required by bearer and api-key authentication. Never put it in configuration."}}, "run": map[string]any{"command": command}}
	return json.MarshalIndent(m, "", "  ")
}

// Templates are deliberately limited to named substitutions, with no recursive
// expansion or expressions. Validate before any input reaches a provider.
func validateTemplate(template, required, prefix string, optional ...string) error {
	if strings.ContainsRune(template, 0) {
		return fmt.Errorf("must not contain NUL")
	}
	allowed := map[string]bool{required: true, "prefix": true}
	for _, key := range optional {
		allowed[key] = true
	}
	seen := map[string]bool{}
	for rest := template; rest != ""; {
		start := strings.IndexAny(rest, "{}")
		if start < 0 {
			break
		}
		if rest[start] != '{' {
			return fmt.Errorf("unmatched template brace")
		}
		key, tail, ok := strings.Cut(rest[start+1:], "}")
		if !ok || !allowed[key] {
			return fmt.Errorf("unsupported or unclosed placeholder")
		}
		seen[key] = true
		rest = tail
	}
	if !seen[required] {
		return fmt.Errorf("must contain {%s}", required)
	}
	if prefix != "" && !seen["prefix"] {
		return fmt.Errorf("nonempty prefix requires {prefix}")
	}
	return nil
}

package plugins

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/The-Vibe-Company/quivr/contracts"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// EngineMaxResponseBytes caps any declared max_response_bytes: the engine never
// reads a larger normalizer response.
const EngineMaxResponseBytes = 16 << 20

// Issue codes for normalizer output judged in its invocation context.
const (
	CodeResponseTooLarge        = "response_too_large"
	CodeTooManyParts            = "too_many_parts"
	CodeForeignBlob             = "foreign_blob"
	CodeUnverifiedBlob          = "unverified_blob"
	CodeUndeclaredNamespace     = "undeclared_namespace"
	CodeUndeclaredSchemaVersion = "undeclared_schema_version"
	CodeInvalidExtension        = "invalid_extension"
)

// MaxResponseBytes is the response bound for a normalizer: the declared
// max_response_bytes (or its default), capped by EngineMaxResponseBytes.
func MaxResponseBytes(m *Manifest) int {
	limit := DefaultMaxResponseBytes
	if m != nil && m.Contributions.Normalizer != nil && m.Contributions.Normalizer.Limits.MaxResponseBytes > 0 {
		limit = m.Contributions.Normalizer.Limits.MaxResponseBytes
	}
	return min(limit, EngineMaxResponseBytes)
}

// InputBlob is the input Blob named by a normalizer request.
type InputBlob struct {
	BlobID    string `json:"blob_id"`
	MediaType string `json:"media_type"`
	SHA256    string `json:"sha256"`
}

// VerifiedBlob is a Blob whose bytes the caller has verified: the engine's Blob
// store, or the file the Contract Runner served.
type VerifiedBlob struct {
	ID, MediaType, SHA256 string
}

// OutputContext is what the engine knows about one invocation when it judges
// the plugin's answer.
type OutputContext struct {
	Manifest *Manifest
	Input    InputBlob
	// VerifyBlob resolves a Blob id to its verified identity. Nil means only
	// the input Blob is known, with the request's media type and checksum.
	VerifyBlob func(ctx context.Context, id string) (VerifiedBlob, error)
}

// InputFromRequest reads the input Blob of a normalizer request body.
func InputFromRequest(request []byte) (InputBlob, error) {
	var r struct {
		Input InputBlob `json:"input"`
	}
	err := json.Unmarshal(request, &r)
	return r.Input, err
}

// Violation is a rejection of plugin output with a stable issue code. Its
// error resolves through Kind (content.ErrInvalid or content.ErrUnsupported)
// like content.ManifestViolation, so engine callers map it unchanged.
type Violation struct {
	Kind   error
	Code   string
	Path   string
	Detail string
}

func (v *Violation) Error() string { return v.Kind.Error() }
func (v *Violation) Unwrap() error { return v.Kind }

// CheckNormalizerOutput judges a 200 normalizer response exactly as the engine
// does before anything is committed: the response bound, the response schema
// (unknown fields are rejected), the declared max_parts, the engine's
// structural Manifest rules (content.CheckManifest), Blob Parts that may
// reference only the verified input Blob, and extensions (top-level and on
// Parts) only in namespaces and schema versions the manifest declares, with
// data valid against the declared schema, and part_media and derivatives
// (checkNormalizerMedia) only from a plugin that negotiated them.
func CheckNormalizerOutput(ctx context.Context, raw []byte, oc OutputContext) []Issue {
	if limit := MaxResponseBytes(oc.Manifest); len(raw) > limit {
		return []Issue{{Code: CodeResponseTooLarge, Message: fmt.Sprintf("the response is %d bytes; the limit is %d (declared max_response_bytes, capped by the engine at %d)", len(raw), limit, EngineMaxResponseBytes)}}
	}
	if issues := ValidateDocument("normalizer-response.schema.json", raw); len(issues) > 0 {
		return issues
	}
	var response struct {
		Manifest    content.Manifest        `json:"manifest"`
		Extensions  content.Extensions      `json:"extensions"`
		PartMedia   []content.BlobPartFacts `json:"part_media"`
		Derivatives []NormalizerDerivative  `json:"derivatives"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return []Issue{{Code: CodeSchema, Path: "/manifest", Message: err.Error()}}
	}
	m := &response.Manifest
	if oc.Manifest != nil && oc.Manifest.Contributions.Normalizer != nil {
		if limit := oc.Manifest.Contributions.Normalizer.Limits.MaxParts; limit > 0 && len(m.Parts) > limit {
			return []Issue{{Code: CodeTooManyParts, Path: "/manifest/parts",
				Message: fmt.Sprintf("%d Parts exceed the declared max_parts %d", len(m.Parts), limit)}}
		}
	}
	validator := newDeclaredExtensions(oc.Manifest)
	err := content.CheckManifest(m, func(i int) error {
		p := m.Parts[i]
		prefix := fmt.Sprintf("/manifest/parts/%d", i)
		if p.Content.Kind == "blob" {
			if err := checkBlobPart(ctx, oc, p); err != nil {
				return withPrefix(err, prefix+"/content")
			}
		}
		return withPrefix(content.CheckExtensions(ctx, validator, p.Extensions), prefix+"/extensions")
	})
	if err == nil {
		err = withPrefix(content.CheckExtensions(ctx, validator, response.Extensions), "/extensions")
	}
	if err == nil {
		err = checkNormalizerMedia(m, oc, response.PartMedia, response.Derivatives)
	}
	if err == nil {
		return nil
	}
	return []Issue{issueFrom(err)}
}

func checkBlobPart(ctx context.Context, oc OutputContext, p content.Part) error {
	ref := p.Content
	if ref.BlobID != oc.Input.BlobID {
		return &Violation{Kind: content.ErrUnverifiedBlob, Code: CodeForeignBlob, Path: "/blob_id",
			Detail: fmt.Sprintf("Part %q references Blob %s; Plugin API 0.1 Blob Parts may reference only the input Blob %s", p.Key, ref.BlobID, oc.Input.BlobID)}
	}
	verified := VerifiedBlob{ID: oc.Input.BlobID, MediaType: oc.Input.MediaType, SHA256: oc.Input.SHA256}
	if oc.VerifyBlob != nil {
		var err error
		if verified, err = oc.VerifyBlob(ctx, ref.BlobID); err != nil {
			return &Violation{Kind: content.ErrUnverifiedBlob, Code: CodeUnverifiedBlob, Path: "/blob_id",
				Detail: fmt.Sprintf("Part %q references the input Blob %s, which cannot be verified: %v", p.Key, ref.BlobID, err)}
		}
	}
	switch {
	case verified.MediaType != ref.MediaType:
		return &Violation{Kind: content.ErrUnverifiedBlob, Code: CodeUnverifiedBlob, Path: "/media_type",
			Detail: fmt.Sprintf("Part %q references the input Blob %s as %s; the verified Blob is %s", p.Key, ref.BlobID, ref.MediaType, verified.MediaType)}
	case verified.SHA256 != oc.Input.SHA256:
		return &Violation{Kind: content.ErrUnverifiedBlob, Code: CodeUnverifiedBlob, Path: "/blob_id",
			Detail: fmt.Sprintf("Part %q references Blob %s whose verified sha256 %s differs from the input sha256 %s", p.Key, ref.BlobID, verified.SHA256, oc.Input.SHA256)}
	}
	return nil
}

func withPrefix(err error, prefix string) error {
	var v *Violation
	if errors.As(err, &v) {
		v.Path = prefix + v.Path
	}
	return err
}

func issueFrom(err error) Issue {
	var v *Violation
	if errors.As(err, &v) {
		return Issue{Code: v.Code, Path: v.Path, Message: v.Detail}
	}
	var mv *content.ManifestViolation
	if errors.As(err, &mv) {
		return Issue{Code: CodeInvalidManifest, Path: "/manifest", Message: mv.Detail + " (engine code " + mv.Error() + ")"}
	}
	return Issue{Code: CodeInvalidManifest, Path: "/manifest", Message: err.Error()}
}

// declaredExtensions validates extensions against the namespaces a plugin
// manifest declares. It implements content.ExtensionValidator, the seam the
// engine uses to register plugin-owned namespaces. Errors are *Violation.
type declaredExtensions struct {
	plugin  string
	schemas map[string]map[string]*jsonschema.Schema
	errs    map[string]error
	// noPersons refuses common metadata persons from a plugin whose range
	// admits a Plugin API before 0.25 (depicted_persons): its declared
	// contract has no such key. Content without a plugin may carry it.
	noPersons bool
	pluginAPI string
}

// maxCompiledExtensions bounds the compiled-schema cache. Only the manifests
// a process has loaded fill it, so it rarely holds more than a few entries.
const maxCompiledExtensions = 256

// compiledExtensions caches each manifest's compiled extension schemas. A
// validator is read-only once built and every compiled schema is safe for
// concurrent use, so one validator serves every check of its manifest.
var compiledExtensions = struct {
	sync.Mutex
	byKey map[[sha256.Size]byte]*declaredExtensions
}{byKey: map[[sha256.Size]byte]*declaredExtensions{}}

// newDeclaredExtensions returns the validator of the manifest's declared
// extension schemas, compiling it on first use. Its key is the SHA-256 of
// the plugin ID and the canonical JSON of the declared schemas, never the
// manifest's address or its ID and version alone: a manifest reloaded with
// other schemas under the same version compiles its own.
func newDeclaredExtensions(m *Manifest) *declaredExtensions {
	key, ok := extensionsKey(m)
	if !ok {
		return compileDeclaredExtensions(m)
	}
	compiledExtensions.Lock()
	d, hit := compiledExtensions.byKey[key]
	compiledExtensions.Unlock()
	if hit {
		return d
	}
	d = compileDeclaredExtensions(m)
	compiledExtensions.Lock()
	if len(compiledExtensions.byKey) >= maxCompiledExtensions {
		clear(compiledExtensions.byKey)
	}
	compiledExtensions.byKey[key] = d
	compiledExtensions.Unlock()
	return d
}

// extensionsKey identifies everything a compiled validator depends on: no
// manifest, or the plugin ID its violations name, its plugin_api range (which
// decides depicted persons) and its declared schemas.
// Map keys marshal sorted and each raw schema compacted.
func extensionsKey(m *Manifest) ([sha256.Size]byte, bool) {
	h := sha256.New()
	if m == nil {
		h.Write([]byte{0})
	} else {
		declared, err := json.Marshal(m.Extensions)
		if err != nil {
			return [sha256.Size]byte{}, false
		}
		id, _ := json.Marshal(m.ID)
		pluginAPI, _ := json.Marshal(m.Compatibility.PluginAPI)
		h.Write([]byte{1})
		h.Write(id)
		h.Write(pluginAPI)
		h.Write(declared)
	}
	var key [sha256.Size]byte
	h.Sum(key[:0])
	return key, true
}

// compileDeclaredExtensions compiles the manifest's declared extension schemas and
// always installs the reserved common metadata schema. A nil manifest declares
// no plugin-owned namespaces, but common metadata remains available.
func compileDeclaredExtensions(m *Manifest) *declaredExtensions {
	d := &declaredExtensions{schemas: map[string]map[string]*jsonschema.Schema{}, errs: map[string]error{}}
	schema, err := contracts.CompileCommonMetadata()
	d.schemas[content.CommonMetadataNamespace] = map[string]*jsonschema.Schema{}
	if err != nil {
		d.errs[content.CommonMetadataNamespace+"\x00"+content.CommonMetadataVersion] = err
	} else {
		d.schemas[content.CommonMetadataNamespace][content.CommonMetadataVersion] = schema
	}
	if m == nil {
		return d
	}
	d.plugin = m.ID
	d.noPersons = !m.SupportsDepictedPersons()
	d.pluginAPI = m.Compatibility.PluginAPI
	for namespace, versions := range m.Extensions {
		// Common metadata is built in and authoritative. A plugin never owns
		// this namespace, even if an old manifest happens to repeat it.
		if namespace == content.CommonMetadataNamespace {
			continue
		}
		d.schemas[namespace] = map[string]*jsonschema.Schema{}
		for version, raw := range versions {
			value, err := decodeInstance(raw)
			var schema *jsonschema.Schema
			if err == nil {
				schema, err = compileUserSchema(value)
			}
			if err != nil {
				d.errs[namespace+"\x00"+version] = err
				continue
			}
			d.schemas[namespace][version] = schema
		}
	}
	return d
}

// Validate implements content.ExtensionValidator.
func (d *declaredExtensions) Validate(_ context.Context, exts content.Extensions) error {
	namespaces := make([]string, 0, len(exts))
	for ns := range exts {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces)
	for _, ns := range namespaces {
		ext := exts[ns]
		path := "/" + pointerToken(ns)
		versions, ok := d.schemas[ns]
		if !ok {
			return &Violation{Kind: content.ErrUnsupported, Code: CodeUndeclaredNamespace, Path: path,
				Detail: fmt.Sprintf("extension namespace %q is not declared by plugin %q; declare it under extensions in quivr-plugin.yaml", ns, d.plugin)}
		}
		schema, ok := versions[ext.SchemaVersion]
		if !ok {
			detail := fmt.Sprintf("schema version %q of %q is not declared", ext.SchemaVersion, ns)
			if err := d.errs[ns+"\x00"+ext.SchemaVersion]; err != nil {
				detail = fmt.Sprintf("schema version %q of %q does not compile: %v", ext.SchemaVersion, ns, err)
			}
			return &Violation{Kind: content.ErrUnsupported, Code: CodeUndeclaredSchemaVersion, Path: path + "/schema_version", Detail: detail}
		}
		data, err := json.Marshal(ext.Data)
		if err != nil {
			return &Violation{Kind: content.ErrInvalid, Code: CodeInvalidExtension, Path: path + "/data", Detail: err.Error()}
		}
		if string(data) == "null" {
			data = []byte("{}")
		}
		// The engine stores extension data as JSON text, which cannot hold
		// NUL; like Part text, such output is invalid, not retryable.
		if containsNUL(ext.Data) {
			return &Violation{Kind: content.ErrInvalid, Code: CodeInvalidExtension, Path: path + "/data",
				Detail: fmt.Sprintf("%q data contains a NUL character, which the engine cannot store", ns)}
		}
		instance, err := decodeInstance(data)
		if err == nil {
			err = schema.Validate(instance)
		}
		if err != nil {
			detail := err.Error()
			var verr *jsonschema.ValidationError
			if errors.As(err, &verr) {
				if leaves := leafIssues(verr, CodeInvalidExtension, ""); len(leaves) > 0 {
					detail = fmt.Sprintf("at %s: %s", orRoot(leaves[0].Path), leaves[0].Message)
				}
			}
			return &Violation{Kind: content.ErrInvalid, Code: CodeInvalidExtension, Path: path + "/data",
				Detail: fmt.Sprintf("%q data does not match its declared schema version %q: %s", ns, ext.SchemaVersion, detail)}
		}
		if _, ok := ext.Data[commonMetadataPersons]; ok && d.noPersons && ns == content.CommonMetadataNamespace {
			return &Violation{Kind: content.ErrInvalid, Code: CodeInvalidExtension, Path: path + "/data/" + commonMetadataPersons,
				Detail: fmt.Sprintf("%q persons requires a plugin_api range admitting only Plugin API %s or later; plugin %q declares %q",
					ns, FeatureSince(FeatureDepictedPersons), d.plugin, d.pluginAPI)}
		}

	}
	return nil
}

// containsNUL reports whether a decoded JSON value holds a NUL character in a
// string or an object key.
func containsNUL(v any) bool {
	switch v := v.(type) {
	case string:
		return strings.ContainsRune(v, 0)
	case map[string]any:
		for k, e := range v {
			if strings.ContainsRune(k, 0) || containsNUL(e) {
				return true
			}
		}
	case []any:
		for _, e := range v {
			if containsNUL(e) {
				return true
			}
		}
	}
	return false
}

func orRoot(path string) string {
	if path == "" {
		return "/"
	}
	return path
}

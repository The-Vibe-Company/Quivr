package plugins_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

const outputManifest = `id: acme.pages
version: 1.0.0
compatibility:
  engine: ">=0.1.0 <0.3.0"
  plugin_api: ">=0.1.0 <0.2.0"
contributions:
  normalizer:
    media_types: [application/pdf]
    limits:
      max_parts: 3
extensions:
  acme.pages.stats:
    "1":
      type: object
      additionalProperties: false
      required: [pages]
      properties:
        pages: {type: integer, minimum: 0}
  acme.pages.notes:
    "1": {type: object}
`

func outputContext(t *testing.T) plugins.OutputContext {
	t.Helper()
	return outputContextFor(t, outputManifest)
}

func outputContextFor(t *testing.T, manifest string) plugins.OutputContext {
	t.Helper()
	report := plugins.Validate([]byte(manifest))
	if !report.Valid {
		t.Fatalf("manifest: %+v", report.Errors)
	}
	sum := strings.Repeat("a", 64)
	return plugins.OutputContext{
		Manifest: report.Manifest,
		Input:    plugins.InputBlob{BlobID: "blob-1", MediaType: "application/pdf", SHA256: sum},
		VerifyBlob: func(_ context.Context, id string) (plugins.VerifiedBlob, error) {
			if id != "blob-1" {
				return plugins.VerifiedBlob{}, errors.New("unknown")
			}
			return plugins.VerifiedBlob{ID: id, MediaType: "application/pdf", SHA256: sum}, nil
		},
	}
}

func TestCheckNormalizerOutput(t *testing.T) {
	cases := []struct {
		name, body string
		code, want string
	}{
		{"valid with input Blob Part and declared extension", `{"manifest":{"kind":"manifest","parts":[
			{"key":"pdf","role":"original","content":{"kind":"blob","blob_id":"blob-1","media_type":"application/pdf"}},
			{"key":"p1","parent_key":"pdf","role":"page","content":{"kind":"text","text":"one"},
			 "extensions":{"acme.pages.stats":{"schema_version":"1","data":{"pages":1}}}}]},
			 "extensions":{"acme.pages.stats":{"schema_version":"1","data":{"pages":1}}}}`, "", ""},
		{"common metadata needs no manifest declaration", `{"manifest":{"kind":"manifest","parts":[{"key":"a","role":"r","content":{"kind":"text","text":"x"}}]},
			"extensions":{"quivr.metadata":{"schema_version":"1","data":{"language":"en","source_type":"rss"}}}}`, "", ""},
		{"common metadata invalid date", `{"manifest":{"kind":"manifest","parts":[{"key":"a","role":"r","content":{"kind":"text","text":"x"}}]},
			"extensions":{"quivr.metadata":{"schema_version":"1","data":{"published_at":"not-a-date"}}}}`, plugins.CodeInvalidExtension, "published_at"},
		{"common metadata unknown key on a Part", `{"manifest":{"kind":"manifest","parts":[{"key":"a","role":"r","content":{"kind":"text","text":"x"},
			"extensions":{"quivr.metadata":{"schema_version":"1","data":{"unknown":"x"}}}}]}}`, plugins.CodeInvalidExtension, "unknown"},
		{"unknown response field", `{"manifest":{"kind":"manifest","parts":[{"key":"a","role":"r","content":{"kind":"text","text":"x"}}]},"extra":1}`,
			plugins.CodeSchema, "extra"},
		{"engine Manifest rule", `{"manifest":{"kind":"manifest","parts":[{"key":"a","role":"r","content":{"kind":"text","text":"x\u0000"}}]}}`,
			plugins.CodeInvalidManifest, "without NUL"},
		{"declared max_parts", `{"manifest":{"kind":"manifest","parts":[
			{"key":"a","role":"r","content":{"kind":"text","text":"x"}},{"key":"b","role":"r","content":{"kind":"text","text":"x"}},
			{"key":"c","role":"r","content":{"kind":"text","text":"x"}},{"key":"d","role":"r","content":{"kind":"text","text":"x"}}]}}`,
			plugins.CodeTooManyParts, "max_parts 3"},
		{"foreign Blob", `{"manifest":{"kind":"manifest","parts":[{"key":"a","role":"r","content":{"kind":"blob","blob_id":"blob-2","media_type":"application/pdf"}}]}}`,
			plugins.CodeForeignBlob, "only the input Blob blob-1"},
		{"input Blob with another media type", `{"manifest":{"kind":"manifest","parts":[{"key":"a","role":"r","content":{"kind":"blob","blob_id":"blob-1","media_type":"text/plain"}}]}}`,
			plugins.CodeUnverifiedBlob, "text/plain"},
		{"undeclared namespace", `{"manifest":{"kind":"manifest","parts":[{"key":"a","role":"r","content":{"kind":"text","text":"x"}}]},
			"extensions":{"acme.other":{"schema_version":"1","data":{}}}}`, plugins.CodeUndeclaredNamespace, `"acme.other"`},
		{"undeclared namespace on a Part", `{"manifest":{"kind":"manifest","parts":[{"key":"a","role":"r","content":{"kind":"text","text":"x"},
			"extensions":{"example.editorial":{"schema_version":"1","data":{}}}}]}}`, plugins.CodeUndeclaredNamespace, `"example.editorial"`},
		{"undeclared schema version", `{"manifest":{"kind":"manifest","parts":[{"key":"a","role":"r","content":{"kind":"text","text":"x"}}]},
			"extensions":{"acme.pages.stats":{"schema_version":"2","data":{"pages":1}}}}`, plugins.CodeUndeclaredSchemaVersion, `"2"`},
		{"extension data invalid", `{"manifest":{"kind":"manifest","parts":[{"key":"a","role":"r","content":{"kind":"text","text":"x"}}]},
			"extensions":{"acme.pages.stats":{"schema_version":"1","data":{"pages":-1}}}}`, plugins.CodeInvalidExtension, "pages"},
		// Extension data is stored as JSON text, which cannot hold NUL: such
		// output is invalid, never a storage failure retried.
		{"NUL in extension data", `{"manifest":{"kind":"manifest","parts":[{"key":"a","role":"r","content":{"kind":"text","text":"x"}}]},
			"extensions":{"acme.pages.notes":{"schema_version":"1","data":{"title":"a\u0000b"}}}}`, plugins.CodeInvalidExtension, "NUL"},
		{"NUL in nested extension data on a Part", `{"manifest":{"kind":"manifest","parts":[{"key":"a","role":"r","content":{"kind":"text","text":"x"},
			"extensions":{"acme.pages.notes":{"schema_version":"1","data":{"list":[{"x":"\u0000"}]}}}}]}}`, plugins.CodeInvalidExtension, "NUL"},
		{"NUL in an extension data key", `{"manifest":{"kind":"manifest","parts":[{"key":"a","role":"r","content":{"kind":"text","text":"x"}}]},
			"extensions":{"acme.pages.notes":{"schema_version":"1","data":{"a\u0000":1}}}}`, plugins.CodeInvalidExtension, "NUL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			issues := plugins.CheckNormalizerOutput(context.Background(), []byte(tc.body), outputContext(t))
			if tc.code == "" {
				if len(issues) > 0 {
					t.Fatalf("unexpected issues: %+v", issues)
				}
				return
			}
			if len(issues) != 1 || issues[0].Code != tc.code || !strings.Contains(issues[0].Message, tc.want) {
				t.Fatalf("want one %s issue mentioning %q, got %+v", tc.code, tc.want, issues)
			}
		})
	}
}

func TestMaxResponseBytesIsBoundedByTheEngine(t *testing.T) {
	m := outputContext(t).Manifest
	if got := plugins.MaxResponseBytes(m); got != plugins.DefaultMaxResponseBytes {
		t.Fatalf("default: %d", got)
	}
	m.Contributions.Normalizer.Limits.MaxResponseBytes = 64 << 20
	if got := plugins.MaxResponseBytes(m); got != plugins.EngineMaxResponseBytes {
		t.Fatalf("capped: %d", got)
	}
}

// Compiled extension schemas are reused across checks, but a manifest
// reloaded with other schemas under the same ID and version is judged by its
// own: the cache keys on the declared schemas, never the identity alone.
func TestExtensionSchemasFollowTheLoadedManifest(t *testing.T) {
	body := `{"manifest":{"kind":"manifest","parts":[{"key":"a","role":"r","content":{"kind":"text","text":"x"}}]},
		"extensions":{"acme.pages.stats":{"schema_version":"1","data":{"pages":-1}}}}`
	strict := outputContext(t)
	relaxed := plugins.Validate([]byte(strings.Replace(outputManifest, "pages: {type: integer, minimum: 0}", "pages: {type: integer}", 1)))
	if !relaxed.Valid {
		t.Fatalf("manifest: %+v", relaxed.Errors)
	}
	for i, want := range []int{1, 0, 1} {
		oc := strict
		if want == 0 {
			oc.Manifest = relaxed.Manifest
		} else {
			oc = outputContext(t) // the same schemas reloaded at another address
		}
		if issues := plugins.CheckNormalizerOutput(context.Background(), []byte(body), oc); len(issues) != want {
			t.Fatalf("check %d: %+v, want %d issues", i, issues, want)
		}
	}
}

func BenchmarkCheckNormalizerOutputExtensions(b *testing.B) {
	report := plugins.Validate([]byte(outputManifest))
	oc := plugins.OutputContext{Manifest: report.Manifest}
	body := []byte(`{"manifest":{"kind":"manifest","parts":[{"key":"a","role":"r","content":{"kind":"text","text":"x"},
		"extensions":{"acme.pages.stats":{"schema_version":"1","data":{"pages":1}}}}]},
		"extensions":{"acme.pages.stats":{"schema_version":"1","data":{"pages":1}},"quivr.metadata":{"schema_version":"1","data":{"language":"en"}}}}`)
	b.ReportAllocs()
	for b.Loop() {
		if issues := plugins.CheckNormalizerOutput(context.Background(), body, oc); len(issues) > 0 {
			b.Fatal(issues)
		}
	}
}

// Common metadata persons (Plugin API 0.25, depicted_persons) is bounded by the
// shared contract and accepted only from a plugin whose range speaks 0.25: an
// older or wide range declares a contract without the key.
func TestCheckNormalizerOutputDepictedPersons(t *testing.T) {
	persons := func(data string) string {
		return `{"manifest":{"kind":"manifest","parts":[{"key":"a","role":"r","content":{"kind":"text","text":"x"}}]},
			"extensions":{"quivr.metadata":{"schema_version":"1","data":` + data + `}}}`
	}
	current := strings.Replace(outputManifest, `plugin_api: ">=0.1.0 <0.2.0"`, `plugin_api: ">=0.25.0 <0.26.0"`, 1)
	wide := strings.Replace(outputManifest, `plugin_api: ">=0.1.0 <0.2.0"`, `plugin_api: ">=0.24.0 <0.26.0"`, 1)
	if current == outputManifest || wide == outputManifest {
		t.Fatal("test manifest has no plugin_api range to replace")
	}
	valid := persons(`{"source_type":"image","persons":["Jane Example","` + strings.Repeat("é", 256) + `"]}`)
	for _, tc := range []struct {
		name, manifest, body string
		want                 string // "" accepts; otherwise the invalid_extension message
	}{
		{"0.25 range", current, valid, ""},
		{"0.25 range, 33 persons", current, persons(`{"persons":[` + strings.Repeat(`"x",`, 32) + `"x"]}`), "persons"},
		{"0.25 range, 257 runes", current, persons(`{"persons":["` + strings.Repeat("é", 257) + `"]}`), "persons"},
		{"0.25 range, non-string", current, persons(`{"persons":[{"name":"Jane Example"}]}`), "persons"},
		{"old range", outputManifest, valid, "requires a plugin_api range admitting only Plugin API 0.25.0"},
		{"wide range", wide, valid, "requires a plugin_api range admitting only Plugin API 0.25.0"},
		{"old range without persons", outputManifest, persons(`{"source_type":"image"}`), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issues := plugins.CheckNormalizerOutput(context.Background(), []byte(tc.body), outputContextFor(t, tc.manifest))
			if tc.want == "" {
				if len(issues) > 0 {
					t.Fatalf("unexpected issues: %+v", issues)
				}
				return
			}
			if len(issues) != 1 || issues[0].Code != plugins.CodeInvalidExtension || !strings.Contains(issues[0].Message, tc.want) {
				t.Fatalf("want one invalid_extension issue mentioning %q, got %+v", tc.want, issues)
			}
		})
	}
}

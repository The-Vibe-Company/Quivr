package plugin

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"
)

const normalizerRoute = "/v0/contributions/normalizer"

var signingSecret = []byte("image-metadata-test-signing-key-0123456789")

// samplePhoto is a synthetic 96x64 JPEG stored rotated (EXIF orientation 6)
// with EXIF, IPTC and XMP metadata.
func samplePhoto(t testing.TB) []byte {
	img := fillImage(96, 64, func(x, y int) color.NRGBA {
		if x < 32 && y < 32 {
			return red
		}
		return blue
	})
	return makeJPEG(t, img, exifSegment(sampleEXIF(le, 6)), iptcSegment(sampleIPTC()), xmpSegment(xmpPacket(sampleXMPElements)))
}

// largePhoto is a synthetic 1600x1200 JPEG stored rotated (EXIF orientation
// 6), so its upright size is 1200x1600.
func largePhoto(t testing.TB) []byte {
	img := fillImage(1600, 1200, func(x, y int) color.NRGBA {
		return color.NRGBA{R: uint8(x * 255 / 1600), G: uint8(y * 255 / 1200), B: 128, A: 255}
	})
	return makeJPEG(t, img, exifSegment(sampleEXIF(le, 6)))
}

// engineToken signs a call the way the engine does (HS256 quivr-engine+jwt),
// independently of the SDK verifier.
func engineToken(t *testing.T, body []byte) string {
	t.Helper()
	enc := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}
	digest := sha256.Sum256(body)
	now := time.Now().Unix()
	unsigned := enc(map[string]any{"alg": "HS256", "typ": "quivr-engine+jwt", "kid": "test"}) + "." + enc(map[string]any{
		"aud": "image-metadata", "plugin_id": "image-metadata", "contribution": "normalizer",
		"method": http.MethodPost, "target": normalizerRoute, "iat": now - 1, "exp": now + 59,
		"body_sha256": hex.EncodeToString(digest[:]),
	})
	mac := hmac.New(sha256.New, signingSecret)
	mac.Write([]byte(unsigned))
	return "Bearer " + unsigned + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func normalizerHandler(t *testing.T) http.Handler {
	t.Helper()
	ring, _ := json.Marshal(map[string]any{"active": "test", "keys": []any{map[string]any{"id": "test", "secret": base64.RawURLEncoding.EncodeToString(signingSecret)}}})
	t.Setenv(quivrplugin.EnvSigningKeys, string(ring))
	p, err := quivrplugin.New("../quivr-plugin.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Normalizer(imageMetadataPlugin{}); err != nil {
		t.Fatal(err)
	}
	h, err := p.Handler()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// normalizerRequest writes data as the input Blob and returns a request body.
func normalizerRequest(t *testing.T, data []byte, mediaType, configuration string) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "input")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	body, err := json.Marshal(map[string]any{
		"invocation_id": "inv-1", "idempotency_key": "key-1", "contribution": "normalizer",
		"organization_id": "org-1", "corpus_id": "corpus-1", "record_id": "rec-1", "record_version_id": "ver-1",
		"source": map[string]any{"corpus_id": "corpus-1", "namespace": "photos", "record_key": "harbour.jpg"},
		"input": map[string]any{
			"blob_id": "blob-1", "media_type": mediaType, "size_bytes": len(data), "sha256": hex.EncodeToString(sum[:]),
			"reference": map[string]any{"kind": "file", "url": "file://" + path},
		},
		"configuration": json.RawMessage(configuration),
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// extensionSchemas compiles the declared image-metadata.image v1 schema and
// the reserved common metadata schema.
func extensionSchemas(t *testing.T) map[string]*jsonschema.Schema {
	t.Helper()
	raw, err := os.ReadFile("../quivr-plugin.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Extensions map[string]map[string]any `yaml:"extensions"`
	}
	if err := yaml.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	declared, _ := json.Marshal(manifest.Extensions[imageNamespace][imageSchemaVersion])
	common, err := os.ReadFile("../../../contracts/shared/v0/common-metadata.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*jsonschema.Schema{}
	for namespace, doc := range map[string][]byte{imageNamespace: declared, quivrplugin.CommonMetadataNamespace: common} {
		v, err := jsonschema.UnmarshalJSON(bytes.NewReader(doc))
		if err != nil {
			t.Fatal(err)
		}
		c := jsonschema.NewCompiler()
		if err := c.AddResource("mem://"+namespace, v); err != nil {
			t.Fatal(err)
		}
		if out[namespace], err = c.Compile("mem://" + namespace); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// The normalizer contract at the HTTP boundary: a signed call answers a
// response the SDK validated against normalizer-response.schema.json, with
// extensions valid against their schemas, a thumbnail the engine accepts,
// and stable terminal codes for refused images.
func TestNormalizeOverHTTP(t *testing.T) {
	h := normalizerHandler(t)
	schemas := extensionSchemas(t)
	photo := samplePhoto(t)
	plain := makePNG(t, fillImage(40, 20, gray))
	for _, tc := range []struct {
		name, mediaType, configuration string
		data                           []byte
		status                         int
		code                           string
		check                          func(*testing.T, quivrplugin.NormalizerResponse)
	}{
		{name: "annotated photo", mediaType: "image/jpeg", configuration: `{}`, data: photo, status: 200, check: func(t *testing.T, r quivrplugin.NormalizerResponse) {
			wantParts := []string{"image/image//blob", "title/title/image/text", "caption/caption/image/text", "metadata/metadata/image/text"}
			var got []string
			for _, p := range r.Manifest.Parts {
				got = append(got, p.Key+"/"+p.Role+"/"+p.ParentKey+"/"+p.Content.Kind)
			}
			if strings.Join(got, ",") != strings.Join(wantParts, ",") || r.Manifest.Parts[0].Content.BlobID != "blob-1" || r.Manifest.Parts[0].Content.MediaType != "image/jpeg" {
				t.Fatalf("parts %+v", r.Manifest.Parts)
			}
			if r.Manifest.Parts[1].Content.Text != "Harbour at dusk" || r.Manifest.Parts[2].Content.Text != "Fishing boats moored along the old harbour wall." {
				t.Fatalf("title/caption %+v", r.Manifest.Parts[1:3])
			}
			wantText := "Title: Harbour at dusk\nHeadline: Harbour at dusk\nCaption: Fishing boats moored along the old harbour wall.\n" +
				"Keywords: Harbour, dusk, Boats\nCreator: Example Photographer\nCredit: Example Studio\nSource: Example Archive\n" +
				"Copyright: (c) 2024 Example Photographer\nLocation: Old Town, Example City, Example Region, Example Country\n" +
				"Captured: 2024-05-01T18:30:00+02:00\nCamera: ExampleCam Model 7\nLens: Example 35mm f/1.4\n" +
				"Exposure: f/2.8, 1/250 s, ISO 200, 35 mm\nImage: JPEG, 96 x 64 pixels"
			if got := r.Manifest.Parts[3].Content.Text; got != wantText {
				t.Fatalf("metadata text\n%s\nwant\n%s", got, wantText)
			}
			common := r.Extensions[quivrplugin.CommonMetadataNamespace].Data
			wantCommon := `{"author":["Example Photographer"],"country":["Example Country"],"place":["Old Town","Example City","Example Region"],"published_at":"2024-05-01T18:30:00+02:00","source":"Example Archive","source_type":"image","tags":["Harbour","dusk","Boats"]}`
			if b, _ := json.Marshal(common); string(b) != wantCommon {
				t.Fatalf("common metadata %s", b)
			}
			if pm := r.PartMedia; len(pm) != 1 || pm[0] != (quivrplugin.NormalizerPartMedia{PartKey: "image", Width: 96, Height: 64, ExifOrientation: 6, OrientationNormalized: true}) {
				t.Fatalf("part_media %+v", pm)
			}
		}},
		{name: "image without metadata", mediaType: "image/png", configuration: `{}`, data: plain, status: 200, check: func(t *testing.T, r quivrplugin.NormalizerResponse) {
			if len(r.Manifest.Parts) != 2 || r.Manifest.Parts[1].Key != "metadata" || r.Manifest.Parts[1].Content.Text != "Image: PNG, 40 x 20 pixels" {
				t.Fatalf("parts %+v", r.Manifest.Parts)
			}
			if b, _ := json.Marshal(r.Extensions[quivrplugin.CommonMetadataNamespace].Data); string(b) != `{"source_type":"image"}` {
				t.Fatalf("common metadata %s", b)
			}
		}},
		{name: "large rotated photo has a preview", mediaType: "image/jpeg", configuration: `{}`, data: largePhoto(t), status: 200, check: func(t *testing.T, r quivrplugin.NormalizerResponse) {
			if pm := r.PartMedia; len(pm) != 1 || pm[0].Width != 1600 || pm[0].Height != 1200 || pm[0].ExifOrientation != 6 {
				t.Fatalf("part_media %+v", pm)
			}
			if d := r.Derivatives; d[0].Width != 384 || d[0].Height != 512 || d[1].Width != 768 || d[1].Height != 1024 {
				t.Fatalf("renditions %dx%d and %dx%d, want 384x512 and 768x1024", d[0].Width, d[0].Height, d[1].Width, d[1].Height)
			}
		}},
		{name: "thumbnail at the preview edge leaves no preview", mediaType: "image/jpeg", configuration: `{"thumbnail_max_edge":1024,"thumbnail_max_bytes":524288}`, data: largePhoto(t), status: 200, check: func(t *testing.T, r quivrplugin.NormalizerResponse) {
			if len(r.Derivatives) != 1 || r.Derivatives[0].Variant != "thumbnail" || r.Derivatives[0].Height != 1024 {
				t.Fatalf("derivatives %+v", r.Derivatives)
			}
		}},
		{name: "corrupt image data", mediaType: "image/jpeg", configuration: `{}`, data: photo[:len(photo)-200], status: 422, code: "invalid_image"},
		{name: "not an image", mediaType: "image/png", configuration: `{}`, data: []byte("plain text, not pixels"), status: 422, code: "invalid_image"},
		{name: "bytes differ from the media type", mediaType: "image/jpeg", configuration: `{}`, data: plain, status: 422, code: "media_type_mismatch"},
		{name: "pixel budget refused from the header", mediaType: "image/png", configuration: `{}`, data: pngHeaderOnly(20000, 20000), status: 422, code: "image_too_large"},
		{name: "edge beyond the engine bound", mediaType: "image/png", configuration: `{}`, data: pngHeaderOnly(70000, 1), status: 422, code: "image_too_large"},
		{name: "configured pixel budget", mediaType: "image/png", configuration: `{"max_pixels":1024}`, data: makePNG(t, fillImage(40, 40, gray)), status: 422, code: "image_too_large"},
		{name: "configured input size", mediaType: "image/jpeg", configuration: `{"max_input_bytes":1024}`, data: photo, status: 422, code: "image_too_large"},
		{name: "configuration out of bounds", mediaType: "image/jpeg", configuration: `{"thumbnail_max_bytes":1048576}`, data: photo, status: 400, code: "invalid_configuration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := normalizerRequest(t, tc.data, tc.mediaType, tc.configuration)
			req := httptest.NewRequest(http.MethodPost, normalizerRoute, bytes.NewReader(body))
			req.Header.Set("Authorization", engineToken(t, body))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.status, rec.Body)
			}
			if tc.code != "" {
				var e struct {
					Code      string `json:"code"`
					Retryable bool   `json:"retryable"`
				}
				if json.Unmarshal(rec.Body.Bytes(), &e) != nil || e.Code != tc.code || e.Retryable {
					t.Fatalf("error %s, want terminal %s", rec.Body, tc.code)
				}
				return
			}
			var r quivrplugin.NormalizerResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
				t.Fatal(err)
			}
			for namespace, schema := range schemas {
				ext, ok := r.Extensions[namespace]
				if !ok {
					t.Fatalf("missing extension %s", namespace)
				}
				doc, _ := json.Marshal(ext.Data)
				v, _ := jsonschema.UnmarshalJSON(bytes.NewReader(doc))
				if err := schema.Validate(v); err != nil {
					t.Fatalf("%s: %v", namespace, err)
				}
			}
			cfg, err := decodeConfig(json.RawMessage(tc.configuration))
			if err != nil {
				t.Fatal(err)
			}
			checkDerivative(t, r, cfg)
			tc.check(t, r)
		})
	}
}

// checkDerivative applies the engine's checks to the renditions: checksum,
// header type and dimensions, the configured bounds, and upright orientation.
// Every image has a thumbnail; one whose long edge exceeds the thumbnail edge
// also has a preview of at most 1024 pixels, unless the thumbnail edge is
// already 1024, and a smaller one never does.
func checkDerivative(t *testing.T, r quivrplugin.NormalizerResponse, cfg pluginConfig) {
	t.Helper()
	pm := r.PartMedia[0]
	w, h := pm.Width, pm.Height
	if pm.ExifOrientation >= 5 {
		w, h = h, w
	}
	want := []struct {
		variant  string
		edge     int
		maxBytes int
	}{{"thumbnail", cfg.ThumbnailMaxEdge, cfg.ThumbnailMaxBytes}}
	if max(w, h) > cfg.ThumbnailMaxEdge && cfg.ThumbnailMaxEdge < previewMaxEdge {
		want = append(want, struct {
			variant  string
			edge     int
			maxBytes int
		}{"preview", previewMaxEdge, previewMaxBytes})
	}
	if len(r.Derivatives) != len(want) {
		t.Fatalf("%d derivatives for an upright %dx%d image, want %d", len(r.Derivatives), w, h, len(want))
	}
	for i, d := range r.Derivatives {
		sum := sha256.Sum256(d.Data)
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(d.Data))
		if err != nil || d.PartKey != "image" || d.Kind != "image_rendition" || d.Variant != want[i].variant || d.MediaType != "image/jpeg" ||
			d.SHA256 != hex.EncodeToString(sum[:]) || cfg.Width != d.Width || cfg.Height != d.Height || len(d.Data) > want[i].maxBytes {
			t.Fatalf("derivative %s/%s %s %dx%d in %d bytes (%v)", d.Kind, d.Variant, d.MediaType, d.Width, d.Height, len(d.Data), err)
		}
		// Upright: the long edge follows the oriented image, scaled to the cap.
		uw, uh := fit(w, h, want[i].edge)
		if d.Width != uw || d.Height != uh {
			t.Fatalf("%s %dx%d is not the upright %dx%d", d.Variant, d.Width, d.Height, uw, uh)
		}
	}
}

// Configuration keys as operators write them, and the omitted-key defaults.
func TestDecodeConfig(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want pluginConfig
		ok   bool
	}{
		{`{}`, pluginConfig{MaxInputBytes: 32 << 20, MaxPixels: 40_000_000, ThumbnailMaxEdge: 512, ThumbnailMaxBytes: 256 << 10}, true},
		{`{"max_input_bytes":2048,"max_pixels":64000000,"thumbnail_max_edge":1024,"thumbnail_max_bytes":524288}`, pluginConfig{MaxInputBytes: 2048, MaxPixels: 64_000_000, ThumbnailMaxEdge: 1024, ThumbnailMaxBytes: 512 << 10}, true},
		{`{"max_pixels":64000001}`, pluginConfig{}, false},
		{`{"thumbnail_max_edge":2048}`, pluginConfig{}, false},
		{`{"thumbnail_max_bytes":1024}`, pluginConfig{}, false},
		{`{"max_input_bytes":104857601}`, pluginConfig{}, false},
	} {
		got, err := decodeConfig(json.RawMessage(tc.raw))
		if (err == nil) != tc.ok || (tc.ok && got != tc.want) {
			t.Errorf("%s: got %+v, %v", tc.raw, got, err)
		}
	}
}

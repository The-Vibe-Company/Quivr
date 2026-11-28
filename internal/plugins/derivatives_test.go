package plugins_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

func mediaContext(t *testing.T, api string) plugins.OutputContext {
	t.Helper()
	report := plugins.Validate([]byte("id: example.photo\nversion: 1.0.0\ncompatibility:\n  engine: \">=0.1.0 <0.3.0\"\n  plugin_api: \"" + api + "\"\ncontributions:\n  normalizer:\n    media_types: [image/jpeg]\n"))
	if !report.Valid {
		t.Fatalf("manifest: %+v", report.Errors)
	}
	return plugins.OutputContext{Manifest: report.Manifest, Input: plugins.InputBlob{BlobID: "blob-photo", MediaType: "image/jpeg", SHA256: strings.Repeat("b", 64)}}
}

func encoded(t *testing.T, mediaType string, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	var b bytes.Buffer
	var err error
	if mediaType == "image/png" {
		err = png.Encode(&b, img)
	} else {
		err = jpeg.Encode(&b, img, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// losslessWebP is the header of a VP8L file of the given canvas: all the
// engine reads of a WebP derivative.
func losslessWebP(width, height int) []byte {
	b := append([]byte("RIFF\x00\x00\x00\x00WEBPVP8L\x00\x00\x00\x00\x2f"), make([]byte, 4)...)
	binary.LittleEndian.PutUint32(b[21:], uint32(width-1)|uint32(height-1)<<14)
	return append(b, make([]byte, 8)...)
}

func rendition(variant, mediaType string, width, height int, data []byte) plugins.NormalizerDerivative {
	return plugins.NormalizerDerivative{PartKey: "image", Kind: "image_rendition", Variant: variant, MediaType: mediaType, Width: width, Height: height, SHA256: content.Hash(data), Data: data}
}

// TestNormalizerMediaChecks owns the engine's judgement of part_media and
// derivatives: only after Plugin API 0.22.0, only on the Manifest's Blob
// Parts, and only bytes whose checksum, header type, dimensions and size are
// the declared ones within the engine's bounds.
func TestNormalizerMediaChecks(t *testing.T) {
	thumb := encoded(t, "image/jpeg", 32, 24)
	manifest := content.Manifest{Kind: "manifest", Parts: []content.Part{
		{Key: "image", Role: "image", Content: content.Text{Kind: "blob", BlobID: "blob-photo", MediaType: "image/jpeg"}},
		{Key: "caption", Role: "caption", Content: content.Text{Kind: "text", Text: "Harbour lights at dusk"}},
	}}
	facts := []content.BlobPartFacts{{PartKey: "image", Width: 4000, Height: 3000, ExifOrientation: 6, OrientationNormalized: true}}
	valid := plugins.NormalizerResponse{Manifest: manifest, PartMedia: facts, Derivatives: []plugins.NormalizerDerivative{rendition("thumbnail", "image/jpeg", 32, 24, thumb)}}
	altered := rendition("thumbnail", "image/jpeg", 32, 24, thumb)
	altered.SHA256 = strings.Repeat("0", 64)
	big := encoded(t, "image/png", 1100, 10)
	for _, tc := range []struct {
		name string
		api  string
		edit func(*plugins.NormalizerResponse)
		code string
	}{
		{"jpeg thumbnail", ">=0.22.0 <0.23.0", func(*plugins.NormalizerResponse) {}, ""},
		{"png preview and webp thumbnail", ">=0.22.0 <0.23.0", func(r *plugins.NormalizerResponse) {
			r.Derivatives = []plugins.NormalizerDerivative{rendition("preview", "image/png", 1100, 10, big), rendition("thumbnail", "image/webp", 10, 7, losslessWebP(10, 7))}
		}, ""},
		{"no media from an older plugin", ">=0.21.0 <0.22.0", func(r *plugins.NormalizerResponse) { r.PartMedia, r.Derivatives = nil, nil }, ""},
		{"media from an older plugin", ">=0.21.0 <0.22.0", func(*plugins.NormalizerResponse) {}, plugins.CodeUndeclaredFeature},
		{"facts on a text Part", ">=0.22.0 <0.23.0", func(r *plugins.NormalizerResponse) { r.PartMedia[0].PartKey = "caption" }, plugins.CodeInvalidPartMedia},
		{"half dimensions", ">=0.22.0 <0.23.0", func(r *plugins.NormalizerResponse) { r.PartMedia[0].Height = 0 }, plugins.CodeInvalidPartMedia},
		{"derivative of a text Part", ">=0.22.0 <0.23.0", func(r *plugins.NormalizerResponse) { r.Derivatives[0].PartKey = "caption" }, plugins.CodeInvalidDerivative},
		{"two thumbnails", ">=0.22.0 <0.23.0", func(r *plugins.NormalizerResponse) { r.Derivatives = append(r.Derivatives, r.Derivatives[0]) }, plugins.CodeInvalidDerivative},
		{"altered bytes", ">=0.22.0 <0.23.0", func(r *plugins.NormalizerResponse) { r.Derivatives[0] = altered }, plugins.CodeInvalidDerivative},
		{"png declared jpeg", ">=0.22.0 <0.23.0", func(r *plugins.NormalizerResponse) {
			r.Derivatives[0] = rendition("thumbnail", "image/jpeg", 32, 24, encoded(t, "image/png", 32, 24))
		}, plugins.CodeInvalidDerivative},
		{"wrong dimensions", ">=0.22.0 <0.23.0", func(r *plugins.NormalizerResponse) { r.Derivatives[0].Width = 31 }, plugins.CodeInvalidDerivative},
		{"thumbnail over the edge bound", ">=0.22.0 <0.23.0", func(r *plugins.NormalizerResponse) {
			r.Derivatives[0] = rendition("thumbnail", "image/png", 1100, 10, big)
		}, plugins.CodeInvalidDerivative},
		{"thumbnail over the byte bound", ">=0.22.0 <0.23.0", func(r *plugins.NormalizerResponse) {
			r.Derivatives[0] = rendition("thumbnail", "image/jpeg", 32, 24, append(bytes.Clone(thumb), make([]byte, plugins.MaxThumbnailBytes)...))
		}, plugins.CodeInvalidDerivative},
		{"not an image", ">=0.22.0 <0.23.0", func(r *plugins.NormalizerResponse) {
			r.Derivatives[0] = rendition("thumbnail", "image/jpeg", 32, 24, []byte("<svg xmlns='http://www.w3.org/2000/svg'/>"))
		}, plugins.CodeInvalidDerivative},
	} {
		r := valid
		r.PartMedia = append([]content.BlobPartFacts(nil), valid.PartMedia...)
		r.Derivatives = append([]plugins.NormalizerDerivative(nil), valid.Derivatives...)
		tc.edit(&r)
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		issues := plugins.CheckNormalizerOutput(context.Background(), raw, mediaContext(t, tc.api))
		switch {
		case tc.code == "" && len(issues) > 0:
			t.Fatalf("%s: %+v", tc.name, issues)
		case tc.code != "" && (len(issues) != 1 || issues[0].Code != tc.code):
			t.Fatalf("%s: %+v, want %s", tc.name, issues, tc.code)
		}
	}
}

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
	report := plugins.Validate([]byte("id: example.photo\nversion: 1.0.0\ncompatibility:\n  engine: \">=0.1.0 <0.3.0\"\n  plugin_api: \"" + api + "\"\ncontributions:\n  normalizer:\n    media_types: [image/jpeg]\n    limits:\n      max_response_bytes: 16777216\n"))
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

// webpFile wraps one chunk in a RIFF container whose lengths are exact.
func webpFile(fourcc string, payload []byte) []byte {
	b := append([]byte("RIFF\x00\x00\x00\x00WEBP"+fourcc), make([]byte, 4)...)
	binary.LittleEndian.PutUint32(b[16:], uint32(len(payload)))
	b = append(b, payload...)
	if len(payload)%2 == 1 {
		b = append(b, 0)
	}
	binary.LittleEndian.PutUint32(b[4:], uint32(len(b)-8))
	return b
}

// The engine reads only these headers of a WebP derivative.
func losslessWebP(width, height int) []byte {
	p := make([]byte, 13)
	p[0] = 0x2f
	binary.LittleEndian.PutUint32(p[1:], uint32(width-1)|uint32(height-1)<<14)
	return webpFile("VP8L", p)
}

func extendedWebP(width, height int) []byte {
	p := make([]byte, 10)
	p[4], p[5], p[6] = byte(width-1), byte((width-1)>>8), byte((width-1)>>16)
	p[7], p[8], p[9] = byte(height-1), byte((height-1)>>8), byte((height-1)>>16)
	return webpFile("VP8X", p)
}

func lossyWebP(width, height int) []byte {
	p := []byte{0x10, 0x02, 0x00, 0x9d, 0x01, 0x2a, 0, 0, 0, 0, 0, 0}
	binary.LittleEndian.PutUint16(p[6:], uint16(width))
	binary.LittleEndian.PutUint16(p[8:], uint16(height))
	return webpFile("VP8 ", p)
}

func rendition(partKey, variant, mediaType string, width, height int, data []byte) plugins.NormalizerDerivative {
	return plugins.NormalizerDerivative{PartKey: partKey, Kind: "image_rendition", Variant: variant, MediaType: mediaType, Width: width, Height: height, SHA256: content.Hash(data), Data: data}
}

// TestNormalizerMediaChecks owns the engine's judgement of part_media and
// derivatives: only after Plugin API 0.22.0, only on the Manifest's Blob
// Parts, and only bytes whose checksum, header type, dimensions and size are
// the declared ones within the engine's bounds. Bounds a single derivative
// can break are also in the response schema, so the schema reports them.
func TestNormalizerMediaChecks(t *testing.T) {
	thumb := encoded(t, "image/jpeg", 32, 24)
	blob := content.Text{Kind: "blob", BlobID: "blob-photo", MediaType: "image/jpeg"}
	manifest := content.Manifest{Kind: "manifest", Parts: []content.Part{
		{Key: "image", Role: "image", Content: blob},
		{Key: "crop", Role: "image", Content: blob},
		{Key: "detail", Role: "image", Content: blob},
		{Key: "caption", Role: "caption", Content: content.Text{Kind: "text", Text: "Harbour lights at dusk"}},
	}}
	facts := []content.BlobPartFacts{{PartKey: "image", Width: 4000, Height: 3000, ExifOrientation: 6, OrientationNormalized: true}}
	valid := plugins.NormalizerResponse{Manifest: manifest, PartMedia: facts, Derivatives: []plugins.NormalizerDerivative{rendition("image", "thumbnail", "image/jpeg", 32, 24, thumb)}}
	altered := rendition("image", "thumbnail", "image/jpeg", 32, 24, thumb)
	altered.SHA256 = strings.Repeat("0", 64)
	big := encoded(t, "image/png", 1100, 10)
	// A header-only check reads past nothing: padding keeps the image valid.
	padded := func(size int) []byte { return append(bytes.Clone(big), make([]byte, size-len(big))...) }
	const gate = ">=0.22.0 <0.23.0"
	for _, tc := range []struct {
		name string
		api  string
		edit func(*plugins.NormalizerResponse)
		code string
	}{
		{"jpeg thumbnail", gate, func(*plugins.NormalizerResponse) {}, ""},
		{"png preview and webp thumbnails", gate, func(r *plugins.NormalizerResponse) {
			r.Derivatives = []plugins.NormalizerDerivative{rendition("image", "preview", "image/png", 1100, 10, big),
				rendition("crop", "thumbnail", "image/webp", 10, 7, losslessWebP(10, 7)),
				rendition("detail", "thumbnail", "image/webp", 300, 200, extendedWebP(300, 200)),
				rendition("image", "thumbnail", "image/webp", 64, 48, lossyWebP(64, 48))}
		}, ""},
		{"no media from an older plugin", ">=0.21.0 <0.22.0", func(r *plugins.NormalizerResponse) { r.PartMedia, r.Derivatives = nil, nil }, ""},
		{"media from an older plugin", ">=0.21.0 <0.22.0", func(*plugins.NormalizerResponse) {}, plugins.CodeUndeclaredFeature},
		{"facts on a text Part", gate, func(r *plugins.NormalizerResponse) { r.PartMedia[0].PartKey = "caption" }, plugins.CodeInvalidPartMedia},
		{"facts repeated for a Part", gate, func(r *plugins.NormalizerResponse) { r.PartMedia = append(r.PartMedia, r.PartMedia[0]) }, plugins.CodeInvalidPartMedia},
		{"half dimensions", gate, func(r *plugins.NormalizerResponse) { r.PartMedia[0].Height = 0 }, plugins.CodeInvalidPartMedia},
		{"orientation out of range", gate, func(r *plugins.NormalizerResponse) { r.PartMedia[0].ExifOrientation = 9 }, plugins.CodeSchema},
		{"derivative of a text Part", gate, func(r *plugins.NormalizerResponse) { r.Derivatives[0].PartKey = "caption" }, plugins.CodeInvalidDerivative},
		{"two thumbnails of one Part", gate, func(r *plugins.NormalizerResponse) { r.Derivatives = append(r.Derivatives, r.Derivatives[0]) }, plugins.CodeInvalidDerivative},
		{"altered bytes", gate, func(r *plugins.NormalizerResponse) { r.Derivatives[0] = altered }, plugins.CodeInvalidDerivative},
		{"png declared jpeg", gate, func(r *plugins.NormalizerResponse) {
			r.Derivatives[0] = rendition("image", "thumbnail", "image/jpeg", 32, 24, encoded(t, "image/png", 32, 24))
		}, plugins.CodeInvalidDerivative},
		{"wrong dimensions", gate, func(r *plugins.NormalizerResponse) { r.Derivatives[0].Width = 31 }, plugins.CodeInvalidDerivative},
		{"not an image", gate, func(r *plugins.NormalizerResponse) {
			r.Derivatives[0] = rendition("image", "thumbnail", "image/jpeg", 32, 24, []byte("<svg xmlns='http://www.w3.org/2000/svg'/>"))
		}, plugins.CodeInvalidDerivative},
		{"thumbnail over the edge bound", gate, func(r *plugins.NormalizerResponse) {
			r.Derivatives[0] = rendition("image", "thumbnail", "image/png", 1100, 10, big)
		}, plugins.CodeSchema},
		{"thumbnail over the byte bound", gate, func(r *plugins.NormalizerResponse) {
			r.Derivatives[0] = rendition("image", "thumbnail", "image/jpeg", 32, 24, append(bytes.Clone(thumb), make([]byte, plugins.MaxThumbnailBytes)...))
		}, plugins.CodeSchema},
		{"preview over the edge bound", gate, func(r *plugins.NormalizerResponse) {
			r.Derivatives[0] = rendition("image", "preview", "image/png", 2100, 10, encoded(t, "image/png", 2100, 10))
		}, plugins.CodeSchema},
		// One byte over encodes to the schema's base64 bound: the engine is exact.
		{"preview one byte over the byte bound", gate, func(r *plugins.NormalizerResponse) {
			r.Derivatives[0] = rendition("image", "preview", "image/png", 1100, 10, padded(plugins.MaxPreviewBytes+1))
		}, plugins.CodeInvalidDerivative},
		{"more derivatives than the count bound", gate, func(r *plugins.NormalizerResponse) {
			for _, key := range []string{"crop", "detail"} {
				r.Derivatives = append(r.Derivatives, rendition(key, "thumbnail", "image/jpeg", 32, 24, thumb), rendition(key, "preview", "image/jpeg", 32, 24, thumb))
			}
		}, plugins.CodeSchema},
		{"derivatives over the aggregate byte bound", gate, func(r *plugins.NormalizerResponse) {
			r.Derivatives = nil
			for _, key := range []string{"image", "crop", "detail"} {
				r.Derivatives = append(r.Derivatives, rendition(key, "preview", "image/png", 1100, 10, padded(3<<19)))
			}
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
		case tc.code != "" && (len(issues) == 0 || issues[0].Code != tc.code):
			t.Fatalf("%s: %+v, want %s", tc.name, issues, tc.code)
		}
	}
}

// TestImageConfigTrustsOnlyWellFormedWebP owns the WebP header reader: every
// length is checked before an offset or a dimension is read.
func TestImageConfigTrustsOnlyWellFormedWebP(t *testing.T) {
	for name, tc := range map[string]struct {
		data []byte
		w, h int
	}{"lossless": {losslessWebP(10, 7), 10, 7}, "extended": {extendedWebP(300, 200), 300, 200}, "lossy": {lossyWebP(64, 48), 64, 48}} {
		mediaType, w, h, err := plugins.ImageConfig(tc.data)
		if err != nil || mediaType != "image/webp" || w != tc.w || h != tc.h {
			t.Fatalf("%s: %s %dx%d %v", name, mediaType, w, h, err)
		}
	}
	riff := func(data []byte, size uint32) []byte {
		data = bytes.Clone(data)
		binary.LittleEndian.PutUint32(data[4:], size)
		return data
	}
	chunk := func(data []byte, size uint32) []byte {
		data = bytes.Clone(data)
		binary.LittleEndian.PutUint32(data[16:], size)
		return data
	}
	valid := losslessWebP(10, 7)
	interframe := lossyWebP(64, 48)
	interframe[20] |= 1
	for name, data := range map[string][]byte{
		"truncated header":          valid[:18],
		"RIFF longer than bytes":    riff(valid, uint32(len(valid))),
		"RIFF shorter than bytes":   riff(valid, uint32(len(valid)-10)),
		"chunk shorter than header": chunk(valid, 4),
		"chunk past the container":  chunk(valid, uint32(len(valid))),
		"lossy inter frame":         interframe,
		"unknown chunk":             webpFile("ALPH", make([]byte, 10)),
		"zero-pixel lossy":          lossyWebP(0, 48),
	} {
		if _, _, _, err := plugins.ImageConfig(data); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

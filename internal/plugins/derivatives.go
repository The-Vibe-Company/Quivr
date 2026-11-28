package plugins

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image/jpeg"
	"image/png"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// Engine safety bounds on what one normalizer response may carry beside its
// Manifest (ADR 0010). They protect memory and the invocation budget; they
// are not usage limits.
const (
	MaxNormalizerDerivatives = 4
	MaxThumbnailBytes        = 512 << 10
	MaxPreviewBytes          = 2 << 20
	// MaxDerivativeBytes bounds the decoded derivatives of one response.
	MaxDerivativeBytes = 4 << 20
	MaxThumbnailEdge   = 1024
	MaxPreviewEdge     = 2048
	// MaxImageEdge bounds the intrinsic dimensions reported for a Blob Part.
	MaxImageEdge = 65535
)

// Issue codes of the media a normalizer returns beside its Manifest.
const (
	CodeUndeclaredFeature = "undeclared_feature"
	CodeInvalidDerivative = "invalid_derivative"
	CodeInvalidPartMedia  = "invalid_part_media"
)

// derivativeMediaTypes are the renditions the engine serves; none is active content.
var derivativeMediaTypes = map[string]bool{"image/jpeg": true, "image/png": true, "image/webp": true}

// SpeaksNormalizerDerivatives reports whether the Plugin API negotiated for
// the manifest lets its normalizer return part_media and derivatives.
func (m *Manifest) SpeaksNormalizerDerivatives() bool {
	if m == nil {
		return false
	}
	r, err := ParseRange(m.Compatibility.PluginAPI)
	if err != nil {
		return false
	}
	version, ok := NegotiatePluginAPI(r)
	return ok && ResolveAPI(version).Speaks(FeatureNormalizerDerivatives)
}

// checkNormalizerMedia judges part_media and derivatives against the
// Manifest they describe: each names a distinct Blob Part, and each
// derivative's bytes are a bounded image of an allowed type whose checksum,
// header type and dimensions are the declared ones.
func checkNormalizerMedia(m *content.Manifest, oc OutputContext, facts []content.BlobPartFacts, derivatives []NormalizerDerivative) error {
	if len(facts) == 0 && len(derivatives) == 0 {
		return nil
	}
	if !oc.Manifest.SpeaksNormalizerDerivatives() {
		return &Violation{Kind: content.ErrInvalid, Code: CodeUndeclaredFeature, Path: "/derivatives",
			Detail: fmt.Sprintf("part_media and derivatives need Plugin API %s (%s)", FeatureSince(FeatureNormalizerDerivatives), FeatureNormalizerDerivatives)}
	}
	blobs := map[string]bool{}
	for _, p := range m.Parts {
		if p.Content.Kind == "blob" {
			blobs[p.Key] = true
		}
	}
	seen := map[string]bool{}
	for i, f := range facts {
		path := fmt.Sprintf("/part_media/%d", i)
		switch {
		case !blobs[f.PartKey]:
			return mediaViolation(CodeInvalidPartMedia, path+"/part_key", "part_media %q names no Blob Part of the Manifest", f.PartKey)
		case seen[f.PartKey]:
			return mediaViolation(CodeInvalidPartMedia, path+"/part_key", "part_media repeats Blob Part %q", f.PartKey)
		case f.Width < 0 || f.Height < 0 || f.Width > MaxImageEdge || f.Height > MaxImageEdge || (f.Width == 0) != (f.Height == 0):
			return mediaViolation(CodeInvalidPartMedia, path, "dimensions of Blob Part %q must both be in [1, %d]", f.PartKey, MaxImageEdge)
		case f.ExifOrientation < 0 || f.ExifOrientation > 8:
			return mediaViolation(CodeInvalidPartMedia, path+"/exif_orientation", "EXIF orientation must be in [1, 8]")
		}
		seen[f.PartKey] = true
	}
	if len(derivatives) > MaxNormalizerDerivatives {
		return mediaViolation(CodeInvalidDerivative, "/derivatives", "%d derivatives exceed the engine bound %d", len(derivatives), MaxNormalizerDerivatives)
	}
	total := 0
	identities := map[[3]string]bool{}
	for i, d := range derivatives {
		path := fmt.Sprintf("/derivatives/%d", i)
		identity := [3]string{d.PartKey, d.Kind, d.Variant}
		limit, edge := MaxThumbnailBytes, MaxThumbnailEdge
		if d.Variant == content.VariantPreview {
			limit, edge = MaxPreviewBytes, MaxPreviewEdge
		}
		total += len(d.Data)
		switch {
		case !blobs[d.PartKey]:
			return mediaViolation(CodeInvalidDerivative, path+"/part_key", "derivative of %q names no Blob Part of the Manifest", d.PartKey)
		case d.Kind != content.DerivativeImageRendition || d.Variant != content.VariantThumbnail && d.Variant != content.VariantPreview:
			return mediaViolation(CodeInvalidDerivative, path+"/variant", "unsupported derivative %s/%s", d.Kind, d.Variant)
		case identities[identity]:
			return mediaViolation(CodeInvalidDerivative, path, "Blob Part %q has two %s/%s derivatives", d.PartKey, d.Kind, d.Variant)
		case !derivativeMediaTypes[d.MediaType]:
			return mediaViolation(CodeInvalidDerivative, path+"/media_type", "unsupported derivative media type %q", d.MediaType)
		case len(d.Data) == 0 || len(d.Data) > limit:
			return mediaViolation(CodeInvalidDerivative, path+"/data", "a %s is %d bytes; the engine bound is %d", d.Variant, len(d.Data), limit)
		case total > MaxDerivativeBytes:
			return mediaViolation(CodeInvalidDerivative, path+"/data", "derivatives exceed %d bytes in total", MaxDerivativeBytes)
		case content.Hash(d.Data) != d.SHA256:
			return mediaViolation(CodeInvalidDerivative, path+"/sha256", "the derivative bytes do not match their declared sha256")
		case d.Width < 1 || d.Height < 1 || d.Width > edge || d.Height > edge:
			return mediaViolation(CodeInvalidDerivative, path, "a %s must be at most %d pixels per edge", d.Variant, edge)
		}
		mediaType, width, height, err := ImageConfig(d.Data)
		switch {
		case err != nil:
			return mediaViolation(CodeInvalidDerivative, path+"/data", "the derivative bytes are not a readable image: %v", err)
		case mediaType != d.MediaType:
			return mediaViolation(CodeInvalidDerivative, path+"/media_type", "the derivative bytes are %s, declared %s", mediaType, d.MediaType)
		case width != d.Width || height != d.Height:
			return mediaViolation(CodeInvalidDerivative, path, "the derivative is %dx%d, declared %dx%d", width, height, d.Width, d.Height)
		}
		identities[identity] = true
	}
	return nil
}

func mediaViolation(code, path, format string, args ...any) error {
	return &Violation{Kind: content.ErrInvalid, Code: code, Path: path, Detail: fmt.Sprintf(format, args...)}
}

// ImageConfig reads the media type and pixel dimensions from an image header
// (JPEG, PNG or WebP) without decoding its pixels.
func ImageConfig(data []byte) (mediaType string, width, height int, err error) {
	switch {
	case bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}):
		c, err := jpeg.DecodeConfig(bytes.NewReader(data))
		return "image/jpeg", c.Width, c.Height, err
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		c, err := png.DecodeConfig(bytes.NewReader(data))
		return "image/png", c.Width, c.Height, err
	case len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		width, height, err = webpConfig(data)
		return "image/webp", width, height, err
	}
	return "", 0, 0, errors.New("unknown image format")
}

// webpConfig reads the canvas size of a simple (VP8, VP8L) or extended (VP8X)
// WebP file. The RIFF container must span exactly the bytes, and the first
// chunk must lie inside it and be long enough for the header it carries,
// before any offset or dimension is trusted.
func webpConfig(data []byte) (int, int, error) {
	if len(data) < 20 {
		return 0, 0, errors.New("truncated WebP header")
	}
	if riff := binary.LittleEndian.Uint32(data[4:8]); uint64(riff)+8 != uint64(len(data)) {
		return 0, 0, errors.New("WebP RIFF length differs from the bytes")
	}
	size := uint64(binary.LittleEndian.Uint32(data[16:20]))
	need := map[string]uint64{"VP8X": 10, "VP8L": 5, "VP8 ": 10}[string(data[12:16])]
	if need == 0 {
		return 0, 0, errors.New("unknown WebP chunk")
	}
	if size < need || 20+size > uint64(len(data)) {
		return 0, 0, errors.New("WebP chunk length is invalid")
	}
	chunk := data[20 : 20+size]
	switch string(data[12:16]) {
	case "VP8X":
		w := int(chunk[4]) | int(chunk[5])<<8 | int(chunk[6])<<16
		h := int(chunk[7]) | int(chunk[8])<<8 | int(chunk[9])<<16
		return w + 1, h + 1, nil
	case "VP8L":
		if chunk[0] != 0x2f {
			return 0, 0, errors.New("invalid lossless WebP signature")
		}
		bits := binary.LittleEndian.Uint32(chunk[1:5])
		return int(bits&0x3fff) + 1, int(bits>>14&0x3fff) + 1, nil
	}
	// A lossy key frame: frame tag, start code, then 14-bit dimensions.
	if chunk[0]&1 != 0 || chunk[3] != 0x9d || chunk[4] != 0x01 || chunk[5] != 0x2a {
		return 0, 0, errors.New("invalid lossy WebP key frame")
	}
	w, h := int(binary.LittleEndian.Uint16(chunk[6:8])&0x3fff), int(binary.LittleEndian.Uint16(chunk[8:10])&0x3fff)
	if w == 0 || h == 0 {
		return 0, 0, errors.New("lossy WebP has no pixels")
	}
	return w, h, nil
}

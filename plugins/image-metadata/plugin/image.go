package plugin

import (
	"bytes"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
	_ "golang.org/x/image/webp"
)

// maxImageEdge is the largest intrinsic edge the engine records for a Blob
// Part (part_media width and height).
const maxImageEdge = 65535

// formatOf maps each accepted media type to the decoder that must recognize
// its bytes.
var formatOf = map[string]string{
	"image/jpeg": "jpeg",
	"image/png":  "png",
	"image/webp": "webp",
}

type imageHeader struct {
	format string
	width  int
	height int
}

// inspectImage reads only the image header and refuses anything that is not
// the declared format or that exceeds the pixel budget, before any pixel
// buffer is allocated (decompression-bomb protection).
func inspectImage(data []byte, mediaType string, maxPixels int64) (imageHeader, error) {
	want, ok := formatOf[mediaType]
	if !ok {
		return imageHeader{}, quivrplugin.TerminalError("unsupported_media_type", "the media type is not an image this plugin reads")
	}
	if len(data) == 0 {
		return imageHeader{}, quivrplugin.TerminalError("invalid_image", "the image is empty")
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return imageHeader{}, quivrplugin.TerminalError("invalid_image", "the image header cannot be read")
	}
	if format != want {
		return imageHeader{}, quivrplugin.TerminalError("media_type_mismatch", fmt.Sprintf("the bytes are %s, not %s", format, mediaType))
	}
	if cfg.Width < 1 || cfg.Height < 1 {
		return imageHeader{}, quivrplugin.TerminalError("invalid_image", "the image has no pixels")
	}
	if cfg.Width > maxImageEdge || cfg.Height > maxImageEdge || int64(cfg.Width)*int64(cfg.Height) > maxPixels {
		return imageHeader{}, quivrplugin.TerminalError("image_too_large", fmt.Sprintf("the image is %dx%d pixels; max_pixels is %d and each edge at most %d", cfg.Width, cfg.Height, maxPixels, maxImageEdge))
	}
	return imageHeader{format: format, width: cfg.Width, height: cfg.Height}, nil
}

// decodePixels fully decodes an image whose header inspectImage accepted.
func decodePixels(data []byte, h imageHeader) (image.Image, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, quivrplugin.TerminalError("invalid_image", "the image data is corrupt or truncated")
	}
	if b := img.Bounds(); b.Dx() != h.width || b.Dy() != h.height {
		return nil, quivrplugin.TerminalError("invalid_image", "the decoded image does not match its header")
	}
	return img, nil
}

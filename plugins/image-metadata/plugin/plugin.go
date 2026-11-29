package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"image"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// Namespace and schema version of the structured image facts this plugin
// publishes on every Record Version (declared in quivr-plugin.yaml).
const (
	imageNamespace     = "image-metadata.image"
	imageSchemaVersion = "1"
)

// Configuration bounds. A full decode holds every pixel in memory: at the
// default 40 megapixels that is about 160 MB for 8-bit RGBA and about 320 MB
// for a 16-bit PNG (8 bytes per pixel), plus the thumbnail. Size workers for
// the configured max_pixels, or lower it.
const (
	defaultMaxInputBytes     = int64(32 << 20)
	maxMaxInputBytes         = int64(100 << 20)
	defaultMaxPixels         = int64(40_000_000)
	maxMaxPixels             = int64(64_000_000)
	defaultThumbnailMaxEdge  = 512
	maxThumbnailMaxEdge      = 1024
	defaultThumbnailMaxBytes = 256 << 10
	maxThumbnailMaxBytes     = 512 << 10
	// The preview is the larger upright rendition a visual model or a detail
	// view reads instead of the master (ADR 0010); the engine caps a preview
	// at 2 MiB and 2048 pixels per edge.
	previewMaxEdge  = 1024
	previewMaxBytes = 1 << 20
)

type pluginConfig struct {
	MaxInputBytes     int64 `json:"max_input_bytes"`
	MaxPixels         int64 `json:"max_pixels"`
	ThumbnailMaxEdge  int   `json:"thumbnail_max_edge"`
	ThumbnailMaxBytes int   `json:"thumbnail_max_bytes"`
}

func decodeConfig(raw json.RawMessage) (pluginConfig, error) {
	cfg := pluginConfig{
		MaxInputBytes:     defaultMaxInputBytes,
		MaxPixels:         defaultMaxPixels,
		ThumbnailMaxEdge:  defaultThumbnailMaxEdge,
		ThumbnailMaxBytes: defaultThumbnailMaxBytes,
	}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return cfg, quivrplugin.TerminalError("invalid_configuration", "configuration is not a valid object")
		}
	}
	switch {
	case cfg.MaxInputBytes < 1024 || cfg.MaxInputBytes > maxMaxInputBytes:
		return cfg, quivrplugin.TerminalError("invalid_configuration", fmt.Sprintf("max_input_bytes must be in 1024..%d", maxMaxInputBytes))
	case cfg.MaxPixels < 1024 || cfg.MaxPixels > maxMaxPixels:
		return cfg, quivrplugin.TerminalError("invalid_configuration", fmt.Sprintf("max_pixels must be in 1024..%d", maxMaxPixels))
	case cfg.ThumbnailMaxEdge < 64 || cfg.ThumbnailMaxEdge > maxThumbnailMaxEdge:
		return cfg, quivrplugin.TerminalError("invalid_configuration", fmt.Sprintf("thumbnail_max_edge must be in 64..%d", maxThumbnailMaxEdge))
	case cfg.ThumbnailMaxBytes < 16<<10 || cfg.ThumbnailMaxBytes > maxThumbnailMaxBytes:
		return cfg, quivrplugin.TerminalError("invalid_configuration", fmt.Sprintf("thumbnail_max_bytes must be in 16384..%d", maxThumbnailMaxBytes))
	}
	return cfg, nil
}

type imageMetadataPlugin struct{}

// Normalize bounds and decodes one image, extracts its embedded EXIF, IPTC,
// XMP and PNG text metadata, and returns a Manifest with the image Blob Part,
// searchable text Parts, structured extensions, the Part's intrinsic facts and
// the upright JPEG thumbnail and preview the engine stores.
func (imageMetadataPlugin) Normalize(ctx context.Context, req *quivrplugin.NormalizerRequest) (*quivrplugin.NormalizerResponse, error) {
	cfg, err := decodeConfig(req.Configuration)
	if err != nil {
		return nil, err
	}
	if req.Input.SizeBytes > cfg.MaxInputBytes {
		return nil, quivrplugin.TerminalError("image_too_large", fmt.Sprintf("the image is %d bytes; max_input_bytes is %d", req.Input.SizeBytes, cfg.MaxInputBytes))
	}
	data, err := req.ReadInput(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, quivrplugin.RetryableError("input_unavailable", "image read cancelled or timed out")
		}
		return nil, err
	}
	header, err := inspectImage(data, req.Input.MediaType, cfg.MaxPixels)
	if err != nil {
		return nil, err
	}
	meta := extractMetadata(data, header)
	img, err := decodePixels(data, header)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, quivrplugin.RetryableError("deadline_exceeded", "normalization ran out of time")
	}
	resp := buildResponse(req, meta)
	thumb, err := renderThumbnail(img, meta.orientation, cfg.ThumbnailMaxEdge, cfg.ThumbnailMaxBytes)
	if err != nil {
		resp.Warnings = append(resp.Warnings, quivrplugin.NormalizerWarning{Code: "thumbnail_skipped", Message: err.Error()})
	} else {
		resp.Derivatives = append(resp.Derivatives,
			quivrplugin.ImageRendition(imagePartKey, "thumbnail", "image/jpeg", thumb.width, thumb.height, thumb.data))
	}
	if wantsPreview(img, cfg.ThumbnailMaxEdge) {
		if err := ctx.Err(); err != nil {
			return nil, quivrplugin.RetryableError("deadline_exceeded", "normalization ran out of time")
		}
		preview, err := renderThumbnail(img, meta.orientation, previewMaxEdge, previewMaxBytes)
		if err != nil {
			resp.Warnings = append(resp.Warnings, quivrplugin.NormalizerWarning{Code: "preview_skipped", Message: err.Error()})
		} else {
			resp.Derivatives = append(resp.Derivatives,
				quivrplugin.ImageRendition(imagePartKey, "preview", "image/jpeg", preview.width, preview.height, preview.data))
		}
	}
	return resp, nil
}

// wantsPreview reports whether a preview would show more than the thumbnail:
// only when the image's long edge exceeds the thumbnail edge, which also
// leaves no room for a preview when thumbnail_max_edge is already 1024. A
// smaller image is fully shown by its thumbnail and is never upscaled.
func wantsPreview(img image.Image, thumbnailEdge int) bool {
	b := img.Bounds()
	return thumbnailEdge < previewMaxEdge && max(b.Dx(), b.Dy()) > thumbnailEdge
}

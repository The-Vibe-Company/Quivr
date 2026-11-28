package plugin

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// Part keys and roles of the Manifest. Text Parts are children of the image
// Part they describe.
const (
	imagePartKey    = "image"
	titlePartKey    = "title"
	captionPartKey  = "caption"
	metadataPartKey = "metadata"
)

var formatNames = map[string]string{"jpeg": "JPEG", "png": "PNG", "webp": "WebP"}

func buildResponse(req *quivrplugin.NormalizerRequest, m imageMeta) *quivrplugin.NormalizerResponse {
	parts := []quivrplugin.NormalizedPart{{
		Key:     imagePartKey,
		Role:    "image",
		Content: quivrplugin.NormalizedContent{Kind: "blob", BlobID: req.Input.BlobID, MediaType: req.Input.MediaType},
	}}
	text := func(key, value string) {
		if value != "" {
			parts = append(parts, quivrplugin.NormalizedPart{
				Key: key, ParentKey: imagePartKey, Role: key,
				Content: quivrplugin.NormalizedContent{Kind: "text", Text: value},
			})
		}
	}
	text(titlePartKey, firstClean(maxFieldRunes, m.headline, m.title))
	text(captionPartKey, m.caption)
	text(metadataPartKey, metadataText(m))
	return &quivrplugin.NormalizerResponse{
		Manifest: quivrplugin.NormalizedManifest{Kind: "manifest", Parts: parts},
		Extensions: map[string]quivrplugin.Extension{
			quivrplugin.CommonMetadataNamespace: commonMetadata(req, m),
			imageNamespace:                      {SchemaVersion: imageSchemaVersion, Data: imageExtension(m)},
		},
		PartMedia: []quivrplugin.NormalizerPartMedia{{
			PartKey: imagePartKey, Width: m.width, Height: m.height,
			ExifOrientation: m.orientation, OrientationNormalized: true,
		}},
	}
}

// metadataText renders every known fact on its own labelled line, so the
// image is lexically and semantically searchable before any visual model
// runs. It always carries at least the dimensions and format.
func metadataText(m imageMeta) string {
	var lines []string
	line := func(label, value string) {
		if value != "" {
			lines = append(lines, label+": "+value)
		}
	}
	line("Title", m.title)
	line("Headline", m.headline)
	line("Caption", m.caption)
	line("Keywords", strings.Join(m.keywords, ", "))
	line("Creator", strings.Join(m.creators, ", "))
	line("Credit", m.credit)
	line("Source", m.source)
	line("Copyright", m.copyright)
	line("Location", joinNonEmpty(", ", m.sublocation, m.city, m.state, m.country))
	line("Captured", m.capturedAt)
	line("Camera", camera(m.cameraMake, m.cameraModel))
	line("Lens", m.lens)
	var exposure []string
	if m.fNumber > 0 {
		exposure = append(exposure, "f/"+strconv.FormatFloat(m.fNumber, 'f', -1, 64))
	}
	if m.exposureText != "" {
		exposure = append(exposure, m.exposureText)
	}
	if m.iso > 0 {
		exposure = append(exposure, "ISO "+strconv.Itoa(m.iso))
	}
	if m.focalLength > 0 {
		exposure = append(exposure, strconv.FormatFloat(m.focalLength, 'f', -1, 64)+" mm")
	}
	line("Exposure", strings.Join(exposure, ", "))
	line("Image", fmt.Sprintf("%s, %d x %d pixels", formatNames[m.format], m.width, m.height))
	return strings.Join(lines, "\n")
}

// camera avoids repeating the make when the model already starts with it.
func camera(maker, model string) string {
	if maker != "" && strings.HasPrefix(strings.ToLower(model), strings.ToLower(maker)) {
		return model
	}
	return joinNonEmpty(" ", maker, model)
}

func joinNonEmpty(sep string, values ...string) string {
	var out []string
	for _, v := range values {
		if v != "" {
			out = append(out, v)
		}
	}
	return strings.Join(out, sep)
}

// commonMetadata maps the image onto the reserved quivr.metadata namespace.
// A capture date becomes published_at only when it is an instant with a
// zone; the submitted source_type, when any, is kept.
func commonMetadata(req *quivrplugin.NormalizerRequest, m imageMeta) quivrplugin.Extension {
	c := quivrplugin.CommonMetadata{
		SourceType: "image",
		Source:     m.source,
		Author:     m.creators,
		Tags:       m.keywords,
		Place:      cleanList(50, maxFieldRunes, []string{m.sublocation, m.city, m.state}),
	}
	if m.country != "" {
		c.Country = []string{m.country}
	}
	if hasZone(m.capturedAt) {
		c.PublishedAt = m.capturedAt
	}
	if submitted, ok := req.Extensions[quivrplugin.CommonMetadataNamespace]; ok {
		if v, ok := submitted.Data["source_type"].(string); ok && strings.TrimSpace(v) != "" {
			c.SourceType = v
		}
	}
	return quivrplugin.CommonMetadataExtension(c)
}

// imageExtension is the image-metadata.image v1 data; quivr-plugin.yaml
// declares its schema. Absent facts are omitted.
func imageExtension(m imageMeta) map[string]any {
	d := map[string]any{
		"width":            m.width,
		"height":           m.height,
		"format":           m.format,
		"exif_orientation": m.orientation,
	}
	put := func(object map[string]any, key, value string) {
		if value != "" {
			object[key] = value
		}
	}
	nested := func(key string, object map[string]any) {
		if len(object) > 0 {
			d[key] = object
		}
	}
	cam := map[string]any{}
	put(cam, "make", m.cameraMake)
	put(cam, "model", m.cameraModel)
	put(cam, "lens", m.lens)
	nested("camera", cam)
	exposure := map[string]any{}
	if m.fNumber > 0 {
		exposure["f_number"] = m.fNumber
	}
	if m.exposureSeconds > 0 {
		exposure["exposure_time_s"] = m.exposureSeconds
	}
	if m.iso > 0 {
		exposure["iso"] = m.iso
	}
	if m.focalLength > 0 {
		exposure["focal_length_mm"] = m.focalLength
	}
	nested("exposure", exposure)
	location := map[string]any{}
	put(location, "sublocation", m.sublocation)
	put(location, "city", m.city)
	put(location, "state", m.state)
	put(location, "country", m.country)
	nested("location", location)
	put(d, "captured_at", m.capturedAt)
	put(d, "title", m.title)
	put(d, "headline", m.headline)
	put(d, "caption", m.caption)
	put(d, "credit", m.credit)
	put(d, "source", m.source)
	put(d, "copyright", m.copyright)
	if len(m.keywords) > 0 {
		d["keywords"] = m.keywords
	}
	if len(m.creators) > 0 {
		d["creator"] = m.creators
	}
	return d
}

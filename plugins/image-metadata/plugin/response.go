package plugin

import (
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

// metadataText renders the editorial facts the title and caption Parts do not
// already carry, one labelled line each, so the image is lexically and
// semantically searchable before any visual model runs: who and what it
// shows, where and when, then its attribution. The title only appears when
// a distinct headline took the title Part. Technical facts (camera, lens,
// exposure, format and size) describe the file, not the picture: they stay
// structured in the image-metadata.image extension, so a photo without
// editorial metadata has no metadata Part and pairs no camera noise with its
// pixels in a joint vector.
func metadataText(m imageMeta) string {
	var lines []string
	line := func(label, value string) {
		if value != "" {
			lines = append(lines, label+": "+value)
		}
	}
	if m.headline != "" && !strings.EqualFold(m.title, m.headline) {
		line("Title", m.title)
	}
	line("Persons", strings.Join(m.persons, ", "))
	line("Keywords", strings.Join(m.keywords, ", "))
	line("Location", joinNonEmpty(", ", m.sublocation, m.city, m.state, m.country))
	line("Captured", m.capturedAt)
	line("Creator", strings.Join(m.creators, ", "))
	line("Credit", m.credit)
	line("Source", m.source)
	line("Copyright", m.copyright)
	return strings.Join(lines, "\n")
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
// A capture date with a time of day becomes published_at, read as UTC when
// it records no zone, and a capture day its midnight UTC; the submitted
// source_type, when any, is kept.
func commonMetadata(req *quivrplugin.NormalizerRequest, m imageMeta) quivrplugin.Extension {
	c := quivrplugin.CommonMetadata{
		SourceType: "image",
		Source:     m.source,
		Author:     m.creators,
		Tags:       m.keywords,
		Place:      cleanList(50, maxFieldRunes, []string{m.sublocation, m.city, m.state}),
		// Depicted persons only (Plugin API 0.25): IPTC PersonInImage names
		// who is shown; people the caption mentions never enter this list.
		Persons: m.persons,
	}
	if m.country != "" {
		c.Country = []string{m.country}
	}
	c.PublishedAt = publishedAt(m.capturedAt)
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
	if len(m.persons) > 0 {
		d["persons_shown"] = m.persons
	}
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

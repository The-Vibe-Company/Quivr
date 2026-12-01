package plugin

import (
	"encoding/json"
	"encoding/xml"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func manifestText(r *quivrplugin.NormalizerResponse, key string) (string, bool) {
	for _, p := range r.Manifest.Parts {
		if p.Key == key {
			return p.Content.Text, true
		}
	}
	return "", false
}

// A multilingual rdf:Alt keeps every language once, x-default first; a
// caption joins them so each language is searchable, and the title keeps the
// x-default.
func TestXMPAltKeepsEveryLanguageOnce(t *testing.T) {
	for _, tc := range []struct {
		name, alt string
		want      []string
	}{
		{"x-default repeats a language", `<rdf:li xml:lang="fr">Bateaux au port</rdf:li><rdf:li xml:lang="x-default">Boats in the harbour</rdf:li><rdf:li xml:lang="en">boats in  the harbour</rdf:li>`,
			[]string{"Boats in the harbour", "Bateaux au port"}},
		{"no x-default", `<rdf:li xml:lang="en">Boats</rdf:li><rdf:li xml:lang="fr">Bateaux</rdf:li><rdf:li xml:lang="de"> </rdf:li>`,
			[]string{"Boats", "Bateaux"}},
		{"single language", `<rdf:li xml:lang="x-default">Boats</rdf:li>`, []string{"Boats"}},
	} {
		x := parseXMP(xmpPacket(`<rdf:Description xmlns:dc="` + nsDC + `"><dc:description><rdf:Alt>` + tc.alt + `</rdf:Alt></dc:description></rdf:Description>`))
		if got := x[xml.Name{Space: nsDC, Local: "description"}]; strings.Join(got, "|") != strings.Join(tc.want, "|") {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}

	packet := `<rdf:Description xmlns:dc="` + nsDC + `">
 <dc:title><rdf:Alt><rdf:li xml:lang="fr">Port au crepuscule</rdf:li><rdf:li xml:lang="x-default">Harbour at dusk</rdf:li></rdf:Alt></dc:title>
 <dc:description><rdf:Alt><rdf:li xml:lang="x-default">Boats in the harbour.</rdf:li><rdf:li xml:lang="en">Boats in the harbour.</rdf:li><rdf:li xml:lang="fr">Bateaux au port.</rdf:li></rdf:Alt></dc:description>
</rdf:Description>`
	data := makeJPEG(t, fillImage(8, 6, gray), xmpSegment(xmpPacket(packet)))
	h, err := inspectImage(data, "image/jpeg", defaultMaxPixels)
	if err != nil {
		t.Fatal(err)
	}
	m := extractMetadata(data, h)
	if m.title != "Harbour at dusk" || m.caption != "Boats in the harbour. / Bateaux au port." {
		t.Fatalf("title %q caption %q", m.title, m.caption)
	}
}

// IPTC Extension PersonInImage becomes persons_shown and a Persons line.
func TestPersonsShownFromIPTCExtension(t *testing.T) {
	packet := `<rdf:Description xmlns:Iptc4xmpExt="` + nsIPTCExt + `"><Iptc4xmpExt:PersonInImage><rdf:Bag>` +
		`<rdf:li>Jane Example</rdf:li><rdf:li>JANE EXAMPLE</rdf:li><rdf:li>John  Sample</rdf:li></rdf:Bag></Iptc4xmpExt:PersonInImage></rdf:Description>`
	data := makeJPEG(t, fillImage(8, 6, gray), xmpSegment(xmpPacket(packet)))
	h, err := inspectImage(data, "image/jpeg", defaultMaxPixels)
	if err != nil {
		t.Fatal(err)
	}
	m := extractMetadata(data, h)
	if strings.Join(m.persons, "|") != "Jane Example|John Sample" {
		t.Fatalf("persons %q", m.persons)
	}
	if b, _ := json.Marshal(imageExtension(m)["persons_shown"]); string(b) != `["Jane Example","John Sample"]` {
		t.Fatalf("persons_shown %s", b)
	}
	if got := metadataText(m); got != "Persons: Jane Example, John Sample" {
		t.Fatalf("metadata text %q", got)
	}
}

// The two PersonInImage names reach common_metadata.persons (Plugin API 0.25)
// through the normalizer response and round-trip through the SDK type. Names
// the caption only mentions never do.
func TestCommonMetadataPersonsFromPersonInImage(t *testing.T) {
	packet := `<rdf:Description xmlns:dc="` + nsDC + `" xmlns:Iptc4xmpExt="` + nsIPTCExt + `">` +
		`<dc:description><rdf:Alt><rdf:li xml:lang="x-default">Barack Obama greets John Kerry at the harbour.</rdf:li></rdf:Alt></dc:description>` +
		`<Iptc4xmpExt:PersonInImage><rdf:Bag><rdf:li>Jane Example</rdf:li><rdf:li>John Sample</rdf:li></rdf:Bag></Iptc4xmpExt:PersonInImage></rdf:Description>`
	data := makeJPEG(t, fillImage(8, 6, gray), xmpSegment(xmpPacket(packet)))
	h, err := inspectImage(data, "image/jpeg", defaultMaxPixels)
	if err != nil {
		t.Fatal(err)
	}
	req := &quivrplugin.NormalizerRequest{Input: quivrplugin.NormalizerInput{BlobID: "blob-1", MediaType: "image/jpeg"}}
	r := buildResponse(req, extractMetadata(data, h))
	common := r.Extensions[quivrplugin.CommonMetadataNamespace]
	if b, _ := json.Marshal(common.Data["persons"]); string(b) != `["Jane Example","John Sample"]` {
		t.Fatalf("common_metadata.persons %s", b)
	}
	var wire quivrplugin.CommonMetadata
	if b, err := json.Marshal(common.Data); err != nil || json.Unmarshal(b, &wire) != nil || strings.Join(wire.Persons, "|") != "Jane Example|John Sample" {
		t.Fatalf("persons do not round-trip: %+v (%v)", wire, err)
	}

	noPersons := makeJPEG(t, fillImage(8, 6, gray), xmpSegment(xmpPacket(`<rdf:Description xmlns:dc="`+nsDC+`">`+
		`<dc:description><rdf:Alt><rdf:li xml:lang="x-default">Barack Obama greets John Kerry at the harbour.</rdf:li></rdf:Alt></dc:description></rdf:Description>`)))
	h, err = inspectImage(noPersons, "image/jpeg", defaultMaxPixels)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := buildResponse(req, extractMetadata(noPersons, h)).Extensions[quivrplugin.CommonMetadataNamespace].Data["persons"]; ok {
		t.Fatalf("caption names became persons: %v", got)
	}
}

// The metadata Part carries editorial facts only: no repeat of the title or
// caption Parts and no camera, exposure or file facts. A photo with camera
// facts only has no metadata Part, so it pairs no text with its pixels.
func TestMetadataPartIsEditorialOnly(t *testing.T) {
	req := &quivrplugin.NormalizerRequest{Input: quivrplugin.NormalizerInput{BlobID: "blob-1", MediaType: "image/jpeg"}}
	camera := imageMeta{format: "jpeg", width: 6000, height: 4000, orientation: 1, cameraMake: "ExampleCam", cameraModel: "Model 7",
		lens: "Example 35mm", fNumber: 2.8, exposureSeconds: 0.004, iso: 200, focalLength: 35}
	r := buildResponse(req, camera)
	if len(r.Manifest.Parts) != 1 {
		t.Fatalf("camera-only photo has text Parts: %+v", r.Manifest.Parts)
	}
	if ext := r.Extensions[imageNamespace].Data; ext["camera"] == nil || ext["exposure"] == nil {
		t.Fatalf("camera facts left the extension: %v", ext)
	}

	full := camera
	full.title, full.headline, full.caption = "Harbour at dusk", "HARBOUR AT DUSK", "Boats moored along the wall."
	full.keywords, full.city, full.capturedAt = []string{"harbour"}, "Example City", "2013-11-18T05:39:00"
	r = buildResponse(req, full)
	text, _ := manifestText(r, metadataPartKey)
	if text != "Keywords: harbour\nLocation: Example City\nCaptured: 2013-11-18T05:39:00" {
		t.Fatalf("metadata text %q", text)
	}
	for _, noise := range []string{"Camera", "Lens", "Exposure", "Image:", "Caption", "Headline", "Title"} {
		if strings.Contains(text, noise) {
			t.Fatalf("metadata text carries %q: %q", noise, text)
		}
	}
	if title, _ := manifestText(r, titlePartKey); title != "HARBOUR AT DUSK" {
		t.Fatalf("title Part %q", title)
	}

	// A distinct title the headline displaced stays searchable once.
	full.headline = "Evening in the old port"
	if got := metadataText(full); !strings.HasPrefix(got, "Title: Harbour at dusk\n") || strings.Count(got, "Harbour at dusk") != 1 {
		t.Fatalf("metadata text %q", got)
	}
}

// A capture date without a zone is read as UTC rather than dropped.
func TestPublishedAtUTCFallback(t *testing.T) {
	for in, want := range map[string]string{
		"2013-11-18T05:39:00":       "2013-11-18T05:39:00Z",
		"2013-11-18T05:39:00.25":    "2013-11-18T05:39:00.25Z",
		"2024-05-01T18:30:00+02:00": "2024-05-01T18:30:00+02:00",
		"2024-05-01T18:30:00Z":      "2024-05-01T18:30:00Z",
		"2013-11-18":                "2013-11-18T00:00:00Z",
		"2013-11":                   "",
		"2013":                      "",
		"":                          "",
	} {
		if got := publishedAt(in); got != want {
			t.Errorf("publishedAt(%q) = %q, want %q", in, got, want)
		}
	}
	for name, packet := range map[string]string{
		"XMP without seconds or zone": `<rdf:Description xmlns:photoshop="` + nsPhotoshop + `"><photoshop:DateCreated>2013-11-18T05:39</photoshop:DateCreated></rdf:Description>`,
	} {
		data := makeJPEG(t, fillImage(8, 6, gray), xmpSegment(xmpPacket(packet)))
		h, err := inspectImage(data, "image/jpeg", defaultMaxPixels)
		if err != nil {
			t.Fatal(err)
		}
		m := extractMetadata(data, h)
		c := commonMetadata(&quivrplugin.NormalizerRequest{}, m)
		if m.capturedAt != "2013-11-18T05:39:00" || c.Data["published_at"] != "2013-11-18T05:39:00Z" {
			t.Fatalf("%s: captured_at %q published_at %v", name, m.capturedAt, c.Data["published_at"])
		}
	}
	// EXIF DateTimeOriginal without OffsetTimeOriginal, and IPTC without a
	// time zone.
	exif := makeJPEG(t, fillImage(8, 6, gray), exifSegment(buildTIFF(le, nil, []tiffEntry{asciiTag(tagDateTimeOriginal, "2013:11:18 05:39:00")})))
	iptc := makeJPEG(t, fillImage(8, 6, gray), iptcSegment(photoshopIRB(iimDataset{2, 55, "20131118"}, iimDataset{2, 60, "053900"})))
	for name, data := range map[string][]byte{"EXIF": exif, "IPTC": iptc} {
		h, err := inspectImage(data, "image/jpeg", defaultMaxPixels)
		if err != nil {
			t.Fatal(err)
		}
		if got := commonMetadata(&quivrplugin.NormalizerRequest{}, extractMetadata(data, h)).Data["published_at"]; got != "2013-11-18T05:39:00Z" {
			t.Fatalf("%s published_at %v", name, got)
		}
	}
}

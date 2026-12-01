package plugin

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// personsSurrogateCases are photo bundles without persons whose surrogates are
// pinned to the bytes newsroom.retrieve produced before Plugin API 0.25.
func personsSurrogateCases() map[string]*recordBundle {
	meta := &quivrplugin.CommonMetadata{
		Place:       []string{"Marseille"},
		Country:     []string{"France"},
		PublishedAt: "2026-03-14T18:30:00Z",
		Subjects:    []string{"politics", "diplomacy"},
		Tags:        []string{"summit"},
		Author:      []string{"Staff Photographer"},
	}
	photo := func(title, caption string, m *quivrplugin.CommonMetadata) *recordBundle {
		return &recordBundle{
			RecordID:       "rec_p",
			Title:          title,
			BestSeg:        quivrplugin.Candidate{SegmentID: "img_p", RecordID: "rec_p", Modality: "image", Text: caption},
			HasBestSeg:     true,
			Modality:       "image",
			CommonMetadata: m,
		}
	}
	return map[string]*recordBundle{
		"full":          photo("Foreign ministers meet in Marseille", "John Kerry speaks to reporters after talks; the statement quotes Barack Obama on the agreement.", meta),
		"long caption":  photo("Foreign ministers meet in Marseille", strings.Repeat("Delegates leave the conference hall after the final session. ", 20), meta),
		"no metadata":   photo("Harbour cranes at dusk", "Trawlers moored beside gantry cranes.", nil),
		"metadata only": photo("", "", meta),
		"empty":         photo("", "", &quivrplugin.CommonMetadata{}),
	}
}

// Without persons the photo surrogate (text rerank document and VLM document
// text) is byte-identical to the one before Plugin API 0.25.
func TestPhotoSurrogateWithoutPersonsIsUnchanged(t *testing.T) {
	cases := personsSurrogateCases()
	for _, tc := range []struct {
		name     string
		maxChars int
		want     string
	}{
		{"empty", 200, "[PHOTO] (no caption)"},
		{"empty", 400, "[PHOTO] (no caption)"},
		{"empty", 2000, "[PHOTO] (no caption)"},
		{"full", 200, "[TITLE] Foreign ministers meet in Marseille\n[CAPTION] John Kerry speaks to reporters after talks; the st\n[LOCATION] Marseille, Fra\n[DATE] 2026-03-14\n[TOPICS] politics, diplom\n[AUTHOR] Staff Photograph"},
		{"full", 400, "[TITLE] Foreign ministers meet in Marseille\n[CAPTION] John Kerry speaks to reporters after talks; the statement quotes Barack Obama on the agreement.\n[LOCATION] Marseille, France\n[DATE] 2026-03-14\n[TOPICS] politics, diplomacy, summit\n[AUTHOR] Staff Photographer"},
		{"full", 2000, "[TITLE] Foreign ministers meet in Marseille\n[CAPTION] John Kerry speaks to reporters after talks; the statement quotes Barack Obama on the agreement.\n[LOCATION] Marseille, France\n[DATE] 2026-03-14\n[TOPICS] politics, diplomacy, summit\n[AUTHOR] Staff Photographer"},
		{"long caption", 200, "[TITLE] Foreign ministers meet in Marseille\n[CAPTION] Delegates leave the conference hall after the fina\n[LOCATION] Marseille, Fra\n[DATE] 2026-03-14\n[TOPICS] politics, diplom\n[AUTHOR] Staff Photograph"},
		{"long caption", 400, "[TITLE] Foreign ministers meet in Marseille\n[CAPTION] Delegates leave the conference hall after the final session. Delegates leave the conference hall after the final session. Delegates leave the conference hall after the final session. Delegates leave the conference hall after the final\n[LOCATION] Marseille, France\n[DATE] 2026-03-14\n[TOPICS] politics, diplomacy, summit\n[AUTHOR] Staff Photographer"},
		{"metadata only", 200, "[LOCATION] Marseille, Fra\n[DATE] 2026-03-14\n[TOPICS] politics, diplom\n[AUTHOR] Staff Photograph"},
		{"metadata only", 400, "[LOCATION] Marseille, France\n[DATE] 2026-03-14\n[TOPICS] politics, diplomacy, summit\n[AUTHOR] Staff Photographer"},
		{"metadata only", 2000, "[LOCATION] Marseille, France\n[DATE] 2026-03-14\n[TOPICS] politics, diplomacy, summit\n[AUTHOR] Staff Photographer"},
		{"no metadata", 200, "[TITLE] Harbour cranes at dusk\n[CAPTION] Trawlers moored beside gantry cranes."},
		{"no metadata", 400, "[TITLE] Harbour cranes at dusk\n[CAPTION] Trawlers moored beside gantry cranes."},
		{"no metadata", 2000, "[TITLE] Harbour cranes at dusk\n[CAPTION] Trawlers moored beside gantry cranes."},
	} {
		got, ok := buildPhotoSurrogate(cases[tc.name], tc.maxChars)
		if !ok || got != tc.want {
			t.Errorf("%s at %d:\ngot  %q\nwant %q", tc.name, tc.maxChars, got, tc.want)
		}
	}
}

// [PERSONS] follows [TITLE], survives caption truncation at maxChars 200 and
// lists distinct names with "; " so a comma inside a name stays readable.
func TestPhotoSurrogatePersonsSection(t *testing.T) {
	persons := []string{" John Kerry ", "Kerry, John", "John Kerry", ""}
	for name, b := range personsSurrogateCases() {
		if b.CommonMetadata == nil {
			continue
		}
		m := *b.CommonMetadata
		m.Persons = persons
		b.CommonMetadata = &m
		for _, maxChars := range []int{200, 400, 2000} {
			got, ok := buildPhotoSurrogate(b, maxChars)
			if !ok || utf8.RuneCountInString(got) > maxChars {
				t.Fatalf("%s at %d: ok=%v, %d runes", name, maxChars, ok, utf8.RuneCountInString(got))
			}
			lines := strings.Split(got, "\n")
			at := 0
			if strings.HasPrefix(lines[0], "[TITLE] ") {
				at = 1
			}
			if lines[at] != "[PERSONS] John Kerry; Kerry, John" {
				t.Fatalf("%s at %d: [PERSONS] not right after [TITLE]:\n%s", name, maxChars, got)
			}
			title, caption := photoTitleAndCaption(b)
			if caption != "" && !strings.Contains(got, "\n[CAPTION] "+caption[:10]) {
				t.Fatalf("%s at %d: caption lost:\n%s", name, maxChars, got)
			}
			if title == "" && caption == "" && got == photoNoCaptionMarker {
				t.Fatalf("%s at %d: persons-only photo has no surrogate", name, maxChars)
			}
		}
	}

	// The VLM receives the same document text.
	b := personsSurrogateCases()["full"]
	m := *b.CommonMetadata
	m.Persons = []string{"John Kerry"}
	b.CommonMetadata = &m
	b.Thumbnail = &quivrplugin.CandidateThumbnail{MediaType: "image/jpeg", Data: []byte{0xff, 0xd8, 0xff}}
	cfg, err := readConfig([]byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req := buildMultimodalRequest(cfg, "Obama president", []*recordBundle{b}, nil)
	if len(req.Documents) != 1 || !strings.HasPrefix(req.Documents[0].Text, "[TITLE] Foreign ministers meet in Marseille\n[PERSONS] John Kerry\n[CAPTION] ") {
		t.Fatalf("VLM document text %q", req.Documents[0].Text)
	}

	// A long name list is capped, label included.
	m.Persons = []string{strings.Repeat("Jean-Baptiste Example ", 20)}
	if got, _ := buildPhotoSurrogate(b, 200); !strings.Contains(got, "\n[PERSONS] Jean-Baptiste") || !strings.Contains(got, "\n[CAPTION] John") {
		t.Fatalf("long persons line not capped:\n%s", got)
	}
	if lines := strings.Split(mustPhotoSurrogate(t, b, 200), "\n"); utf8.RuneCountInString(lines[1]) != photoPersonsCap(200) {
		t.Fatalf("persons line %q is %d runes, want %d", lines[1], utf8.RuneCountInString(lines[1]), photoPersonsCap(200))
	}
}

func mustPhotoSurrogate(t *testing.T, b *recordBundle, maxChars int) string {
	t.Helper()
	got, ok := buildPhotoSurrogate(b, maxChars)
	if !ok {
		t.Fatal("not a photo surrogate")
	}
	return got
}

// Persons count in the CommonMetadata overlap signal exactly like subjects.
func TestMetadataTokenSetCountsPersonsLikeSubjects(t *testing.T) {
	asSubject := (configuration{}).metadataTokenSet(&quivrplugin.CommonMetadata{Subjects: []string{"Barack Obama"}})
	asPerson := (configuration{}).metadataTokenSet(&quivrplugin.CommonMetadata{Persons: []string{"Barack Obama"}})
	if len(asPerson) == 0 || len(asPerson) != len(asSubject) {
		t.Fatalf("persons tokens %v, subject tokens %v", asPerson, asSubject)
	}
	for tok := range asSubject {
		if !asPerson[tok] {
			t.Fatalf("persons miss token %q: %v", tok, asPerson)
		}
	}
	if got := (configuration{}).metadataTokenSet(&quivrplugin.CommonMetadata{Persons: []string{" "}}); got != nil {
		t.Fatalf("blank persons produced tokens %v", got)
	}
}

// Depicted persons are record-level text evidence like subjects: a photo they
// describe is not pure-visual, and a short caption whose persons name the
// query's subject is not weak.
func TestPersonsCountAsPhotoTextEvidence(t *testing.T) {
	photo := func(caption string, persons ...string) *recordBundle {
		return &recordBundle{
			RecordID:       "rec_p",
			BestSeg:        quivrplugin.Candidate{SegmentID: "img_p", RecordID: "rec_p", Modality: "image", Text: caption},
			HasBestSeg:     true,
			Modality:       "image",
			CommonMetadata: &quivrplugin.CommonMetadata{Persons: persons},
		}
	}
	if !isPureVisualBundle(photo("")) {
		t.Fatal("a photo without any text evidence must stay pure-visual")
	}
	if isPureVisualBundle(photo("", "Jean-Baptiste Example", "Marie-Claire Sample")) {
		t.Fatal("persons beyond pureVisualMaxTextRunes must count as text evidence")
	}

	query := tokenSetOf("Obama president")
	if !weakPhotoCaption(photo("Leaders at the summit."), query) {
		t.Fatal("a short caption sharing no word with the query is weak")
	}
	if weakPhotoCaption(photo("Leaders at the summit.", "Barack Obama"), query) {
		t.Fatal("persons naming the query's subject must keep the caption from being weak")
	}
}

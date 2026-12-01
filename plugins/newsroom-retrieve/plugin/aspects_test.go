package plugin

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// captionedPhoto is a photo VLM candidate whose Stage-1 evidence is caption.
func captionedPhoto(i int, caption string) *recordBundle {
	id := fmt.Sprintf("P%03d", i)
	return &recordBundle{
		RecordID:   "rec_" + id,
		BestSeg:    quivrplugin.Candidate{SegmentID: id, RecordID: "rec_" + id, PartKey: "image", Modality: "image", Text: caption},
		HasBestSeg: true,
		Modality:   "image",
		Thumbnail:  &quivrplugin.CandidateThumbnail{MediaType: "image/jpeg", Data: append(append([]byte(nil), testThumb...), byte(i))},
	}
}

func captionedPhotos(captions ...string) []*recordBundle {
	out := make([]*recordBundle, len(captions))
	for i, c := range captions {
		out[i] = captionedPhoto(i, c)
	}
	return out
}

func ent(text string) multimodalAspect { return multimodalAspect{Text: text, Role: aspectRoleEntity} }
func desc(text string) multimodalAspect {
	return multimodalAspect{Text: text, Role: aspectRoleDescriptor}
}

func TestMultimodalAspects(t *testing.T) {
	enEvidence := []string{
		"Singer Lena Varga poses for a portrait in her studio.",
		"A portrait of a fisherman at dawn.",
		"The singer Lena Varga arrives in Lisbon for a concert.",
		"Crowds gather in Lisbon before the final.",
		"A tram climbs a hill in Lisbon.",
		"Minister Tomas Brandt shakes hands with Lena Varga in Lisbon.",
	}
	frEvidence := []string{
		"Le ministre Tomas Brandt prononce un discours à Lyon.",
		"Un discours au parlement, mardi.",
		"Arrivée de Tomas Brandt à Lyon pour un meeting.",
		"Vue générale de Lyon sous la neige.",
	}
	for _, tc := range []struct {
		name, query string
		evidence    []string
		want        []multimodalAspect
	}{
		{"en capitalized entity then descriptor", "Lena Varga portrait", enEvidence,
			[]multimodalAspect{ent("Lena Varga"), desc("portrait")}},
		{"en sentence-case first word is a descriptor", "Portrait of Lena Varga", enEvidence,
			[]multimodalAspect{desc("Portrait"), ent("Lena Varga")}},
		{"en lowercase names from evidence casing", "lena varga portrait", enEvidence,
			[]multimodalAspect{ent("lena varga"), desc("portrait")}},
		{"en all caps uses evidence casing", "LENA VARGA PORTRAIT", enEvidence,
			[]multimodalAspect{ent("LENA VARGA"), desc("PORTRAIT")}},
		{"en person then place: rarest name is the entity", "Lena Varga Lisbon", enEvidence,
			[]multimodalAspect{ent("Lena Varga"), desc("Lisbon")}},
		{"en three names: two rarest are entities, the third joins the descriptor",
			"Lisbon Tomas Brandt Lena Varga handshake", enEvidence,
			[]multimodalAspect{desc("Lisbon"), ent("Tomas Brandt"), ent("Lena Varga"), desc("handshake")}},
		{"fr capitalized with elision and stopwords", "portrait de Tomas Brandt", frEvidence,
			[]multimodalAspect{desc("portrait"), ent("Tomas Brandt")}},
		{"fr elided entity", "discours d'Brandt", frEvidence,
			[]multimodalAspect{desc("discours"), ent("Brandt")}},
		{"fr lowercase three aspects", "discours de tomas brandt à lyon", frEvidence,
			[]multimodalAspect{desc("discours"), ent("tomas brandt"), ent("lyon")}},
		{"capitalized first word written lower case in the evidence", "Portrait fisherman", enEvidence, nil},
		{"lowercase without name evidence", "harbour storm", enEvidence, nil},
		{"single token entity", "Lena", enEvidence, nil},
		{"single token descriptor", "portrait", enEvidence, nil},
		{"stopwords only around one word", "the portrait of", enEvidence, nil},
		{"entity only", "Lena Varga", enEvidence, nil},
		{"short function words are not descriptors", "Lena Varga in Lisbon", enEvidence,
			[]multimodalAspect{ent("Lena Varga"), desc("Lisbon")}},
		{"no evidence for a lowercase query", "lena varga portrait", nil, nil},
		{"empty query", "", enEvidence, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := multimodalAspects(tc.query, captionedPhotos(tc.evidence...))
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("multimodalAspects(%q) = %+v, want %+v", tc.query, got, tc.want)
			}
		})
	}
}

func TestStripElision(t *testing.T) {
	for in, want := range map[string]string{
		"l'Élysée": "Élysée", "d’Lyon": "Lyon", "qu'il": "il", "O'Neill": "O'Neill",
		"aujourd'hui": "aujourd'hui", "l'": "l'", "Lisbon": "Lisbon",
	} {
		if got := stripElision(in); got != want {
			t.Errorf("stripElision(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMultimodalAspectsBounded(t *testing.T) {
	// Every descriptor is a run between capitalized names, so a long query
	// yields many aspects; the field stays within its count and size bounds and
	// keeps the entities.
	var words []string
	for i := 0; i < 12; i++ {
		words = append(words, fmt.Sprintf("Name%c", 'A'+i), strings.Repeat(fmt.Sprintf("descriptor%c", 'a'+i), 6))
	}
	query := "Lena " + strings.Join(words, " ")
	got := multimodalAspects(query, captionedPhotos("Singer Lena Varga at home."))
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 || len(got) > maxMultimodalAspects || len(raw) > maxMultimodalAspectsBytes {
		t.Fatalf("aspects not bounded: %d aspects, %d bytes", len(got), len(raw))
	}
	for _, a := range got {
		if len(a.Text) > maxMultimodalAspectTextBytes {
			t.Fatalf("aspect over the per-aspect bound: %q", a.Text)
		}
	}
	entities, descriptors := 0, 0
	for _, a := range got {
		if a.Role == aspectRoleEntity {
			entities++
		} else {
			descriptors++
		}
	}
	if entities != maxMultimodalEntityAspects || descriptors == 0 {
		t.Fatalf("want %d entities and some descriptors, got %+v", maxMultimodalEntityAspects, got)
	}

	// An entity over the per-aspect bound leaves nothing to send.
	huge := []multimodalAspect{ent(strings.Repeat("x", maxMultimodalAspectTextBytes+1)), desc("portrait")}
	if b := boundMultimodalAspects(huge); b != nil {
		t.Fatalf("oversized entity must drop the field, got %+v", b)
	}
	// A long descriptor is cut on a rune boundary to the per-aspect bound, which
	// the endpoint enforces on its own, even when the whole field would fit.
	long := desc(strings.Repeat("é", maxMultimodalAspectTextBytes))
	b := boundMultimodalAspects([]multimodalAspect{ent("a"), long})
	if len(b) != 2 || len(b[1].Text) != maxMultimodalAspectTextBytes || !utf8.ValidString(b[1].Text) {
		t.Fatalf("want the descriptor cut to %d bytes, got %+v", maxMultimodalAspectTextBytes, b)
	}
	// Descriptors are dropped from the end until the field fits, and bounding
	// never mutates the caller's slice.
	in := []multimodalAspect{ent("a"), desc("b"), long, long}
	before := append([]multimodalAspect(nil), in...)
	if b := boundMultimodalAspects(in); !reflect.DeepEqual(b, []multimodalAspect{ent("a"), desc("b"), {Text: strings.Repeat("é", maxMultimodalAspectTextBytes/2), Role: aspectRoleDescriptor}}) {
		t.Fatalf("want the trailing descriptor dropped, got %+v", b)
	}
	if !reflect.DeepEqual(in, before) {
		t.Fatalf("boundMultimodalAspects mutated its input: %+v", in)
	}
	if b := boundMultimodalAspects([]multimodalAspect{ent("a")}); b != nil {
		t.Fatalf("no descriptor: want nil, got %+v", b)
	}
}

func TestMultimodalAspectsNameParticlesAndLeadingNames(t *testing.T) {
	evidence := []string{
		"La ministre Anne de Montclair visite une usine.",
		"Portrait officiel d'Anne de Montclair, mardi.",
		"Le député Paul Le Roux prononce un discours.",
		"Discours de Paul Le Roux devant la presse.",
		"Chancellor Ursel von der Brink meets Mayor Varga.",
		"A portrait of Ursel von der Brink at her desk.",
		"Talks between Varga and Brandt resumed on Monday.",
		"Minister Brandt waves in Lisbon.",
		"Mayor Varga in Lisbon.",
		"Crowds in Lisbon.",
		"A tram in Lisbon.",
		// Candidates that name the last word without the first one: the
		// independent evidence that "de Montclair" is a name.
		"Madame de Montclair salue la foule.",
		"Ms von der Brink speaks.",
		"Interview de Le Roux, lundi.",
	}
	// Candidates retrieved for "<person> in <place>" repeat its phrase; only
	// one names the place alone. The bare phrase dominates the place's
	// context (3 of 4 candidates), the independent evidence does not.
	porto := []string{
		"Mayor Varga in Porto greets supporters.",
		"Crowds as Varga in Porto for the parade.",
		"Varga in Porto, Tuesday.",
		"Rain over Porto.",
	}
	for _, tc := range []struct {
		name, query string
		evidence    []string
		want        []multimodalAspect
	}{
		{"leading name followed by a verb and a second name", "Varga meets Brandt", nil,
			[]multimodalAspect{ent("Varga"), desc("meets"), ent("Brandt")}},
		{"two names joined by a stopword", "Varga and Brandt portrait", nil,
			[]multimodalAspect{ent("Varga"), ent("Brandt"), desc("portrait")}},
		{"interior particle attested as the name", "Anne de Montclair portrait", nil,
			[]multimodalAspect{ent("Anne de Montclair"), desc("portrait")}},
		{"two-word particle", "Ursel von der Brink portrait", nil,
			[]multimodalAspect{ent("Ursel von der Brink"), desc("portrait")}},
		{"leading capitalized particle", "Le Roux discours", nil,
			[]multimodalAspect{ent("Le Roux"), desc("discours")}},
		{"lowercase query with particles", "discours de paul le roux", nil,
			[]multimodalAspect{desc("discours"), ent("paul le roux")}},
		{"an attested but non-dominant interior word does not join", "Varga in Lisbon", nil,
			[]multimodalAspect{ent("Varga"), desc("Lisbon")}},
		{"the query's own phrase dominating its candidates does not join", "Varga in Porto", porto,
			[]multimodalAspect{ent("Varga"), desc("Porto")}},
		{"lowercase person in place", "varga in porto", porto,
			[]multimodalAspect{ent("varga"), desc("porto")}},
		{"a verb is never a particle", "Varga visits Porto", porto,
			[]multimodalAspect{ent("Varga"), desc("visits"), ent("Porto")}},
		{"bare name with an interior particle sends nothing", "Anne de Montclair", nil, nil},
		{"bare name with a leading particle sends nothing", "Paul Le Roux", nil, nil},
		{"bare person in place splits on independent evidence", "Varga in Porto", porto,
			[]multimodalAspect{ent("Varga"), desc("Porto")}},
		{"undecidable bare phrase sends nothing", "Varga in Porto", porto[:3], nil},
		{"undecidable phrase with a descriptor splits", "Varga in Porto portrait", porto[:3],
			[]multimodalAspect{ent("Varga"), ent("Porto"), desc("portrait")}},
		{"capitalized particle after a sentence-initial name", "Paul Le Roux discours",
			// "Paul" only ever starts a sentence, so the evidence alone does not make it a name.
			[]string{"Paul Le Roux prononce un discours.", "Paul Le Roux arrive.", "Interview de Le Roux, lundi."},
			[]multimodalAspect{ent("Paul Le Roux"), desc("discours")}},
		{"person in place with a descriptor keeps the place out of the entity", "Varga in Porto portrait", porto,
			[]multimodalAspect{ent("Varga"), ent("Porto"), desc("portrait")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev := evidence
			if tc.evidence != nil {
				ev = tc.evidence
			}
			got := multimodalAspects(tc.query, captionedPhotos(ev...))
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("multimodalAspects(%q) = %+v, want %+v", tc.query, got, tc.want)
			}
		})
	}
}

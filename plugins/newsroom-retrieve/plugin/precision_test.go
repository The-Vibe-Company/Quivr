package plugin

import (
	"encoding/json"
	"testing"
)

func TestPrecisionConfigKeysDefaultsAndValidation(t *testing.T) {
	omitted, err := readConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	if omitted.RelevanceFloorLogit != nil {
		t.Fatalf("an omitted relevance_floor_logit must leave the floor off, got %v", *omitted.RelevanceFloorLogit)
	}
	got, err := readConfig(json.RawMessage(`{"relevance_floor_logit":-2}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.RelevanceFloorLogit == nil || *got.RelevanceFloorLogit != -2 {
		t.Fatalf("literal keys not decoded: %+v", got)
	}
	for _, raw := range []string{`{"relevance_floor_logit":31}`, `{"relevance_floor_logit":-31}`} {
		if _, err := readConfig(json.RawMessage(raw)); err == nil {
			t.Fatalf("%s must be rejected", raw)
		}
	}
}

func TestRelevanceFloorKeepsOnlyRerankedRecordsAtOrAboveTheFloor(t *testing.T) {
	floor := -1.0
	cfg := configuration{RerankScoreSpace: "logit", RelevanceFloorLogit: &floor}
	a := &recordBundle{RecordID: "a", Modality: "text", RerankScore: 3, HasRerankScore: true}
	b := &recordBundle{RecordID: "b", Modality: "text", RerankScore: -1, HasRerankScore: true}
	c := &recordBundle{RecordID: "c", Modality: "text", RerankScore: -4, HasRerankScore: true}
	photo := &recordBundle{RecordID: "photo", Modality: "image", RerankScore: -9, HasRerankScore: true}
	unscored := &recordBundle{RecordID: "tail", Modality: "text"}
	got := cfg.applyRelevanceFloor([]*recordBundle{a, photo, b, c, unscored})
	if len(got) != 3 || got[0] != a || got[1] != photo || got[2] != b {
		t.Fatalf("want [a photo b]: text below the floor or unscored is dropped, photos are kept; got %d records", len(got))
	}
	if len(cfg.applyRelevanceFloor([]*recordBundle{c})) != 0 {
		t.Fatal("a query with nothing above the floor returns no Records")
	}
	cfg.RerankScoreSpace = "prob"
	if len(cfg.applyRelevanceFloor([]*recordBundle{a, c})) != 2 {
		t.Fatal("the logit floor does not apply outside logit space")
	}
}

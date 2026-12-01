package quivrplugin

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCommonMetadataExtensionFiltersBeforeCappingLists(t *testing.T) {
	values := make([]string, 0, 102)
	for i := 0; i < 50; i++ {
		values = append(values, "")
	}
	values = append(values, "late value")
	for i := 0; i < 51; i++ {
		values = append(values, "value")
	}

	ext := CommonMetadataExtension(CommonMetadata{Tags: values})
	got, ok := ext.Data["tags"].([]string)
	if !ok {
		t.Fatalf("tags has type %T, want []string", ext.Data["tags"])
	}
	if len(got) != 50 || got[0] != "late value" {
		t.Fatalf("tags = %v, want 50 non-empty values beginning with the late value", got)
	}
	for _, value := range got {
		if strings.TrimSpace(value) == "" {
			t.Fatalf("blank tag survived filtering: %q", value)
		}
	}
}

func TestCommonMetadataExtensionStaysWithinGenericJSONLimit(t *testing.T) {
	values := make([]string, 50)
	for i := range values {
		values[i] = strings.Repeat("界", 200)
	}
	ext := CommonMetadataExtension(CommonMetadata{
		Language:   "en",
		SourceType: "document",
		Source:     strings.Repeat("source", 200),
		Author:     values,
		Subjects:   values,
		Tags:       values,
		Country:    values,
		Place:      values,
	})
	commonOnly, err := json.Marshal(map[string]Extension{CommonMetadataNamespace: ext})
	if err != nil {
		t.Fatal(err)
	}
	const documentedCommonBudget = 8 << 10
	if len(commonOnly) > documentedCommonBudget {
		t.Fatalf("common metadata is %d bytes, exceeds the documented 8 KiB helper budget", len(commonOnly))
	}
	combined, err := json.Marshal(map[string]Extension{
		CommonMetadataNamespace: ext,
		"connector.rss":         {SchemaVersion: "1", Data: map[string]any{"payload": strings.Repeat("x", 48<<10)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(combined) > 64<<10 {
		t.Fatalf("common and 48 KiB connector metadata are %d bytes, exceeds the engine's 64 KiB generic JSON limit", len(combined))
	}
}

// Persons (Plugin API 0.25) is bounded to 32 names of 256 runes, blanks are
// dropped, and the wire key round-trips into CommonMetadata.
func TestCommonMetadataExtensionPersonsRoundTrip(t *testing.T) {
	persons := []string{" ", "  Jane Example ", strings.Repeat("é", 300)}
	for i := 0; i < 40; i++ {
		persons = append(persons, "Person")
	}
	ext := CommonMetadataExtension(CommonMetadata{SourceType: "image", Persons: persons})
	got, ok := ext.Data["persons"].([]string)
	if !ok {
		t.Fatalf("persons has type %T, want []string", ext.Data["persons"])
	}
	if len(got) != 32 || got[0] != "Jane Example" || got[1] != strings.Repeat("é", 256) {
		t.Fatalf("persons = %d values starting %q, want 32 bounded values", len(got), got[:2])
	}
	raw, err := json.Marshal(ext.Data)
	if err != nil {
		t.Fatal(err)
	}
	var back CommonMetadata
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.SourceType != "image" || len(back.Persons) != 32 || back.Persons[0] != "Jane Example" {
		t.Fatalf("round trip = %+v", back)
	}
	if ext := CommonMetadataExtension(CommonMetadata{SourceType: "image", Persons: []string{" "}}); ext.Data["persons"] != nil {
		t.Fatalf("blank persons emitted: %v", ext.Data["persons"])
	}
	if b, _ := json.Marshal(CommonMetadata{SourceType: "image"}); string(b) != `{"source_type":"image"}` {
		t.Fatalf("empty persons serialized: %s", b)
	}
}

// The 8 KiB budget trims the other lists before the depicted persons.
func TestCommonMetadataExtensionTrimsPersonsLast(t *testing.T) {
	values := make([]string, 50)
	for i := range values {
		values[i] = strings.Repeat("界", 200)
	}
	persons := []string{"Jane Example", "John Sample"}
	ext := CommonMetadataExtension(CommonMetadata{Author: values, Subjects: values, Tags: values, Place: values, Persons: persons})
	if got, _ := ext.Data["persons"].([]string); strings.Join(got, "|") != "Jane Example|John Sample" {
		t.Fatalf("persons = %v, want both names kept", got)
	}
	if size := commonMetadataJSONSize(ext.Data); size > commonMetadataJSONBudget {
		t.Fatalf("common metadata is %d bytes", size)
	}
}

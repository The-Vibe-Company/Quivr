package quivrplugin

import (
	"encoding/json"
	"strings"
)

// CommonMetadataNamespace is the reserved extension namespace available to
// every connector and normalizer.
const CommonMetadataNamespace = "quivr.metadata"

// CommonMetadataVersion is the first version of the shared metadata contract.
const CommonMetadataVersion = "1"

// CommonMetadata contains source metadata that the engine can expose through
// the same contract for every first-party plugin. Empty values are omitted.
type CommonMetadata struct {
	Language    string   `json:"language,omitempty"`
	PublishedAt string   `json:"published_at,omitempty"`
	SourceType  string   `json:"source_type,omitempty"`
	Source      string   `json:"source,omitempty"`
	Author      []string `json:"author,omitempty"`
	Subjects    []string `json:"subjects,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Country     []string `json:"country,omitempty"`
	Place       []string `json:"place,omitempty"`
	// Persons names the people shown in the media (Plugin API 0.25), such as
	// IPTC PersonInImage: never people only mentioned in the text. Emit it only
	// from a plugin whose plugin_api range starts at 0.25.0 or later: the engine
	// refuses it (invalid_extension) from a range admitting an older version.
	Persons []string `json:"persons,omitempty"`
}

// CommonMetadataExtension builds the reserved extension using only the
// contract's wire keys. Values are bounded before they leave a plugin; date
// syntax is intentionally left for the engine contract validator to reject.
// The serialized common extension is kept below the helper's 8 KiB budget;
// callers still own the combined size of all extensions in one item.
func CommonMetadataExtension(metadata CommonMetadata) Extension {
	data := map[string]any{}
	put := func(key, value string) {
		if value = boundedMetadataString(value); value != "" {
			data[key] = value
		}
	}
	put("language", metadata.Language)
	put("published_at", metadata.PublishedAt)
	put("source_type", metadata.SourceType)
	put("source", metadata.Source)
	putList := func(key string, values []string) {
		bounded := boundedMetadataList(values)
		if len(bounded) > 0 {
			data[key] = bounded
		}
	}
	putList("author", metadata.Author)
	putList("subjects", metadata.Subjects)
	putList("tags", metadata.Tags)
	putList("country", metadata.Country)
	putList("place", metadata.Place)
	if persons := boundedList(metadata.Persons, maxCommonMetadataPersons, maxCommonMetadataPersonRunes); len(persons) > 0 {
		data["persons"] = persons
	}
	boundCommonMetadataJSON(data)
	return Extension{SchemaVersion: CommonMetadataVersion, Data: data}
}

// Common metadata bounds: most strings hold 200 runes and lists 50 values;
// persons holds 32 names of 256 runes.
const (
	maxCommonMetadataRunes       = 200
	maxCommonMetadataValues      = 50
	maxCommonMetadataPersons     = 32
	maxCommonMetadataPersonRunes = 256
)

func boundedMetadataString(value string) string {
	return boundedString(value, maxCommonMetadataRunes)
}

func boundedString(value string, maxRunes int) string {
	value = strings.TrimSpace(value)
	runes := []rune(value)
	if len(runes) > maxRunes {
		runes = runes[:maxRunes]
	}
	return string(runes)
}

func boundedMetadataList(values []string) []string {
	return boundedList(values, maxCommonMetadataValues, maxCommonMetadataRunes)
}

func boundedList(values []string, maxValues, maxRunes int) []string {
	out := make([]string, 0, min(len(values), maxValues))
	for _, value := range values {
		if value = boundedString(value, maxRunes); value != "" {
			out = append(out, value)
			if len(out) == maxValues {
				break
			}
		}
	}
	return out
}

// The engine bounds the combined extension JSON at 64 KiB. Keep this common
// extension below 8 KiB so a connector's own extension can use the remaining
// space (RSS, for example, allows 48 KiB for its owned extension). This budget
// applies to the common extension alone; callers with other large extensions
// still own the combined-payload check. Trimming list tails preserves the
// first values and makes the helper safe to use without a second common-only
// size check in every connector.
const commonMetadataJSONBudget = 8 << 10

// Persons is trimmed last: it is the only list that names who is shown.
var commonMetadataListKeys = [...]string{"author", "subjects", "tags", "country", "place", "persons"}

func boundCommonMetadataJSON(data map[string]any) {
	for commonMetadataJSONSize(data) > commonMetadataJSONBudget {
		removed := false
		for _, key := range commonMetadataListKeys {
			values, ok := data[key].([]string)
			if !ok || len(values) == 0 {
				continue
			}
			if len(values) == 1 {
				delete(data, key)
			} else {
				data[key] = values[:len(values)-1]
			}
			removed = true
			break
		}
		if !removed {
			return
		}
	}
}

func commonMetadataJSONSize(data map[string]any) int {
	b, err := json.Marshal(map[string]Extension{
		CommonMetadataNamespace: {SchemaVersion: CommonMetadataVersion, Data: data},
	})
	if err != nil {
		return int(^uint(0) >> 1)
	}
	return len(b)
}

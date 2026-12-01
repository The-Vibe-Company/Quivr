package plugins_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

// CandidateCommonMetadata removes persons exactly as encoding/json reads the
// object (escaped keys, last duplicate wins) for ranges that admit a Plugin
// API before 0.25, and returns other metadata byte-identical.
func TestCandidateCommonMetadataStripsPersonsForOlderRanges(t *testing.T) {
	old := &plugins.Manifest{Compatibility: plugins.Compatibility{PluginAPI: ">=0.24.0 <0.25.0"}}
	current := &plugins.Manifest{Compatibility: plugins.Compatibility{PluginAPI: ">=0.25.0 <0.26.0"}}
	for _, tc := range []struct {
		name, raw string
		want      string // "" means omitted; "=" means the input bytes
	}{
		{"no persons", `{"tags": ["persons"], "source": "a\\b"}`, "="},
		{"jsonb spacing", `{"tags": ["x"], "persons": ["Jane Example"]}`, `{"tags":["x"]}`},
		{"escaped key", `{"person\u0073": ["Jane Example"], "language": "en"}`, `{"language":"en"}`},
		{"duplicate persons", `{"persons": ["a"], "language": "en", "persons": null}`, `{"language":"en"}`},
		{"persons only", `{"persons": []}`, ""},
		{"surrogates kept", `{"source": "\ud83d\ude00 \ud83d", "persons": ["a"]}`, `{"source":"\ud83d\ude00 \ud83d"}`},
		{"number kept", `{"n": 1.0e+2, "persons": ["a"]}`, `{"n":1.0e+2}`},
		{"leading zero is not JSON", `{"n": 01, "persons": ["a"]}`, "="},
		{"persons as a value", `{"source": "persons"}`, "="},
		{"not an object", `["persons"]`, "="},
		{"invalid JSON", `{"persons": [}`, "="},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := json.RawMessage(tc.raw)
			if tc.name == "escaped key" && strings.Contains(tc.raw, "persons") {
				t.Fatal("the escaped key case must not hold the literal key")
			}
			if got := current.StrictAPI().CandidateCommonMetadata(raw); string(got) != tc.raw {
				t.Fatalf("0.25 range changed metadata: %s", got)
			}
			got := old.StrictAPI().CandidateCommonMetadata(raw)
			switch tc.want {
			case "=":
				if string(got) != tc.raw {
					t.Fatalf("got %s, want input unchanged", got)
				}
			case "":
				if got != nil {
					t.Fatalf("got %s, want omitted", got)
				}
			default:
				if string(got) != tc.want {
					t.Fatalf("got %s, want %s", got, tc.want)
				}
			}
		})
	}
	if got := (*plugins.Manifest)(nil).StrictAPI().CandidateCommonMetadata(json.RawMessage(`{"persons":["a"]}`)); got != nil {
		t.Fatalf("nil manifest got %s, want persons removed", got)
	}
}

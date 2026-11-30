package app

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/adapters/weaviate"
)

// Literal deployment keys and omission own retrieval.modality_centering defaults
// and startup bounds.
func TestModalityCenteringConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		want  weaviate.ModalityCenteringConfig
		valid bool
	}{
		{
			name:  "omitted defaults to off",
			input: `{}`,
			want: weaviate.ModalityCenteringConfig{
				Mode:   weaviate.ModalityCenteringOff,
				Beta:   weaviate.DefaultModalityCenteringBeta,
				Sample: weaviate.DefaultModalityCenteringSample,
			},
			valid: true,
		},
		{
			name:  "explicit off",
			input: `{"retrieval":{"modality_centering":{"mode":"off"}}}`,
			want: weaviate.ModalityCenteringConfig{
				Mode:   weaviate.ModalityCenteringOff,
				Beta:   weaviate.DefaultModalityCenteringBeta,
				Sample: weaviate.DefaultModalityCenteringSample,
			},
			valid: true,
		},
		{
			name:  "first_order with defaults",
			input: `{"retrieval":{"modality_centering":{"mode":"first_order"}}}`,
			want: weaviate.ModalityCenteringConfig{
				Mode:   weaviate.ModalityCenteringFirstOrder,
				Beta:   1.0,
				Sample: 4096,
			},
			valid: true,
		},
		{
			name:  "first_order with explicit beta and sample",
			input: `{"retrieval":{"modality_centering":{"mode":"first_order","beta":0.75,"sample":2048}}}`,
			want: weaviate.ModalityCenteringConfig{
				Mode:   weaviate.ModalityCenteringFirstOrder,
				Beta:   0.75,
				Sample: 2048,
			},
			valid: true,
		},
		{
			name:  "boundary beta 0 and sample 1",
			input: `{"retrieval":{"modality_centering":{"mode":"first_order","beta":0,"sample":1}}}`,
			want: weaviate.ModalityCenteringConfig{
				Mode:   weaviate.ModalityCenteringFirstOrder,
				Beta:   0,
				Sample: 1,
			},
			valid: true,
		},
		{
			name:  "boundary beta 2 and sample 65536",
			input: `{"retrieval":{"modality_centering":{"mode":"first_order","beta":2.0,"sample":65536}}}`,
			want: weaviate.ModalityCenteringConfig{
				Mode:   weaviate.ModalityCenteringFirstOrder,
				Beta:   2.0,
				Sample: 65536,
			},
			valid: true,
		},
		{
			name:  "invalid mode",
			input: `{"retrieval":{"modality_centering":{"mode":"second_order"}}}`,
			valid: false,
		},
		{
			name:  "negative beta",
			input: `{"retrieval":{"modality_centering":{"mode":"first_order","beta":-0.1}}}`,
			valid: false,
		},
		{
			name:  "beta above max",
			input: `{"retrieval":{"modality_centering":{"mode":"first_order","beta":2.5}}}`,
			valid: false,
		},
		{
			name:  "sample zero",
			input: `{"retrieval":{"modality_centering":{"mode":"first_order","sample":0}}}`,
			valid: false,
		},
		{
			name:  "sample negative",
			input: `{"retrieval":{"modality_centering":{"mode":"first_order","sample":-10}}}`,
			valid: false,
		},
		{
			name:  "sample above max",
			input: `{"retrieval":{"modality_centering":{"mode":"first_order","sample":65537}}}`,
			valid: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cfg Config
			dec := json.NewDecoder(bytes.NewReader([]byte(tc.input)))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&cfg); err != nil {
				t.Fatalf("decode %s: %v", tc.input, err)
			}
			got, err := cfg.Retrieval.modalityCentering()
			if (err == nil) != tc.valid {
				t.Fatalf("config %s: got (%+v, %v), want valid=%v", tc.input, got, err, tc.valid)
			}
			if tc.valid && got != tc.want {
				t.Fatalf("config %s: got %+v, want %+v", tc.input, got, tc.want)
			}
		})
	}

	t.Run("unknown_field_rejected", func(t *testing.T) {
		var cfg Config
		dec := json.NewDecoder(bytes.NewReader([]byte(`{"retrieval":{"modality_centering":{"mode":"first_order","bogus":1}}}`)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&cfg); err == nil {
			t.Fatal("unknown field inside retrieval.modality_centering was accepted")
		}
	})
}

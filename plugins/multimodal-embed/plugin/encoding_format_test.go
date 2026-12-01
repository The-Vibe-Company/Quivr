package plugin

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// A vector with values that a decimal round trip could easily disturb.
var encodingVector = []float32{0.1, -0.33333334, 1e-8, 3.1415927, -2.5e12, 0.7071068, 1, 16777216}

func floatJSON(v []float32) string {
	parts := make([]string, len(v))
	for i, f := range v {
		parts[i] = strconv.FormatFloat(float64(f), 'g', -1, 32)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func base64Vector(v []float32) string {
	packed := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(packed[4*i:], math.Float32bits(f))
	}
	return base64.StdEncoding.EncodeToString(packed)
}

// embedOnce sends one query through the real provider with a stubbed transport and returns
// the request body the provider sent and the vector or error it produced.
func embedOnce(t *testing.T, c configuration, embedding string) (map[string]any, []float32, error) {
	t.Helper()
	var sent map[string]any
	ing := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
	ing.provider.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(req.Body)
		if err := json.Unmarshal(raw, &sent); err != nil {
			t.Errorf("request is not JSON: %v", err)
		}
		body := `{"data":[{"index":0,"embedding":` + embedding + `}],"usage":{"prompt_tokens":3}}`
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	vector, err := ing.EmbedQuery(t.Context(), queryRequest(c, "harbour budget"))
	return sent, vector, err
}

// Owns the encoding_format contract: what is requested, and that base64 decodes to exactly
// the float32 values the JSON-number form carries.
func TestEncodingFormatRequestAndDecodeParity(t *testing.T) {
	for _, tc := range []struct {
		name, setting string
		wantKey       any // nil: the field is not sent at all
		response      string
	}{
		{"omitted", "", nil, floatJSON(encodingVector)},
		{"float", `,"encoding_format":"float"`, "float", floatJSON(encodingVector)},
		{"base64", `,"encoding_format":"base64"`, "base64", `"` + base64Vector(encodingVector) + `"`},
		// Compatible servers differ: either form is accepted whatever was asked for.
		{"base64 asked, numbers answered", `,"encoding_format":"base64"`, "base64", floatJSON(encodingVector)},
		{"float asked, base64 answered", `,"encoding_format":"float"`, "float", `"` + base64Vector(encodingVector) + `"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := parseConfiguration([]byte(`{"format":"openai","base_url":"http://example.org","auth":"bearer","model":"m","dimensions":8` + tc.setting + `}`))
			if err != nil {
				t.Fatal(err)
			}
			sent, vector, err := embedOnce(t, c, tc.response)
			if err != nil {
				t.Fatalf("embed: %v", err)
			}
			if got := sent["encoding_format"]; got != tc.wantKey {
				t.Fatalf("encoding_format sent = %v, want %v", got, tc.wantKey)
			}
			if len(vector) != len(encodingVector) {
				t.Fatalf("vector length %d", len(vector))
			}
			for i := range vector {
				if math.Float32bits(vector[i]) != math.Float32bits(encodingVector[i]) {
					t.Fatalf("component %d = %v, want bit-exact %v", i, vector[i], encodingVector[i])
				}
			}
		})
	}
	if floatLen, packedLen := len(floatJSON(encodingVector)), len(base64Vector(encodingVector))+2; packedLen >= floatLen {
		t.Fatalf("base64 form (%d bytes) is not smaller than the number form (%d bytes)", packedLen, floatLen)
	}
}

func TestEncodingFormatRejectsMalformedEmbeddings(t *testing.T) {
	good := base64Vector(encodingVector)
	short := base64Vector(encodingVector[:7])
	long := base64Vector(append(append([]float32{}, encodingVector...), 1))
	nonFinite := base64Vector([]float32{float32(math.NaN()), 1, 1, 1, 1, 1, 1, 1})
	infinite := base64Vector([]float32{float32(math.Inf(1)), 1, 1, 1, 1, 1, 1, 1})
	zero := base64Vector(make([]float32, 8))
	for _, tc := range []struct{ name, embedding string }{
		{"not base64", `"` + strings.Repeat("!", len(good)) + `"`},
		{"padding stripped", `"` + strings.TrimRight(good, "=") + `"`},
		{"url alphabet", `"` + strings.NewReplacer("+", "-", "/", "_").Replace(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0xfb, 0xff}, 16))) + `"`},
		{"too short", `"` + short + `"`},
		{"too long", `"` + long + `"`},
		{"empty", `""`},
		{"NaN component", `"` + nonFinite + `"`},
		{"infinite component", `"` + infinite + `"`},
		{"all zero", `"` + zero + `"`},
		{"null", `null`},
		{"number", `5`},
		{"object", `{"b64":"` + good + `"}`},
		{"wrong dimensions as numbers", `[1,2,3]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := parseConfiguration([]byte(`{"format":"openai","base_url":"http://example.org","auth":"bearer","model":"m","dimensions":8,"encoding_format":"base64"}`))
			if err != nil {
				t.Fatal(err)
			}
			_, vector, err := embedOnce(t, c, tc.embedding)
			var refusal *quivrplugin.IngestError
			if vector != nil || !errors.As(err, &refusal) || refusal.Code != "invalid_provider_response" || !refusal.Retryable {
				t.Fatalf("got vector %v, error %v; want retryable invalid_provider_response", vector, err)
			}
			if strings.Contains(err.Error(), tc.embedding) && len(tc.embedding) > 12 {
				t.Fatalf("provider payload leaked into the error: %v", err)
			}
		})
	}
}

func TestEncodingFormatConfiguration(t *testing.T) {
	base := func(extra string) []byte {
		return []byte(`{"format":"openai","base_url":"http://example.org","auth":"none","model":"m","dimensions":8` + extra + `}`)
	}
	for _, tc := range []struct{ raw, want string }{
		{string(base("")), ""},
		{string(base(`,"encoding_format":"float"`)), "float"},
		{string(base(`,"encoding_format":"base64"`)), "base64"},
	} {
		c, err := parseConfiguration([]byte(tc.raw))
		if err != nil || c.EncodingFormat != tc.want {
			t.Fatalf("%s: got %q, %v; want %q", tc.raw, c.EncodingFormat, err, tc.want)
		}
	}
	for _, raw := range []string{
		string(base(`,"encoding_format":"hex"`)),
		string(base(`,"encoding_format":"BASE64"`)),
		string(base(`,"encoding_format":null,"model":""`)),
		`{"format":"cohere","base_url":"http://example.org","auth":"none","model":"m","dimensions":8,"encoding_format":"base64"}`,
	} {
		if _, err := parseConfiguration([]byte(raw)); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	// Transport only: the same vectors, so the same space.
	plain, _ := parseConfiguration(base(""))
	packed, _ := parseConfiguration(base(`,"encoding_format":"base64"`))
	if plain.spaceID() != packed.spaceID() {
		t.Fatalf("encoding_format changed the vector space: %s != %s", plain.spaceID(), packed.spaceID())
	}
}

func TestEncodingFormatManifestAcceptsEverySpelling(t *testing.T) {
	for _, setting := range []string{"", `,"encoding_format":"float"`, `,"encoding_format":"base64"`} {
		raw := []byte(`{"format":"openai","base_url":"http://127.0.0.1:9/v1","auth":"none","model":"m","dimensions":8` + setting + `}`)
		c, err := parseConfiguration(raw)
		if err != nil {
			t.Fatal(err)
		}
		body, err := c.manifest([]string{"multimodal-embed"})
		if err != nil {
			t.Fatal(err)
		}
		path := t.TempDir() + "/quivr-plugin.yaml"
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
		p, err := quivrplugin.New(path)
		if err != nil {
			t.Fatalf("%q: manifest admission: %v", setting, err)
		}
		_ = p.Ingestion(newIngester(c, "", slog.Default()))
		handler, err := p.Handler()
		if err != nil {
			t.Fatal(err)
		}
		req := ingestRequest(c, "hello", false)
		req.Configuration = raw
		request, _ := json.Marshal(req)
		response := httptest.NewRecorder()
		signed := httptest.NewRequest("POST", "/v0/contributions/ingestion/segment_and_embed", bytes.NewReader(request))
		signTestRequest(t, c.PluginID, signed, request)
		handler.ServeHTTP(response, signed)
		if response.Code != 200 {
			t.Fatalf("%q: configuration rejected by its own manifest: %d %s", setting, response.Code, response.Body.String())
		}
	}
}

// Owns decoding of production-size base64 vectors, which span several decode
// chunks: bit-exact values, JSON-escaped slashes, and padding at a chunk
// boundary refused.
func TestDecodeEmbeddingAcrossChunks(t *testing.T) {
	vector := make([]float32, 768)
	for n := range vector {
		vector[n] = float32(n-384) / 97
	}
	vector[1] = math.SmallestNonzeroFloat32
	packed := base64Vector(vector)
	if !strings.Contains(packed, "/") {
		t.Fatal("fixture has no slash to escape")
	}
	for name, raw := range map[string]string{
		"plain":           `"` + packed + `"`,
		"escaped slashes": `"` + strings.ReplaceAll(packed, "/", `\/`) + `"`,
	} {
		got, ok := decodeEmbedding(json.RawMessage(raw), len(vector))
		if !ok || len(got) != len(vector) {
			t.Fatalf("%s: refused a valid vector", name)
		}
		for n := range got {
			if math.Float32bits(got[n]) != math.Float32bits(vector[n]) {
				t.Fatalf("%s: component %d = %v, want bit-exact %v", name, n, got[n], vector[n])
			}
		}
	}
	early := packed[:1022] + "==" + packed[1024:] // padding closing the first chunk
	if _, ok := decodeEmbedding(json.RawMessage(`"`+early+`"`), len(vector)); ok {
		t.Fatal("accepted padding before the end of the vector")
	}
}

func BenchmarkDecodeEmbedding(b *testing.B) {
	vector := make([]float32, 768)
	for n := range vector {
		vector[n] = float32(n) / 768
	}
	raw := json.RawMessage(`"` + base64Vector(vector) + `"`)
	b.ReportAllocs()
	for b.Loop() {
		if _, ok := decodeEmbedding(raw, len(vector)); !ok {
			b.Fatal("refused")
		}
	}
}

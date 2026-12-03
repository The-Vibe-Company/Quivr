package quivrplugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

// BenchmarkEncodeSegments measures the response check of a full 256-passage
// answer with 768-dimension vectors, the shape a text plugin returns.
func BenchmarkEncodeSegments(b *testing.B) {
	p, err := New(filepath.Join(fixtures, "manifests/valid/ingestion.yaml"))
	if err != nil {
		b.Fatal(err)
	}
	const segments, dims = 256, 768
	in := p.m.Ingestion
	in.Limits.MaxSegments, in.Limits.MaxResponseBytes = segments, 64<<20
	space := in.Spaces["example.words.small"]
	space.Dimensions = dims
	in.Spaces["example.words.small"] = space
	text := strings.Repeat("word ", segments*8)
	req := &IngestRequest{Parts: []IngestPart{{Key: "body", Role: "body", Text: text}}, Spaces: []string{"example.words.small"}}
	out := make([]Segment, segments)
	for n := range out {
		vector := make([]float32, dims)
		for k := range vector {
			vector[k] = float32(k%97) / 97
		}
		vector[0] = 1
		out[n] = Segment{PartKey: "body", Start: n * 40, End: n*40 + 40, Vectors: map[string][]float32{"example.words.small": vector}, LexicalText: "word word", Provenance: map[string]any{"tokens": 10}}
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, problem := p.encodeSegments(req, out); problem != "" {
			b.Fatal(problem)
		}
	}
}

// BenchmarkReadIngestionConfiguration measures request decoding with the
// multimodal-embed plugin's configuration schema and an identical configuration on
// every call, as the engine sends it.
func BenchmarkReadIngestionConfiguration(b *testing.B) {
	// The shipped manifest is JSON. Build a representative request from its
	// constants, allowed values and execution defaults.
	manifest := "../../../plugins/multimodal-embed/quivr-plugin.yaml"
	raw, err := os.ReadFile(manifest)
	if err != nil {
		b.Skip("multimodal-embed plugin files are not available")
	}
	var declared struct {
		Configuration struct {
			Schema struct {
				Properties map[string]struct {
					Const   json.RawMessage   `json:"const"`
					Enum    []json.RawMessage `json:"enum"`
					Default json.RawMessage   `json:"default"`
				} `json:"properties"`
			} `json:"schema"`
		} `json:"configuration"`
	}
	if err := json.Unmarshal(raw, &declared); err != nil {
		b.Fatal(err)
	}
	config := map[string]json.RawMessage{}
	for key, property := range declared.Configuration.Schema.Properties {
		switch {
		case len(property.Const) > 0:
			config[key] = property.Const
		case len(property.Enum) > 0:
			config[key] = property.Enum[0]
		case len(property.Default) > 0:
			config[key] = property.Default
		}
	}
	p, err := New(manifest)
	if err != nil {
		b.Fatal(err)
	}
	if p.configSch == nil {
		b.Fatal("multimodal-embed declares no configuration schema")
	}
	var request map[string]any
	raw, err = os.ReadFile(filepath.Join(fixtures, "requests/ingestion/segment-and-embed-body-only.json"))
	if err != nil {
		b.Fatal(err)
	}
	if err := json.Unmarshal(raw, &request); err != nil {
		b.Fatal(err)
	}
	request["configuration"] = config
	request["spaces"] = []string{}
	body, _ := json.Marshal(request)
	b.ReportAllocs()
	for b.Loop() {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/v0/contributions/ingestion/segment_and_embed", bytes.NewReader(body))
		var into IngestRequest
		if !p.readIngestion(w, r, "plugins/v0/ingestion-segment-and-embed-request.schema.json", &into) {
			b.Fatalf("refused: %s", w.Body.String())
		}
	}
}

// BenchmarkReadBlobParallel reads a signed-URL Blob from 64 goroutines and
// reports how many TCP connections the reads opened.
func BenchmarkReadBlobParallel(b *testing.B) {
	data := bytes.Repeat([]byte{0xab}, 64<<10)
	sum := sha256.Sum256(data)
	var conns atomic.Int64
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(data)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			conns.Add(1)
		}
	}
	server.Start()
	defer server.Close()
	part := IngestBlobPart{Key: "image", MediaType: "image/jpeg", SizeBytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), Reference: BlobReference{Kind: "signed_url", URL: server.URL + "/blob"}}
	b.SetParallelism(max(1, 64/runtime.GOMAXPROCS(0)))
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := part.ReadBlob(context.Background(), 4<<20); err != nil {
				b.Error(err)
				return
			}
		}
	})
	b.StopTimer()
	b.ReportMetric(float64(conns.Load()), "conns")
	b.ReportMetric(float64(conns.Load())/float64(b.N), "conns/op")
}

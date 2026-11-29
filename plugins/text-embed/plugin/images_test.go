package plugin

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// The configuration keys as operators write them. Omitting enable_images
// keeps the released text-only manifest and space; enabling it declares
// image indexing and queries under Plugin API 0.23 in a new space.
func TestImageConfigurationKeys(t *testing.T) {
	base := `"format":"openai","base_url":"http://127.0.0.1:9","auth":"bearer","model":"test-model","dimensions":8`
	parse := func(t *testing.T, extra string) (configuration, error) {
		t.Helper()
		return parseConfiguration([]byte("{" + base + extra + "}"))
	}
	declared := func(t *testing.T, c configuration) (api string, space map[string]any, props map[string]any) {
		t.Helper()
		raw, err := c.manifest([]string{"text-embed"})
		if err != nil {
			t.Fatal(err)
		}
		var m struct {
			Compatibility struct {
				PluginAPI string `json:"plugin_api"`
			} `json:"compatibility"`
			Contributions struct {
				Ingestion struct {
					Spaces map[string]map[string]any `json:"spaces"`
					Limits struct {
						MaxSegments int `json:"max_segments"`
					} `json:"limits"`
				} `json:"ingestion"`
			} `json:"contributions"`
			Configuration struct {
				Schema struct {
					Properties map[string]any `json:"properties"`
				} `json:"schema"`
			} `json:"configuration"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "quivr-plugin.yaml")
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := quivrplugin.New(path); err != nil {
			t.Fatalf("manifest admission: %v", err)
		}
		space = m.Contributions.Ingestion.Spaces[c.spaceID()]
		space["max_segments"] = m.Contributions.Ingestion.Limits.MaxSegments
		return m.Compatibility.PluginAPI, space, m.Configuration.Schema.Properties
	}
	modalities := func(space map[string]any, key string) string {
		b, _ := json.Marshal(space[key])
		return string(b)
	}

	text, err := parse(t, "")
	if err != nil {
		t.Fatal(err)
	}
	// The released identity of this configuration; it must never move.
	const textSpace = "text.embed.test-model-8-d62de35f52480ea0"
	if text.spaceID() != textSpace {
		t.Fatalf("text-only space %s, want %s", text.spaceID(), textSpace)
	}
	api, space, props := declared(t, text)
	if api != ">=0.18.0 <0.19.0" || space["max_segments"] != 256 || modalities(space, "indexes") != `["text"]` || modalities(space, "query_modalities") != `["text"]` {
		t.Fatalf("text-only manifest %s %v", api, space)
	}
	if _, ok := props["enable_images"]; ok {
		t.Fatal("text-only schema declares enable_images")
	}
	if _, ok := props["image_max_edge"]; ok {
		t.Fatal("text-only schema declares image_max_edge")
	}
	if raw, _ := json.Marshal(text); strings.Contains(string(raw), "image") {
		t.Fatalf("text-only configuration serializes image settings: %s", raw)
	}

	images, err := parse(t, `,"enable_images":true`)
	if err != nil {
		t.Fatal(err)
	}
	if images.ImageMaxEdge != 512 || images.spaceID() == textSpace {
		t.Fatalf("image settings %d in space %s", images.ImageMaxEdge, images.spaceID())
	}
	api, space, props = declared(t, images)
	// One segment per Blob Part (at most 256) beside 256 text passages.
	if api != ">=0.23.0 <0.24.0" || space["max_segments"] != 512 || modalities(space, "indexes") != `["text","image"]` || modalities(space, "query_modalities") != `["text","image"]` {
		t.Fatalf("image manifest %s %v", api, space)
	}
	if b, _ := json.Marshal([]any{props["enable_images"], props["image_max_edge"]}); string(b) != `[{"const":true},{"const":512}]` {
		t.Fatalf("image schema %s", b)
	}
	explicit, err := parse(t, `,"enable_images":true,"image_max_edge":512`)
	if err != nil || explicit.spaceID() != images.spaceID() {
		t.Fatalf("explicit default edge %v changed space %s", err, explicit.spaceID())
	}
	larger, err := parse(t, `,"enable_images":true,"image_max_edge":1024`)
	if err != nil || larger.spaceID() == images.spaceID() || larger.spaceID() == textSpace {
		t.Fatalf("image_max_edge 1024 %v shares space %s", err, larger.spaceID())
	}

	for _, extra := range []string{
		`,"image_max_edge":512`,
		`,"enable_images":true,"image_max_edge":63`,
		`,"enable_images":true,"image_max_edge":1025`,
		`,"enable_images":"yes"`,
	} {
		if _, err := parse(t, extra); err == nil {
			t.Errorf("accepted %s", extra)
		}
	}
	cohere := strings.Replace(base, `"openai"`, `"cohere"`, 1)
	if _, err := parseConfiguration([]byte("{" + cohere + `,"enable_images":true}`)); err == nil {
		t.Error("accepted images with format cohere")
	}
}

// imageProvider is an OpenAI-compatible endpoint answering text and
// image_base64 inputs; it records every image item it receives.
type imageProvider struct {
	mu     sync.Mutex
	calls  int
	images [][]map[string]any
	texts  int
}

func (p *imageProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Input []json.RawMessage `json:"input"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(400)
		return
	}
	p.mu.Lock()
	p.calls++
	var batch []map[string]any
	data := []map[string]any{}
	for n, raw := range body.Input {
		var item map[string]any
		if json.Unmarshal(raw, &item) == nil {
			batch = append(batch, item)
		} else {
			p.texts++
		}
		vector := make([]float32, 8)
		vector[n%8] = 1
		data = append(data, map[string]any{"index": n, "embedding": vector})
	}
	if batch != nil {
		p.images = append(p.images, batch)
	}
	p.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

// imageHandler serves a configuration with images enabled through the SDK,
// which applies the engine's segment checks to every answer.
func imageHandler(t *testing.T, c configuration, configure func(*ingester)) http.Handler {
	t.Helper()
	raw, err := c.manifest([]string{"text-embed"})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "quivr-plugin.yaml")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	p, err := quivrplugin.New(path)
	if err != nil {
		t.Fatal(err)
	}
	i := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
	if configure != nil {
		configure(i)
	}
	if err := p.Ingestion(i); err != nil {
		t.Fatal(err)
	}
	h, err := p.Handler()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func invokeIngestion(t *testing.T, h http.Handler, c configuration, method string, request any) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(request)
	response := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v0/contributions/ingestion/"+method, bytes.NewReader(body))
	signTestRequest(t, c.PluginID, r, body)
	h.ServeHTTP(response, r)
	return response
}

func imageConfig(t *testing.T, url string) configuration {
	t.Helper()
	c, err := parseConfiguration([]byte(`{"format":"openai","base_url":"` + url + `","auth":"bearer","model":"test-model","dimensions":8,"enable_images":true,"image_max_edge":768}`))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// fileBlob writes an image and references it the way a development host does.
func fileBlob(t *testing.T, key, mediaType string, data []byte) quivrplugin.IngestBlobPart {
	t.Helper()
	path := filepath.Join(t.TempDir(), key)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return quivrplugin.IngestBlobPart{Key: key, Role: "image", BlobID: "blob-" + key, MediaType: mediaType, SizeBytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:]),
		Reference: quivrplugin.BlobReference{Kind: "file", URL: "file://" + path}, Width: 640, Height: 480}
}

type ingestAnswer struct {
	Segments []quivrplugin.Segment `json:"segments"`
}

// Stage 1 asks for segments only: the caption and metadata are text
// segments and each image is one full-frame visual segment, with no Blob
// read and no provider call. Stage 2 then returns the same segments with
// vectors, reading each image once and sending at most 8 per provider call.
func TestImageSegmentsAndEmbeddings(t *testing.T) {
	provider := &imageProvider{}
	server := httptest.NewServer(provider)
	defer server.Close()
	var storageReads atomic.Int32
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		storageReads.Add(1)
		w.WriteHeader(500)
	}))
	defer storage.Close()
	c := imageConfig(t, server.URL)
	h := imageHandler(t, c, nil)

	req := ingestRequest(c, "", false)
	req.Parts = []quivrplugin.IngestPart{
		{Key: "title", Role: "title", Text: "Harbour at dusk"},
		{Key: "caption", Role: "caption", Text: "Fishing boats moored along the harbour wall."},
		{Key: "metadata", Role: "metadata", Text: "Keywords: harbour, boats"},
	}
	var images [][]byte
	for n := range 10 {
		data := bytes.Repeat([]byte{0xff, 0xd8, byte(n)}, 64+n)
		images = append(images, data)
		req.BlobParts = append(req.BlobParts, fileBlob(t, "photo-"+string(rune('a'+n)), "image/jpeg", data))
	}
	// Not read by the model: a document and an image above the request cap.
	req.BlobParts = append(req.BlobParts,
		quivrplugin.IngestBlobPart{Key: "scan", Role: "attachment", BlobID: "blob-scan", MediaType: "application/pdf", SizeBytes: 10, SHA256: strings.Repeat("0", 64), Reference: quivrplugin.BlobReference{Kind: "signed_url", URL: storage.URL + "/scan", ExpiresAt: "2030-01-01T00:00:00Z"}},
		quivrplugin.IngestBlobPart{Key: "master", Role: "image", BlobID: "blob-master", MediaType: "image/png", SizeBytes: maxImageBytes + 1, SHA256: strings.Repeat("0", 64), Reference: quivrplugin.BlobReference{Kind: "signed_url", URL: storage.URL + "/master", ExpiresAt: "2030-01-01T00:00:00Z"}})
	// Stage 1 may sign the eligible images too; none is read.
	for n := range req.BlobParts[:10] {
		if n%2 == 0 {
			req.BlobParts[n].Reference = quivrplugin.BlobReference{Kind: "signed_url", URL: storage.URL + "/" + req.BlobParts[n].Key, ExpiresAt: "2030-01-01T00:00:00Z"}
		}
	}

	got := invokeIngestion(t, h, c, "segment_and_embed", req)
	if got.Code != 200 {
		t.Fatalf("segments only: %d %s", got.Code, got.Body)
	}
	if provider.calls != 0 || storageReads.Load() != 0 {
		t.Fatalf("segments only made %d provider calls and %d storage reads", provider.calls, storageReads.Load())
	}
	var stage1 ingestAnswer
	if err := json.Unmarshal(got.Body.Bytes(), &stage1); err != nil {
		t.Fatal(err)
	}
	var textKeys []string
	var visual []quivrplugin.Segment
	for _, s := range stage1.Segments {
		if len(s.Vectors) != 0 {
			t.Fatalf("segments only carry vectors: %+v", s)
		}
		switch s.Modality {
		case "text":
			textKeys = append(textKeys, s.PartKey)
			for _, r := range s.SourceRanges {
				textKeys = append(textKeys, r.PartKey)
			}
		case "image":
			visual = append(visual, s)
		default:
			t.Fatalf("segment without modality: %+v", s)
		}
	}
	if !slices.Contains(textKeys, "caption") || !slices.Contains(textKeys, "metadata") {
		t.Fatalf("caption and metadata are not indexed: %v", textKeys)
	}
	if len(visual) != 10 {
		t.Fatalf("%d visual segments, want one per eligible image", len(visual))
	}
	for n, s := range visual {
		want := quivrplugin.ImageRegion{CoordinateSystem: "normalized_bbox", Width: 1, Height: 1, ImageWidth: 640, ImageHeight: 480}
		if s.PartKey != req.BlobParts[n].Key || s.Start != 0 || s.End != 0 || s.Region == nil || *s.Region != want {
			t.Fatalf("visual segment %d: %+v %+v", n, s, s.Region)
		}
	}

	// Stage 2: every image is read from its reference.
	for n := range req.BlobParts[:10] {
		req.BlobParts[n] = fileBlob(t, req.BlobParts[n].Key, "image/jpeg", images[n])
	}
	req.Spaces = []string{c.spaceID()}
	got = invokeIngestion(t, h, c, "segment_and_embed", req)
	if got.Code != 200 {
		t.Fatalf("embed: %d %s", got.Code, got.Body)
	}
	var stage2 ingestAnswer
	if err := json.Unmarshal(got.Body.Bytes(), &stage2); err != nil {
		t.Fatal(err)
	}
	if len(stage2.Segments) != len(stage1.Segments) {
		t.Fatalf("stage 2 has %d segments, stage 1 %d", len(stage2.Segments), len(stage1.Segments))
	}
	for n := range stage2.Segments {
		a, b := stage1.Segments[n], stage2.Segments[n]
		if len(b.Vectors[c.spaceID()]) != 8 {
			t.Fatalf("segment %d has no vector", n)
		}
		b.Vectors = a.Vectors
		ja, _ := json.Marshal(a)
		jb, _ := json.Marshal(b)
		if !bytes.Equal(ja, jb) {
			t.Fatalf("segment %d differs between stages:\n%s\n%s", n, ja, jb)
		}
	}
	if len(provider.images) != 2 || len(provider.images[0]) != 8 || len(provider.images[1]) != 2 {
		t.Fatalf("image batches %d, want 8 then 2", len(provider.images))
	}
	var sent [][]byte
	for _, batch := range provider.images {
		for _, item := range batch {
			data, err := base64.StdEncoding.DecodeString(item["data"].(string))
			if err != nil || item["type"] != "image_base64" || item["media_type"] != "image/jpeg" || item["max_edge"] != float64(768) || len(item) != 4 {
				t.Fatalf("image item %v (%v)", item, err)
			}
			sent = append(sent, data)
		}
	}
	for n := range images {
		if !bytes.Equal(sent[n], images[n]) {
			t.Fatalf("image %d sent other bytes", n)
		}
	}
	if storageReads.Load() != 0 {
		t.Fatalf("ineligible Blob Parts were read %d times", storageReads.Load())
	}
}

// An image query is read from its Blob and encoded by the configured
// provider, never by the text-only local query encoder; text queries keep
// using the local encoder.
func TestImageQueryUsesConfiguredProvider(t *testing.T) {
	remote := &imageProvider{}
	server := httptest.NewServer(remote)
	defer server.Close()
	var localCalls atomic.Int32
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		localCalls.Add(1)
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0,0,0,0,0,0,0]}]}`))
	}))
	defer local.Close()
	c := imageConfig(t, server.URL)
	h := imageHandler(t, c, func(i *ingester) {
		q := c
		q.BaseURL, q.Auth = local.URL+"/v1", "none"
		i.queries = &provider{config: q, log: i.provider.log, local: true, gate: newProviderGate(4), client: newProviderHTTPClient(time.Second, 4)}
	})
	photo := fileBlob(t, "query.png", "image/png", []byte("\x89PNG\r\n\x1a\nquery-pixels"))
	req := queryRequest(c, "")
	req.Query.Modality = "image"
	req.Query.Blob = &quivrplugin.QueryBlob{BlobID: photo.BlobID, MediaType: photo.MediaType, SizeBytes: photo.SizeBytes, SHA256: photo.SHA256, Reference: photo.Reference}
	if got := invokeIngestion(t, h, c, "embed_query", req); got.Code != 200 {
		t.Fatalf("image query: %d %s", got.Code, got.Body)
	}
	if localCalls.Load() != 0 || len(remote.images) != 1 || len(remote.images[0]) != 1 || remote.images[0][0]["media_type"] != "image/png" {
		t.Fatalf("image query reached local %d times; provider images %v", localCalls.Load(), remote.images)
	}
	if got := invokeIngestion(t, h, c, "embed_query", queryRequest(c, "harbour at dusk")); got.Code != 200 {
		t.Fatalf("text query: %d %s", got.Code, got.Body)
	}
	if localCalls.Load() != 1 || remote.calls != 1 {
		t.Fatalf("text query: %d local and %d provider calls", localCalls.Load(), remote.calls)
	}
}

// A Version whose text passages and images exceed max_segments is refused
// with segmentation_limit in both stages, before any Blob read or provider
// call, so the engine never stores segments it cannot embed. The SDK admits
// at most 256 Blob Parts, so the ingester is called directly past the limit.
func TestImageSegmentsRespectMaxSegments(t *testing.T) {
	remote := &imageProvider{}
	server := httptest.NewServer(remote)
	defer server.Close()
	c := imageConfig(t, server.URL)
	i := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
	req := ingestRequest(c, "", false)
	req.Parts = []quivrplugin.IngestPart{{Key: "caption", Role: "caption", Text: "Boats at the quay."}}
	for n := range c.maxSegments() {
		req.BlobParts = append(req.BlobParts, quivrplugin.IngestBlobPart{Key: "photo-" + strconv.Itoa(n), Role: "image", BlobID: "blob-" + strconv.Itoa(n), MediaType: "image/jpeg", SizeBytes: 3,
			SHA256: strings.Repeat("0", 64), Reference: quivrplugin.BlobReference{Kind: "file", URL: "file:///nonexistent"}})
	}
	for _, spaces := range [][]string{nil, {c.spaceID()}} {
		req.Spaces = spaces
		_, err := i.SegmentAndEmbed(t.Context(), req)
		var e *quivrplugin.IngestError
		if !errors.As(err, &e) || e.Code != "segmentation_limit" || e.Retryable {
			t.Fatalf("spaces %v: %v", spaces, err)
		}
	}
	if remote.calls != 0 {
		t.Fatalf("%d provider calls", remote.calls)
	}
	// One image fewer fits: one text segment and 511 image segments.
	req.BlobParts = req.BlobParts[:len(req.BlobParts)-1]
	req.Spaces = nil
	if segments, err := i.SegmentAndEmbed(t.Context(), req); err != nil || len(segments) != c.maxSegments() {
		t.Fatalf("at the limit: %d segments, %v", len(segments), err)
	}
}

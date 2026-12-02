package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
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

// Omission enables images for the new owner. A legacy pin with the same
// literal configuration retains its text-only schema and space.
func TestImageConfigurationKeys(t *testing.T) {
	base := `"format":"openai","base_url":"http://127.0.0.1:9","auth":"bearer","model":"test-model","dimensions":8`
	parse := func(t *testing.T, extra string) (configuration, error) {
		t.Helper()
		return parseConfiguration([]byte("{" + base + extra + "}"))
	}
	declared := func(t *testing.T, c configuration) (api string, space map[string]any, props map[string]any) {
		t.Helper()
		raw, err := c.manifest([]string{"multimodal-embed"})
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

	text, err := parse(t, `,"plugin_id":"text.embed"`)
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

	images, err := parse(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if images.ImageMaxEdge != 512 || images.spaceID() != "multimodal.embed.test-model-8-a5f95a6271c1a565" {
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

	cpu, err := parse(t, `,"enable_images":false`)
	if err != nil || cpu.EnableImages {
		t.Fatalf("explicit CPU configuration: images=%v, error=%v", cpu.EnableImages, err)
	}
	if api, space, props := declared(t, cpu); api != ">=0.18.0 <0.19.0" || modalities(space, "indexes") != `["text"]` || fmt.Sprint(props["enable_images"]) != "map[const:false]" {
		t.Fatalf("CPU-only manifest %s %v %v", api, space, props["enable_images"])
	}

	for _, extra := range []string{
		`,"enable_images":false,"image_max_edge":512`,
		`,"enable_images":true,"image_max_edge":63`,
		`,"enable_images":true,"image_max_edge":1025`,
		`,"enable_images":"yes"`,
		`,"enable_images":null`,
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
	paired []int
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
	width := 1
	if strings.HasSuffix(r.URL.Path, "/embeddings-paired") {
		width = 2
		p.paired = append(p.paired, len(body.Input))
	}
	for n, raw := range body.Input {
		var item map[string]any
		if json.Unmarshal(raw, &item) == nil {
			batch = append(batch, item)
		} else {
			p.texts++
		}
		for output := n * width; output < (n+1)*width; output++ {
			vector := make([]float32, 8)
			vector[output%8] = 1
			data = append(data, map[string]any{"index": output, "embedding": vector})
		}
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
	raw, err := c.manifest([]string{"multimodal-embed"})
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
	c, err := parseConfiguration([]byte(`{"format":"openai","base_url":"` + url + `","auth":"bearer","model":"test-model","dimensions":8,"image_max_edge":768}`))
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

type countingImageTokenizer struct {
	byteCounter
	calls int
}

func (c *countingImageTokenizer) Encode(ctx context.Context, input []tokenInput) ([]tokenEncoding, error) {
	c.calls++
	return c.byteCounter.Encode(ctx, input)
}

// Stage 1 plans the mixed Version without reading Blobs or embedding.
// Stage 2 reuses the plan and reads every image through its fresh reference.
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
	tokenizer := &countingImageTokenizer{}
	h := imageHandler(t, c, func(i *ingester) { i.tokenizer = tokenizer })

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
	stage1TokenizerCalls := tokenizer.calls
	for n := range req.BlobParts[:10] {
		req.BlobParts[n] = fileBlob(t, req.BlobParts[n].Key, "image/jpeg", images[n])
	}
	req.Spaces = []string{c.spaceID()}
	got = invokeIngestion(t, h, c, "segment_and_embed", req)
	if got.Code != 200 {
		t.Fatalf("embed: %d %s", got.Code, got.Body)
	}
	if stage1TokenizerCalls == 0 || tokenizer.calls != stage1TokenizerCalls {
		t.Fatalf("tokenizer calls after Stage 1 and Stage 2 = %d and %d, want only Stage 1 to tokenize", stage1TokenizerCalls, tokenizer.calls)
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
	if len(provider.images) != 1 || len(provider.images[0]) != 10 {
		t.Fatalf("image batches %d, want one of 10 (at most %d per request)", len(provider.images), maxImagesPerRequest)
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

	for _, modality := range []string{"text", "image"} {
		t.Run(modality+"-only", func(t *testing.T) {
			single := ingestRequest(c, "A standalone text passage.", true)
			single.InvocationID = modality + "-only"
			single.IdempotencyKey = single.InvocationID
			single.Version.RecordID = single.InvocationID
			single.Version.RecordVersionID = single.InvocationID
			if modality == "image" {
				single.Parts = []quivrplugin.IngestPart{}
				single.BlobParts = []quivrplugin.IngestBlobPart{fileBlob(t, "single", "image/jpeg", []byte{0xff, 0xd8, 0xff})}
			}
			result := invokeIngestion(t, h, c, "segment_and_embed", single)
			var answer ingestAnswer
			if result.Code != 200 || json.Unmarshal(result.Body.Bytes(), &answer) != nil || len(answer.Segments) != 1 {
				t.Fatalf("embedding %s Version: HTTP %d %s", modality, result.Code, result.Body)
			}
			segment := answer.Segments[0]
			if segment.Modality != modality || len(segment.Vectors) != 1 || len(segment.Vectors[c.spaceID()]) != 8 {
				t.Fatalf("%s Version did not embed into paired Version's space %s: %+v", modality, c.spaceID(), segment)
			}
		})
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

func makeSyntheticPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8((x * 255) / max(1, w)), G: uint8((y * 255) / max(1, h)), B: 120, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeSyntheticJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8((x * 255) / max(1, w)), G: 80, B: uint8((y * 255) / max(1, h)), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestJointAndCropConfigurationOptIn(t *testing.T) {
	base := `"format":"openai","base_url":"http://127.0.0.1:9","auth":"bearer","model":"test-model","dimensions":8`
	parse := func(extra string) (configuration, error) {
		return parseConfiguration([]byte("{" + base + extra + "}"))
	}

	defImg, err := parse("")
	if err != nil {
		t.Fatal(err)
	}
	noneCrop, err := parse(`,"enable_images":true,"image_crop_mode":"none"`)
	if err != nil {
		t.Fatal(err)
	}
	if noneCrop.spaceID() != defImg.spaceID() {
		t.Fatalf("image_crop_mode=none changed default image spaceID: %s vs %s", noneCrop.spaceID(), defImg.spaceID())
	}

	jointCfg, err := parse(`,"enable_images":true,"emit_joint_image_vector":true`)
	if err != nil {
		t.Fatal(err)
	}
	cropCfg, err := parse(`,"enable_images":true,"image_crop_mode":"quads_70"`)
	if err != nil {
		t.Fatal(err)
	}
	bothCfg, err := parse(`,"enable_images":true,"emit_joint_image_vector":true,"image_crop_mode":"quads_70"`)
	if err != nil {
		t.Fatal(err)
	}
	if jointCfg.spaceID() == defImg.spaceID() || cropCfg.spaceID() == defImg.spaceID() || bothCfg.spaceID() == jointCfg.spaceID() || bothCfg.spaceID() == cropCfg.spaceID() {
		t.Fatalf("opt-in multimodal modes should produce distinct spaceIDs: def=%s joint=%s crop=%s both=%s", defImg.spaceID(), jointCfg.spaceID(), cropCfg.spaceID(), bothCfg.spaceID())
	}

	// Generated manifest exposes opt-in properties and passes SDK admission.
	rawManifest, err := bothCfg.manifest([]string{"multimodal-embed"})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "quivr-plugin.yaml")
	if err := os.WriteFile(path, rawManifest, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := quivrplugin.New(path); err != nil {
		t.Fatalf("manifest admission failed for opt-in joint+crop config: %v", err)
	}
	if !strings.Contains(string(rawManifest), `"emit_joint_image_vector"`) || !strings.Contains(string(rawManifest), `"image_crop_mode"`) {
		t.Fatalf("expected opt-in fields in generated manifest: %s", rawManifest)
	}

	// Validation rejects invalid values or image options when enable_images is false.
	for _, bad := range []string{
		`,"enable_images":true,"paired_image_vision_reuse":true`,
		`,"enable_images":false,"emit_joint_image_vector":true,"paired_image_vision_reuse":true`,
		`,"enable_images":false,"emit_joint_image_vector":true`,
		`,"enable_images":false,"image_crop_mode":"quads_70"`,
		`,"enable_images":false,"image_crop_mode":"none"`,
		`,"enable_images":true,"image_crop_mode":"grid_3x3"`,
	} {
		if _, err := parse(bad); err == nil {
			t.Errorf("expected configuration error for %s", bad)
		}
	}
}

func TestEmitJointImageVectorPayloadWireTagStripAndDistinctCacheKey(t *testing.T) {
	provider := &imageProvider{}
	server := httptest.NewServer(provider)
	defer server.Close()

	c, err := parseConfiguration([]byte(`{"format":"openai","base_url":"` + server.URL + `","auth":"bearer","model":"test-model","dimensions":8,"enable_images":true,"emit_joint_image_vector":true}`))
	if err != nil {
		t.Fatal(err)
	}
	h := imageHandler(t, c, nil)
	imgBytes := makeSyntheticJPEG(t, 100, 80)

	// Build a caption with >120 words and leading uppercase wire tags.
	longWords := make([]string, 140)
	for idx := range longWords {
		longWords[idx] = "word" + strconv.Itoa(idx+1)
	}
	req := ingestRequest(c, "", false)
	req.Parts = []quivrplugin.IngestPart{
		{Key: "title", Role: "title", Text: "FILES - ARCHIVE - Harbour cranes at sunset"},
		{Key: "caption", Role: "caption", Text: "HANDOUT - " + strings.Join(longWords, " ")},
		{Key: "metadata", Role: "metadata", Text: "Location: Marseille"},
	}
	req.BlobParts = []quivrplugin.IngestBlobPart{fileBlob(t, "photo-1", "image/jpeg", imgBytes)}

	// Stage 1: segments only (no provider calls).
	got1 := invokeIngestion(t, h, c, "segment_and_embed", req)
	if got1.Code != 200 {
		t.Fatalf("stage 1: %d %s", got1.Code, got1.Body)
	}
	if provider.calls != 0 {
		t.Fatalf("stage 1 made %d provider calls", provider.calls)
	}
	var stage1 ingestAnswer
	if err := json.Unmarshal(got1.Body.Bytes(), &stage1); err != nil {
		t.Fatal(err)
	}

	// Stage 2: embeddings.
	req.Spaces = []string{c.spaceID()}
	got2 := invokeIngestion(t, h, c, "segment_and_embed", req)
	if got2.Code != 200 {
		t.Fatalf("stage 2: %d %s", got2.Code, got2.Body)
	}
	var stage2 ingestAnswer
	if err := json.Unmarshal(got2.Body.Bytes(), &stage2); err != nil {
		t.Fatal(err)
	}
	if len(stage1.Segments) != len(stage2.Segments) {
		t.Fatalf("stage parity mismatch: %d vs %d", len(stage1.Segments), len(stage2.Segments))
	}

	var imageSegs []quivrplugin.Segment
	for _, s := range stage2.Segments {
		if s.Modality == "image" {
			imageSegs = append(imageSegs, s)
		}
	}
	if len(imageSegs) != 2 {
		t.Fatalf("expected 2 image segments (pure + joint), got %d: %+v", len(imageSegs), imageSegs)
	}
	if imageSegs[0].Region.Label != "" || imageSegs[1].Region.Label != "joint" {
		t.Fatalf("unexpected image labels: %q, %q", imageSegs[0].Region.Label, imageSegs[1].Region.Label)
	}
	if imageSegs[1].Region.X != 0 || imageSegs[1].Region.Y != 0 || imageSegs[1].Region.Width != 1 || imageSegs[1].Region.Height != 1 {
		t.Fatalf("joint segment must be full-frame [0,0,1,1], got %+v", imageSegs[1].Region)
	}

	// Verify provider received 2 image items, each in a request of its own
	// kind: pure (no text field) and joint (with cleaned text + <|image|>).
	pure, joint := imageItemsByKind(t, provider)
	if len(provider.images) != 2 || len(pure) != 1 || len(joint) != 1 {
		t.Fatalf("expected one pure and one joint request of one item each, got %v", provider.images)
	}
	jointItem := joint[0]
	jointText, ok := jointItem["text"].(string)
	if !ok || jointText == "" {
		t.Fatalf("joint item missing text field: %v", jointItem)
	}
	if !strings.HasPrefix(jointText, "title: Harbour cranes at sunset | text: word1 ") {
		t.Fatalf("wire tags were not cleanly stripped from joint text: %q", jointText)
	}
	if !strings.HasSuffix(jointText, " <|image|>") {
		t.Fatalf("joint text missing <|image|> suffix: %q", jointText)
	}
	if strings.Contains(jointText, "FILES") || strings.Contains(jointText, "ARCHIVE") || strings.Contains(jointText, "HANDOUT") {
		t.Fatalf("leading uppercase wire tags leaked into joint text: %q", jointText)
	}
	if strings.Contains(jointText, "word121") {
		t.Fatalf("joint editorial text exceeded 120-word cap: %q", jointText)
	}

	// Verify distinct imageKey between pure visual, joint text A, and joint text B.
	ing := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
	specsA := c.imageSegmentSpecs(req.Parts, req.BlobParts)
	reqOtherText := ingestRequest(c, "", false)
	reqOtherText.Parts = []quivrplugin.IngestPart{{Key: "caption", Role: "caption", Text: "Different caption"}}
	specsB := c.imageSegmentSpecs(reqOtherText.Parts, req.BlobParts)
	keyPure := ing.imageKey("org-1", specsA[0])
	keyJointA := ing.imageKey("org-1", specsA[1])
	keyJointB := ing.imageKey("org-1", specsB[1])
	if keyPure == keyJointA || keyPure == keyJointB || keyJointA == keyJointB {
		t.Fatalf("imageKey collision detected between pure and joint specs")
	}

	// Image-only Record without editorial text emits only the pure-visual segment (no joint).
	specsNoText := c.imageSegmentSpecs(nil, req.BlobParts)
	if len(specsNoText) != 1 || specsNoText[0].segment.Region.Label != "" {
		t.Fatalf("image without editorial text should not emit joint segment: %+v", specsNoText)
	}
}

func TestPairedVisionIngestionKeepsSingleSidedMissesAndCropSegments(t *testing.T) {
	provider := &imageProvider{}
	server := httptest.NewServer(provider)
	defer server.Close()

	c, err := parseConfiguration([]byte(`{"format":"openai","base_url":"` + server.URL + `","auth":"bearer","model":"test-model","dimensions":8,"emit_joint_image_vector":true,"paired_image_vision_reuse":true,"image_crop_mode":"quads_70","batch_wait_ms":5}`))
	if err != nil {
		t.Fatal(err)
	}

	req := ingestRequest(c, "", false)
	req.Parts = []quivrplugin.IngestPart{{Key: "caption", Role: "caption", Text: "A garden gate"}}
	req.BlobParts = []quivrplugin.IngestBlobPart{
		fileBlob(t, "cached", "image/jpeg", makeSyntheticJPEG(t, 100, 80)),
		fileBlob(t, "fresh", "image/jpeg", makeSyntheticJPEG(t, 103, 79)),
	}
	req.Spaces = []string{c.spaceID()}
	cached := []float32{0, 0, 0, 0, 0, 0, 0, 1}
	h := imageHandler(t, c, func(i *ingester) {
		specs := c.imageSegmentSpecs(req.Parts, req.BlobParts)
		i.put(i.imageKey(req.OrganizationID, specs[0]), cached)
	})
	response := invokeIngestion(t, h, c, "segment_and_embed", req)
	if response.Code != 200 {
		t.Fatalf("ingest: %d %s", response.Code, response.Body)
	}
	var result ingestAnswer
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	var visuals []quivrplugin.Segment
	for _, segment := range result.Segments {
		if segment.Modality == "image" {
			visuals = append(visuals, segment)
		}
	}
	if len(visuals) != 12 {
		t.Fatalf("expected two groups of full, four crops, and joint; got %d", len(visuals))
	}
	for _, check := range []struct{ row, component int }{{0, 7}, {5, 0}, {6, 0}, {11, 1}} {
		vector := visuals[check.row].Vectors[c.spaceID()]
		if len(vector) != 8 || vector[check.component] != 1 {
			t.Fatalf("segment %d got the wrong embedding vector: %v", check.row, vector)
		}
	}
	pure, joint := imageItemsByKind(t, provider)
	if len(provider.paired) != 1 || provider.paired[0] != 1 || len(pure) != 8 || len(joint) != 2 {
		t.Fatalf("expected eight crops, one joint miss, and one pair: paired=%v pure=%d joint=%d",
			provider.paired, len(pure), len(joint))
	}
}

func TestImageCropModeQuads70EmitsCornerCropsWithDistinctKeysAndWebPFallback(t *testing.T) {
	provider := &imageProvider{}
	server := httptest.NewServer(provider)
	defer server.Close()

	c, err := parseConfiguration([]byte(`{"format":"openai","base_url":"` + server.URL + `","auth":"bearer","model":"test-model","dimensions":8,"enable_images":true,"image_crop_mode":"quads_70","emit_joint_image_vector":true}`))
	if err != nil {
		t.Fatal(err)
	}
	h := imageHandler(t, c, nil)
	pngBytes := makeSyntheticPNG(t, 200, 100)
	// A truncated WebP the decoder refuses exercises the graceful fallback;
	// decodable WebP crops are covered by TestImageCropsDecodeWebPAndHonourExifOrientation.
	webpBytes := []byte("RIFF\x18\x00\x00\x00WEBPVP8L\x0c\x00\x00\x00\x2f\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00")

	req := ingestRequest(c, "", false)
	req.Parts = []quivrplugin.IngestPart{
		{Key: "title", Role: "title", Text: "Lighthouse pier"},
		{Key: "caption", Role: "caption", Text: "Waves breaking against the seawall."},
	}
	req.BlobParts = []quivrplugin.IngestBlobPart{
		fileBlob(t, "photo-png", "image/png", pngBytes),
		fileBlob(t, "photo-webp", "image/webp", webpBytes),
	}

	// Stage 1: segments only.
	got1 := invokeIngestion(t, h, c, "segment_and_embed", req)
	if got1.Code != 200 {
		t.Fatalf("stage 1: %d %s", got1.Code, got1.Body)
	}
	var stage1 ingestAnswer
	if err := json.Unmarshal(got1.Body.Bytes(), &stage1); err != nil {
		t.Fatal(err)
	}

	// Stage 2: embeddings.
	req.Spaces = []string{c.spaceID()}
	got2 := invokeIngestion(t, h, c, "segment_and_embed", req)
	if got2.Code != 200 {
		t.Fatalf("stage 2: %d %s", got2.Code, got2.Body)
	}
	var stage2 ingestAnswer
	if err := json.Unmarshal(got2.Body.Bytes(), &stage2); err != nil {
		t.Fatal(err)
	}

	// Stage 1 and Stage 2 must match segment-for-segment (excluding vectors).
	if len(stage1.Segments) != len(stage2.Segments) {
		t.Fatalf("stage parity mismatch: %d vs %d", len(stage1.Segments), len(stage2.Segments))
	}
	for n := range stage1.Segments {
		a, b := stage1.Segments[n], stage2.Segments[n]
		b.Vectors = a.Vectors
		ja, _ := json.Marshal(a)
		jb, _ := json.Marshal(b)
		if !bytes.Equal(ja, jb) {
			t.Fatalf("segment %d differs between Stage 1 and Stage 2:\n%s\n%s", n, ja, jb)
		}
	}

	// Check 6 image segments for photo-png: full + 4 crops + joint.
	var pngSegs []quivrplugin.Segment
	for _, s := range stage2.Segments {
		if s.Modality == "image" && s.PartKey == "photo-png" {
			pngSegs = append(pngSegs, s)
		}
	}
	if len(pngSegs) != 6 {
		t.Fatalf("expected 6 image segments for photo-png, got %d", len(pngSegs))
	}
	type wantRegion struct {
		label      string
		x, y, w, h float64
	}
	wantRegions := []wantRegion{
		{"", 0.0, 0.0, 1.0, 1.0},
		{"visual_crop_tl", 0.0, 0.0, 0.70, 0.70},
		{"visual_crop_tr", 0.30, 0.0, 0.70, 0.70},
		{"visual_crop_bl", 0.0, 0.30, 0.70, 0.70},
		{"visual_crop_br", 0.30, 0.30, 0.70, 0.70},
		{"joint", 0.0, 0.0, 1.0, 1.0},
	}
	for idx, wr := range wantRegions {
		r := pngSegs[idx].Region
		if r == nil || r.Label != wr.label || r.X != wr.x || r.Y != wr.y || r.Width != wr.w || r.Height != wr.h {
			t.Fatalf("png segment %d region = %+v, want %+v", idx, r, wr)
		}
	}

	// Verify all 6 specs for photo-png have strictly distinct imageKey cache entries.
	ing := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
	specs := c.imageSegmentSpecs(req.Parts, req.BlobParts[:1])
	seenKeys := map[[32]byte]string{}
	for _, sp := range specs {
		k := ing.imageKey("org-1", sp)
		if prev, dup := seenKeys[k]; dup {
			t.Fatalf("imageKey collision between %q and %q", prev, sp.segment.Region.Label)
		}
		seenKeys[k] = sp.segment.Region.Label
	}

	// Verify PNG crops were actually cropped to 140x70 while WebP fell back
	// gracefully. Requests of different kinds may arrive in either order, so
	// items are recognized by their bytes.
	pure, joint := imageItemsByKind(t, provider)
	if len(pure) != 10 || len(joint) != 2 {
		t.Fatalf("expected 10 pure and 2 joint image items (6 per blob), got %d and %d", len(pure), len(joint))
	}
	var pngFull, pngCrops, webp int
	for n, item := range pure {
		raw, err := base64.StdEncoding.DecodeString(item["data"].(string))
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case bytes.Equal(raw, pngBytes):
			pngFull++
		case bytes.Equal(raw, webpBytes):
			webp++ // the full frame, and every crop's fallback to the raw bytes
		default:
			cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
			if err != nil || cfg.Width != 140 || cfg.Height != 70 {
				t.Fatalf("pure item %d is neither a source image nor a 140x70 PNG crop (%v, %dx%d)", n, err, cfg.Width, cfg.Height)
			}
			pngCrops++
		}
	}
	if pngFull != 1 || pngCrops != 4 || webp != 5 {
		t.Fatalf("png full=%d crops=%d, webp=%d; want 1, 4 and 5", pngFull, pngCrops, webp)
	}
}

// imageItemsByKind splits the image items a provider received into pure and
// joint ones, failing when one request mixes the two kinds.
func imageItemsByKind(t *testing.T, p *imageProvider) (pure, joint []map[string]any) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	for n, batch := range p.images {
		_, first := batch[0]["text"]
		for _, item := range batch {
			if _, hasText := item["text"]; hasText != first {
				t.Fatalf("request %d mixes pure and joint image items", n)
			}
			if first {
				joint = append(joint, item)
			} else {
				pure = append(pure, item)
			}
		}
	}
	return pure, joint
}

// query_template_visual as operators write it: omitted, the image space and
// its Plugin API 0.23 manifest are the released ones; set, a text query whose
// embed_query target_modalities are only image renders with it, every other
// text query with query_template, and the manifest admits only Plugin API
// 0.24, the first range the engine sends target modalities to.
func TestQueryTemplateVisualKeys(t *testing.T) {
	var mu sync.Mutex
	var inputs []string
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Input) != 1 {
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		inputs = append(inputs, body.Input[0])
		mu.Unlock()
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0,0,0,0,0,0,0]}]}`))
	}))
	defer provider.Close()
	base := `{"format":"openai","base_url":"` + provider.URL + `","auth":"bearer","model":"test-model","dimensions":8,"enable_images":true,"query_prefix":"query: "`
	parse := func(extra string) (configuration, error) { return parseConfiguration([]byte(base + extra + "}")) }
	pluginAPI := func(t *testing.T, c configuration) (string, map[string]any) {
		t.Helper()
		raw, err := c.manifest([]string{"multimodal-embed"})
		if err != nil {
			t.Fatal(err)
		}
		var m struct {
			Compatibility struct {
				PluginAPI string `json:"plugin_api"`
			} `json:"compatibility"`
			Configuration struct {
				Schema struct {
					Properties map[string]any `json:"properties"`
				} `json:"schema"`
			} `json:"configuration"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		return m.Compatibility.PluginAPI, m.Configuration.Schema.Properties
	}

	omitted, err := parse("")
	if err != nil {
		t.Fatal(err)
	}
	// The released identity of this image configuration; it must never move.
	if got := omitted.spaceID(); got != "multimodal.embed.test-model-8-c5491520ea9d266f" {
		t.Fatalf("omitted query_template_visual moved the image space to %s", got)
	}
	if api, props := pluginAPI(t, omitted); api != ">=0.23.0 <0.24.0" || props["query_template_visual"] != nil {
		t.Fatalf("omitted query_template_visual manifest %s declares %v", api, props["query_template_visual"])
	}

	visual, err := parse(`,"query_template_visual":"{query}"`)
	if err != nil {
		t.Fatal(err)
	}
	if visual.spaceID() == omitted.spaceID() {
		t.Fatal("query_template_visual kept the space of the default query rendering")
	}
	if api, props := pluginAPI(t, visual); api != ">=0.24.0 <0.25.0" || fmt.Sprint(props["query_template_visual"]) != "map[const:{query}]" {
		t.Fatalf("query_template_visual manifest %s declares %v", api, props["query_template_visual"])
	}
	h := imageHandler(t, visual, nil)
	for _, tc := range []struct {
		targets []string
		want    string
	}{
		{nil, "query: red boat"},
		{[]string{"text"}, "query: red boat"},
		{[]string{"image", "text"}, "query: red boat"},
		{[]string{"image"}, "red boat"},
	} {
		query := map[string]any{"modality": "text", "text": "red boat"}
		if tc.targets != nil {
			query["target_modalities"] = tc.targets
		}
		raw, _ := json.Marshal(visual)
		request := map[string]any{"invocation_id": "query", "contribution": "ingestion", "organization_id": "org", "configuration": json.RawMessage(raw), "space": visual.spaceID(), "query": query}
		mu.Lock()
		inputs = nil
		mu.Unlock()
		if got := invokeIngestion(t, h, visual, "embed_query", request); got.Code != 200 {
			t.Fatalf("targets %v: %d %s", tc.targets, got.Code, got.Body)
		}
		mu.Lock()
		got := slices.Clone(inputs)
		mu.Unlock()
		if !slices.Equal(got, []string{tc.want}) {
			t.Fatalf("targets %v sent %q, want %q", tc.targets, got, tc.want)
		}
	}

	for _, bad := range []string{
		`,"query_template_visual":"{prefix}"`,
		`,"query_template_visual":"{query} {title}"`,
		`,"query_template_visual":"{query}\u0000"`,
		`,"enable_images":false,"query_template_visual":"{query}"`,
	} {
		if _, err := parse(bad); err == nil || !strings.Contains(err.Error(), "query_template_visual") {
			t.Errorf("%s: error %v, want a query_template_visual refusal", bad, err)
		}
	}
}

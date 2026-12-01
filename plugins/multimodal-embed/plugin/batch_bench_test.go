package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

type countingWordCounter struct {
	inner wordCounter
	calls atomic.Int64
	rows  atomic.Int64
}

func (c *countingWordCounter) Encode(ctx context.Context, inputs []tokenInput) ([]tokenEncoding, error) {
	c.calls.Add(1)
	c.rows.Add(int64(len(inputs)))
	return c.inner.Encode(ctx, inputs)
}

func makeTwelveSegmentText() string {
	paras := make([]string, 12)
	for i := range paras {
		// 36 distinct words per paragraph: fits BodyTokens=50 individually,
		// while any two adjacent paragraphs (72 words) exceed BodyTokens=50.
		paras[i] = fmt.Sprintf("para%02d %s", i, strings.TrimSpace(strings.Repeat("token ", 35)))
	}
	return strings.Join(paras, "\n\n")
}

func newFastEmbeddingServer(calls *atomic.Int64) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		data := make([]map[string]any, len(req.Input))
		for n := range req.Input {
			data[n] = map[string]any{"index": n, "embedding": []float32{1, 0, 0, 0, 0, 0, 0, 0}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
}

func BenchmarkSegmentAndEmbedPageBatch(b *testing.B) {
	var providerCalls atomic.Int64
	server := newFastEmbeddingServer(&providerCalls)
	defer server.Close()

	c := testConfig("openai", server.URL)
	c.Model = "google/embeddinggemma-2"
	c.DocumentTemplate = "title: {title} | text: {text}"
	c.BodyTokens = 50
	c.MaxTokens = 256
	c.MaxChunks = 16
	c.BatchSize = 12
	c.BatchTokens = 8192
	c.BatchWaitMS = 10
	c.RebalanceTail = false

	counter := &countingWordCounter{}
	ing := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
	ing.tokenizer = counter
	ing.provider.counter = counter
	ing.documents.provider.counter = counter

	text := makeTwelveSegmentText()
	ctx := context.Background()

	// Warm up once to verify segment count and batching invariants before timing.
	warmReq := ingestRequest(c, text, true)
	warmReq.OrganizationID = "warm"
	warmReq.Page = &quivrplugin.IngestPageRequest{Start: 0, MaxSegments: 16}
	page, err := ing.SegmentAndEmbedPage(ctx, warmReq)
	if err != nil {
		b.Fatal(err)
	}
	if len(page.Segments) != 12 {
		b.Fatalf("expected 12 segments, got %d", len(page.Segments))
	}
	if got := providerCalls.Load(); got != 1 {
		b.Fatalf("expected 1 provider call for 12-segment page, got %d", got)
	}
	if got := counter.calls.Load(); got > 2 {
		b.Fatalf("expected <= 2 tokenizer calls for 12-segment page, got %d", got)
	}

	providerCalls.Store(0)
	counter.calls.Store(0)
	counter.rows.Store(0)
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		req := ingestRequest(c, text, true)
		req.OrganizationID = fmt.Sprintf("org-%d", n)
		req.Page = &quivrplugin.IngestPageRequest{Start: 0, MaxSegments: 16}
		got, err := ing.SegmentAndEmbedPage(ctx, req)
		if err != nil {
			b.Fatal(err)
		}
		if len(got.Segments) != 12 {
			b.Fatalf("expected 12 segments, got %d", len(got.Segments))
		}
	}
	b.StopTimer()
	gotProvider := providerCalls.Load()
	gotTok := counter.calls.Load()
	if gotProvider != int64(b.N) {
		b.Fatalf("expected 1 provider call/op (%d total), got %d", b.N, gotProvider)
	}
	if gotTok > int64(2*b.N) {
		b.Fatalf("expected <= 2 tokenizer calls/op (<= %d total), got %d", 2*b.N, gotTok)
	}
	b.ReportMetric(float64(gotProvider)/float64(b.N), "provider_calls/op")
	b.ReportMetric(float64(gotTok)/float64(b.N), "tok_calls/op")
	b.ReportMetric(float64(counter.rows.Load())/float64(b.N), "tok_rows/op")
}

func BenchmarkDocumentBatcherFill(b *testing.B) {
	var providerCalls atomic.Int64
	server := newFastEmbeddingServer(&providerCalls)
	defer server.Close()

	c := testConfig("openai", server.URL)
	c.Model = "google/embeddinggemma-2"
	c.DocumentTemplate = "title: {title} | text: {text}"
	c.BatchSize = 16
	c.BatchTokens = 8192
	c.BatchWaitMS = 50
	c.MaxConcurrentRequests = 4

	counter := &countingWordCounter{}
	ing := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
	ing.tokenizer = counter
	ing.provider.counter = counter
	ing.documents.provider.counter = counter

	ctx := context.Background()
	texts := make([]string, 16)
	for i := range texts {
		texts[i] = fmt.Sprintf("passage %02d about distributed vector indexing", i)
	}

	providerCalls.Store(0)
	counter.calls.Store(0)
	counter.rows.Store(0)
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		org := fmt.Sprintf("org-%d", n)
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make(chan error, 16)
		for k := range 16 {
			wg.Add(1)
			go func(k int) {
				defer wg.Done()
				<-start
				req := ingestRequest(c, texts[k], true)
				req.OrganizationID = org
				req.InvocationID = fmt.Sprintf("inv-%d-%d", n, k)
				_, err := ing.SegmentAndEmbed(ctx, req)
				if err != nil {
					errs <- err
				}
			}(k)
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(providerCalls.Load())/float64(b.N), "provider_calls/op")
	b.ReportMetric(float64(counter.calls.Load())/float64(b.N), "tok_calls/op")
	b.ReportMetric(float64(counter.rows.Load())/float64(b.N), "tok_rows/op")
}

// BenchmarkImageVersionsFill embeds 32 concurrent single-photo Versions of one
// Organization and reports image provider calls per round: one request of 32
// images, where the former 8-image cap needed four.
func BenchmarkImageVersionsFill(b *testing.B) {
	var calls, images atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []json.RawMessage `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		calls.Add(1)
		images.Add(int64(len(body.Input)))
		data := make([]map[string]any, len(body.Input))
		for n := range data {
			vector := make([]float32, 8)
			vector[n%8] = 1
			data[n] = map[string]any{"index": n, "embedding": vector}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer server.Close()
	c, err := parseConfiguration([]byte(`{"format":"openai","base_url":"` + server.URL + `","auth":"bearer","model":"m","dimensions":8,"enable_images":true}`))
	if err != nil {
		b.Fatal(err)
	}
	ing := newIngester(c, "key", slog.New(slog.DiscardHandler))
	dir := b.TempDir()
	reqs := make([]*quivrplugin.IngestRequest, 32)
	for k := range reqs {
		data := []byte(fmt.Sprintf("jpeg photo %02d", k))
		path := filepath.Join(dir, fmt.Sprint(k))
		if err := os.WriteFile(path, data, 0600); err != nil {
			b.Fatal(err)
		}
		sum := sha256.Sum256(data)
		req := ingestRequest(c, "", true)
		req.Parts, req.InvocationID = nil, fmt.Sprint(k)
		req.BlobParts = []quivrplugin.IngestBlobPart{{Key: "photo", Role: "image", BlobID: "blob", MediaType: "image/jpeg", SizeBytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), Reference: quivrplugin.BlobReference{Kind: "file", URL: "file://" + path}}}
		reqs[k] = req
	}
	calls.Store(0)
	images.Store(0)
	rounds := 0
	for b.Loop() {
		// A new Organization each round keeps the vector cache cold.
		org := fmt.Sprint("org-", rounds)
		rounds++
		var wg sync.WaitGroup
		for _, req := range reqs {
			req.OrganizationID = org
			r := *req
			wg.Go(func() {
				if _, err := ing.SegmentAndEmbed(context.Background(), &r); err != nil {
					b.Error(err)
				}
			})
		}
		wg.Wait()
	}
	b.ReportMetric(float64(calls.Load())/float64(rounds), "provider_calls/op")
	b.ReportMetric(float64(images.Load())/float64(max(1, calls.Load())), "images/call")
}

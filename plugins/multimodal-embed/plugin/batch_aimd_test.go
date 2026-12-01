package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// Protects batched SegmentAndEmbedPage provider call reduction, tokenizer
// deduplication, partial cache handling, and BatchSize/BatchTokens capping.
func TestSegmentAndEmbedPageBatchesAndDeduplicatesTokenization(t *testing.T) {
	for _, tc := range []struct {
		name        string
		batchSize   int
		batchWaitMS int
		wantCalls   int64
	}{
		{"direct provider path", 16, 0, 1},
		{"documentBatcher path", 12, 10, 1},
		{"bounded by BatchSize", 5, 0, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var batchLens []int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Input []string `json:"input"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				batchLens = append(batchLens, len(req.Input))
				mu.Unlock()
				data := make([]map[string]any, len(req.Input))
				for n, text := range req.Input {
					data[n] = map[string]any{"index": n, "embedding": []float32{float32(len(text)), float32(n + 1), 0, 0, 0, 0, 0, 0}}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			}))
			defer server.Close()

			c := testConfig("openai", server.URL)
			c.Model = "google/embeddinggemma-2"
			c.DocumentTemplate = "title: {title} | text: {text}"
			c.BodyTokens = 50
			c.MaxTokens = 256
			c.MaxChunks = 16
			c.BatchSize = tc.batchSize
			c.BatchTokens = 8192
			c.BatchWaitMS = tc.batchWaitMS
			c.RebalanceTail = false

			counter := &countingWordCounter{}
			ing := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
			ing.tokenizer = counter
			ing.provider.counter = counter
			ing.documents.provider.counter = counter

			text := makeTwelveSegmentText()
			req := ingestRequest(c, text, true)
			req.Page = &quivrplugin.IngestPageRequest{Start: 0, MaxSegments: 16}

			page, err := ing.SegmentAndEmbedPage(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			if len(page.Segments) != 12 || page.NextStart != nil {
				t.Fatalf("got %d segments (next=%v), want 12 with nil NextStart", len(page.Segments), page.NextStart)
			}
			prev := 0
			for idx, seg := range page.Segments {
				if seg.Start != prev {
					t.Fatalf("segment %d start=%d want %d", idx, seg.Start, prev)
				}
				if len(seg.Vectors[c.spaceID()]) != 8 {
					t.Fatalf("segment %d missing vector", idx)
				}
				prev = seg.End
			}
			if prev != utf8.RuneCountInString(text) {
				t.Fatalf("covered %d runes, want %d", prev, utf8.RuneCountInString(text))
			}

			mu.Lock()
			gotCalls := int64(len(batchLens))
			gotLens := slices.Clone(batchLens)
			mu.Unlock()
			if gotCalls != tc.wantCalls {
				t.Fatalf("provider calls = %d (batches=%v), want %d", gotCalls, gotLens, tc.wantCalls)
			}
			for _, l := range gotLens {
				if l > tc.batchSize {
					t.Fatalf("batch len %d exceeded BatchSize %d", l, tc.batchSize)
				}
			}
			if gotTok := counter.calls.Load(); gotTok > 2 {
				t.Fatalf("tokenizer calls = %d, want <= 2", gotTok)
			}
		})
	}
}

// Protects 100% deterministic parity between batched SegmentAndEmbedPage and
// sequential single-passage processing across *inputRefusal isolation and
// Unicode bisection, including page boundaries inside bisected segments.
func TestSegmentAndEmbedPageInputRefusalBisectionParity(t *testing.T) {
	runPagedAll := func(t *testing.T, batchSize, maxSegments int, text string, handler http.HandlerFunc) ([]quivrplugin.IngestPage, int64) {
		t.Helper()
		var calls atomic.Int64
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			handler(w, r)
		}))
		defer server.Close()

		c := testConfig("openai", server.URL)
		c.Model = "google/embeddinggemma-2"
		c.DocumentTemplate = "title: {title} | text: {text}"
		c.Auth = "none"
		c.Dimensions = 2
		c.BodyTokens = 5
		c.MaxTokens = 64
		c.MaxChunks = maxSegments
		c.BatchSize = batchSize
		c.BatchTokens = 8192
		c.BatchWaitMS = 0
		c.RebalanceTail = false

		ing := newIngester(c, "", slog.New(slog.DiscardHandler))
		ing.tokenizer = wordCounter{}
		ing.provider.counter = wordCounter{}

		var pages []quivrplugin.IngestPage
		start := 0
		for {
			req := ingestRequest(c, text, true)
			req.Page = &quivrplugin.IngestPageRequest{Start: start, MaxSegments: maxSegments}
			page, err := ing.SegmentAndEmbedPage(t.Context(), req)
			if err != nil {
				t.Fatalf("batchSize=%d start=%d: %v", batchSize, start, err)
			}
			pages = append(pages, page)
			if page.NextStart == nil {
				break
			}
			start = *page.NextStart
		}
		return pages, calls.Load()
	}

	assertPagesEqual := func(t *testing.T, spaceID string, want, got []quivrplugin.IngestPage) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("page count=%d, want %d", len(got), len(want))
		}
		for p := range want {
			if (want[p].NextStart == nil) != (got[p].NextStart == nil) {
				t.Fatalf("page %d NextStart mismatch: got=%v want=%v", p, got[p].NextStart, want[p].NextStart)
			}
			if want[p].NextStart != nil && *want[p].NextStart != *got[p].NextStart {
				t.Fatalf("page %d NextStart=%d, want %d", p, *got[p].NextStart, *want[p].NextStart)
			}
			if len(got[p].Segments) != len(want[p].Segments) {
				t.Fatalf("page %d segment count=%d, want %d", p, len(got[p].Segments), len(want[p].Segments))
			}
			for s := range want[p].Segments {
				ws, gs := want[p].Segments[s], got[p].Segments[s]
				if ws.PartKey != gs.PartKey || ws.Start != gs.Start || ws.End != gs.End ||
					ws.SourceSeparator != gs.SourceSeparator || !slices.Equal(ws.SourceRanges, gs.SourceRanges) ||
					!slices.Equal(ws.Vectors[spaceID], gs.Vectors[spaceID]) ||
					ws.Provenance["provider_split"] != gs.Provenance["provider_split"] ||
					ws.Provenance["input_tokens"] != gs.Provenance["input_tokens"] ||
					ws.Provenance["context_mode"] != gs.Provenance["context_mode"] {
					t.Fatalf("page %d seg %d mismatch:\n got=%+v\nwant=%+v", p, s, gs, ws)
				}
			}
		}
	}

	const prefix = "title: none | text: "
	refuseLongUnicode := func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, in := range req.Input {
			body := strings.TrimPrefix(in, prefix)
			if strings.ContainsRune(body, 'α') && utf8.RuneCountInString(body) > 4 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":"context_length_exceeded"}}`))
				return
			}
		}
		data := make([]map[string]any, len(req.Input))
		for n, in := range req.Input {
			body := strings.TrimPrefix(in, prefix)
			r0, _ := utf8.DecodeRuneInString(body)
			data[n] = map[string]any{"index": n, "embedding": []float32{float32(r0), float32(utf8.RuneCountInString(body))}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}

	// Build 8 paragraphs (each 4 words so BodyTokens=5 keeps each its own segment);
	// offending Unicode tokens trigger provider refusal and monotone bisection.
	p := func(tag string) string { return tag + " one two three" }
	singleOffender := strings.Join([]string{p("p0"), p("p1"), p("p2"), p("p3"), p("p4"), "αβγδεζηθ", p("p6"), p("p7")}, "\n\n")
	multiOffender := strings.Join([]string{p("p0"), p("p1"), "αβγδεζηθ", p("p3"), p("p4"), p("p5"), "αβγδεζηθ", p("p7")}, "\n\n")

	cRef := testConfig("openai", "http://127.0.0.1:9")
	cRef.Model = "google/embeddinggemma-2"
	cRef.DocumentTemplate = "title: {title} | text: {text}"
	cRef.Auth = "none"
	cRef.Dimensions = 2
	spaceID := cRef.spaceID()

	for _, tc := range []struct {
		name        string
		text        string
		maxSegments int
	}{
		{"single offender full page", singleOffender, 16},
		{"single offender split across page boundary", singleOffender, 6},
		{"multiple offenders in one batch", multiOffender, 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantPages, _ := runPagedAll(t, 1, tc.maxSegments, tc.text, refuseLongUnicode)
			gotPages, _ := runPagedAll(t, 16, tc.maxSegments, tc.text, refuseLongUnicode)
			assertPagesEqual(t, spaceID, wantPages, gotPages)
		})
	}

	t.Run("batch-level size refusal does not bisect healthy segments", func(t *testing.T) {
		text := strings.Join([]string{p("p0"), p("p1"), p("p2"), p("p3"), p("p4"), p("p5")}, "\n\n")
		refuseBigBatch := func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if len(req.Input) > 2 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":"input_too_long"}}`))
				return
			}
			data := make([]map[string]any, len(req.Input))
			for n, in := range req.Input {
				data[n] = map[string]any{"index": n, "embedding": []float32{float32(len(in)), 1}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		}
		pages, _ := runPagedAll(t, 16, 16, text, refuseBigBatch)
		if len(pages) != 1 || len(pages[0].Segments) != 6 {
			t.Fatalf("got pages=%+v, want 1 page of 6 unsplit segments", pages)
		}
		for idx, seg := range pages[0].Segments {
			if seg.Provenance["provider_split"] == true {
				t.Fatalf("segment %d unexpectedly bisected on batch-level refusal: %+v", idx, seg.Provenance)
			}
		}
	})
}

// Protects shared keep-alive HTTP client pooling across provider calls.
func TestProviderHTTPClientReusesKeepAliveConnections(t *testing.T) {
	var newConns atomic.Int64
	var reqCount atomic.Int64
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		data := make([]map[string]any, len(req.Input))
		for n := range req.Input {
			data[n] = map[string]any{"index": n, "embedding": []float32{1, 0, 0, 0, 0, 0, 0, 0}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	server.Start()
	defer server.Close()

	c := testConfig("openai", server.URL)
	c.Model = "google/embeddinggemma-2"
	c.MaxConcurrentRequests = 16
	ing := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))

	tr, ok := ing.provider.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", ing.provider.client.Transport)
	}
	if tr.MaxIdleConns != 128 || tr.MaxIdleConnsPerHost != 32 || tr.IdleConnTimeout != 90*time.Second {
		t.Fatalf("unexpected transport pool settings: MaxIdleConns=%d MaxIdleConnsPerHost=%d IdleConnTimeout=%v",
			tr.MaxIdleConns, tr.MaxIdleConnsPerHost, tr.IdleConnTimeout)
	}
	if ing.documents.provider.client != ing.provider.client {
		t.Fatal("documentBatcher did not share provider *http.Client")
	}

	for n := range 16 {
		if _, err := ing.EmbedQuery(t.Context(), queryRequest(c, fmt.Sprintf("query %d", n))); err != nil {
			t.Fatal(err)
		}
	}
	if reqCount.Load() != 16 {
		t.Fatalf("requests = %d, want 16", reqCount.Load())
	}
	if got := newConns.Load(); got != 1 {
		t.Fatalf("opened %d TCP connections for 16 sequential requests; want 1 reused keep-alive connection", got)
	}

	t.Run("custom DefaultTransport does not panic", func(t *testing.T) {
		orig := http.DefaultTransport
		custom := roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("unused") })
		http.DefaultTransport = custom
		defer func() { http.DefaultTransport = orig }()

		client := newProviderHTTPClient(time.Second, 8)
		if client.Transport == nil {
			t.Fatal("expected non-nil Transport fallback")
		}
	})
}

type lineSizeCheckingCounter struct {
	t        *testing.T
	maxBytes int
	calls    int
}

func (c *lineSizeCheckingCounter) Encode(_ context.Context, inputs []tokenInput) ([]tokenEncoding, error) {
	c.calls++
	raw, err := json.Marshal(inputs)
	if err != nil {
		c.t.Fatalf("marshal chunk: %v", err)
	}
	if len(raw)+1 > c.maxBytes {
		c.t.Fatalf("IPC line length %d exceeded cap %d (rows=%d)", len(raw)+1, c.maxBytes, len(inputs))
	}
	out := make([]tokenEncoding, len(inputs))
	for i := range inputs {
		out[i] = tokenEncoding{Tokens: 1}
	}
	return out, nil
}

// Protects encodeBatch against JSON-escaping expansion exceeding the helper's
// 4 MiB line limit on markup/control-heavy text.
func TestEncodeBatchRespectsJSONEscapedLineLimit(t *testing.T) {
	// '<' expands 6x ("\u003c") under encoding/json. 150 KiB raw -> ~900 KiB JSON per row;
	// 8 rows (~1.2 MiB raw) expand to ~7.2 MiB JSON and must split across multiple calls.
	markup := strings.Repeat("<", 150<<10)
	inputs := make([]tokenInput, 8)
	for i := range inputs {
		inputs[i] = tokenInput{Text: markup, Special: true}
	}
	counter := &lineSizeCheckingCounter{t: t, maxBytes: 4 << 20}
	out, err := encodeBatch(t.Context(), counter, inputs)
	if err != nil {
		t.Fatalf("encodeBatch failed: %v", err)
	}
	if len(out) != len(inputs) {
		t.Fatalf("got %d encodings, want %d", len(out), len(inputs))
	}
	if counter.calls < 2 {
		t.Fatalf("expected JSON-expanded batch to split across >=2 calls, got %d", counter.calls)
	}
}

// Protects query-first admission ordering, bounded anti-starvation for document
// batches, non-slot-holding throttle waits, and cancellation cleanup without sleeps.
func TestProviderGateQueryFirstPreemption(t *testing.T) {
	t.Run("queries preempt documents with bounded anti-starvation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			g := newProviderGate(1)
			ctx := t.Context()

			// Hold the single slot.
			if err := g.acquire(ctx, "document"); err != nil {
				t.Fatal(err)
			}

			order := make(chan string, 10)
			spawnWaiter := func(waitCtx context.Context, mode, label string) <-chan error {
				errCh := make(chan error, 1)
				go func() {
					err := g.acquire(waitCtx, mode)
					if err == nil {
						order <- label
					}
					errCh <- err
				}()
				synctest.Wait()
				return errCh
			}

			// Enqueue two documents first, then a canceled query, then six live queries.
			doc1Err := spawnWaiter(ctx, "document", "doc1")
			doc2Err := spawnWaiter(ctx, "document", "doc2")

			cancelCtx, cancel := context.WithCancel(ctx)
			canceledQueryErr := spawnWaiter(cancelCtx, "query", "canceled-query")
			cancel()
			synctest.Wait()
			if err := <-canceledQueryErr; !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled query err = %v, want context.Canceled", err)
			}

			var queryErrs []<-chan error
			for idx := 1; idx <= 6; idx++ {
				queryErrs = append(queryErrs, spawnWaiter(ctx, "query", fmt.Sprintf("q%d", idx)))
			}

			// First 4 queries preempt doc1, then doc1 is admitted to prevent starvation,
			// followed by remaining queries and doc2.
			wantOrder := []string{"q1", "q2", "q3", "q4", "doc1", "q5", "q6", "doc2"}
			for _, want := range wantOrder {
				g.release()
				synctest.Wait()
				select {
				case got := <-order:
					if got != want {
						t.Fatalf("woke %q, want %q (full expected order %v)", got, want, wantOrder)
					}
				default:
					t.Fatalf("expected %q to wake on release", want)
				}
			}
			g.release()

			for _, ch := range append([]<-chan error{doc1Err, doc2Err}, queryErrs...) {
				if err := <-ch; err != nil {
					t.Fatalf("waiter error: %v", err)
				}
			}
		})
	})

	t.Run("throttle wait does not hold inFlight slot", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			g := newProviderGate(1)
			ctx := t.Context()

			// Hold slot 1 and queue a document waiter, then trigger Retry-After and release.
			if err := g.acquire(ctx, "document"); err != nil {
				t.Fatal(err)
			}
			docDone := make(chan error, 1)
			go func() {
				err := g.acquire(ctx, "document")
				if err == nil {
					g.release()
				}
				docDone <- err
			}()
			synctest.Wait()

			g.throttle(500 * time.Millisecond)
			g.release()
			synctest.Wait()

			// While the document waits out Retry-After, no inFlight slot may be held.
			g.mu.Lock()
			inFlight := g.inFlight
			g.mu.Unlock()
			if inFlight != 0 {
				t.Fatalf("inFlight = %d during Retry-After wait, want 0", inFlight)
			}

			if err := <-docDone; err != nil {
				t.Fatalf("throttled document failed: %v", err)
			}
		})
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Protects AIMD multiplicative backoff (/2 on 429/503/timeout, floor 1) and
// additive recovery (+1 per 16 healthy calls, ceiling maxConcurrent) using
// Go's synctest virtual clock with zero wall-clock sleeps.
func TestProviderGateAIMDBackoffAndRecovery(t *testing.T) {
	// probeCapacity measures the exact observable concurrency allowed by g
	// right now without inspecting private fields or sleeping.
	probeCapacity := func(t *testing.T, g *providerGate, maxProbe int) int {
		t.Helper()
		ctx := t.Context()
		held := 0
		for held < maxProbe+2 {
			probeCtx, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() {
				done <- g.acquire(probeCtx, "document")
			}()
			synctest.Wait()
			select {
			case err := <-done:
				cancel()
				if err != nil {
					t.Fatalf("unexpected probe error: %v", err)
				}
				held++
			default:
				cancel()
				synctest.Wait()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatalf("blocked probe cancel err = %v", err)
				}
				for range held {
					g.release()
				}
				return held
			}
		}
		for range held {
			g.release()
		}
		return held
	}

	t.Run("gate window backoff recovery and drain", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			g := newProviderGate(8)
			if got := probeCapacity(t, g, 8); got != 8 {
				t.Fatalf("initial capacity = %d, want 8", got)
			}

			// /2 on backoff: 8 -> 4 -> 2 -> 1 -> 1 (floor 1).
			for _, want := range []int{4, 2, 1, 1} {
				g.onBackoff()
				if got := probeCapacity(t, g, 8); got != want {
					t.Fatalf("capacity after backoff = %d, want %d", got, want)
				}
			}

			// 15 healthy calls must not yet increase capacity.
			for range 15 {
				g.onSuccess()
			}
			if got := probeCapacity(t, g, 8); got != 1 {
				t.Fatalf("capacity after 15 healthy calls = %d, want 1", got)
			}

			// 16th healthy call increases capacity by +1 (1 -> 2) and wakes waiters.
			if err := g.acquire(t.Context(), "document"); err != nil {
				t.Fatal(err)
			}
			woken := make(chan struct{}, 1)
			go func() {
				if err := g.acquire(t.Context(), "document"); err == nil {
					woken <- struct{}{}
				}
			}()
			synctest.Wait()
			g.onSuccess() // 16th healthy call -> limit becomes 2 and wakes waiter
			synctest.Wait()
			select {
			case <-woken:
			default:
				t.Fatal("AIMD +1 recovery did not wake blocked waiter")
			}
			g.release()
			g.release()
			if got := probeCapacity(t, g, 8); got != 2 {
				t.Fatalf("capacity after 16 healthy calls = %d, want 2", got)
			}

			// Recover all the way back to maxConcurrent=8, then verify ceiling holds.
			for want := 3; want <= 8; want++ {
				for range 16 {
					g.onSuccess()
				}
				if got := probeCapacity(t, g, 8); got != want {
					t.Fatalf("capacity after recovery step = %d, want %d", got, want)
				}
			}
			for range 32 {
				g.onSuccess()
			}
			if got := probeCapacity(t, g, 8); got != 8 {
				t.Fatalf("capacity exceeded maxConcurrent: got %d, want 8", got)
			}

			// Backoff while 4 slots are in-flight (8 -> 4 -> 2) must drain down below 2
			// before waking a queued waiter.
			g.onBackoff() // 4
			for range 4 {
				if err := g.acquire(t.Context(), "document"); err != nil {
					t.Fatal(err)
				}
			}
			g.onBackoff() // 2 while 4 are in-flight
			queued := make(chan struct{}, 1)
			go func() {
				if err := g.acquire(t.Context(), "document"); err == nil {
					queued <- struct{}{}
				}
			}()
			synctest.Wait()
			g.release() // 3 in-flight >= 2
			synctest.Wait()
			g.release() // 2 in-flight >= 2
			synctest.Wait()
			select {
			case <-queued:
				t.Fatal("waiter woke while in-flight still >= reduced limit")
			default:
			}
			g.release() // 1 in-flight < 2 -> wakes queued
			synctest.Wait()
			select {
			case <-queued:
			default:
				t.Fatal("waiter did not wake after in-flight drained below reduced limit")
			}
			g.release()
			g.release()

			// Throttle delay advances cleanly on virtual clock without wall-clock sleep.
			g.throttle(500 * time.Millisecond)
			start := time.Now()
			if err := g.acquire(t.Context(), "query"); err != nil {
				t.Fatal(err)
			}
			g.release()
			if elapsed := time.Since(start); elapsed < 500*time.Millisecond {
				t.Fatalf("throttle returned early: %v", elapsed)
			}
		})
	})

	t.Run("provider 429 5xx timeout backoff and 200 recovery", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var nextStatus atomic.Int32
			var failTimeout atomic.Bool
			c := testConfig("openai", "http://fake.local")
			c.Model = "google/embeddinggemma-2"
			c.MaxConcurrentRequests = 32
			c.MaxRetries = 0
			ing := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
			ing.provider.client = &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if failTimeout.Load() {
						return nil, context.DeadlineExceeded
					}
					status := int(nextStatus.Load())
					if status != http.StatusOK {
						hdr := make(http.Header)
						hdr.Set("Retry-After", "0")
						return &http.Response{
							StatusCode: status,
							Header:     hdr,
							Body:       io.NopCloser(bytes.NewReader(nil)),
						}, nil
					}
					body := `{"data":[{"index":0,"embedding":[1,0,0,0,0,0,0,0]}]}`
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				}),
			}

			// Every retryable status (429, 500, 502, 503, 504) halves capacity:
			// 32 -> 16 -> 8 -> 4 -> 2 -> 1.
			for _, tc := range []struct {
				status int
				want   int
			}{
				{http.StatusTooManyRequests, 16},
				{http.StatusInternalServerError, 8},
				{http.StatusBadGateway, 4},
				{http.StatusServiceUnavailable, 2},
				{http.StatusGatewayTimeout, 1},
			} {
				nextStatus.Store(int32(tc.status))
				if _, err := ing.EmbedQuery(t.Context(), queryRequest(c, fmt.Sprintf("q-%d", tc.status))); err == nil {
					t.Fatalf("expected HTTP %d error", tc.status)
				}
				if got := probeCapacity(t, ing.provider.gate, 32); got != tc.want {
					t.Fatalf("capacity after HTTP %d = %d, want %d", tc.status, got, tc.want)
				}
			}

			// Recover 1 -> 2 via 16 healthy HTTP 200 calls, then confirm timeout halves 2 -> 1.
			nextStatus.Store(http.StatusOK)
			for n := range 16 {
				if _, err := ing.EmbedQuery(t.Context(), queryRequest(c, fmt.Sprintf("q-ok-%d", n))); err != nil {
					t.Fatalf("healthy call %d failed: %v", n, err)
				}
			}
			if got := probeCapacity(t, ing.provider.gate, 32); got != 2 {
				t.Fatalf("capacity after 16 healthy HTTP 200 calls = %d, want 2", got)
			}

			failTimeout.Store(true)
			if _, err := ing.EmbedQuery(t.Context(), queryRequest(c, "q-timeout")); err == nil {
				t.Fatal("expected timeout error")
			}
			failTimeout.Store(false)
			if got := probeCapacity(t, ing.provider.gate, 32); got != 1 {
				t.Fatalf("capacity after timeout = %d, want 1", got)
			}
		})
	})
}

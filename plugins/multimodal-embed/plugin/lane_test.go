package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
)

// Protects lane propagation: the engine's priorityHeader reaches the request
// context, and only live or bulk are kept.
func TestLaneHandlerReadsPriorityHeader(t *testing.T) {
	for header, want := range map[string]string{"live": laneLive, "bulk": laneBulk, "": laneBulk, "urgent": laneBulk} {
		var got string
		h := laneHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = documentLane(r.Context()) }))
		req := httptest.NewRequest(http.MethodPost, "/v0/contributions/ingestion/segment_and_embed", nil)
		if header != "" {
			req.Header.Set(priorityHeader, header)
		}
		h.ServeHTTP(httptest.NewRecorder(), req)
		if got != want {
			t.Fatalf("header %q gave lane %q, want %q", header, got, want)
		}
	}
	if got := priorityFor(withLane(context.Background(), laneLive), "query"); got != laneLive {
		t.Fatalf("query priority %q, want live", got)
	}
}

// Protects document lane isolation: a live Version's passages are sent on the
// live lane and never share a request with bulk passages of its Organization.
func TestDocumentBatcherSeparatesLanes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		calls := map[string][]int{}
		c := testConfig("openai", "http://embeddings.invalid")
		ing := newIngester(c, "key", slog.New(slog.DiscardHandler))
		ing.provider.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			var body struct {
				Input []string `json:"input"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				return nil, err
			}
			mu.Lock()
			calls[req.Header.Get(priorityHeader)] = append(calls[req.Header.Get(priorityHeader)], len(body.Input))
			mu.Unlock()
			data := make([]map[string]any, len(body.Input))
			for n := range data {
				vector := make([]float32, 8)
				vector[n%8] = 1
				data[n] = map[string]any{"index": n, "embedding": vector}
			}
			encoded, _ := json.Marshal(map[string]any{"data": data})
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(encoded)), Request: req}, nil
		})}
		ing.documents.provider.client = ing.provider.client
		lanes := []string{laneLive, laneBulk, laneBulk}
		texts := []string{"A live upload.", "A rebuilt passage.", "A backfilled passage."}
		var wg sync.WaitGroup
		errs := make([]error, len(lanes))
		for n := range lanes {
			wg.Go(func() {
				_, errs[n] = ing.SegmentAndEmbed(withLane(context.Background(), lanes[n]), ingestRequest(c, texts[n], true))
			})
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		if !slices.Equal(calls[laneLive], []int{1}) || !slices.Equal(calls[laneBulk], []int{2}) || len(calls) != 2 {
			t.Fatalf("calls by lane %v, want one live call of 1 and one bulk call of 2", calls)
		}
	})
}

// Protects live latency: a live batch is never held behind in-flight calls,
// while a bulk batch keeps the queue-aware hold.
func TestDocumentBatcherNeverHoldsLive(t *testing.T) {
	c := testConfig("openai", "http://embeddings.invalid")
	b := newDocumentBatcher(newIngester(c, "key", slog.New(slog.DiscardHandler)).provider)
	key := documentBatchKey{organization: "org", lane: laneBulk}
	b.inflight[key] = b.holdDepth
	b.outstanding[key] = demand{items: (b.holdDemand + 1) * c.BatchSize}
	if !b.shouldHoldLocked(documentBatchKey{organization: "org", lane: laneBulk}) {
		t.Fatal("bulk batch under load is not held")
	}
	if b.shouldHoldLocked(documentBatchKey{organization: "org", lane: laneLive}) {
		t.Fatal("live batch is held")
	}
}

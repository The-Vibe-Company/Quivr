package plugin

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// This diagnostic is opt-in. Only numeric values cross the plugin boundary.
const embeddingTimingHeader = "Quivr-Embedding-Timing"

type embeddingTimingKey struct{}

type embeddingSample struct {
	admission, httpTime, hold time.Duration
	batchSize                 int
}

type embeddingTiming struct {
	mu     sync.Mutex
	sample embeddingSample
}

func embeddingTimingFrom(ctx context.Context) *embeddingTiming {
	timing, _ := ctx.Value(embeddingTimingKey{}).(*embeddingTiming)
	return timing
}

func (t *embeddingTiming) add(s embeddingSample) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.sample.admission += s.admission
	t.sample.httpTime += s.httpTime
	t.sample.hold += s.hold
	t.sample.batchSize = max(t.sample.batchSize, s.batchSize)
	t.mu.Unlock()
}

func (t *embeddingTiming) snapshot() embeddingSample {
	if t == nil {
		return embeddingSample{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sample
}

func (t *embeddingTiming) start() time.Time {
	if t != nil {
		return time.Now()
	}
	return time.Time{}
}

func recordBatchWait(ctx context.Context, queued, dispatched, admitted time.Time) {
	if timing := embeddingTimingFrom(ctx); timing != nil {
		timing.add(embeddingSample{
			hold:      max(0, dispatched.Sub(queued)),
			admission: max(0, admitted.Sub(maxTime(queued, dispatched))),
		})
	}
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func serveEmbeddingTiming(next http.Handler, w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(embeddingTimingHeader) != "1" {
		next.ServeHTTP(w, r)
		return
	}
	timing := &embeddingTiming{}
	w.Header().Add("Trailer", embeddingTimingHeader)
	next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), embeddingTimingKey{}, timing)))
	s := timing.snapshot()
	w.Header().Set(embeddingTimingHeader, fmt.Sprintf("1,%d,%d,%d,%d",
		s.admission.Microseconds(), s.httpTime.Microseconds(), s.hold.Microseconds(), s.batchSize))
}

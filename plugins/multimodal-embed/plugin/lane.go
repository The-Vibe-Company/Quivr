package plugin

import (
	"context"
	"net/http"
)

// Scheduling lanes named by priorityHeader. The engine names the lane of a
// segment_and_embed call from the work queue the Version came from: live for
// an interactive upload, bulk for rebuild, backfill and connector batches.
const (
	laneLive = "live"
	laneBulk = "bulk"
)

type laneKey struct{}

// withLane records the scheduling lane of an ingestion call. Any value other
// than live or bulk is ignored.
func withLane(ctx context.Context, lane string) context.Context {
	if lane != laneLive && lane != laneBulk {
		return ctx
	}
	return context.WithValue(ctx, laneKey{}, lane)
}

// documentLane is the lane of document work in ctx. Without one, documents
// stay on the bulk lane, as before an engine named it.
func documentLane(ctx context.Context) string {
	if lane, _ := ctx.Value(laneKey{}).(string); lane == laneLive {
		return laneLive
	}
	return laneBulk
}

// laneHandler carries the engine's priorityHeader into the request context.
// The lane travels as a header so the protocol's JSON bodies are unchanged;
// it only orders provider work, so it is not part of the signed body.
func laneHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if lane := r.Header.Get(priorityHeader); lane != "" {
			r = r.WithContext(withLane(r.Context(), lane))
		}
		serveEmbeddingTiming(next, w, r)
	})
}

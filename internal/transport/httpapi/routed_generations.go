package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// maxRoutedGenerationReads bounds the routing reads one request runs at once;
// listings and facet counts accept at most 16 Corpora.
const maxRoutedGenerationReads = 16

var errRoutingReadPanicked = errors.New("routing read panicked")

// routedGenerations reads the routed generation of each Corpus concurrently,
// one storage round trip for the whole request instead of one per Corpus.
// Results and errors keep request order, so callers that judge the Corpora in
// order still let the lowest failing Corpus decide the answer. A failed read
// does not cancel the others: an earlier Corpus may decide a different error.
func (a *API) routedGenerations(ctx context.Context, org string, ids []string) ([]content.Generation, []error) {
	generations := make([]content.Generation, len(ids))
	errs := make([]error, len(ids))
	read := func(i int) {
		defer func() {
			if rec := recover(); rec != nil {
				// Never log the panic value: it may quote tenant data.
				slog.ErrorContext(ctx, "routing read panicked", "component", "routing", "panic_type", fmt.Sprintf("%T", rec), "stack", string(debug.Stack()))
				errs[i] = errRoutingReadPanicked
			}
		}()
		generations[i], errs[i] = a.Retrieval.Routing.Generation(ctx, org, ids[i])
	}
	if len(ids) == 1 {
		read(0)
		return generations, errs
	}
	next := make(chan int, len(ids))
	for i := range ids {
		next <- i
	}
	close(next)
	var wg sync.WaitGroup
	for range min(len(ids), maxRoutedGenerationReads) {
		wg.Go(func() {
			for i := range next {
				read(i)
			}
		})
	}
	wg.Wait()
	return generations, errs
}

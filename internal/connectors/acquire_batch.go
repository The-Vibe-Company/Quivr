package connectors

import (
	"context"
	"slices"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"golang.org/x/sync/errgroup"
)

type batchIngestor interface {
	TrustedAcceptBatch(ctx context.Context, org, corpus string, commands []content.Command, concurrency int) []content.AcceptanceResult
}

// Only independent items can share this path. A page with repeated Record Keys
// or withdrawals uses the regular per-key submission path and its ordering.
func (a Acquirer) submitBatchedPage(ctx context.Context, org string, rc runContext, items []Item, workers int, batch batchIngestor) []submissionResult {
	keys := make(map[string]bool, len(items))
	for _, item := range items {
		if item.Withdraw || keys[item.RecordKey] {
			return nil
		}
		keys[item.RecordKey] = true
	}
	results := make([]submissionResult, len(items))
	offset := 0
	for chunk := range slices.Chunk(items, content.MaxTrustedAcceptBatch) {
		window := results[offset : offset+len(chunk)]
		a.submitBatch(ctx, org, rc, chunk, workers, batch, window)
		for _, result := range window {
			if submissionStopsPage(result.err) {
				return results
			}
		}
		offset += len(chunk)
	}
	return results
}

func (a Acquirer) submitBatch(ctx context.Context, org string, rc runContext, items []Item, workers int, batch batchIngestor, results []submissionResult) {
	prepared := make([]content.Command, len(items))
	var group errgroup.Group
	group.SetLimit(workers)
	for i, item := range items {
		group.Go(func() error {
			results[i].size, prepared[i], results[i].err = a.prepareSubmission(ctx, org, rc, item)
			return nil
		})
	}
	_ = group.Wait()

	commands := make([]content.Command, 0, len(prepared))
	indices := make([]int, 0, len(prepared))
	for i, command := range prepared {
		if submissionStopsPage(results[i].err) {
			break
		}
		if results[i].err == nil {
			commands = append(commands, command)
			indices = append(indices, i)
		}
	}
	if len(commands) == 0 {
		return
	}
	done := a.measure(rc.timing, stageAccept)
	accepted := batch.TrustedAcceptBatch(ctx, org, rc.target.CorpusID, commands, workers)
	done()
	for i, index := range indices {
		results[index].receipt, results[index].err = accepted[i].Receipt, accepted[i].Err
	}
}

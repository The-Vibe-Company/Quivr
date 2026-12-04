package postgres

import (
	"context"
	"log/slog"
	"time"
)

type CorpusStatsConfig struct {
	BootstrapEnabled *bool `json:"bootstrap_enabled,omitempty"`
}

// RunBootstrap initializes historical corpus totals in bounded, resumable pages.
func (c CorpusStatsConfig) RunBootstrap(ctx context.Context, stats CorpusStatsStore) {
	if c.BootstrapEnabled != nil && !*c.BootstrapEnabled {
		return
	}
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		progress, err := stats.Bootstrap(attempt, 1000)
		cancel()
		delay := time.Second
		if err != nil && ctx.Err() == nil {
			slog.Warn("corpus totals initialization unavailable")
		} else if progress {
			delay = 100 * time.Millisecond
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

package postgres

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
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
		// Idle replicas still discover new corpora, with fewer empty passes.
		delay := 30 * time.Second
		if err != nil && ctx.Err() == nil {
			// Keep connection strings and server error details out of logs.
			reason := "database"
			var databaseError *pgconn.PgError
			switch {
			case errors.Is(err, context.DeadlineExceeded):
				reason = "deadline_exceeded"
			case errors.As(err, &databaseError):
				reason = databaseError.SQLState()
			case pgconn.SafeToRetry(err):
				reason = "retryable_connection"
			}
			slog.WarnContext(ctx, "corpus totals initialization unavailable", "error", reason)
			delay = 5 * time.Second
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

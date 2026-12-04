package postgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

type CorpusStatsConfig struct {
	BootstrapEnabled *bool `json:"bootstrap_enabled,omitempty"`
}

// BootstrapTask returns the bounded, resumable totals initializer when enabled.
func (c CorpusStatsConfig) BootstrapTask(stats CorpusStatsStore) func(context.Context) {
	if c.BootstrapEnabled != nil && !*c.BootstrapEnabled {
		return nil
	}
	return stats.runBootstrap
}

func (s CorpusStatsStore) runBootstrap(ctx context.Context) {
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		progress, err := s.Bootstrap(attempt, 1000)
		cancel()
		// Idle replicas still discover new corpora, with fewer empty passes.
		delay := 30 * time.Second
		if err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "corpus totals initialization unavailable", "error", safeBootstrapError(err))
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

// Keep the diagnostic SQLSTATE or transport cause without logging connection
// strings, SQL text or server error payloads.
func safeBootstrapError(err error) error {
	var databaseError *pgconn.PgError
	var systemError syscall.Errno
	switch {
	case errors.As(err, &databaseError):
		return fmt.Errorf("PostgreSQL SQLSTATE %s", databaseError.SQLState())
	case errors.Is(err, context.DeadlineExceeded) || pgconn.Timeout(err):
		return errors.New("PostgreSQL bootstrap deadline exceeded")
	case errors.As(err, &systemError):
		return systemError
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
		return errors.New("PostgreSQL connection closed")
	default:
		return fmt.Errorf("PostgreSQL bootstrap failed (%T, safe to retry: %t)", err, pgconn.SafeToRetry(err))
	}
}

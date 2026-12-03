package telemetry

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
)

type DeriveOperation uint8

const (
	DerivePoolAcquire DeriveOperation = iota
	DeriveSQLRead
	DeriveSQLWrite
	DeriveSQLOther
	DeriveSQLTransaction
	DeriveSQLCommit
	DeriveSQLAdvisory
	DeriveSQLRowLock
	DeriveSQLBatch
	DeriveSQLBatchWithLock
	DerivePluginHTTP
	DeriveBlobRead
	deriveOperations
)

var deriveOperationNames = [...]string{
	"pool_acquire", "sql_read", "sql_write", "sql_other", "sql_transaction", "sql_commit",
	"sql_advisory_lock", "sql_row_lock", "sql_batch", "sql_batch_with_lock", "plugin_http", "blob_read",
}

const EmbeddingTimingTrailer = "Quivr-Embedding-Timing"

type deriveTimingKey struct{}

type DeriveTiming struct {
	start   time.Time
	mu      sync.Mutex
	timings [deriveOperations]struct {
		count   int
		elapsed time.Duration
	}
	// Provider measurements sum shared work as seen by this invocation.
	provider             [5]int64
	backendPIDs          [8]uint32
	backendPIDsTruncated bool
}

func StartDeriveTiming(ctx context.Context) (context.Context, *DeriveTiming) {
	d := &DeriveTiming{start: time.Now()}
	return context.WithValue(ctx, deriveTimingKey{}, d), d
}

func DeriveTimingFrom(ctx context.Context) *DeriveTiming {
	d, _ := ctx.Value(deriveTimingKey{}).(*DeriveTiming)
	return d
}

func (d *DeriveTiming) Record(op DeriveOperation, elapsed time.Duration) {
	d.RecordSQL(op, elapsed, 0)
}

func (d *DeriveTiming) RecordSQL(op DeriveOperation, elapsed time.Duration, pid uint32) {
	d.mu.Lock()
	if pid != 0 {
		for i, seen := range d.backendPIDs {
			if seen == pid {
				break
			}
			if seen == 0 {
				d.backendPIDs[i] = pid
				break
			}
			if i == len(d.backendPIDs)-1 {
				d.backendPIDsTruncated = true
			}
		}
	}
	d.timings[op].count++
	d.timings[op].elapsed += elapsed
	d.mu.Unlock()
}

// MeasureDerive records dependency time only when the caller owns a derive attempt.
func MeasureDerive(ctx context.Context, op DeriveOperation) func() {
	d := DeriveTimingFrom(ctx)
	if d == nil {
		return func() {}
	}
	start := time.Now()
	return func() { d.Record(op, time.Since(start)) }
}

// RecordEmbeddingTiming accepts only bounded numeric metadata from a plugin.
// The fields are version 1, admission microseconds, HTTP microseconds, batch
// hold microseconds, and maximum batch size. Each valid trailer contributes
// one timed response. Older plugins and canceled HTTP responses may omit it.
func (d *DeriveTiming) RecordEmbeddingTiming(value string) {
	if value == "" || len(value) > 100 {
		return
	}
	var data [5]int64
	for i := range data {
		field, rest, more := strings.Cut(value, ",")
		n, err := strconv.ParseInt(field, 10, 64)
		if err != nil || n < 0 || n > 1_000_000_000 || more != (i < len(data)-1) {
			return
		}
		data[i], value = n, rest
	}
	if data[0] != 1 {
		return
	}
	d.mu.Lock()
	d.provider[0]++
	for i := 1; i < 4; i++ {
		d.provider[i] += data[i]
	}
	d.provider[4] = max(d.provider[4], data[4])
	d.mu.Unlock()
}

// Log reports one bounded summary. SQL durations include server and wire time;
// the client can identify explicit lock statements but cannot see server wait events.
func (d *DeriveTiming) Log(ctx context.Context, receiptID string, bulkLimit int, failed bool) {
	elapsed := time.Since(d.start)
	if !failed && elapsed < 5*time.Second {
		return
	}
	d.mu.Lock()
	attrs := make([]slog.Attr, 0, deriveOperations)
	for i, stat := range d.timings {
		attrs = append(attrs, slog.Group(deriveOperationNames[i],
			"count", stat.count, "elapsed_ms", float64(stat.elapsed)/float64(time.Millisecond)))
	}
	provider, truncated := d.provider, d.backendPIDsTruncated
	var pids []slog.Attr
	for i, pid := range d.backendPIDs {
		if pid == 0 {
			break
		}
		pids = append(pids, slog.Uint64("pid_"+strconv.Itoa(i), uint64(pid)))
	}
	d.mu.Unlock()
	slog.WarnContext(ctx, "baseline derive timing",
		"receipt_id", receiptID, "bulk_limit_at_start", bulkLimit,
		"failed", failed, "elapsed_ms", elapsed.Milliseconds(), slog.Attr{Key: "postgres_backend_pids", Value: slog.GroupValue(pids...)}, "postgres_backend_pids_truncated", truncated,
		slog.Attr{Key: "substeps", Value: slog.GroupValue(attrs...)},
		slog.Group("embedding", "timed_responses", provider[0],
			"admission_ms", float64(provider[1])/1000,
			"http_ms", float64(provider[2])/1000,
			"batch_hold_ms", float64(provider[3])/1000, "max_batch_size", provider[4]))
}

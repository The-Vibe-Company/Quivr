package postgres

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// BenchmarkQueueTrackerRebuildWorkers tracks Versions from 16-64 concurrent
// rebuild workers sharing a 16-connection pool, as Rebuilder's derivation
// stage does, and reports the lease statements each Version costs. Run with
// make adapter-postgres args='-run ^$ -bench QueueTracker'.
func BenchmarkQueueTrackerRebuildWorkers(b *testing.B) {
	trackers := []struct {
		name string
		new  func(*pgxpool.Pool) QueueTracker
	}{
		{"per-attempt", func(p *pgxpool.Pool) QueueTracker { return QueueTracker{Pool: p, Lease: time.Minute} }},
		{"coalesced", func(p *pgxpool.Pool) QueueTracker { return NewQueueTracker(p, time.Minute) }},
	}
	for _, tracker := range trackers {
		for _, workers := range []int{16, 48, 64} {
			b.Run(fmt.Sprintf("%s/workers=%d", tracker.name, workers), func(b *testing.B) {
				ctx := context.Background()
				pool, counter := trackerTestPool(b, ctx)
				t := tracker.new(pool)
				var next atomic.Int64
				b.ResetTimer()
				counter.n.Store(0)
				var wg sync.WaitGroup
				for range workers {
					wg.Go(func() {
						for {
							i := next.Add(1)
							if i > int64(b.N) {
								return
							}
							if err := t.Track(ctx, "bench", "operation", "op", fmt.Sprintf("v%09d", i), func(context.Context) error { return nil }); err != nil {
								b.Error(err)
								return
							}
						}
					})
				}
				wg.Wait()
				b.StopTimer()
				b.ReportMetric(float64(counter.n.Load())/float64(b.N), "stmts/version")
				var left int
				if err := pool.QueryRow(ctx, `SELECT count(*) FROM queue_document_attempts`).Scan(&left); err != nil || left != 0 {
					b.Fatalf("released attempts left %d rows (err %v)", left, err)
				}
			})
		}
	}
}

// BenchmarkQueueTrackerRenewHeldWindow renews the 512 leases a 48-worker
// rebuild Step holds (workers plus three 160-Version batches) once per op.
func BenchmarkQueueTrackerRenewHeldWindow(b *testing.B) {
	const held = 512
	for _, coalesced := range []bool{false, true} {
		name := map[bool]string{false: "per-attempt", true: "coalesced"}[coalesced]
		b.Run(name, func(b *testing.B) {
			ctx := context.Background()
			pool, counter := trackerTestPool(b, ctx)
			tracker := NewQueueTracker(pool, time.Minute)
			attempts := make([]*trackedAttempt, held)
			for i := range attempts {
				key := attemptKey{organization: "bench", kind: "operation", workID: "op", documentID: fmt.Sprintf("v%09d", i)}
				token, err := tracker.claim(ctx, key.organization, key.kind, key.workID, key.documentID, time.Minute)
				if err != nil {
					b.Fatal(err)
				}
				attempts[i] = &trackedAttempt{held: heldAttempt{key: key, token: token}, failed: func(step string, err error) { b.Errorf("%s: %v", step, err) }}
				tracker.attempts.tracked[attempts[i]] = struct{}{}
			}
			b.ResetTimer()
			counter.n.Store(0)
			for range b.N {
				if coalesced {
					tracker.attempts.renewOnce()
					continue
				}
				var wg sync.WaitGroup
				for w := range 16 {
					wg.Go(func() {
						for i := w; i < held; i += 16 {
							k := attempts[i].held
							if _, err := tracker.renew(ctx, k.key.organization, k.key.kind, k.key.workID, k.key.documentID, k.token, time.Minute); err != nil {
								b.Error(err)
							}
						}
					})
				}
				wg.Wait()
			}
			b.StopTimer()
			b.ReportMetric(float64(counter.n.Load())/float64(b.N), "stmts/tick")
		})
	}
}

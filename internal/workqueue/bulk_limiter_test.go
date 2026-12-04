package workqueue

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", timeout, desc)
		}
		runtime.Gosched()
	}
}

type httpStatusErr struct {
	code int
	msg  string
}

func (e httpStatusErr) Error() string   { return e.msg }
func (e httpStatusErr) HTTPStatus() int { return e.code }

type s3HTTPStatusCodeErr struct {
	code int
	msg  string
}

func (e s3HTTPStatusCodeErr) Error() string       { return e.msg }
func (e s3HTTPStatusCodeErr) HTTPStatusCode() int { return e.code }

type timeoutErr struct{}

func (timeoutErr) Error() string { return "i/o timeout" }
func (timeoutErr) Timeout() bool { return true }

// Owns AIMD ramp-up, multiplicative backoff down to floor >= 1, and saturation
// error classification.
func TestBulkLimiterAIMDRampUpAndBackoff(t *testing.T) {
	lim := NewBulkLimiter(AIMDConfig{
		Min:            1,
		Initial:        4,
		Max:            6,
		RecoveryWindow: 3,
		AdditiveStep:   1,
	})
	bulkCtx := WithClass(context.Background(), Bulk)
	if got := lim.Limit(); got != 4 {
		t.Fatalf("initial limit = %d, want 4", got)
	}

	// Non-saturation errors and caller cancellations neither ramp up nor back off.
	for _, neutral := range []error{
		context.Canceled,
		fmt.Errorf("receipt: %w", context.DeadlineExceeded),
		errors.Join(ErrDeriveBudgetExpired, DependencyTimeout, context.DeadlineExceeded),
		errors.New("HTTP 429 overload"),
		errors.New("validation failed"),
		s3HTTPStatusCodeErr{code: 404, msg: "not found"},
		errors.New("plugin error bad_input (HTTP 400, retryable=false): malformed"),
		errors.New("plugin error provider_unavailable (HTTP 503, retryable=false): disabled"),
	} {
		if IsSaturationError(neutral) {
			t.Fatalf("IsSaturationError(%v) = true, want false", neutral)
		}
		rel, err := lim.Acquire(bulkCtx)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		rel(neutral)
		if got := lim.Limit(); got != 4 {
			t.Fatalf("neutral error %v changed limit to %d, want 4", neutral, got)
		}
	}

	// Consecutive healthy completions ramp additively up to Max.
	for step := 1; step <= 2; step++ {
		wantBefore := 4 + step - 1
		for i := 0; i < 2; i++ {
			rel, err := lim.Acquire(bulkCtx)
			if err != nil {
				t.Fatalf("Acquire: %v", err)
			}
			rel(nil)
			if got := lim.Limit(); got != wantBefore {
				t.Fatalf("step %d completion %d: limit = %d, want %d", step, i+1, got, wantBefore)
			}
		}
		rel, err := lim.Acquire(bulkCtx)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		rel(nil)
		if got := lim.Limit(); got != wantBefore+1 {
			t.Fatalf("after recovery window %d: limit = %d, want %d", step, got, wantBefore+1)
		}
	}
	// Additional healthy completions clamp at Max=6.
	for i := 0; i < 6; i++ {
		rel, err := lim.Acquire(bulkCtx)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		rel(nil)
	}
	if got := lim.Limit(); got != 6 {
		t.Fatalf("clamped limit = %d, want 6", got)
	}

	// Retryable saturation errors halve multiplicatively down to floor 1.
	saturationCases := []struct {
		err       error
		wantLimit int
	}{
		{httpStatusErr{code: 429, msg: "rate limited"}, 3},
		{s3HTTPStatusCodeErr{code: 503, msg: "slow down"}, 1},
		{s3HTTPStatusCodeErr{code: 429, msg: "throttled"}, 1},
		{QueueSaturated, 1},
		{PoolSaturated, 1},
		{fmt.Errorf("dependency: %w: %w", DependencyTimeout, context.DeadlineExceeded), 1},
		{timeoutErr{}, 1},
	}
	for _, tc := range saturationCases {
		if !IsSaturationError(tc.err) {
			t.Fatalf("IsSaturationError(%v) = false, want true", tc.err)
		}
		rel, err := lim.Acquire(bulkCtx)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		rel(tc.err)
		// Calling release a second time must be a no-op.
		rel(tc.err)
		if got := lim.Limit(); got != tc.wantLimit {
			t.Fatalf("after saturation %v: limit = %d, want %d", tc.err, got, tc.wantLimit)
		}
	}
	st := lim.Stats()
	if st.BulkInUse != 0 || st.BulkWaiting != 0 || st.LiveActive != 0 {
		t.Fatalf("leaked accounting after releases: %+v", st)
	}
	if st.DeriveBudgetExpiries != 1 {
		t.Fatalf("derive budget expiries = %d, want 1", st.DeriveBudgetExpiries)
	}
	if st.Backoffs[ProviderThrottled] != 2 || st.Backoffs[DependencyUnavailable] != 1 ||
		st.Backoffs[DependencyTimeout] != 2 || st.Backoffs[QueueSaturated] != 1 || st.Backoffs[PoolSaturated] != 1 {
		t.Fatalf("backoff counters after idempotent releases: %+v", st.Backoffs)
	}
}

// Owns strict live-over-bulk priority: active workqueue.Live work never waits
// behind bulk work, pauses new bulk acquisitions while live is active, and
// immediately resumes waiting bulk callers in FIFO order when live finishes.
func TestBulkLimiterLiveOverBulkPriority(t *testing.T) {
	lim := NewBulkLimiter(AIMDConfig{Min: 1, Initial: 2, Max: 4, RecoveryWindow: 4})
	bulkCtx := WithClass(context.Background(), Bulk)
	liveCtx := WithClass(context.Background(), Live)

	// Fill all bulk slots first.
	b1, err := lim.Acquire(bulkCtx)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := lim.Acquire(bulkCtx)
	if err != nil {
		t.Fatal(err)
	}

	// A Live caller must acquire immediately even while bulk slots are full.
	liveRelease, err := lim.Acquire(liveCtx)
	if err != nil {
		t.Fatalf("live Acquire blocked or failed: %v", err)
	}
	if st := lim.Stats(); st.LiveActive != 1 || st.BulkInUse != 2 {
		t.Fatalf("unexpected stats with active live and bulk: %+v", st)
	}

	// Releasing both bulk slots while live is active must NOT admit a new bulk caller.
	b1(nil)
	b2(nil)

	order := make(chan int, 2)
	started := make(chan struct{}, 2)
	var wg sync.WaitGroup
	for i := 1; i <= 2; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			started <- struct{}{}
			rel, err := lim.Acquire(bulkCtx)
			if err != nil {
				t.Errorf("bulk waiter %d: %v", id, err)
				return
			}
			order <- id
			rel(nil)
		}(i)
	}
	<-started
	<-started
	// Wait until both goroutines are queued in lim.waiters.
	waitUntil(t, 5*time.Second, "two bulk waiters queued behind live", func() bool {
		return lim.Stats().BulkWaiting >= 2
	})
	select {
	case id := <-order:
		t.Fatalf("bulk waiter %d acquired while live traffic was active", id)
	default:
	}

	// Releasing live immediately unblocks waiting bulk callers.
	liveRelease(nil)
	wg.Wait()
	close(order)
	got := 0
	for range order {
		got++
	}
	if got != 2 {
		t.Fatalf("resumed %d bulk waiters after live drain, want 2", got)
	}
	if st := lim.Stats(); st.BulkInUse != 0 || st.BulkWaiting != 0 || st.LiveActive != 0 {
		t.Fatalf("leaked accounting after live drain: %+v", st)
	}
}

// Owns ctx.Done() cancellation while waiting on BulkLimiter (both under slot
// exhaustion and under active live traffic) with zero slot or waiter leaks.
func TestBulkLimiterRespectsContextCancellation(t *testing.T) {
	lim := NewBulkLimiter(AIMDConfig{Min: 1, Initial: 1, Max: 2, RecoveryWindow: 2})
	bulkCtx := WithClass(context.Background(), Bulk)

	// Case 0: already-cancelled context never acquires a slot or updates AIMD.
	preCanceled, cancelPre := context.WithCancel(bulkCtx)
	cancelPre()
	if _, err := lim.Acquire(preCanceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("already-cancelled Acquire error = %v, want context.Canceled", err)
	}
	if st := lim.Stats(); st.BulkInUse != 0 || st.BulkWaiting != 0 || st.Limit != 1 {
		t.Fatalf("already-cancelled Acquire mutated state: %+v", st)
	}

	// Case 1: cancelled while waiting on capacity.
	held, err := lim.Acquire(bulkCtx)
	if err != nil {
		t.Fatal(err)
	}
	cancelCtx, cancel := context.WithCancel(bulkCtx)
	waitErr := make(chan error, 1)
	go func() {
		_, err := lim.Acquire(cancelCtx)
		waitErr <- err
	}()
	waitUntil(t, 5*time.Second, "capacity-blocked bulk waiter queued", func() bool {
		return lim.Stats().BulkWaiting == 1
	})
	cancel()
	if err := <-waitErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter error = %v, want context.Canceled", err)
	}
	if st := lim.Stats(); st.BulkWaiting != 0 || st.BulkInUse != 1 {
		t.Fatalf("waiter leaked after cancellation: %+v", st)
	}
	held(nil)

	// Case 2: cancelled while waiting on active live traffic.
	lim.EnterLive()
	cancelLiveCtx, cancelLive := context.WithCancel(bulkCtx)
	liveWaitErr := make(chan error, 1)
	go func() {
		_, err := lim.Acquire(cancelLiveCtx)
		liveWaitErr <- err
	}()
	waitUntil(t, 5*time.Second, "live-blocked bulk waiter queued", func() bool {
		return lim.Stats().BulkWaiting == 1
	})
	cancelLive()
	if err := <-liveWaitErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("live-blocked waiter error = %v, want context.Canceled", err)
	}
	lim.LeaveLive()

	// Next bulk caller acquires cleanly, proving no slot leaked.
	rel, err := lim.Acquire(bulkCtx)
	if err != nil {
		t.Fatalf("subsequent Acquire after cancellations failed: %v", err)
	}
	rel(nil)
	if st := lim.Stats(); st.BulkInUse != 0 || st.BulkWaiting != 0 || st.LiveActive != 0 {
		t.Fatalf("accounting leaked: %+v", st)
	}
}

// Owns race-freedom and concurrency invariants under concurrent bulk/live
// traffic, cancellations, and AIMD backoff/recovery transitions.
func TestBulkLimiterConcurrentStress(t *testing.T) {
	lim := NewBulkLimiter(AIMDConfig{Min: 1, Initial: 4, Max: 8, RecoveryWindow: 4})
	ctx := WithBulkLimiter(context.Background(), lim)
	if BulkLimiterFrom(ctx) != lim {
		t.Fatal("BulkLimiterFrom did not return attached limiter")
	}

	var inFlight, peak atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			wctx := WithClass(ctx, Bulk)
			if id%7 == 0 {
				wctx = WithClass(ctx, Live)
			}
			rel, err := BulkLimiterFrom(wctx).Acquire(wctx)
			if err != nil {
				t.Errorf("worker %d Acquire: %v", id, err)
				return
			}
			if Class(wctx) == Bulk {
				n := inFlight.Add(1)
				for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
				}
				inFlight.Add(-1)
			}
			var outcome error
			if Class(wctx) == Bulk && id%11 == 0 {
				outcome = fmt.Errorf("HTTP 429 too many requests")
			}
			rel(outcome)
		}(i)
	}
	wg.Wait()
	if st := lim.Stats(); st.BulkInUse != 0 || st.BulkWaiting != 0 || st.LiveActive != 0 {
		t.Fatalf("leaked state after stress test: %+v", st)
	}
	if peak.Load() > 8 {
		t.Fatalf("peak bulk concurrency %d exceeded Max=8", peak.Load())
	}
}

// Owns congestion-epoch deduplication and AdditiveStep overflow safety:
// a burst of concurrent in-flight 429/503 errors from the same congestion epoch
// halves the limit ONCE (not once per failed call), and a huge AdditiveStep
// saturates at Max without signed integer overflow.
func TestBulkLimiterCongestionEpochAndAdditiveStepOverflow(t *testing.T) {
	bulkCtx := WithClass(context.Background(), Bulk)

	t.Run("4 concurrent in-flight 429s from same epoch halve limit once", func(t *testing.T) {
		lim := NewBulkLimiter(AIMDConfig{Min: 1, Initial: 8, Max: 16, RecoveryWindow: 4})
		releases := make([]func(error), 4)
		for i := range releases {
			rel, err := lim.Acquire(bulkCtx)
			if err != nil {
				t.Fatalf("Acquire %d: %v", i, err)
			}
			releases[i] = rel
		}
		for _, rel := range releases {
			rel(httpStatusErr{code: 429, msg: "burst throttled"})
		}
		if got := lim.Limit(); got != 4 {
			t.Fatalf("limit after 4 same-epoch 429s = %d, want 4 (halved once)", got)
		}

		// A fresh call admitted in the new epoch halves cleanly again (4 -> 2).
		rel, err := lim.Acquire(bulkCtx)
		if err != nil {
			t.Fatalf("Acquire next epoch: %v", err)
		}
		rel(s3HTTPStatusCodeErr{code: 503, msg: "next epoch overload"})
		if got := lim.Limit(); got != 2 {
			t.Fatalf("limit after next-epoch 503 = %d, want 2", got)
		}
	})

	t.Run("large AdditiveStep clamps at Max without overflow", func(t *testing.T) {
		lim := NewBulkLimiter(AIMDConfig{
			Min:            1,
			Initial:        2,
			Max:            10,
			RecoveryWindow: 1,
			AdditiveStep:   math.MaxInt,
		})
		rel, err := lim.Acquire(bulkCtx)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		rel(nil)
		if got := lim.Limit(); got != 10 {
			t.Fatalf("limit after MaxInt additive step = %d, want 10", got)
		}
	})
}

// Owns anti-starvation bulk floor protection under sustained and continuously
// overlapping live traffic (e.g., continuous 1-doc/s live ingestion) while
// preserving live-over-bulk priority and capping bulk at AIMDConfig.Min while
// live traffic remains active.
func TestBulkLimiterPreventsStarvationUnderContinuousLiveTraffic(t *testing.T) {
	t.Run("continuous overlapping 1-doc/s live traffic preserves minimum bulk floor", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			lim := NewBulkLimiter(AIMDConfig{Min: 1, Initial: 4, Max: 8, RecoveryWindow: 4})
			bulkCtx := WithClass(context.Background(), Bulk)
			liveCtx := WithClass(context.Background(), Live)

			stopLive := make(chan struct{})
			var liveCompleted atomic.Int32
			var liveWG sync.WaitGroup
			liveWG.Add(1)
			go func() {
				defer liveWG.Done()
				// Continuous 1-doc/s live stream where each live doc takes 1.5s,
				// so liveActive stays >= 1 continuously without ever hitting 0.
				for i := 0; i < 6; i++ {
					rel, err := lim.Acquire(liveCtx)
					if err != nil {
						t.Errorf("live Acquire %d: %v", i, err)
						return
					}
					liveWG.Add(1)
					go func(release func(error)) {
						defer liveWG.Done()
						time.Sleep(1500 * time.Millisecond)
						release(nil)
						liveCompleted.Add(1)
					}(rel)
					select {
					case <-stopLive:
						return
					case <-time.After(time.Second):
					}
				}
			}()

			// Wait until live traffic is active.
			synctest.Wait()
			if st := lim.Stats(); st.LiveActive < 1 {
				t.Fatalf("expected active live traffic, got %+v", st)
			}

			// Launch 4 bulk workers trying to run 4 items each while live is active.
			var bulkCompleted atomic.Int32
			var bulkInFlight, peakWhileLive atomic.Int32
			var bulkWG sync.WaitGroup
			for w := 0; w < 4; w++ {
				bulkWG.Add(1)
				go func() {
					defer bulkWG.Done()
					for range 3 {
						rel, err := lim.Acquire(bulkCtx)
						if err != nil {
							t.Errorf("bulk Acquire: %v", err)
							return
						}
						cur := bulkInFlight.Add(1)
						if lim.Stats().LiveActive > 0 {
							for old := peakWhileLive.Load(); cur > old && !peakWhileLive.CompareAndSwap(old, cur); old = peakWhileLive.Load() {
							}
						}
						time.Sleep(100 * time.Millisecond)
						bulkInFlight.Add(-1)
						rel(nil)
						bulkCompleted.Add(1)
					}
				}()
			}

			// Advance virtual clock while live is continuously active.
			time.Sleep(4 * time.Second)
			synctest.Wait()
			if got := bulkCompleted.Load(); got == 0 {
				t.Fatal("bulk starved completely under continuous 1-doc/s live traffic")
			}
			if peak := peakWhileLive.Load(); peak > 1 {
				t.Fatalf("peak bulk concurrency while live active = %d, want <= Min(1)", peak)
			}

			close(stopLive)
			liveWG.Wait()
			bulkWG.Wait()
			if got := bulkCompleted.Load(); got != 12 {
				t.Fatalf("bulk completed = %d, want 12", got)
			}
			if liveCompleted.Load() == 0 {
				t.Fatal("expected live completions")
			}
			if st := lim.Stats(); st.BulkInUse != 0 || st.BulkWaiting != 0 || st.LiveActive != 0 {
				t.Fatalf("leaked accounting: %+v", st)
			}
		})
	})

	t.Run("long single live request activates bulk floor after grace period", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			lim := NewBulkLimiter(AIMDConfig{Min: 1, Initial: 3, Max: 4, RecoveryWindow: 4})
			bulkCtx := WithClass(context.Background(), Bulk)

			lim.EnterLive()
			acquired := make(chan func(error), 2)
			for range 2 {
				go func() {
					rel, err := lim.Acquire(bulkCtx)
					if err != nil {
						t.Errorf("bulk Acquire: %v", err)
						return
					}
					acquired <- rel
				}()
			}
			synctest.Wait()
			// Before grace elapses, strict yield holds.
			if st := lim.Stats(); st.BulkWaiting != 2 || st.BulkInUse != 0 {
				t.Fatalf("expected strict yield before grace, got %+v", st)
			}

			// Advancing past defaultLiveYieldGrace admits exactly Min=1 bulk slot.
			time.Sleep(defaultLiveYieldGrace)
			synctest.Wait()
			var rel1 func(error)
			select {
			case rel1 = <-acquired:
			default:
				t.Fatal("bulk waiter remained starved past live yield grace")
			}
			if st := lim.Stats(); st.BulkInUse != 1 || st.BulkWaiting != 1 {
				t.Fatalf("expected 1 floor slot in use and 1 waiting, got %+v", st)
			}
			// Releasing the floor slot hands it straight to the second waiter.
			rel1(nil)
			synctest.Wait()
			var rel2 func(error)
			select {
			case rel2 = <-acquired:
			default:
				t.Fatal("second bulk waiter did not inherit active bulk floor")
			}
			rel2(nil)
			lim.LeaveLive()
			if st := lim.Stats(); st.BulkInUse != 0 || st.BulkWaiting != 0 || st.LiveActive != 0 {
				t.Fatalf("leaked accounting: %+v", st)
			}
		})
	})

	t.Run("waiter queued before live starts still activates bulk floor after grace", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			lim := NewBulkLimiter(AIMDConfig{Min: 1, Initial: 1, Max: 2, RecoveryWindow: 4})
			bulkCtx := WithClass(context.Background(), Bulk)

			// Saturate bulk capacity with no live work active yet.
			held, err := lim.Acquire(bulkCtx)
			if err != nil {
				t.Fatal(err)
			}
			acquired := make(chan func(error), 1)
			go func() {
				rel, err := lim.Acquire(bulkCtx)
				if err != nil {
					t.Errorf("queued bulk Acquire: %v", err)
					return
				}
				acquired <- rel
			}()
			synctest.Wait()
			// Let more than defaultLiveYieldGrace elapse while no live traffic is active.
			time.Sleep(2 * defaultLiveYieldGrace)
			synctest.Wait()

			// Now a long-lived live request starts, and the previously held bulk completes.
			lim.EnterLive()
			held(nil)
			synctest.Wait()
			if st := lim.Stats(); st.BulkWaiting != 1 || st.BulkInUse != 0 {
				t.Fatalf("expected queued waiter to yield initially to live, got %+v", st)
			}

			// After defaultLiveYieldGrace under live load, the shared floor timer
			// must wake the pre-existing waiter so it does not starve indefinitely.
			time.Sleep(defaultLiveYieldGrace)
			synctest.Wait()
			select {
			case rel := <-acquired:
				rel(nil)
			default:
				t.Fatal("waiter queued before live started starved indefinitely")
			}
			lim.LeaveLive()
			if st := lim.Stats(); st.BulkInUse != 0 || st.BulkWaiting != 0 || st.LiveActive != 0 {
				t.Fatalf("leaked accounting: %+v", st)
			}
		})
	})
}

// A configured high ceiling ramps past the default 32 in AdditiveStep
// increments and still yields every new bulk admission to live work.
func TestBulkLimiterHighCeilingKeepsLivePriority(t *testing.T) {
	lim := BulkLimiterFor(AIMDConfig{Min: 4, Initial: 32, Max: 128, RecoveryWindow: 8, AdditiveStep: 4})
	if lim == DefaultBulkLimiter() {
		t.Fatal("configured bounds returned the shared default limiter")
	}
	if BulkLimiterFor(AIMDConfig{}) != DefaultBulkLimiter() {
		t.Fatal("empty bounds must keep the shared default limiter")
	}
	if s := DefaultBulkLimiter().Stats(); s.Min != 4 || s.Limit != 8 || s.Max != 32 {
		t.Fatalf("default bounds changed: %+v", s)
	}
	for _, cfg := range []AIMDConfig{{Initial: 2}, {Max: 2}} {
		if s := NewBulkLimiter(cfg).Stats(); s.Min != 2 || s.Limit != 2 {
			t.Fatalf("default floor raised explicit bounds %+v: %+v", cfg, s)
		}
	}
	bulkCtx := WithClass(context.Background(), Bulk)
	for round := 0; lim.Limit() < 128; round++ {
		if round > 1000 {
			t.Fatalf("limit stuck at %d", lim.Limit())
		}
		held := make([]func(error), lim.Limit())
		for i := range held {
			rel, err := lim.Acquire(bulkCtx)
			if err != nil {
				t.Fatal(err)
			}
			held[i] = rel
		}
		if got := lim.Stats().BulkInUse; got != lim.Limit() {
			t.Fatalf("admitted %d of limit %d", got, lim.Limit())
		}
		before := lim.Limit()
		for _, rel := range held {
			rel(nil)
		}
		// Each window of 8 healthy completions adds 4, clamped at Max.
		if after := lim.Limit(); after <= before || (after != 128 && (after-before)%4 != 0) {
			t.Fatalf("limit %d -> %d, want +4 steps up to 128", before, after)
		}
	}
	lim.EnterLive()
	ctx, cancel := context.WithCancel(bulkCtx)
	acquired := make(chan error, 1)
	go func() {
		rel, err := lim.Acquire(ctx)
		if rel != nil {
			rel(nil)
		}
		acquired <- err
	}()
	waitUntil(t, time.Second, "bulk waiter", func() bool { return lim.Stats().BulkWaiting == 1 })
	select {
	case err := <-acquired:
		t.Fatalf("bulk admitted during live burst at ceiling 128: %v", err)
	default:
	}
	cancel()
	if err := <-acquired; !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting bulk err = %v, want canceled", err)
	}
	lim.LeaveLive()
	if s := lim.Stats(); s.BulkInUse != 0 || s.BulkWaiting != 0 {
		t.Fatalf("leaked slots: %+v", s)
	}
}

// Contended bulk admission at the default ceiling and a 128 ceiling; the
// wider ceiling admits more concurrent slow bulk work per process.
func BenchmarkBulkLimiterThroughput(b *testing.B) {
	for _, cfg := range []AIMDConfig{{}, {Min: 4, Initial: 128, Max: 128, RecoveryWindow: 8, AdditiveStep: 4}} {
		lim := NewBulkLimiter(cfg)
		b.Run(fmt.Sprintf("max=%d", lim.Stats().Max), func(b *testing.B) {
			ctx := WithClass(context.Background(), Bulk)
			b.SetParallelism(256 / max(1, runtime.GOMAXPROCS(0)))
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					rel, err := lim.Acquire(ctx)
					if err != nil {
						b.Error(err)
						return
					}
					time.Sleep(50 * time.Microsecond) // a downstream call
					rel(nil)
				}
			})
		})
	}
}

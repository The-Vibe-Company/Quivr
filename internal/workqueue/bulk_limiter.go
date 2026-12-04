package workqueue

import (
	"context"
	"maps"
	"sync"
	"time"
)

const (
	defaultLiveYieldGrace     = 500 * time.Millisecond
	pluginUnavailableCooldown = time.Second
)

type bulkWaiter struct {
	ch chan uint64
}

// BulkLimiterStats snapshots the state of a BulkLimiter.
type BulkLimiterStats struct {
	Limit                int
	Min                  int
	Max                  int
	BulkInUse            int
	BulkWaiting          int
	LiveActive           int
	Backoffs             map[Congestion]uint64
	DeriveBudgetExpiries uint64
}

// BulkLimiter is a process-wide AIMD concurrency controller for bulk workloads
// with live-over-bulk priority and anti-starvation floor protection.
//
// Active workqueue.Live traffic never blocks behind bulk work: calling
// EnterLive (or Acquire with a Live context) increments the active live count
// immediately and pauses new bulk acquisitions for short live bursts. Under
// sustained or continuously overlapping live traffic, BulkLimiter preserves a
// minimum bulk concurrency floor (AIMDConfig.Min, >= 1) so bulk/backfill
// workloads cannot starve indefinitely while live work continues unblocked.
// Already running bulk work finishes cleanly without deadlock, and waiting bulk
// callers honor ctx.Done() without leaking slots or goroutines.
type BulkLimiter struct {
	mu                   sync.Mutex
	aimd                 aimdController
	bulkInUse            int
	liveActive           int
	liveGen              uint64
	floorActive          bool
	floorTimer           *time.Timer
	unavailableTimer     *time.Timer
	liveYieldGrace       time.Duration
	waiters              []*bulkWaiter
	backoffs             map[Congestion]uint64
	deriveBudgetExpiries uint64
}

// NewBulkLimiter constructs an AIMD BulkLimiter with normalized bounds.
func NewBulkLimiter(cfg AIMDConfig) *BulkLimiter {
	return &BulkLimiter{
		aimd:           newAIMDController(cfg),
		liveYieldGrace: defaultLiveYieldGrace,
		backoffs: map[Congestion]uint64{
			ProviderThrottled: 0, PoolSaturated: 0, QueueSaturated: 0,
			DependencyTimeout: 0, DependencyUnavailable: 0,
		},
	}
}

var defaultBulkLimiter = NewBulkLimiter(AIMDConfig{})

// DefaultBulkLimiter returns the process-wide BulkLimiter shared across bulk
// ingestion and backfill workers. Its bounds are the AIMDConfig defaults
// (Min 4, Initial 8, Max 32).
func DefaultBulkLimiter() *BulkLimiter {
	return defaultBulkLimiter
}

// BulkLimiterFor returns the process-wide limiter for configured bounds: the
// shared DefaultBulkLimiter when cfg is empty, otherwise a new limiter that
// callers attach with WithBulkLimiter.
func BulkLimiterFor(cfg AIMDConfig) *BulkLimiter {
	if cfg == (AIMDConfig{}) {
		return DefaultBulkLimiter()
	}
	return NewBulkLimiter(cfg)
}

type bulkLimiterKey struct{}

// WithBulkLimiter attaches a BulkLimiter to ctx, overriding DefaultBulkLimiter
// for callers reading BulkLimiterFrom(ctx).
func WithBulkLimiter(ctx context.Context, l *BulkLimiter) context.Context {
	return context.WithValue(ctx, bulkLimiterKey{}, l)
}

// BulkLimiterFrom returns the BulkLimiter attached to ctx, or
// DefaultBulkLimiter when none is attached.
func BulkLimiterFrom(ctx context.Context) *BulkLimiter {
	if l, ok := ctx.Value(bulkLimiterKey{}).(*BulkLimiter); ok && l != nil {
		return l
	}
	return DefaultBulkLimiter()
}

// EnterLive marks a workqueue.Live request or batch as active. While live work
// is active, new bulk acquisitions yield initially and fall back to the minimum
// bulk concurrency floor under sustained or continuously overlapping live load.
func (l *BulkLimiter) EnterLive() {
	l.mu.Lock()
	if l.liveActive == 0 {
		l.liveGen++
		l.floorActive = false
		l.stopFloorTimerLocked()
	}
	l.liveActive++
	if len(l.waiters) > 0 {
		l.armFloorTimerLocked()
	}
	l.mu.Unlock()
}

// LeaveLive marks a workqueue.Live request or batch as finished and wakes
// waiting bulk callers once no live work remains active (or activates the
// minimum bulk floor if live requests are turning over continuously while
// keeping liveActive > 0).
func (l *BulkLimiter) LeaveLive() {
	l.mu.Lock()
	if l.liveActive > 0 {
		l.liveActive--
	}
	if l.liveActive == 0 {
		l.liveGen++
		l.floorActive = false
		l.stopFloorTimerLocked()
	} else if len(l.waiters) > 0 {
		// Live traffic is overlapping continuously (a live request finished
		// while another live request is already active); preserve the minimum
		// bulk floor so backfill/bulk workloads cannot starve.
		l.floorActive = true
		l.stopFloorTimerLocked()
	}
	l.wakeLocked()
	l.mu.Unlock()
}

// Acquire claims admission according to workqueue.Class(ctx).
//
// For workqueue.Live contexts, Acquire succeeds immediately (subject to
// ctx.Err()), calls EnterLive, and returns an idempotent release function that
// calls LeaveLive.
//
// For workqueue.Bulk contexts, Acquire yields to short bursts of live work and
// waits until an AIMD bulk slot is available (up to AIMDConfig.Limit when no
// live work is active, or up to the minimum bulk floor AIMDConfig.Min once
// sustained or continuously overlapping live load activates floor protection),
// or until ctx is done. The returned release function is idempotent and feeds
// its err argument into the AIMD controller gated by the congestion epoch
// captured at admission: outcomes from admissions made before the most recent
// backoff are ignored, so nil ramps up additively and IsSaturationError(err)
// halves the limit down to the floor at most once per congestion epoch (other
// errors leave the limit unchanged).
func (l *BulkLimiter) Acquire(ctx context.Context) (func(error), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if Class(ctx) != Bulk {
		l.EnterLive()
		var once sync.Once
		return func(error) {
			once.Do(l.LeaveLive)
		}, nil
	}

	l.mu.Lock()
	if err := ctx.Err(); err != nil {
		l.mu.Unlock()
		return nil, err
	}
	if l.bulkInUse < l.effectiveLimitLocked() && len(l.waiters) == 0 {
		l.bulkInUse++
		epoch := l.aimd.epoch
		l.mu.Unlock()
		return l.bulkReleaser(epoch), nil
	}
	w := &bulkWaiter{ch: make(chan uint64, 1)}
	l.waiters = append(l.waiters, w)
	if l.liveActive > 0 && !l.floorActive {
		l.armFloorTimerLocked()
	}
	l.mu.Unlock()

	select {
	case epoch := <-w.ch:
		if err := ctx.Err(); err != nil {
			l.releaseBulk(epoch, nil, false)
			return nil, err
		}
		return l.bulkReleaser(epoch), nil
	case <-ctx.Done():
		l.mu.Lock()
		if !l.removeWaiterLocked(w) {
			// A concurrent releaser, LeaveLive, or floor activation already
			// popped w and transferred a slot into w.ch; return that slot
			// immediately.
			l.releaseBulkLocked()
		}
		l.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (l *BulkLimiter) bulkReleaser(admittedEpoch uint64) func(error) {
	var once sync.Once
	return func(err error) {
		once.Do(func() {
			l.releaseBulk(admittedEpoch, err, true)
		})
	}
}

func (l *BulkLimiter) releaseBulk(admittedEpoch uint64, err error, recordOutcome bool) {
	l.mu.Lock()
	if recordOutcome {
		l.recordOutcomeLocked(admittedEpoch, err)
	}
	l.releaseBulkLocked()
	l.mu.Unlock()
}

func (l *BulkLimiter) releaseBulkLocked() {
	if l.bulkInUse > 0 {
		l.bulkInUse--
	}
	l.wakeLocked()
}

func (l *BulkLimiter) recordOutcomeLocked(admittedEpoch uint64, err error) {
	if err == nil {
		l.aimd.onSuccess(admittedEpoch)
		return
	}
	cause := congestionOf(err)
	if cause == "" || admittedEpoch != l.aimd.epoch {
		return
	}
	if isPluginUnavailable(err) && l.unavailableTimer == nil {
		// Even at the AIMD floor, fast failures need a pause before
		// releasing another wave of bulk work into the same outage.
		l.unavailableTimer = time.AfterFunc(pluginUnavailableCooldown, func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.unavailableTimer = nil
			l.wakeLocked()
		})
	}
	if _, known := l.backoffs[cause]; known {
		l.backoffs[cause]++
	}
	l.aimd.onBackoff(admittedEpoch)
}

// RecordOutcome feeds an explicit bulk completion outcome into the AIMD
// controller without releasing a slot.
func (l *BulkLimiter) RecordOutcome(err error) {
	l.mu.Lock()
	l.recordOutcomeLocked(l.aimd.epoch, err)
	l.wakeLocked()
	l.mu.Unlock()
}

// Limit returns the current AIMD bulk concurrency limit.
func (l *BulkLimiter) Limit() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.aimd.limit
}

// RecordDeriveBudgetExpiry counts an expired derive attempt independently of
// its receipt outcome, even when the receipt can proceed to normalization.
func (l *BulkLimiter) RecordDeriveBudgetExpiry() {
	l.mu.Lock()
	l.deriveBudgetExpiries++
	l.mu.Unlock()
}

// Stats returns a point-in-time snapshot of limiter state.
func (l *BulkLimiter) Stats() BulkLimiterStats {
	l.mu.Lock()
	defer l.mu.Unlock()
	return BulkLimiterStats{
		Limit:                l.aimd.limit,
		Min:                  l.aimd.min,
		Max:                  l.aimd.max,
		BulkInUse:            l.bulkInUse,
		BulkWaiting:          len(l.waiters),
		LiveActive:           l.liveActive,
		Backoffs:             maps.Clone(l.backoffs),
		DeriveBudgetExpiries: l.deriveBudgetExpiries,
	}
}

func (l *BulkLimiter) removeWaiterLocked(target *bulkWaiter) bool {
	for i, w := range l.waiters {
		if w == target {
			copy(l.waiters[i:], l.waiters[i+1:])
			l.waiters[len(l.waiters)-1] = nil
			l.waiters = l.waiters[:len(l.waiters)-1]
			if len(l.waiters) == 0 {
				l.waiters = nil
				l.stopFloorTimerLocked()
			}
			return true
		}
	}
	return false
}

func (l *BulkLimiter) stopFloorTimerLocked() {
	if l.floorTimer != nil {
		l.floorTimer.Stop()
		l.floorTimer = nil
	}
}

func (l *BulkLimiter) armFloorTimerLocked() {
	if l.floorTimer != nil || l.floorActive || l.liveActive == 0 || l.liveYieldGrace <= 0 {
		return
	}
	gen := l.liveGen
	l.floorTimer = time.AfterFunc(l.liveYieldGrace, func() {
		l.mu.Lock()
		if l.liveActive > 0 && l.liveGen == gen {
			l.floorTimer = nil
			if len(l.waiters) > 0 {
				l.floorActive = true
				l.wakeLocked()
			}
		}
		l.mu.Unlock()
	})
}

func (l *BulkLimiter) effectiveLimitLocked() int {
	if l.unavailableTimer != nil {
		return 0
	}
	if l.liveActive == 0 {
		return l.aimd.limit
	}
	if l.floorActive {
		return min(l.aimd.limit, l.aimd.min)
	}
	return 0
}

func (l *BulkLimiter) wakeLocked() {
	limit := l.effectiveLimitLocked()
	for l.bulkInUse < limit && len(l.waiters) > 0 {
		w := l.waiters[0]
		l.waiters[0] = nil
		l.waiters = l.waiters[1:]
		if len(l.waiters) == 0 {
			l.waiters = nil
			l.stopFloorTimerLocked()
		}
		l.bulkInUse++
		w.ch <- l.aimd.epoch
	}
}

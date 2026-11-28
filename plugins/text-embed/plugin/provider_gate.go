package plugin

import (
	"context"
	"sync"
	"time"
)

const (
	aimdRecoveryWindow            = 16
	maxConsecutiveQueryAdmissions = 4
)

type gateWaiter struct {
	ch chan struct{}
}

// providerGate shares admission, bounded query-first priority scheduling, AIMD
// concurrency control, and throttling across document/query calls in one
// plugin process. Already outstanding calls may finish after a 429/5xx.
type providerGate struct {
	mu                 sync.Mutex
	maxLimit           int
	limit              int
	inFlight           int
	healthyStreak      int
	consecutiveQueries int
	queryWaiters       []*gateWaiter
	docWaiters         []*gateWaiter
	blockedUntil       time.Time
}

func newProviderGate(maxConcurrent int) *providerGate {
	if maxConcurrent < 1 {
		maxConcurrent = 1
	}
	return &providerGate{
		maxLimit: maxConcurrent,
		limit:    maxConcurrent,
	}
}

func (g *providerGate) waitThrottle(ctx context.Context) error {
	for {
		g.mu.Lock()
		delay := time.Until(g.blockedUntil)
		g.mu.Unlock()
		if delay <= 0 {
			return nil
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (g *providerGate) acquire(ctx context.Context, mode string) error {
	isQuery := mode == "query"
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Wait out any shared Retry-After fence before claiming an inFlight
		// slot so queries can preempt document work as soon as capacity opens.
		if err := g.waitThrottle(ctx); err != nil {
			return err
		}
		g.mu.Lock()
		if g.maxLimit < 1 {
			g.maxLimit = 1
			g.limit = 1
		}
		if time.Until(g.blockedUntil) > 0 {
			g.mu.Unlock()
			continue
		}
		if g.inFlight < g.limit && len(g.queryWaiters) == 0 && len(g.docWaiters) == 0 {
			g.inFlight++
			g.consecutiveQueries = 0
			g.mu.Unlock()
			return nil
		}
		w := &gateWaiter{ch: make(chan struct{}, 1)}
		if isQuery {
			g.queryWaiters = append(g.queryWaiters, w)
		} else {
			g.docWaiters = append(g.docWaiters, w)
		}
		g.mu.Unlock()
		select {
		case <-w.ch:
			if err := ctx.Err(); err != nil {
				g.release()
				return err
			}
			// If a shared Retry-After fence became active while queued,
			// release the slot and wait outside capacity admission.
			g.mu.Lock()
			throttled := time.Until(g.blockedUntil) > 0
			g.mu.Unlock()
			if throttled {
				g.release()
				continue
			}
			return nil
		case <-ctx.Done():
			g.mu.Lock()
			if !g.removeWaiterLocked(w, isQuery) {
				// A releaser already popped w and transferred a slot to w.ch.
				g.releaseLocked()
			}
			g.mu.Unlock()
			return ctx.Err()
		}
	}
}

func (g *providerGate) removeWaiterLocked(target *gateWaiter, isQuery bool) bool {
	queue := &g.docWaiters
	if isQuery {
		queue = &g.queryWaiters
	}
	s := *queue
	for idx, w := range s {
		if w == target {
			copy(s[idx:], s[idx+1:])
			s[len(s)-1] = nil
			s = s[:len(s)-1]
			if len(s) == 0 {
				s = nil
			}
			*queue = s
			return true
		}
	}
	return false
}

func (g *providerGate) release() {
	g.mu.Lock()
	g.releaseLocked()
	g.mu.Unlock()
}

func (g *providerGate) releaseLocked() {
	if g.inFlight > 0 {
		g.inFlight--
	}
	g.wakeLocked()
}

func (g *providerGate) wakeLocked() {
	for g.inFlight < g.limit {
		var w *gateWaiter
		pickQuery := len(g.queryWaiters) > 0 && (len(g.docWaiters) == 0 || g.consecutiveQueries < maxConsecutiveQueryAdmissions)
		if pickQuery {
			w = g.queryWaiters[0]
			g.queryWaiters[0] = nil
			g.queryWaiters = g.queryWaiters[1:]
			if len(g.queryWaiters) == 0 {
				g.queryWaiters = nil
			}
			if len(g.docWaiters) > 0 {
				g.consecutiveQueries++
			} else {
				g.consecutiveQueries = 0
			}
		} else if len(g.docWaiters) > 0 {
			w = g.docWaiters[0]
			g.docWaiters[0] = nil
			g.docWaiters = g.docWaiters[1:]
			if len(g.docWaiters) == 0 {
				g.docWaiters = nil
			}
			g.consecutiveQueries = 0
		} else {
			break
		}
		g.inFlight++
		w.ch <- struct{}{}
	}
}

func (g *providerGate) onSuccess() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.maxLimit < 1 {
		g.maxLimit = 1
		g.limit = 1
	}
	if g.limit >= g.maxLimit {
		g.healthyStreak = 0
		return
	}
	g.healthyStreak++
	if g.healthyStreak >= aimdRecoveryWindow {
		g.healthyStreak = 0
		g.limit = min(g.maxLimit, g.limit+1)
		g.wakeLocked()
	}
}

func (g *providerGate) onBackoff() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.maxLimit < 1 {
		g.maxLimit = 1
		g.limit = 1
	}
	g.healthyStreak = 0
	g.limit = max(1, g.limit/2)
}

func (g *providerGate) throttle(delay time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	until := time.Now().Add(delay)
	if until.After(g.blockedUntil) {
		g.blockedUntil = until
	}
}

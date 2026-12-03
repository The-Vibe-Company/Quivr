package workqueue

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

const (
	defaultAIMDMin            = 1
	defaultAIMDInitial        = 8
	defaultAIMDMax            = 32
	defaultAIMDRecoveryWindow = 16
	defaultAIMDAdditiveStep   = 1

	// MaxAIMDBound caps every configurable AIMD bound, matching the worker
	// slot ceiling.
	MaxAIMDBound = 1024
)

// AIMDConfig bounds additive-increase / multiplicative-decrease concurrency
// adaptation for bulk workloads.
//
// Zero fields select their defaults. The JSON keys are the deployment
// contract of worker.bulk_limiter.
type AIMDConfig struct {
	// Min is the concurrency floor (>= 1; default 1). It is also the bulk
	// concurrency kept under sustained live traffic.
	Min int `json:"min"`
	// Initial is the starting concurrency (default 8, clamped to [Min, Max]).
	Initial int `json:"initial"`
	// Max is the concurrency ceiling (>= Min; default 32).
	Max int `json:"max"`
	// RecoveryWindow is the number of consecutive healthy completions required
	// before increasing concurrency by AdditiveStep (default 16).
	RecoveryWindow int `json:"recovery_window"`
	// AdditiveStep is the additive concurrency increase per RecoveryWindow
	// (default 1).
	AdditiveStep int `json:"additive_step"`
}

// Validate refuses negative or oversized bounds and explicit bounds that
// contradict each other. Zero fields are valid and select defaults.
func (c AIMDConfig) Validate() error {
	for _, f := range []struct {
		name string
		n    int
	}{{"min", c.Min}, {"initial", c.Initial}, {"max", c.Max}, {"recovery_window", c.RecoveryWindow}, {"additive_step", c.AdditiveStep}} {
		if f.n < 0 || f.n > MaxAIMDBound {
			return fmt.Errorf("worker.bulk_limiter.%s must be between 0 and %d (zero selects the default)", f.name, MaxAIMDBound)
		}
	}
	if c.Max > 0 && c.Min > c.Max {
		return fmt.Errorf("worker.bulk_limiter.min must not exceed max")
	}
	if c.Max > 0 && c.Initial > c.Max {
		return fmt.Errorf("worker.bulk_limiter.initial must not exceed max")
	}
	if c.Initial > 0 && c.Min > c.Initial {
		return fmt.Errorf("worker.bulk_limiter.min must not exceed initial")
	}
	return nil
}

// Resolve returns a normalized AIMDConfig with all bounds clamped to safe
// positive values.
func (c AIMDConfig) Resolve() AIMDConfig {
	if c.Min < 1 {
		c.Min = defaultAIMDMin
	}
	if c.Max <= 0 {
		c.Max = defaultAIMDMax
	}
	if c.Max < c.Min {
		c.Max = c.Min
	}
	if c.Initial <= 0 {
		c.Initial = min(defaultAIMDInitial, c.Max)
	}
	if c.Initial < c.Min {
		c.Initial = c.Min
	}
	if c.Initial > c.Max {
		c.Initial = c.Max
	}
	if c.RecoveryWindow <= 0 {
		c.RecoveryWindow = defaultAIMDRecoveryWindow
	}
	if c.AdditiveStep <= 0 {
		c.AdditiveStep = defaultAIMDAdditiveStep
	}
	return c
}

// aimdController tracks concurrency limits under additive increase and
// multiplicative decrease (halving at most once per congestion epoch down to a
// floor >= 1). Callers must serialize access.
type aimdController struct {
	min            int
	max            int
	limit          int
	recoveryWindow int
	additiveStep   int
	healthyStreak  int
	epoch          uint64
}

func newAIMDController(cfg AIMDConfig) aimdController {
	cfg = cfg.Resolve()
	return aimdController{
		min:            cfg.Min,
		max:            cfg.Max,
		limit:          cfg.Initial,
		recoveryWindow: cfg.RecoveryWindow,
		additiveStep:   cfg.AdditiveStep,
	}
}

func (a *aimdController) onSuccess(admittedEpoch uint64) (int, bool) {
	if admittedEpoch != a.epoch {
		return a.limit, false
	}
	if a.limit >= a.max {
		a.healthyStreak = 0
		return a.limit, false
	}
	a.healthyStreak++
	if a.healthyStreak < a.recoveryWindow {
		return a.limit, false
	}
	a.healthyStreak = 0
	var next int
	if a.max-a.limit <= a.additiveStep {
		next = a.max
	} else {
		next = a.limit + a.additiveStep
	}
	increased := next > a.limit
	a.limit = next
	return a.limit, increased
}

func (a *aimdController) onBackoff(admittedEpoch uint64) (int, bool) {
	if admittedEpoch != a.epoch {
		return a.limit, false
	}
	a.epoch++
	a.healthyStreak = 0
	next := max(a.min, a.limit/2)
	decreased := next < a.limit
	a.limit = next
	return a.limit, decreased
}

// IsSaturationError reports whether err represents a retryable downstream
// saturation signal (HTTP 429, HTTP 503, provider_unavailable, overload,
// rate limit, plugin unavailability, or deadline exceeded) that triggers AIMD
// multiplicative backoff. Caller cancellation (context.Canceled) and
// non-retryable errors return false.
func IsSaturationError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || isPluginUnavailable(err) {
		return true
	}
	var timeoutErr interface{ Timeout() bool }
	if errors.As(err, &timeoutErr) && timeoutErr.Timeout() {
		return true
	}
	var statusErr interface{ HTTPStatus() int }
	if errors.As(err, &statusErr) {
		if code := statusErr.HTTPStatus(); code == 429 || code == 503 {
			return true
		}
	}
	var httpStatusCodeErr interface{ HTTPStatusCode() int }
	if errors.As(err, &httpStatusCodeErr) {
		if code := httpStatusCodeErr.HTTPStatusCode(); code == 429 || code == 503 {
			return true
		}
	}
	var statusCodeErr interface{ StatusCode() int }
	if errors.As(err, &statusCodeErr) {
		if code := statusCodeErr.StatusCode(); code == 429 || code == 503 {
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "retryable=false") {
		return false
	}
	for _, token := range []string{
		"http 429",
		"status 429",
		"429 too many requests",
		"too many requests",
		"http 503",
		"status 503",
		"503 service unavailable",
		"service unavailable",
		"provider_unavailable",
		"plugin_deadline",
		"deadline exceeded",
		"overload",
		"rate_limit",
		"rate limit",
		"resource exhausted",
		"resourceexhausted",
	} {
		if strings.Contains(msg, token) {
			return true
		}
	}
	return false
}

// The marker lets the queue recognize a plugin outage without depending on
// plugin packages, which themselves use the queue.
func isPluginUnavailable(err error) bool {
	var unavailable interface{ PluginUnavailable() }
	return errors.As(err, &unavailable)
}

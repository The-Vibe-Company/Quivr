package app

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/plugins/devhost"
)

const (
	sidecarProbeInterval = 2 * time.Second
	sidecarProbeTimeout  = time.Second
	sidecarRestartAfter  = 3
)

type sidecarReadiness struct {
	live       *plugins.Live
	configured *plugins.PinSet
	latest     atomic.Pointer[sidecarCheck]
}

type sidecarCheck struct {
	plan     *plugins.PinSet
	mismatch map[*plugins.Pin]int
}

func (s *sidecarReadiness) ready() error {
	result := s.latest.Load()
	if result == nil || result.plan != s.live.Set() {
		return errors.New("checking local plugin discovery")
	}
	if len(result.mismatch) > 0 {
		return errors.New("local plugin discovery is incompatible with the active plan")
	}
	return nil
}

// poll checks the active pins directly so positive invocation-cache entries
// cannot mask a stale sidecar. Roles can share a plan listing sidecars that
// only run on another role, so a missing listener alone is not a mismatch.
func (s *sidecarReadiness) poll(ctx context.Context) *plugins.Pin {
	plan := s.live.Set()
	check := &sidecarCheck{plan: plan, mismatch: map[*plugins.Pin]int{}}
	previous := s.latest.Load()
	ctx, cancel := context.WithTimeout(ctx, sidecarProbeTimeout)
	defer cancel()
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, pin := range plan.Pins() {
		u, err := url.Parse(pin.Endpoint)
		if err != nil || !plugins.IsLoopbackHost(u.Hostname()) {
			continue
		}
		wg.Go(func() {
			observed, mismatch := checkSidecarDiscovery(ctx, pin)
			count := 0
			if previous != nil && previous.plan == plan {
				count = previous.mismatch[pin]
			}
			switch {
			case mismatch:
				count = max(count, 0) + 1
			case observed:
				count = 0
			case count > 0:
				// Keep the probe unready until a good response. Require
				// fresh consecutive mismatches before requesting a restart.
				count = -1
			}
			if count != 0 {
				mu.Lock()
				check.mismatch[pin] = count
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if s.live.Set() != plan {
		return nil
	}
	s.latest.Store(check)
	for _, pin := range s.configured.Pins() {
		for livePin, count := range check.mismatch {
			// Restarting can reload the configured digest. When the plan
			// itself differs from configuration, wait for rollout instead.
			if count >= sidecarRestartAfter && livePin.Endpoint == pin.Endpoint && livePin.ManifestDigest == pin.ManifestDigest {
				return livePin
			}
		}
	}
	return nil
}

func checkSidecarDiscovery(ctx context.Context, pin *plugins.Pin) (observed, mismatch bool) {
	signed, err := plugins.SigningContext(ctx, pin)
	if err != nil {
		return false, false
	}
	_, issues, err := devhost.Discover(signed, pin.Endpoint, pin.Report())
	for _, issue := range issues {
		// A non-200 response has no discovery document. A document with
		// validation issues is incompatible even when its digest matches.
		if issue.Code != devhost.CodeDiscoveryMismatch || issue.Path != "" {
			return true, true
		}
	}
	return err == nil && len(issues) == 0, false
}

func (s *sidecarReadiness) run(ctx context.Context, failures chan<- error) {
	ticker := time.NewTicker(sidecarProbeInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if pin := s.poll(ctx); pin != nil {
			// Packaged entrypoints supervise the engine and sidecars as a
			// group. Exiting through Run's drain path recycles that group.
			select {
			case failures <- fmt.Errorf("restart required: local plugin %s serves incompatible discovery", pin.Manifest.ID):
			case <-ctx.Done():
			}
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

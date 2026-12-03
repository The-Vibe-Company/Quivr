package workqueue_test

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
)

func TestPluginOutagePausesBulkAtFloorWithoutDelayingLive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := workqueue.NewBulkLimiter(workqueue.AIMDConfig{Min: 1, Initial: 1, Max: 1})
		bulk := workqueue.WithClass(t.Context(), workqueue.Bulk)
		release, err := limiter.Acquire(bulk)
		if err != nil {
			t.Fatal(err)
		}
		release(fmt.Errorf("derive: %w", plugins.ErrUnavailable))

		// The normal priority path can still admit live work immediately.
		started := time.Now()
		live, err := limiter.Acquire(workqueue.WithClass(t.Context(), workqueue.Live))
		if err != nil || !time.Now().Equal(started) {
			t.Fatalf("live admission during bulk cooldown took %v, err=%v", time.Since(started), err)
		}
		live(nil)

		canceled, cancel := context.WithTimeout(bulk, 500*time.Millisecond)
		defer cancel()
		if admitted, err := limiter.Acquire(canceled); err != context.DeadlineExceeded {
			if admitted != nil {
				admitted(nil)
			}
			t.Fatalf("bulk work crossed the cooldown early: %v", err)
		}
		recovered, err := limiter.Acquire(bulk)
		if err != nil || time.Since(started) != time.Second {
			t.Fatalf("bulk admission after recovery took %v, err=%v", time.Since(started), err)
		}
		recovered(nil)
	})
}

package temporal

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

// Owns rebuild pacing under rebuild-no-step-sleep: a new run starts the next
// page at once after Version work and waits only after an idle step, while a
// run recorded before the change keeps the legacy step and its 200ms timers.
// Recorded histories of both versions replay in TestBackgroundWorkflowReplaysHistories.
func TestRebuildWorkflowWaitsOnlyAfterIdleSteps(t *testing.T) {
	in := RebuildInput{Organization: "org_a", OperationID: "operation_1"}
	for _, tc := range []struct {
		name    string
		version workflow.Version
		want    []time.Duration
	}{
		{"new run", 1, []time.Duration{200 * time.Millisecond}},
		{"recorded before the change", workflow.DefaultVersion, []time.Duration{200 * time.Millisecond, 200 * time.Millisecond, 200 * time.Millisecond}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestWorkflowEnvironment()
			env.OnGetVersion("rebuild-no-step-sleep", workflow.DefaultVersion, 1).Return(tc.version)
			// Two pages of Version work, one idle step, then activation.
			steps := []retrieval.RebuildProgress{{}, {}, {Wait: retrieval.RebuildIdleWait}, {Done: true}}
			calls := map[string]int{}
			env.RegisterActivityWithOptions(func(context.Context, RebuildInput) (retrieval.RebuildProgress, error) {
				p := steps[calls[rebuildStep]]
				calls[rebuildStep]++
				return p, nil
			}, activity.RegisterOptions{Name: rebuildStep})
			env.RegisterActivityWithOptions(func(context.Context, RebuildInput) (bool, error) {
				done := steps[calls[rebuildLegacyStep]].Done
				calls[rebuildLegacyStep]++
				return done, nil
			}, activity.RegisterOptions{Name: rebuildLegacyStep})
			var timers []time.Duration
			env.SetOnTimerScheduledListener(func(_ string, d time.Duration) { timers = append(timers, d) })
			env.ExecuteWorkflow(rebuildWorkflow, in)
			if err := env.GetWorkflowError(); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(timers, tc.want) {
				t.Fatalf("timers %v, want %v", timers, tc.want)
			}
			legacy := tc.version == workflow.DefaultVersion
			if calls[rebuildLegacyStep]+calls[rebuildStep] != len(steps) || (calls[rebuildLegacyStep] > 0) != legacy {
				t.Fatalf("step calls %v, legacy=%v", calls, legacy)
			}
		})
	}
}

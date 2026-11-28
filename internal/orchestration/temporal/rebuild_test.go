package temporal

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

// rebuildEvents records rebuild step calls and workflow timers in order.
type rebuildEvents struct {
	steps  []retrieval.RebuildProgress
	calls  int
	events []string
}

func (e *rebuildEvents) register(env *testsuite.TestWorkflowEnvironment) {
	env.RegisterActivityWithOptions(func(context.Context, RebuildInput) (retrieval.RebuildProgress, error) {
		p := e.next(rebuildStep)
		return p, nil
	}, activity.RegisterOptions{Name: rebuildStep})
	env.RegisterActivityWithOptions(func(context.Context, RebuildInput) (bool, error) {
		return e.next(rebuildLegacyStep).Done, nil
	}, activity.RegisterOptions{Name: rebuildLegacyStep})
	env.SetOnTimerScheduledListener(func(_ string, d time.Duration) { e.events = append(e.events, "timer "+d.String()) })
}

// next returns the scripted progress of the next step; past the script every
// step is a productive page.
func (e *rebuildEvents) next(name string) retrieval.RebuildProgress {
	p := retrieval.RebuildProgress{}
	if e.calls < len(e.steps) {
		p = e.steps[e.calls]
	}
	e.calls++
	kind := "page"
	switch {
	case p.Done:
		kind = "activation"
	case p.Wait > 0:
		kind = "idle"
	}
	e.events = append(e.events, name+" "+kind)
	return p
}

// Owns rebuild pacing under rebuild-no-step-sleep: a new run starts the next
// page at once after Version work and waits only right after an idle step,
// while a run recorded before the change keeps the legacy step and its 200ms
// timer after every unfinished step. Recorded histories of both versions,
// including a run continued as new, replay in TestBackgroundWorkflowReplaysHistories.
func TestRebuildWorkflowWaitsOnlyAfterIdleSteps(t *testing.T) {
	in := RebuildInput{Organization: "org_a", OperationID: "operation_1"}
	// Two pages of Version work, one idle step, another page, then activation.
	steps := []retrieval.RebuildProgress{{}, {}, {Wait: retrieval.RebuildIdleWait}, {}, {Done: true}}
	for _, tc := range []struct {
		name    string
		version workflow.Version
		want    []string
	}{
		{"new run", 1, []string{
			rebuildStep + " page", rebuildStep + " page", rebuildStep + " idle", "timer 200ms", rebuildStep + " page", rebuildStep + " activation"}},
		{"recorded before the change", workflow.DefaultVersion, []string{
			rebuildLegacyStep + " page", "timer 200ms", rebuildLegacyStep + " page", "timer 200ms", rebuildLegacyStep + " idle", "timer 200ms",
			rebuildLegacyStep + " page", "timer 200ms", rebuildLegacyStep + " activation"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestWorkflowEnvironment()
			env.OnGetVersion("rebuild-no-step-sleep", workflow.DefaultVersion, 1).Return(tc.version)
			e := &rebuildEvents{steps: steps}
			e.register(env)
			env.ExecuteWorkflow(rebuildWorkflow, in)
			if err := env.GetWorkflowError(); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(e.events, tc.want) {
				t.Fatalf("events %q, want %q", e.events, tc.want)
			}
		})
	}
}

// A new run records its own rebuild-no-step-sleep marker, so a run continued
// as new after 400 pages keeps the unpaced step without carrying the version
// in its input. rebuild-no-step-sleep-continued.json.gz is such a continued run
// recorded by a Temporal server.
func TestRebuildContinuationKeepsNoStepSleep(t *testing.T) {
	in := RebuildInput{Organization: "org_a", OperationID: "operation_1"}
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	first := &rebuildEvents{}
	first.register(env)
	env.ExecuteWorkflow(rebuildWorkflow, in)
	var continuation *workflow.ContinueAsNewError
	if !errors.As(env.GetWorkflowError(), &continuation) {
		t.Fatalf("continuation error=%v", env.GetWorkflowError())
	}
	want := slices.Repeat([]string{rebuildStep + " page"}, operationRounds)
	if !slices.Equal(first.events, want) {
		t.Fatalf("first run: %d events %q..., want %d unpaced pages", len(first.events), first.events[:min(len(first.events), 3)], operationRounds)
	}
	var resumed RebuildInput
	if err := converter.GetDefaultDataConverter().FromPayloads(continuation.Input, &resumed); err != nil || resumed != in {
		t.Fatalf("continued input %+v %v", resumed, err)
	}
	env = suite.NewTestWorkflowEnvironment()
	next := &rebuildEvents{steps: []retrieval.RebuildProgress{{}, {Wait: retrieval.RebuildIdleWait}, {Done: true}}}
	next.register(env)
	env.ExecuteWorkflow(rebuildWorkflow, resumed)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	if want := []string{rebuildStep + " page", rebuildStep + " idle", "timer 200ms", rebuildStep + " activation"}; !slices.Equal(next.events, want) {
		t.Fatalf("continued run events %q, want %q", next.events, want)
	}
}

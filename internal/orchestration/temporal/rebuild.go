package temporal

import (
	"context"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/retrieval"

	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

const rebuildWorkflowName = "projection-rebuild-v1"

// RebuildInput carries only stable identifiers; Operation state lives in PostgreSQL.
type RebuildInput struct {
	Organization string
	OperationID  string
}

// Histories recorded before rebuild-no-step-sleep wait 200ms after every
// unfinished step and decode the legacy step's boolean result.
const (
	rebuildLegacyStep     = "rebuild-projection-step"
	rebuildStep           = "rebuild-projection-step-v2"
	rebuildLegacyStepWait = 200 * time.Millisecond
)

func rebuildWorkflow(ctx workflow.Context, in RebuildInput) error {
	ctx = backgroundContext(ctx, rebuildWorkflowName)
	// Version 1 starts the next page at once after Version work, and waits
	// only after a step that found none. Earlier runs keep their timers.
	legacy := workflow.GetVersion(ctx, "rebuild-no-step-sleep", workflow.DefaultVersion, 1) == workflow.DefaultVersion
	return operationWorkflow(ctx, workflowStep(func(ctx workflow.Context) (StepProgress, error) {
		if legacy {
			var done bool
			err := workflow.ExecuteActivity(ctx, rebuildLegacyStep, in).Get(ctx, &done)
			return StepProgress{Done: done, Wait: rebuildLegacyStepWait}, err
		}
		var progress retrieval.RebuildProgress
		err := workflow.ExecuteActivity(ctx, rebuildStep, in).Get(ctx, &progress)
		return StepProgress{Done: progress.Done, Wait: progress.Wait}, err
	}), rebuildWorkflowName, in)
}

func registerRebuild(w worker.Worker, rebuilder retrieval.Rebuilder, pins Pinner) {
	w.RegisterWorkflowWithOptions(rebuildWorkflow, workflow.RegisterOptions{Name: rebuildWorkflowName})
	// Runs started before rebuild-no-step-sleep still schedule the legacy step.
	registerOperationStep(w, rebuildLegacyStep, pins, func(ctx context.Context, in RebuildInput) (bool, error) {
		return rebuilder.Step(ctx, in.Organization, in.OperationID)
	}, func(done bool) bool { return done })
	registerOperationStep(w, rebuildStep, pins, func(ctx context.Context, in RebuildInput) (retrieval.RebuildProgress, error) {
		return rebuilder.Advance(ctx, in.Organization, in.OperationID)
	}, func(p retrieval.RebuildProgress) bool { return p.Done })
}

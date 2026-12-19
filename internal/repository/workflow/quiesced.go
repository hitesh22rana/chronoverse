package workflow

import (
	"context"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hitesh22rana/chronoverse/internal/pkg/alertdispatch"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

// alertDispatcherFor returns this repository's bounded asynchronous
// alert dispatcher (32 concurrent, 5s per attempt), created lazily so
// literal-constructed repositories in tests each get their own — a
// package-global dispatcher would be shared across parallel tests and
// synctest bubbles.
func (r *Repository) alertDispatcherFor() *alertdispatch.Dispatcher {
	r.alertDispatcherOnce.Do(func() {
		r.alertDispatcher = alertdispatch.New(32, 5*time.Second)
	})
	return r.alertDispatcher
}

// recordScheduleQuiesced persists authoritative quiescence for the
// workflow's current generation. Already-recorded state is left alone.
// A failure is returned so the Kafka record retries: the dashboard state
// must not depend on the best-effort notification landing.
func (r *Repository) recordScheduleQuiesced(ctx context.Context, workflow workflowLifecycleMetadata) error {
	if workflow.GetScheduleQuiescedAt() != "" {
		return nil
	}
	if r.svc == nil || r.svc.Workflows == nil {
		return status.Error(codes.FailedPrecondition, "workflows service is not configured")
	}
	_, err := r.svc.Workflows.SetWorkflowScheduleQuiesced(ctx, &workflowspb.SetWorkflowScheduleQuiescedRequest{
		Id:         workflow.GetId(),
		UserId:     workflow.GetUserId(),
		Generation: workflow.GetGeneration(),
		Quiesced:   true,
	})
	return err
}

// clearScheduleQuiesced clears recorded quiescence after automatic
// scheduling is re-established for the current generation.
func (r *Repository) clearScheduleQuiesced(ctx context.Context, workflow workflowLifecycleMetadata) error {
	if workflow.GetScheduleQuiescedAt() == "" {
		return nil
	}
	if r.svc == nil || r.svc.Workflows == nil {
		return status.Error(codes.FailedPrecondition, "workflows service is not configured")
	}
	_, err := r.svc.Workflows.SetWorkflowScheduleQuiesced(ctx, &workflowspb.SetWorkflowScheduleQuiescedRequest{
		Id:         workflow.GetId(),
		UserId:     workflow.GetUserId(),
		Generation: workflow.GetGeneration(),
		Quiesced:   false,
	})
	return err
}

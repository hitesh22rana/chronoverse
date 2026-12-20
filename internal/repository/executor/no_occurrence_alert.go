package executor

import (
	"context"
	"time"

	"github.com/hitesh22rana/chronoverse/internal/pkg/alertdispatch"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/nooccurrencealert"
	notificationspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/notifications"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

// noOccurrenceAlertTitle is the shared user-visible alert title.
const noOccurrenceAlertTitle = nooccurrencealert.Title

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

// workflowsClient and notificationsClient extract the configured
// clients nil-safely: a literal-constructed repository may carry no
// Services at all.
func (r *Repository) workflowsClient() workflowspb.WorkflowsServiceClient {
	if r.svc == nil {
		return nil
	}
	return r.svc.Workflows
}

func (r *Repository) notificationsClient() notificationspb.NotificationsServiceClient {
	if r.svc == nil {
		return nil
	}
	return r.svc.Notifications
}

// recordScheduleQuiesced records quiescence for the generation that
// could not schedule a successor, under this job's deterministic
// successor-scheduling identity. See nooccurrencealert.Record.
func (r *Repository) recordScheduleQuiesced(
	ctx context.Context,
	jobID string,
	workflow *workflowspb.GetWorkflowMetadataResponse,
	generation int64,
) (bool, error) {
	return nooccurrencealert.Record(
		ctx,
		r.workflowsClient(),
		workflow.GetId(),
		workflow.GetUserId(),
		generation,
		idempotency.AutomaticScheduleEventKey("job:"+idempotency.CanonicalUUIDText(jobID)),
	)
}

// alertNoOccurrenceSchedule records authoritative quiescence, then
// dispatches the best-effort user alert asynchronously under this
// job's deterministic identity, so a claim retry deduplicates instead
// of alerting twice and the current job executes regardless. See
// nooccurrencealert.Alert.
func (r *Repository) alertNoOccurrenceSchedule(
	ctx context.Context,
	jobID string,
	workflow *workflowspb.GetWorkflowMetadataResponse,
	generation int64,
) error {
	occurrenceKey := "job:" + idempotency.CanonicalUUIDText(jobID)
	return nooccurrencealert.Alert(ctx, &nooccurrencealert.Params{
		Workflows:     r.workflowsClient(),
		Notifications: r.notificationsClient(),
		Dispatcher:    r.alertDispatcherFor,
		Workflow:      workflow,
		Generation:    generation,
		Site:          "executor.schedule_next_automatic_job",
		JobID:         jobID,
		SchedulingKey: idempotency.AutomaticScheduleEventKey(occurrenceKey),
		OccurrenceKey: occurrenceKey,
	})
}

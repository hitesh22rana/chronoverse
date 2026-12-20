package workflow

import (
	"context"
	"time"

	"github.com/hitesh22rana/chronoverse/internal/pkg/alertdispatch"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/nooccurrencealert"
	notificationspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/notifications"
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

// recordScheduleQuiesced records quiescence for the workflow's
// current generation under this event's deterministic
// automatic-scheduling identity. See nooccurrencealert.Record.
func (r *Repository) recordScheduleQuiesced(
	ctx context.Context,
	workflow workflowLifecycleMetadata,
	schedulingKey string,
) (bool, error) {
	return nooccurrencealert.Record(
		ctx,
		r.workflowsClient(),
		workflow.GetId(),
		workflow.GetUserId(),
		workflow.GetGeneration(),
		schedulingKey,
	)
}

// alertNoOccurrenceSchedule records authoritative quiescence for the
// current generation, then dispatches the best-effort user alert
// asynchronously under the event's deterministic key, off the
// scheduling path, so a slow or hung notifications service cannot
// delay this or later records on the partition. See
// nooccurrencealert.Alert.
func (r *Repository) alertNoOccurrenceSchedule(
	ctx context.Context,
	workflow workflowLifecycleMetadata,
	site, occurrenceKey string,
	cause error,
) error {
	return nooccurrencealert.Alert(ctx, &nooccurrencealert.Params{
		Workflows:     r.workflowsClient(),
		Notifications: r.notificationsClient(),
		Dispatcher:    r.alertDispatcherFor,
		Workflow:      workflow,
		Generation:    workflow.GetGeneration(),
		Site:          site,
		SchedulingKey: idempotency.AutomaticScheduleEventKey(occurrenceKey),
		OccurrenceKey: occurrenceKey,
		Cause:         cause,
	})
}

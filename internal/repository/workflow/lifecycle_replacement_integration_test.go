//nolint:testpackage // Integration tests drive the unexported worker record handler against real repositories.
package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel"
	"google.golang.org/grpc"

	jobsmodel "github.com/hitesh22rana/chronoverse/internal/model/jobs"
	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/commandidempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	kafkapkg "github.com/hitesh22rana/chronoverse/internal/pkg/kafka"
	"github.com/hitesh22rana/chronoverse/internal/pkg/postgres"
	jobsrepo "github.com/hitesh22rana/chronoverse/internal/repository/jobs"
	jobspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/jobs"
)

// lifecycleReplacementJobsClient adapts the exported jobs repository to
// the Jobs RPC surface the workflow worker calls, so the replacement
// job is inserted (and deduplicated on replay) by production code
// against PostgreSQL, not by a stub.
type lifecycleReplacementJobsClient struct {
	jobspb.JobsServiceClient
	repo *jobsrepo.Repository
}

func (c lifecycleReplacementJobsClient) ScheduleJob(
	ctx context.Context,
	req *jobspb.ScheduleJobRequest,
	_ ...grpc.CallOption,
) (*jobspb.ScheduleJobResponse, error) {
	jobID, err := c.repo.ScheduleJob(
		ctx,
		req.GetWorkflowId(),
		req.GetUserId(),
		req.GetScheduledAt(),
		req.GetTrigger(),
		req.GetIdempotencyKey(),
		req.GetWorkflowGeneration(),
	)
	if err != nil {
		return nil, err
	}
	return &jobspb.ScheduleJobResponse{Id: jobID}, nil
}

func (c lifecycleReplacementJobsClient) ListJobs(
	ctx context.Context,
	req *jobspb.ListJobsRequest,
	_ ...grpc.CallOption,
) (*jobspb.ListJobsResponse, error) {
	filters := &jobsmodel.ListJobsFilters{}
	if req.GetFilters() != nil {
		filters.Status = req.GetFilters().GetStatus()
		filters.Trigger = req.GetFilters().GetTrigger()
	}
	res, err := c.repo.ListJobs(ctx, req.GetWorkflowId(), req.GetUserId(), req.GetCursor(), filters)
	if err != nil {
		return nil, err
	}
	return res.ToProto(true), nil
}

func (c lifecycleReplacementJobsClient) CancelJob(
	ctx context.Context,
	req *jobspb.CancelJobRequest,
	_ ...grpc.CallOption,
) (*jobspb.CancelJobResponse, error) {
	snapshot, err := c.repo.CancelJob(
		ctx, req.GetId(), req.GetCommandId(), req.GetTerminalReasonCode(), req.GetWorkflowGeneration(),
	)
	if err != nil {
		return nil, err
	}
	return snapshot.ToProto(), nil
}

// lifecycleReplacementJob is one automatic job row at the pinned instant.
type lifecycleReplacementJob struct {
	id         string
	generation int64
	status     string
}

func lifecycleReplacementJobsAt(
	ctx context.Context,
	t *testing.T,
	pg *postgres.Postgres,
	workflowID string,
	scheduledAt time.Time,
) []lifecycleReplacementJob {
	t.Helper()
	rows, err := pg.Query(ctx, fmt.Sprintf(`
		SELECT
			id::text,
			workflow_generation,
			status::text
		FROM
			%s
		WHERE
			workflow_id = $1
			AND trigger = 'AUTOMATIC'
			AND scheduled_at = $2
		ORDER BY
			workflow_generation
	`, postgres.TableJobs), workflowID, scheduledAt)
	if err != nil {
		t.Fatalf("query automatic jobs at instant: %v", err)
	}
	defer rows.Close()

	var jobs []lifecycleReplacementJob
	for rows.Next() {
		var job lifecycleReplacementJob
		if scanErr := rows.Scan(&job.id, &job.generation, &job.status); scanErr != nil {
			t.Fatalf("scan automatic job: %v", scanErr)
		}
		jobs = append(jobs, job)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		t.Fatalf("iterate automatic jobs: %v", rowsErr)
	}
	return jobs
}

// TestIntegrationWorkerConsumesEmittedRescheduleReplacementSameInstant
// proves the worker half of the lifecycle replacement contract end to
// end: a schedule edit cancels the pending automatic job, bumps the
// generation and emits a RESCHEDULE lifecycle event to the outbox; the
// workflow worker consuming that exact emitted record schedules
// exactly one PENDING replacement, for the replacement generation, at
// the very instant the canceled job held — and a redelivery of the
// same record adds nothing.
//
// The instant is pinned against the wall clock rather than frozen:
// the edited schedule is a daily cron for the hour roughly two hours
// ahead, so the worker's next-occurrence computation lands on that
// same instant for any consumption time inside the window, with no
// test-only clock seam in production code.
//
//nolint:gocyclo // One lifecycle scenario: seed, edit, consume emitted event, replay.
func TestIntegrationWorkerConsumesEmittedRescheduleReplacementSameInstant(t *testing.T) {
	fixture := durableTerminalSeed(t, 3)
	ctx := t.Context()
	pg := fixture.pg

	// Automatic ScheduleJob commands reserve ledger rows under the
	// workflow scope, which the fixture cleanup does not own.
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), durableTerminalCleanupTimeout)
		defer cancel()
		if _, err := pg.Exec(cleanupCtx, fmt.Sprintf(
			`DELETE FROM %s WHERE scope = $1`, postgres.TableCommandIdempotencyKeys,
		), commandidempotency.WorkflowScope(fixture.workflowID)); err != nil {
			t.Errorf("cleanup workflow-scope command ledger: %v", err)
		}
	})

	loaded, err := fixture.workflows.GetWorkflowByID(ctx, fixture.workflowID)
	if err != nil {
		t.Fatalf("GetWorkflowByID: %v", err)
	}
	if loaded.Generation != fixture.generation ||
		loaded.WorkflowBuildStatus != workflowsmodel.WorkflowBuildStatusCompleted.ToString() {
		t.Fatalf("seeded workflow = generation %d build %q, want generation %d COMPLETED",
			loaded.Generation, loaded.WorkflowBuildStatus, fixture.generation)
	}

	target := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Hour)
	editedCron := fmt.Sprintf("%d %d * * *", target.Minute(), target.Hour())
	if editedCron == loaded.CronExpression {
		t.Fatalf("edited cron %q equals seeded cron; the edit must be a schedule change", editedCron)
	}

	jobs := jobsrepo.New(&jobsrepo.Config{}, nil, pg, nil, nil, nil, nil)
	priorKey := idempotency.AutomaticScheduleEventKey(
		idempotency.WorkflowEventKey(fixture.workflowID, workflowsmodel.ActionBuild.ToString(), loaded.Generation),
	)
	priorID, err := jobs.ScheduleJob(
		ctx, fixture.workflowID, fixture.userID,
		target.Format(time.RFC3339Nano), "AUTOMATIC", priorKey, loaded.Generation,
	)
	if err != nil || priorID == "" {
		t.Fatalf("prior ScheduleJob = %q, %v; want accepted job", priorID, err)
	}

	// The schedule edit is the lifecycle transition: it cancels the
	// pending prior job, bumps the generation and emits the
	// RESCHEDULE event the worker will consume.
	if _, updateErr := fixture.workflows.UpdateWorkflow(
		ctx, fixture.workflowID, fixture.userID, loaded.Name, loaded.Payload,
		workflowsmodel.Schedule{CronExpression: editedCron, Timezone: "UTC"}, loaded.MaxConsecutiveJobFailuresAllowed,
		loaded.ConfigRevision, "lifecycle-replacement-edit-"+fixture.tag,
	); updateErr != nil {
		t.Fatalf("UpdateWorkflow (schedule edit): %v", updateErr)
	}

	after, err := fixture.workflows.GetWorkflowByID(ctx, fixture.workflowID)
	if err != nil {
		t.Fatalf("GetWorkflowByID after edit: %v", err)
	}
	if after.Generation != loaded.Generation+1 || after.CronExpression != editedCron ||
		after.WorkflowBuildStatus != workflowsmodel.WorkflowBuildStatusCompleted.ToString() {
		t.Fatalf("workflow after edit = generation %d cron %q build %q, want generation %d cron %q COMPLETED",
			after.Generation, after.CronExpression, after.WorkflowBuildStatus,
			loaded.Generation+1, editedCron)
	}

	// No replacement exists until the worker consumes the event.
	atInstant := lifecycleReplacementJobsAt(ctx, t, pg, fixture.workflowID, target)
	if len(atInstant) != 1 || atInstant[0].id != priorID ||
		atInstant[0].generation != loaded.Generation || atInstant[0].status != "CANCELED" {
		t.Fatalf("jobs at instant after edit = %+v, want only canceled prior %q generation %d",
			atInstant, priorID, loaded.Generation)
	}

	// Read the emitted lifecycle event from the outbox exactly as the
	// relay would publish it; the worker consumes these bytes, not a
	// test-reconstructed event.
	topic, kafkaKey, eventKey, payload := lifecycleReplacementEmittedEvent(ctx, t, pg, fixture.workflowID)
	if topic != kafkapkg.TopicWorkflows || kafkaKey != fixture.workflowID {
		t.Fatalf("emitted event topic/key = %q/%q, want %q/%q",
			topic, kafkaKey, kafkapkg.TopicWorkflows, fixture.workflowID)
	}
	var event workflowsmodel.WorkflowEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		t.Fatalf("decode emitted reschedule payload: %v", err)
	}
	wantEventKey := idempotency.WorkflowEventKey(
		fixture.workflowID, workflowsmodel.ActionReschedule.ToString(), after.Generation,
	)
	if event.Action != workflowsmodel.ActionReschedule || event.ID != fixture.workflowID ||
		event.UserID != fixture.userID || event.Generation != after.Generation ||
		event.EventKey != wantEventKey || eventKey != wantEventKey {
		t.Fatalf("emitted event = %+v (outbox key %q), want RESCHEDULE generation %d key %q",
			event, eventKey, after.Generation, wantEventKey)
	}

	// The worker: real workflows/jobs repositories behind the RPC
	// adapters, fake lock and auth only.
	lock := &lifecycleLock{acquired: true}
	worker := &Repository{
		tp:   otel.Tracer("workflow-lifecycle-replacement-test"),
		auth: testAuth{},
		rdb:  lock,
		svc: &Services{
			Workflows:     durableTerminalWorkflowsClient{repo: fixture.workflows},
			Jobs:          lifecycleReplacementJobsClient{repo: jobs},
			Notifications: fixture.notifications,
		},
	}
	record := &kgo.Record{Topic: topic, Key: []byte(kafkaKey), Value: payload}

	assertExactlyOneReplacement := func(stage string) string {
		t.Helper()
		atInstant := lifecycleReplacementJobsAt(ctx, t, pg, fixture.workflowID, target)
		if len(atInstant) != 2 {
			t.Fatalf("%s: jobs at instant = %+v, want canceled prior plus exactly one replacement",
				stage, atInstant)
		}
		prior, replacement := atInstant[0], atInstant[1]
		if prior.id != priorID || prior.generation != loaded.Generation || prior.status != "CANCELED" {
			t.Fatalf("%s: prior job = %+v, want %q generation %d CANCELED",
				stage, prior, priorID, loaded.Generation)
		}
		if replacement.id == "" || replacement.id == priorID ||
			replacement.generation != after.Generation || replacement.status != "PENDING" {
			t.Fatalf("%s: replacement job = %+v, want fresh generation %d PENDING job at %s",
				stage, replacement, after.Generation, target.Format(time.RFC3339Nano))
		}
		return replacement.id
	}

	if err := worker.processRecord(ctx, record); err != nil {
		t.Fatalf("worker processRecord(emitted reschedule): %v", err)
	}
	replacementID := assertExactlyOneReplacement("after worker consumption")

	// Redelivery of the same emitted record is a replay: still
	// exactly one pending replacement, and it is the same job.
	if err := worker.processRecord(ctx, record); err != nil {
		t.Fatalf("worker processRecord(emitted reschedule replay): %v", err)
	}
	if replayID := assertExactlyOneReplacement("after replay"); replayID != replacementID {
		t.Fatalf("replay replacement = %q, want same job %q", replayID, replacementID)
	}
	assertLockReleased(t, lock, 2)
	assertLockTTLs(t, lock, rescheduleWorkflowExpirationTimeout)
}

// lifecycleReplacementEmittedEvent reads the single RESCHEDULE outbox
// row the schedule edit emitted for the workflow, failing unless
// exactly one exists.
func lifecycleReplacementEmittedEvent(
	ctx context.Context,
	t *testing.T,
	pg *postgres.Postgres,
	workflowID string,
) (topic, kafkaKey, eventKey string, payload []byte) {
	t.Helper()
	rows, err := pg.Query(ctx, fmt.Sprintf(`
		SELECT
			topic,
			kafka_key,
			event_key,
			payload
		FROM
			%s
		WHERE
			kafka_key = $1
			AND payload ->> 'Action' = $2
	`, postgres.TableOutboxEvents), workflowID, workflowsmodel.ActionReschedule.ToString())
	if err != nil {
		t.Fatalf("query emitted reschedule event: %v", err)
	}
	defer rows.Close()

	emitted := 0
	for rows.Next() {
		emitted++
		if scanErr := rows.Scan(&topic, &kafkaKey, &eventKey, &payload); scanErr != nil {
			t.Fatalf("scan emitted reschedule event: %v", scanErr)
		}
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		t.Fatalf("iterate emitted reschedule events: %v", rowsErr)
	}
	if emitted != 1 {
		t.Fatalf("emitted RESCHEDULE events = %d, want exactly 1", emitted)
	}
	return topic, kafkaKey, eventKey, payload
}

// TestIntegrationTerminateUppercaseUUIDWorkerCancelsJobs proves a
// termination requested with equivalent uppercase UUID spellings emits
// canonical identities and the worker consuming that exact outbox
// record reaches cleanup: the pending job is canceled instead of the
// event being dropped by the owner fence.
//
//nolint:gocyclo // One lifecycle scenario: seed, uppercase terminate, consume emitted event.
func TestIntegrationTerminateUppercaseUUIDWorkerCancelsJobs(t *testing.T) {
	fixture := durableTerminalSeed(t, 3)
	ctx := t.Context()
	pg := fixture.pg

	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), durableTerminalCleanupTimeout)
		defer cancel()
		if _, err := pg.Exec(cleanupCtx, fmt.Sprintf(
			`DELETE FROM %s WHERE scope = $1`, postgres.TableCommandIdempotencyKeys,
		), commandidempotency.WorkflowScope(fixture.workflowID)); err != nil {
			t.Errorf("cleanup workflow-scope command ledger: %v", err)
		}
	})

	jobs := jobsrepo.New(&jobsrepo.Config{FetchLimit: 20}, nil, pg, nil, nil, nil, nil)
	scheduledAt := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Hour)
	priorKey := idempotency.AutomaticScheduleEventKey(
		idempotency.WorkflowEventKey(fixture.workflowID, workflowsmodel.ActionBuild.ToString(), fixture.generation),
	)
	jobID, err := jobs.ScheduleJob(
		ctx, fixture.workflowID, fixture.userID,
		scheduledAt.Format(time.RFC3339Nano), "AUTOMATIC", priorKey, fixture.generation,
	)
	if err != nil || jobID == "" {
		t.Fatalf("ScheduleJob = %q, %v; want accepted job", jobID, err)
	}

	if termErr := fixture.workflows.TerminateWorkflow(
		ctx, strings.ToUpper(fixture.workflowID), strings.ToUpper(fixture.userID),
	); termErr != nil {
		t.Fatalf("TerminateWorkflow (uppercase UUIDs): %v", termErr)
	}

	rows, err := pg.Query(ctx, fmt.Sprintf(`
		SELECT topic, kafka_key, payload FROM %s
		WHERE kafka_key = $1 AND payload ->> 'Action' = $2
	`, postgres.TableOutboxEvents), fixture.workflowID, workflowsmodel.ActionTerminate.ToString())
	if err != nil {
		t.Fatalf("query emitted terminate event: %v", err)
	}
	defer rows.Close()
	var topic, kafkaKey string
	var payload []byte
	emitted := 0
	for rows.Next() {
		emitted++
		if scanErr := rows.Scan(&topic, &kafkaKey, &payload); scanErr != nil {
			t.Fatalf("scan emitted terminate event: %v", scanErr)
		}
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		t.Fatalf("iterate emitted terminate events: %v", rowsErr)
	}
	if emitted != 1 {
		t.Fatalf("emitted TERMINATE events = %d, want exactly 1", emitted)
	}
	var event workflowsmodel.WorkflowEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		t.Fatalf("decode emitted terminate payload: %v", err)
	}
	if event.ID != fixture.workflowID || event.UserID != fixture.userID {
		t.Fatalf("emitted terminate identities = %q/%q, want canonical %q/%q",
			event.ID, event.UserID, fixture.workflowID, fixture.userID)
	}

	lock := &lifecycleLock{acquired: true}
	worker := &Repository{
		tp:   otel.Tracer("workflow-terminate-uppercase-test"),
		auth: testAuth{},
		rdb:  lock,
		svc: &Services{
			Workflows:     durableTerminalWorkflowsClient{repo: fixture.workflows},
			Jobs:          lifecycleReplacementJobsClient{repo: jobs},
			Notifications: fixture.notifications,
		},
	}
	record := &kgo.Record{Topic: topic, Key: []byte(kafkaKey), Value: payload}
	if err := worker.processRecord(ctx, record); err != nil {
		t.Fatalf("worker processRecord(emitted terminate): %v", err)
	}

	atInstant := lifecycleReplacementJobsAt(ctx, t, pg, fixture.workflowID, scheduledAt)
	if len(atInstant) != 1 || atInstant[0].id != jobID || atInstant[0].status != "CANCELED" {
		t.Fatalf("jobs after terminate consumption = %+v, want job %q CANCELED", atInstant, jobID)
	}
	assertLockReleased(t, lock, 1)
}

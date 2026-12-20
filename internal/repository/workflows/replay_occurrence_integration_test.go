//nolint:testpackage // Reuses repository fixtures and the request-hash identity a recorded command carries.
package workflows

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/commandidempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/testkit"
)

// recordCompletedWorkflowCommand writes a completed ledger row exactly as
// an accepted command leaves it, so a test can retry that command under
// conditions its original execution never faced — here, a schedule that
// can no longer occur, as after a timezone-rule change. Seeding through
// Reserve/Complete keeps the row shape production-owned; the request
// hash is the one CreateWorkflow/UpdateWorkflow compute for the retry.
func recordCompletedWorkflowCommand(
	ctx context.Context,
	t *testing.T,
	repo *Repository,
	scope, operation, key, requestHash, resourceID string,
	response any,
) {
	t.Helper()

	tx, err := repo.pg.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin recorded-command transaction: %v", err)
	}
	//nolint:errcheck // Rollback after a successful commit is a no-op error.
	defer tx.Rollback(ctx)

	reservation, err := commandidempotency.Reserve(ctx, tx, scope, operation, key, requestHash)
	if err != nil {
		t.Fatalf("reserve recorded command: %v", err)
	}
	if reservation.Replay {
		t.Fatalf("recorded command key %q already exists, want a fresh reservation", key)
	}
	if err := commandidempotency.Complete(
		ctx, tx, scope, operation, key, requestHash, resourceID, response,
		commandidempotency.ClientCommandRetention,
	); err != nil {
		t.Fatalf("complete recorded command: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit recorded command: %v", err)
	}
}

// TestIntegrationCreateWorkflowReplayWhenScheduleNoLongerOccurs proves
// the occurrence check runs after the replay decision: retrying a
// recorded create whose schedule can no longer occur returns the
// recorded workflow instead of InvalidArgument, while the same
// schedule under a fresh key is a new command and is rejected without
// consuming the key.
func TestIntegrationCreateWorkflowReplayWhenScheduleNoLongerOccurs(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepository(t)
	userID := seedUser(ctx, t, repo.pg)

	const (
		name       = "occurrence-replay"
		payload    = `{"endpoint":"https://example.com","timeout":"10s"}`
		kind       = "HEARTBEAT"
		impossible = "0 0 30 2 *"
		timezone   = "UTC"
	)
	recordedID := uuid.NewString()
	sealedPayload, err := repo.sealPayload(payload, recordedID)
	if err != nil {
		t.Fatalf("seal recorded payload: %v", err)
	}
	requestHash, err := workflowRequestHash(map[string]any{
		workflowRequestUserIDField:  userID,
		workflowRequestNameField:    name,
		workflowRequestPayloadField: payload,
		"kind":                      kind,
		workflowRequestScheduleField: map[string]any{
			workflowRequestCronExpressionField: impossible,
			workflowRequestTimezoneField:       timezone,
		},
		workflowRequestMaxConsecutiveJobFailuresField: int32(3),
		"log_retention": false,
	})
	if err != nil {
		t.Fatalf("hash recorded create: %v", err)
	}
	key := uuid.NewString()
	recordCompletedWorkflowCommand(
		ctx, t, repo,
		commandidempotency.UserScope(userID),
		commandidempotency.OperationWorkflowCreate,
		key, requestHash, recordedID,
		&workflowsmodel.GetWorkflowResponse{
			ID:                               recordedID,
			Name:                             name,
			Payload:                          sealedPayload,
			Kind:                             kind,
			WorkflowBuildStatus:              workflowsmodel.WorkflowBuildStatusQueued.ToString(),
			Schedule:                         workflowsmodel.Schedule{CronExpression: impossible, Timezone: timezone},
			MaxConsecutiveJobFailuresAllowed: 3,
			Generation:                       1,
			ConfigRevision:                   1,
		},
	)

	replay, err := repo.CreateWorkflow(ctx, userID, name, payload, kind, workflowsmodel.Schedule{CronExpression: impossible, Timezone: timezone}, 3, false, key)
	if err != nil {
		t.Fatalf("CreateWorkflow replay of a now-impossible schedule: %v, want the recorded workflow", err)
	}
	if replay.ID != recordedID || replay.Payload != payload || replay.CronExpression != impossible || replay.ConfigRevision != 1 {
		t.Fatalf("replay = %+v, want the recorded workflow %s at config revision 1", replay, recordedID)
	}
	// The replay created nothing: no workflow row, no outbox event, and
	// still exactly the one recorded ledger row.
	assertCreateEffects(ctx, t, repo, userID, 0, 0, 1)

	// The same schedule under a fresh key is a new command: rejected,
	// with no effects and the key left unconsumed.
	freshKey := uuid.NewString()
	rejected, err := repo.CreateWorkflow(ctx, userID, name, payload, kind, workflowsmodel.Schedule{CronExpression: impossible, Timezone: timezone}, 3, false, freshKey)
	if rejected != nil || status.Code(err) != codes.InvalidArgument {
		t.Fatalf("CreateWorkflow new impossible schedule = %+v err=%v, want InvalidArgument", rejected, err)
	}
	assertCreateEffects(ctx, t, repo, userID, 0, 0, 1)

	created, err := repo.CreateWorkflow(ctx, userID, name, payload, kind, workflowsmodel.Schedule{CronExpression: "0 0 * * *", Timezone: timezone}, 3, false, freshKey)
	if err != nil {
		t.Fatalf("CreateWorkflow corrected schedule reusing the rejected key: %v", err)
	}
	if created.ID == "" || created.ID == recordedID {
		t.Fatalf("created = %+v, want a new workflow distinct from the recorded %s", created, recordedID)
	}
	assertCreateEffects(ctx, t, repo, userID, 1, 1, 2)
}

// TestIntegrationUpdateWorkflowReplayWhenScheduleNoLongerOccurs is the
// update counterpart: retrying a recorded update whose schedule can no
// longer occur returns its recorded config revision and touches
// nothing, even though its expected revision is the pre-update one,
// while the same schedule under a fresh key is rejected before the
// stored workflow is loaded and leaves the key reusable.
func TestIntegrationUpdateWorkflowReplayWhenScheduleNoLongerOccurs(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)
	fixture := seedWorkflowFixture(ctx, t, pg, repo, 3)

	const impossible = "0 0 30 2 *"
	name := "cv-occurrence-" + fixtureTag()
	recordedRevision := fixture.ConfigRevision + 1
	requestHash, err := workflowRequestHash(map[string]any{
		workflowRequestWorkflowIDField: fixture.WorkflowID,
		workflowRequestUserIDField:     fixture.UserID,
		workflowRequestNameField:       name,
		workflowRequestPayloadField:    fixturePayload,
		workflowRequestScheduleField: map[string]any{
			workflowRequestCronExpressionField: impossible,
			workflowRequestTimezoneField:       fixture.Timezone,
		},
		workflowRequestMaxConsecutiveJobFailuresField: fixture.MaxConsecutiveJobFailures,
		workflowRequestExpectedConfigRevisionField:    fixture.ConfigRevision,
	})
	if err != nil {
		t.Fatalf("hash recorded update: %v", err)
	}
	key := "cv-update-occurrence-" + fixtureTag()
	recordCompletedWorkflowCommand(
		ctx, t, repo,
		commandidempotency.UserScope(fixture.UserID),
		commandidempotency.WorkflowUpdateOperation(fixture.WorkflowID),
		key, requestHash, fixture.WorkflowID,
		map[string]any{"id": fixture.WorkflowID, "config_revision": recordedRevision},
	)

	replayedRevision, err := repo.UpdateWorkflow(
		ctx, fixture.WorkflowID, fixture.UserID, name, fixturePayload,
		workflowsmodel.Schedule{CronExpression: impossible, Timezone: fixture.Timezone}, fixture.MaxConsecutiveJobFailures,
		fixture.ConfigRevision, key,
	)
	if err != nil {
		t.Fatalf("UpdateWorkflow replay of a now-impossible schedule: %v, want the recorded revision", err)
	}
	if replayedRevision != recordedRevision {
		t.Fatalf("config_revision after replay = %d, want the recorded %d", replayedRevision, recordedRevision)
	}
	stored, err := repo.GetWorkflow(ctx, fixture.WorkflowID, fixture.UserID)
	if err != nil {
		t.Fatalf("GetWorkflow after replay: %v", err)
	}
	if stored.ConfigRevision != fixture.ConfigRevision || stored.CronExpression != fixture.CronExpression {
		t.Fatalf("stored = revision %d cron %q, want the untouched fixture revision %d cron %q",
			stored.ConfigRevision, stored.CronExpression, fixture.ConfigRevision, fixture.CronExpression)
	}

	// The same schedule under a fresh key is a new command: rejected
	// with the stored workflow untouched and the key unconsumed, so a
	// corrected schedule can reuse it against the current revision.
	freshKey := "cv-update-occurrence-fresh-" + fixtureTag()
	if _, updateErr := repo.UpdateWorkflow(
		ctx, fixture.WorkflowID, fixture.UserID, name, fixturePayload,
		workflowsmodel.Schedule{CronExpression: impossible, Timezone: fixture.Timezone}, fixture.MaxConsecutiveJobFailures,
		fixture.ConfigRevision, freshKey,
	); status.Code(updateErr) != codes.InvalidArgument {
		t.Fatalf("UpdateWorkflow new impossible schedule err = %v, want InvalidArgument", updateErr)
	}
	stored, err = repo.GetWorkflow(ctx, fixture.WorkflowID, fixture.UserID)
	if err != nil {
		t.Fatalf("GetWorkflow after rejected update: %v", err)
	}
	if stored.ConfigRevision != fixture.ConfigRevision || stored.CronExpression != fixture.CronExpression {
		t.Fatalf("stored after rejection = revision %d cron %q, want untouched revision %d cron %q",
			stored.ConfigRevision, stored.CronExpression, fixture.ConfigRevision, fixture.CronExpression)
	}

	updatedRevision, err := repo.UpdateWorkflow(
		ctx, fixture.WorkflowID, fixture.UserID, name, fixturePayload,
		workflowsmodel.Schedule{CronExpression: "0 */2 * * *", Timezone: fixture.Timezone}, fixture.MaxConsecutiveJobFailures,
		fixture.ConfigRevision, freshKey,
	)
	if err != nil {
		t.Fatalf("UpdateWorkflow corrected schedule reusing the rejected key: %v", err)
	}
	if updatedRevision != fixture.ConfigRevision+1 {
		t.Fatalf("config_revision after corrected update = %d, want %d", updatedRevision, fixture.ConfigRevision+1)
	}
}

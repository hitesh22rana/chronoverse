//nolint:testpackage // Integration tests share package-internal helpers.
package workflows

import (
	"context"
	"fmt"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/postgres"
	"github.com/hitesh22rana/chronoverse/internal/pkg/testkit"
)

// TestIntegrationScheduleQuiescedState proves server-recorded quiescence:
// generation-fenced marking with its applied outcome, exposure on reads,
// stale-generation no-op (applied=false), equivalent-save recovery
// requeue, and clearing.
//
//nolint:gocyclo // One lifecycle scenario: mark, expose, recover, clear.
func TestIntegrationScheduleQuiescedState(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)
	userID := seedUser(ctx, t, pg)
	payload := `{"endpoint":"https://example.com"}`
	created, err := repo.CreateWorkflow(ctx, userID, "quiesced", payload,
		workflowsmodel.KindHeartbeat.ToString(), workflowsmodel.Schedule{CronExpression: "0 0 * * *", Timezone: "UTC"}, 3, false, "quiesced-"+t.Name())
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}
	if _, execErr := pg.Exec(ctx, fmt.Sprintf(
		"UPDATE %s SET build_status = 'COMPLETED' WHERE id = $1", postgres.TableWorkflows,
	), created.ID); execErr != nil {
		t.Fatalf("complete build: %v", execErr)
	}

	schedulingKey := "quiesce-test:" + created.ID + ":automatic-job"
	if applied, setErr := repo.SetWorkflowScheduleQuiesced(ctx, created.ID, userID, 0, schedulingKey); applied || status.Code(setErr) != codes.InvalidArgument {
		t.Fatalf("generation 0 applied=%v code=%s, want applied=false InvalidArgument", applied, status.Code(setErr))
	}
	if applied, setErr := repo.SetWorkflowScheduleQuiesced(ctx, created.ID, userID, created.Generation+9, schedulingKey); applied || setErr != nil {
		t.Fatalf("stale generation mark applied=%v err=%v, want applied=false fenced no-op", applied, setErr)
	}
	got, err := repo.GetWorkflow(ctx, created.ID, userID)
	if err != nil || got.ScheduleQuiescedAt.Valid {
		t.Fatalf("after stale mark quiesced=%v err=%v, want unset", got.ScheduleQuiescedAt, err)
	}
	if applied, setErr := repo.SetWorkflowScheduleQuiesced(ctx, created.ID, userID, created.Generation, schedulingKey); !applied || setErr != nil {
		t.Fatalf("mark quiesced applied=%v err=%v, want applied=true", applied, setErr)
	}
	got, err = repo.GetWorkflow(ctx, created.ID, userID)
	if err != nil || !got.ScheduleQuiescedAt.Valid {
		t.Fatalf("after mark quiesced=%v err=%v, want set", got.ScheduleQuiescedAt, err)
	}
	metadata, err := repo.GetWorkflowMetadata(ctx, created.ID, userID)
	if err != nil || !metadata.ScheduleQuiescedAt.Valid {
		t.Fatalf("metadata quiesced=%v err=%v, want set", metadata.ScheduleQuiescedAt, err)
	}
	byID, err := repo.GetWorkflowByID(ctx, created.ID)
	if err != nil || !byID.ScheduleQuiescedAt.Valid {
		t.Fatalf("byID quiesced=%v err=%v, want set", byID.ScheduleQuiescedAt, err)
	}
	list, err := repo.ListWorkflows(ctx, userID, "", &workflowsmodel.ListWorkflowsFilters{})
	if err != nil || len(list.Workflows) != 1 || !list.Workflows[0].ScheduleQuiescedAt.Valid {
		t.Fatalf("list quiesced err=%v workflows=%v, want one quiesced", err, list)
	}

	// Equivalent save (respelling only) on a quiesced workflow requeues:
	// generation bumps, config_revision stands, reschedule event emitted,
	// and the stale quiescence record no longer shows on reads.
	revision, err := repo.UpdateWorkflow(ctx, created.ID, userID, "quiesced", payload,
		workflowsmodel.Schedule{CronExpression: "@daily", Timezone: "UTC"}, 3, created.ConfigRevision, "quiesced-recover-"+t.Name())
	if err != nil {
		t.Fatalf("equivalent save: %v", err)
	}
	if revision != created.ConfigRevision {
		t.Fatalf("revision = %d, want unchanged %d", revision, created.ConfigRevision)
	}
	got, err = repo.GetWorkflow(ctx, created.ID, userID)
	if err != nil {
		t.Fatalf("GetWorkflow after recovery: %v", err)
	}
	if got.Generation != created.Generation+1 {
		t.Fatalf("generation = %d, want %d (requeued)", got.Generation, created.Generation+1)
	}
	if got.ScheduleQuiescedAt.Valid {
		t.Fatal("stale quiescence still exposed after generation bump")
	}
	var reschedules int
	if setErr := pg.QueryRow(ctx, fmt.Sprintf(`
		SELECT
			count(*)
		FROM
			%s
		WHERE
			kafka_key = $1
			AND event_key = $2
			AND payload ->> 'ID' = $1
			AND payload ->> 'Action' = $3
			AND (payload ->> 'Generation')::bigint = $4
	`, postgres.TableOutboxEvents),
		created.ID,
		idempotency.WorkflowEventKey(created.ID, workflowsmodel.ActionReschedule.ToString(), got.Generation),
		workflowsmodel.ActionReschedule.ToString(),
		got.Generation,
	).Scan(&reschedules); setErr != nil {
		t.Fatalf("count reschedule events: %v", setErr)
	}
	if reschedules != 1 {
		t.Fatalf("RESCHEDULE outbox events for workflow %q generation %d = %d, want exactly 1",
			created.ID, got.Generation, reschedules)
	}

	// Mark at the new generation. The RPC is record-only: clearing
	// happens only on a fresh automatic job insert (covered by the
	// jobs replay integration test), so the marker stands here.
	if applied, setErr := repo.SetWorkflowScheduleQuiesced(ctx, created.ID, userID, got.Generation, schedulingKey); !applied || setErr != nil {
		t.Fatalf("re-mark applied=%v err=%v, want applied=true", applied, setErr)
	}
	got, err = repo.GetWorkflow(ctx, created.ID, userID)
	if err != nil || !got.ScheduleQuiescedAt.Valid {
		t.Fatalf("after re-mark quiesced=%v err=%v, want set", got.ScheduleQuiescedAt, err)
	}
	if applied, setErr := repo.SetWorkflowScheduleQuiesced(ctx, "00000000-0000-7000-8000-000000000001", userID, 1, schedulingKey); applied || status.Code(setErr) != codes.NotFound {
		t.Fatalf("missing workflow applied=%v code=%s, want applied=false NotFound", applied, status.Code(setErr))
	}
}

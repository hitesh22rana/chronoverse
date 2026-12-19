//nolint:testpackage // Integration tests share package-internal helpers.
package workflows

import (
	"context"
	"fmt"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/postgres"
	"github.com/hitesh22rana/chronoverse/internal/pkg/testkit"
)

// TestIntegrationScheduleQuiescedState proves server-recorded quiescence:
// generation-fenced marking, exposure on reads, stale-generation no-op,
// equivalent-save recovery requeue, and clearing.
//
//nolint:gocyclo // One lifecycle scenario: mark, expose, recover, clear.
func TestIntegrationScheduleQuiescedState(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)
	userID := seedUser(ctx, t, pg)
	payload := `{"endpoint":"https://example.com"}`
	created, err := repo.CreateWorkflow(ctx, userID, "quiesced", payload,
		workflowsmodel.KindHeartbeat.ToString(), "0 0 * * *", "UTC", 3, false, "quiesced-"+t.Name())
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}
	if _, execErr := pg.Exec(ctx, fmt.Sprintf(
		"UPDATE %s SET build_status = 'COMPLETED' WHERE id = $1", postgres.TableWorkflows,
	), created.ID); execErr != nil {
		t.Fatalf("complete build: %v", execErr)
	}

	if setErr := repo.SetWorkflowScheduleQuiesced(ctx, created.ID, userID, 0, true); status.Code(setErr) != codes.InvalidArgument {
		t.Fatalf("generation 0 code = %s, want InvalidArgument", status.Code(setErr))
	}
	if setErr := repo.SetWorkflowScheduleQuiesced(ctx, created.ID, userID, created.Generation+9, true); setErr != nil {
		t.Fatalf("stale generation mark: %v, want fenced no-op", setErr)
	}
	got, err := repo.GetWorkflow(ctx, created.ID, userID)
	if err != nil || got.ScheduleQuiescedAt.Valid {
		t.Fatalf("after stale mark quiesced=%v err=%v, want unset", got.ScheduleQuiescedAt, err)
	}
	if setErr := repo.SetWorkflowScheduleQuiesced(ctx, created.ID, userID, created.Generation, true); setErr != nil {
		t.Fatalf("mark quiesced: %v", setErr)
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
		"@daily", "UTC", 3, created.ConfigRevision, "quiesced-recover-"+t.Name())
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
	if setErr := pg.QueryRow(ctx, fmt.Sprintf(
		"SELECT count(*) FROM %s WHERE payload::text LIKE $1", postgres.TableOutboxEvents,
	), "%RESCHEDULE%").Scan(&reschedules); setErr != nil {
		t.Fatalf("count reschedule events: %v", setErr)
	}
	if reschedules < 1 {
		t.Fatal("no RESCHEDULE outbox event for quiesced recovery")
	}

	// Mark at the new generation, then clear.
	if setErr := repo.SetWorkflowScheduleQuiesced(ctx, created.ID, userID, got.Generation, true); setErr != nil {
		t.Fatalf("re-mark: %v", setErr)
	}
	if setErr := repo.SetWorkflowScheduleQuiesced(ctx, created.ID, userID, got.Generation, false); setErr != nil {
		t.Fatalf("clear: %v", setErr)
	}
	got, err = repo.GetWorkflow(ctx, created.ID, userID)
	if err != nil || got.ScheduleQuiescedAt.Valid {
		t.Fatalf("after clear quiesced=%v err=%v, want unset", got.ScheduleQuiescedAt, err)
	}
	if setErr := repo.SetWorkflowScheduleQuiesced(ctx, "00000000-0000-7000-8000-000000000001", userID, 1, true); status.Code(setErr) != codes.NotFound {
		t.Fatalf("missing workflow code = %s, want NotFound", status.Code(setErr))
	}
}

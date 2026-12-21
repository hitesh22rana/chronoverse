//nolint:testpackage // Integration tests share package-internal helpers.
package workflows

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/postgres"
	"github.com/hitesh22rana/chronoverse/internal/pkg/testkit"
	jobsrepo "github.com/hitesh22rana/chronoverse/internal/repository/jobs"
)

// lifecycleSlotJob is one automatic job row at the instant under test.
type lifecycleSlotJob struct {
	id         string
	generation int64
	status     string
}

func lifecycleSlotJobsAt(
	ctx context.Context,
	t *testing.T,
	pg *postgres.Postgres,
	workflowID string,
	scheduledAt time.Time,
) []lifecycleSlotJob {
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

	var jobs []lifecycleSlotJob
	for rows.Next() {
		var job lifecycleSlotJob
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

// TestIntegrationLifecycleReplacementSameInstantExactlyOne proves the
// overlapping lifecycle transitions through the real repository commands
// (not SQL simulation): a schedule edit, a rebuild and a
// terminate/reactivate each cancel the pending automatic job and bump
// the generation, so the replacement generation can schedule the very
// instant the canceled job held — exactly one live replacement, with
// the canceled prior job preserved. A second scheduling identity for
// the same generation and instant then conflicts on the automatic
// schedule slot specifically.
//
//nolint:gocyclo // One lifecycle scenario per transition: seed, transition, replace, conflict.
func TestIntegrationLifecycleReplacementSameInstantExactlyOne(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)
	jobs := jobsrepo.New(&jobsrepo.Config{}, nil, pg, nil, nil, nil, nil)
	// One fixed future instant every generation contends for.
	scheduledAt := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	scheduledAtText := scheduledAt.Format(time.RFC3339Nano)

	completeBuild := func(t *testing.T, fixture *workflowFixture, generation int64, imageRef string) {
		t.Helper()
		if err := repo.UpdateWorkflowBuildStatus(
			ctx, fixture.WorkflowID, fixture.UserID,
			workflowsmodel.WorkflowBuildStatusStarted.ToString(), generation, "", "",
		); err != nil {
			t.Fatalf("UpdateWorkflowBuildStatus(STARTED, generation %d): %v", generation, err)
		}
		if err := repo.UpdateWorkflowBuildStatus(
			ctx, fixture.WorkflowID, fixture.UserID,
			workflowsmodel.WorkflowBuildStatusCompleted.ToString(), generation, imageRef, fixtureImageDigest,
		); err != nil {
			t.Fatalf("UpdateWorkflowBuildStatus(COMPLETED, generation %d): %v", generation, err)
		}
	}

	// Each transition drives one lifecycle path from the loaded workflow
	// and returns the workflow action whose scheduling identity the
	// replacement generation is scheduled under. Rebuild paths complete
	// the queued build, as the build worker would before scheduling.
	transitions := map[string]func(
		t *testing.T,
		fixture *workflowFixture,
		loaded *workflowsmodel.GetWorkflowResponse,
	) workflowsmodel.Action{
		"schedule edit": func(
			t *testing.T,
			fixture *workflowFixture,
			loaded *workflowsmodel.GetWorkflowResponse,
		) workflowsmodel.Action {
			t.Helper()
			if _, err := repo.UpdateWorkflow(
				ctx, fixture.WorkflowID, fixture.UserID, loaded.Name, fixturePayload,
				workflowsmodel.Schedule{CronExpression: "30 * * * *", Timezone: fixture.Timezone}, fixture.MaxConsecutiveJobFailures,
				loaded.ConfigRevision, "cv-lifecycle-edit-"+fixtureTag(),
			); err != nil {
				t.Fatalf("UpdateWorkflow (schedule edit): %v", err)
			}
			return workflowsmodel.ActionReschedule
		},
		"rebuild": func(
			t *testing.T,
			fixture *workflowFixture,
			loaded *workflowsmodel.GetWorkflowResponse,
		) workflowsmodel.Action {
			t.Helper()
			const rebuiltImage = "alpine:3.24.5"
			if _, err := repo.UpdateWorkflow(
				ctx, fixture.WorkflowID, fixture.UserID, loaded.Name,
				`{"image":"`+rebuiltImage+`"}`,
				workflowsmodel.Schedule{CronExpression: fixture.CronExpression, Timezone: fixture.Timezone}, fixture.MaxConsecutiveJobFailures,
				loaded.ConfigRevision, "cv-lifecycle-rebuild-"+fixtureTag(),
			); err != nil {
				t.Fatalf("UpdateWorkflow (rebuild): %v", err)
			}
			completeBuild(t, fixture, loaded.Generation+1, rebuiltImage)
			return workflowsmodel.ActionBuild
		},
		"terminate and reactivate": func(
			t *testing.T,
			fixture *workflowFixture,
			loaded *workflowsmodel.GetWorkflowResponse,
		) workflowsmodel.Action {
			t.Helper()
			if err := repo.TerminateWorkflow(ctx, fixture.WorkflowID, fixture.UserID); err != nil {
				t.Fatalf("TerminateWorkflow: %v", err)
			}
			terminated, err := repo.GetWorkflow(ctx, fixture.WorkflowID, fixture.UserID)
			if err != nil {
				t.Fatalf("GetWorkflow after terminate: %v", err)
			}
			if !terminated.TerminatedAt.Valid {
				t.Fatal("terminated_at unset after TerminateWorkflow")
			}
			if terminated.Generation != loaded.Generation {
				t.Fatalf("generation after terminate = %d, want unchanged %d",
					terminated.Generation, loaded.Generation)
			}
			if terminated.ConfigRevision != loaded.ConfigRevision+1 {
				t.Fatalf("config_revision after terminate = %d, want %d",
					terminated.ConfigRevision, loaded.ConfigRevision+1)
			}
			// Reactivation is a save carrying the post-termination
			// revision; it re-queues the build at the next generation
			// and cancels the still-pending prior job in the same
			// transaction.
			if _, err := repo.UpdateWorkflow(
				ctx, fixture.WorkflowID, fixture.UserID, loaded.Name, fixturePayload,
				workflowsmodel.Schedule{CronExpression: fixture.CronExpression, Timezone: fixture.Timezone}, fixture.MaxConsecutiveJobFailures,
				terminated.ConfigRevision, "cv-lifecycle-reactivate-"+fixtureTag(),
			); err != nil {
				t.Fatalf("UpdateWorkflow (reactivate): %v", err)
			}
			completeBuild(t, fixture, loaded.Generation+1, fixtureImage)
			return workflowsmodel.ActionBuild
		},
	}

	for name, transition := range transitions {
		t.Run(name, func(t *testing.T) {
			fixture := seedWorkflowFixture(ctx, t, pg, repo, 3)
			completeFixtureBuild(ctx, t, repo, fixture)
			loaded, err := repo.GetWorkflow(ctx, fixture.WorkflowID, fixture.UserID)
			if err != nil {
				t.Fatalf("GetWorkflow: %v", err)
			}

			priorKey := idempotency.AutomaticScheduleEventKey(
				idempotency.WorkflowEventKey(fixture.WorkflowID, workflowsmodel.ActionBuild.ToString(), loaded.Generation),
			)
			priorID, err := jobs.ScheduleJob(
				ctx, fixture.WorkflowID, fixture.UserID, scheduledAtText, "AUTOMATIC", priorKey, loaded.Generation,
			)
			if err != nil || priorID == "" {
				t.Fatalf("prior ScheduleJob = %q, %v; want accepted job", priorID, err)
			}

			action := transition(t, fixture, loaded)

			after, err := repo.GetWorkflow(ctx, fixture.WorkflowID, fixture.UserID)
			if err != nil {
				t.Fatalf("GetWorkflow after transition: %v", err)
			}
			if after.Generation != loaded.Generation+1 {
				t.Fatalf("generation after transition = %d, want %d", after.Generation, loaded.Generation+1)
			}
			if after.TerminatedAt.Valid {
				t.Fatalf("terminated_at = %v, want active workflow", after.TerminatedAt.Time.UTC())
			}
			if after.WorkflowBuildStatus != workflowsmodel.WorkflowBuildStatusCompleted.ToString() {
				t.Fatalf("build_status after transition = %q, want COMPLETED", after.WorkflowBuildStatus)
			}
			// The transition canceled the overlapping prior job; no
			// replacement exists yet.
			atInstant := lifecycleSlotJobsAt(ctx, t, pg, fixture.WorkflowID, scheduledAt)
			if len(atInstant) != 1 || atInstant[0].id != priorID ||
				atInstant[0].generation != loaded.Generation || atInstant[0].status != "CANCELED" {
				t.Fatalf("jobs at instant after transition = %+v, want only canceled prior %q generation %d",
					atInstant, priorID, loaded.Generation)
			}

			// The replacement generation schedules the same instant.
			replacementKey := idempotency.AutomaticScheduleEventKey(
				idempotency.WorkflowEventKey(fixture.WorkflowID, action.ToString(), after.Generation),
			)
			replacementID, err := jobs.ScheduleJob(
				ctx, fixture.WorkflowID, fixture.UserID, scheduledAtText, "AUTOMATIC", replacementKey, after.Generation,
			)
			if err != nil || replacementID == "" || replacementID == priorID {
				t.Fatalf("replacement ScheduleJob = %q, %v; want fresh job distinct from prior %q",
					replacementID, err, priorID)
			}

			assertExactlyOneReplacement := func(stage string) {
				t.Helper()
				atInstant := lifecycleSlotJobsAt(ctx, t, pg, fixture.WorkflowID, scheduledAt)
				if len(atInstant) != 2 {
					t.Fatalf("%s: jobs at instant = %+v, want canceled prior plus exactly one replacement",
						stage, atInstant)
				}
				prior, replacement := atInstant[0], atInstant[1]
				if prior.id != priorID || prior.generation != loaded.Generation || prior.status != "CANCELED" {
					t.Fatalf("%s: prior job = %+v, want %q generation %d CANCELED",
						stage, prior, priorID, loaded.Generation)
				}
				if replacement.id != replacementID || replacement.generation != after.Generation ||
					replacement.status != "PENDING" {
					t.Fatalf("%s: replacement job = %+v, want %q generation %d PENDING",
						stage, replacement, replacementID, after.Generation)
				}
			}
			assertExactlyOneReplacement("after replacement")

			// A distinct scheduling identity for the same generation
			// and instant must fail on the automatic schedule slot
			// itself — the slot unique index (SQLSTATE 23505) — not
			// with just any error such as the schedulability guard or
			// an idempotency conflict.
			duplicateKey := idempotency.AutomaticScheduleEventKey("job:" + uuid.Must(uuid.NewV7()).String())
			duplicateID, err := jobs.ScheduleJob(
				ctx, fixture.WorkflowID, fixture.UserID, scheduledAtText, "AUTOMATIC", duplicateKey, after.Generation,
			)
			if duplicateID != "" {
				t.Fatalf("duplicate slot ScheduleJob = %q, want no job", duplicateID)
			}
			if status.Code(err) != codes.Internal ||
				!strings.Contains(err.Error(), "idx_jobs_automatic_schedule_slot") ||
				!strings.Contains(err.Error(), "23505") {
				t.Fatalf("duplicate slot error = %v (code %s), want Internal slot unique violation "+
					"on idx_jobs_automatic_schedule_slot (23505)", err, status.Code(err))
			}
			assertExactlyOneReplacement("after duplicate slot attempt")
		})
	}
}

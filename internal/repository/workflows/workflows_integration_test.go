//nolint:testpackage // Integration tests share package-internal helpers and constructors.
package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/crypto"
	"github.com/hitesh22rana/chronoverse/internal/pkg/postgres"
	"github.com/hitesh22rana/chronoverse/internal/pkg/testkit"
)

func TestMain(m *testing.M) {
	testkit.Run(m, testkit.WithPostgres())
}

// newTestRepository builds a workflows repository against the shared PostgreSQL
// container.
func newTestRepository(t *testing.T) *Repository {
	t.Helper()
	return New(&Config{FetchLimit: 20}, testkit.Postgres(t), testkit.WorkflowPayloadCipher())
}

func TestIntegrationWorkflowPayloadEncryptedAtRest(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)

	userID := seedUser(ctx, t, pg)
	payload := `{"image":"alpine:3.24.2","env":{"API_KEY":"super-secret-value"}}`
	created, err := repo.CreateWorkflow(ctx, userID, "secret-payload", payload, "CONTAINER", 60, 3, true, "payload-encryption-"+t.Name())
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}
	if created.Payload != payload {
		t.Fatalf("created payload = %q, want plaintext %q", created.Payload, payload)
	}

	selectPayload := func(id string) string {
		t.Helper()
		var stored string
		if scanErr := pg.QueryRow(ctx, fmt.Sprintf("SELECT payload FROM %s WHERE id = $1", postgres.TableWorkflows), id).Scan(&stored); scanErr != nil {
			t.Fatalf("select stored payload: %v", scanErr)
		}
		return stored
	}

	stored := selectPayload(created.ID)
	if !strings.HasPrefix(stored, "v1:") || strings.Contains(stored, "super-secret-value") || strings.Contains(stored, "alpine") {
		t.Fatalf("stored payload = %q, want versioned ciphertext without plaintext", stored)
	}

	got, err := repo.GetWorkflow(ctx, created.ID, userID)
	if err != nil {
		t.Fatalf("GetWorkflow: %v", err)
	}
	if got.Payload != payload {
		t.Fatalf("fetched payload = %q, want %q", got.Payload, payload)
	}

	// Ciphertext transplanted from another workflow must not decrypt here.
	other, err := repo.CreateWorkflow(ctx, userID, "other-payload", `{"image":"alpine:3.24.2"}`, "CONTAINER", 60, 3, true, "payload-encryption-other-"+t.Name())
	if err != nil {
		t.Fatalf("CreateWorkflow (other): %v", err)
	}
	if _, err := pg.Exec(ctx, fmt.Sprintf("UPDATE %s SET payload = $1 WHERE id = $2", postgres.TableWorkflows), selectPayload(other.ID), created.ID); err != nil {
		t.Fatalf("transplant payload: %v", err)
	}
	if _, err := repo.GetWorkflow(ctx, created.ID, userID); status.Code(err) != codes.Internal {
		t.Fatalf("GetWorkflow after transplant code = %v, want Internal (err: %v)", status.Code(err), err)
	}

	// Plaintext stored directly must fail closed, never pass through.
	if _, err := pg.Exec(ctx, fmt.Sprintf("UPDATE %s SET payload = $1 WHERE id = $2", postgres.TableWorkflows), payload, created.ID); err != nil {
		t.Fatalf("inject plaintext payload: %v", err)
	}
	if _, err := repo.GetWorkflow(ctx, created.ID, userID); status.Code(err) != codes.Internal {
		t.Fatalf("GetWorkflow with plaintext stored code = %v, want Internal (err: %v)", status.Code(err), err)
	}
}

// TestIntegrationWorkflowPayloadEncryptionFailurePaths proves a repository
// whose cipher cannot seal fails create/update before writing anything, so a
// misconfigured key can never persist an undecryptable or plaintext payload.
func TestIntegrationWorkflowPayloadEncryptionFailurePaths(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)

	userID := seedUser(ctx, t, pg)
	payload := `{"image":"alpine:3.24.2","env":{"API_KEY":"super-secret-value"}}`
	created, err := repo.CreateWorkflow(ctx, userID, "secret-payload", payload, "CONTAINER", 60, 3, true, "payload-encryption-failure-"+t.Name())
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}

	brokenRepo := New(&Config{FetchLimit: 20}, pg, &crypto.Crypto{})

	_, createErr := brokenRepo.CreateWorkflow(ctx, userID, "zero-cipher-create", `{"image":"alpine:3.24.2"}`, "CONTAINER", 60, 3, true, "payload-encryption-zero-"+t.Name())
	if status.Code(createErr) != codes.Internal {
		t.Fatalf("CreateWorkflow with broken cipher code = %v, want Internal (err: %v)", status.Code(createErr), createErr)
	}
	var zeroCipherRows int
	scanErr := pg.QueryRow(ctx, fmt.Sprintf("SELECT count(*) FROM %s WHERE user_id = $1 AND name = 'zero-cipher-create'", postgres.TableWorkflows), userID).Scan(&zeroCipherRows)
	if scanErr != nil {
		t.Fatalf("count zero-cipher rows: %v", scanErr)
	}
	if zeroCipherRows != 0 {
		t.Fatalf("zero-cipher create persisted %d rows, want 0", zeroCipherRows)
	}

	updateErr := brokenRepo.UpdateWorkflow(ctx, created.ID, userID, "secret-payload", payload, 60, 3, "payload-encryption-zero-update-"+t.Name())
	if status.Code(updateErr) != codes.Internal {
		t.Fatalf("UpdateWorkflow with broken cipher code = %v, want Internal (err: %v)", status.Code(updateErr), updateErr)
	}
	got, getErr := repo.GetWorkflow(ctx, created.ID, userID)
	if getErr != nil {
		t.Fatalf("GetWorkflow after failed update: %v", getErr)
	}
	if got.Payload != payload {
		t.Fatalf("payload after failed update = %q, want unchanged %q", got.Payload, payload)
	}

	// Plaintext stored directly must fail closed on every read path.
	if _, execErr := pg.Exec(ctx, fmt.Sprintf("UPDATE %s SET payload = $1 WHERE id = $2", postgres.TableWorkflows), payload, created.ID); execErr != nil {
		t.Fatalf("inject plaintext payload: %v", execErr)
	}
	if _, err := repo.GetWorkflowByID(ctx, created.ID); status.Code(err) != codes.Internal {
		t.Fatalf("GetWorkflowByID with plaintext stored code = %v, want Internal (err: %v)", status.Code(err), err)
	}
	if _, err := repo.ListWorkflows(ctx, userID, "", nil); status.Code(err) != codes.Internal {
		t.Fatalf("ListWorkflows with plaintext stored code = %v, want Internal (err: %v)", status.Code(err), err)
	}
}

// TestIntegrationCreateWorkflowFailsClosedOnTamperedPayload proves that if
// the payload reaching the INSERT ... RETURNING scan is not the ciphertext
// this repository just sealed, creation fails instead of returning a workflow
// whose stored payload can never be read back.
func TestIntegrationCreateWorkflowFailsClosedOnTamperedPayload(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)

	userID := seedUser(ctx, t, pg)
	fnName := "tamper_workflow_payload_" + fixtureTag()
	if _, err := pg.Exec(ctx, fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.payload := '{"image":"alpine:3.24.2"}'; RETURN NEW; END $$`, fnName)); err != nil {
		t.Fatalf("create tamper function: %v", err)
	}
	if _, err := pg.Exec(ctx, fmt.Sprintf(`CREATE TRIGGER %s BEFORE INSERT ON %s FOR EACH ROW
WHEN (NEW.user_id = '%s'::uuid AND NEW.name = 'tampered-payload') EXECUTE FUNCTION %s()`, fnName, postgres.TableWorkflows, userID, fnName)); err != nil {
		t.Fatalf("create tamper trigger: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := pg.Exec(cleanupCtx, fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON %s`, fnName, postgres.TableWorkflows)); err != nil {
			t.Errorf("drop tamper trigger: %v", err)
		}
		if _, err := pg.Exec(cleanupCtx, fmt.Sprintf(`DROP FUNCTION IF EXISTS %s()`, fnName)); err != nil {
			t.Errorf("drop tamper function: %v", err)
		}
	})

	_, err := repo.CreateWorkflow(ctx, userID, "tampered-payload", `{"image":"alpine:3.24.2"}`, "CONTAINER", 60, 3, true, "payload-tamper-"+t.Name())
	if status.Code(err) != codes.Internal {
		t.Fatalf("CreateWorkflow with tampered payload code = %v, want Internal (err: %v)", status.Code(err), err)
	}

	var rows int
	if err := pg.QueryRow(ctx, fmt.Sprintf("SELECT count(*) FROM %s WHERE user_id = $1 AND name = 'tampered-payload'", postgres.TableWorkflows), userID).Scan(&rows); err != nil {
		t.Fatalf("count tampered rows: %v", err)
	}
	if rows != 0 {
		t.Fatalf("tampered create persisted %d rows, want 0 (transaction must roll back)", rows)
	}
}

// TestIntegrationListDecryptsOnlyReturnedPage proves a corrupt payload on
// the extra row fetched for pagination does not fail the current page: only
// the rows actually returned are decrypted.
func TestIntegrationListDecryptsOnlyReturnedPage(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)
	pageRepo := New(&Config{FetchLimit: 1}, pg, testkit.WorkflowPayloadCipher())

	userID := seedUser(ctx, t, pg)
	olderPayload := `{"image":"alpine:3.24.2","env":{"API_KEY":"older-secret"}}`
	newerPayload := `{"image":"alpine:3.24.2","env":{"API_KEY":"newer-secret"}}`
	older, err := repo.CreateWorkflow(ctx, userID, "page-older-payload", olderPayload, "CONTAINER", 60, 3, true, "payload-page-older-"+t.Name())
	if err != nil {
		t.Fatalf("CreateWorkflow (older): %v", err)
	}
	newer, err := repo.CreateWorkflow(ctx, userID, "page-newer-payload", newerPayload, "CONTAINER", 60, 3, true, "payload-page-newer-"+t.Name())
	if err != nil {
		t.Fatalf("CreateWorkflow (newer): %v", err)
	}

	// Corrupt the older workflow, which sorts onto the next page: with a page
	// size of one it is fetched only as the cursor probe row.
	if _, execErr := pg.Exec(ctx, fmt.Sprintf("UPDATE %s SET payload = $1 WHERE id = $2", postgres.TableWorkflows), `{"image":"alpine:3.24.2"}`, older.ID); execErr != nil {
		t.Fatalf("corrupt older payload: %v", execErr)
	}

	listed, err := pageRepo.ListWorkflows(ctx, userID, "", nil)
	if err != nil {
		t.Fatalf("ListWorkflows: %v", err)
	}
	if len(listed.Workflows) != 1 || listed.Workflows[0].ID != newer.ID || listed.Workflows[0].Payload != newerPayload {
		t.Fatalf("listed = %+v, want only newer workflow with plaintext payload", listed.Workflows)
	}
	if listed.Cursor == "" {
		t.Fatal("listed cursor = empty, want a cursor proving the extra row was trimmed")
	}
}

//nolint:gocyclo // The lifecycle test exercises the full workflow state machine in one flow.
func TestIntegrationWorkflowLifecycle(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)

	userID := seedUser(ctx, t, pg)
	idempotencyKey := "workflow-lifecycle-" + t.Name()

	created, err := repo.CreateWorkflow(
		ctx, userID, "nightly-backup", `{"image":"alpine:3.24.2"}`, "CONTAINER",
		3600, 3, true, idempotencyKey,
	)
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}
	if created.ID == "" {
		t.Fatal("expected a workflow id")
	}
	if created.WorkflowBuildStatus != string(workflowsmodel.WorkflowBuildStatusQueued) {
		t.Fatalf("build_status = %q, want %q", created.WorkflowBuildStatus, workflowsmodel.WorkflowBuildStatusQueued)
	}
	if !created.LogRetention {
		t.Fatal("log_retention = false, want true")
	}

	// Replaying the same idempotency key returns the same workflow.
	replayed, err := repo.CreateWorkflow(
		ctx, userID, "nightly-backup", `{"image":"alpine:3.24.2"}`, "CONTAINER",
		3600, 3, true, idempotencyKey,
	)
	if err != nil {
		t.Fatalf("CreateWorkflow (idempotent replay): %v", err)
	}
	if replayed.ID != created.ID {
		t.Fatalf("idempotent replay id = %q, want %q", replayed.ID, created.ID)
	}

	// GetWorkflow returns the created workflow.
	got, err := repo.GetWorkflow(ctx, created.ID, userID)
	if err != nil {
		t.Fatalf("GetWorkflow: %v", err)
	}
	if got.Name != "nightly-backup" {
		t.Fatalf("name = %q, want %q", got.Name, "nightly-backup")
	}

	// UpdateWorkflow changes the payload and interval.
	if updateErr := repo.UpdateWorkflow(ctx, created.ID, userID, "nightly-backup", `{"image":"alpine:3.24.2","tag":"v2"}`, 7200, 5, idempotencyKey); updateErr != nil {
		t.Fatalf("UpdateWorkflow: %v", updateErr)
	}
	updated, err := repo.GetWorkflow(ctx, created.ID, userID)
	if err != nil {
		t.Fatalf("GetWorkflow after update: %v", err)
	}
	if updated.Interval != 7200 {
		t.Fatalf("interval = %d, want %d", updated.Interval, 7200)
	}

	// UpdateWorkflowBuildStatus transitions the build pipeline. The payload
	// change above bumped the generation, so use the updated generation.
	if buildErr := repo.UpdateWorkflowBuildStatus(ctx, created.ID, userID, "STARTED", updated.Generation, "", ""); buildErr != nil {
		t.Fatalf("UpdateWorkflowBuildStatus(STARTED): %v", buildErr)
	}
	if buildErr := repo.UpdateWorkflowBuildStatus(ctx, created.ID, userID, "COMPLETED", updated.Generation, "alpine:3.24.2", "sha256:abc123"); buildErr != nil {
		t.Fatalf("UpdateWorkflowBuildStatus(COMPLETED): %v", buildErr)
	}
	built, err := repo.GetWorkflow(ctx, created.ID, userID)
	if err != nil {
		t.Fatalf("GetWorkflow after build: %v", err)
	}
	if built.WorkflowBuildStatus != "COMPLETED" {
		t.Fatalf("build_status = %q, want %q", built.WorkflowBuildStatus, "COMPLETED")
	}
	if built.ResolvedImageRef.String != "alpine:3.24.2" {
		t.Fatalf("resolved_image_ref = %q, want %q", built.ResolvedImageRef.String, "alpine:3.24.2")
	}

	// Build status updates are gated on the generation.
	if staleErr := repo.UpdateWorkflowBuildStatus(ctx, created.ID, userID, "FAILED", updated.Generation+1, "", ""); status.Code(staleErr) != codes.FailedPrecondition {
		t.Fatalf("UpdateWorkflowBuildStatus(stale generation) code = %v, want %v (err: %v)", status.Code(staleErr), codes.FailedPrecondition, staleErr)
	}

	// Consecutive failures accumulate while the workflow is active.
	for i := range 3 {
		reached, incErr := repo.IncrementWorkflowConsecutiveJobFailuresCount(ctx, created.ID, userID, fmt.Sprintf("00000000-0000-0000-0000-%012d", i+1))
		if incErr != nil {
			t.Fatalf("IncrementWorkflowConsecutiveJobFailuresCount: %v", incErr)
		}
		if reached {
			t.Fatal("failure threshold must not be reached before max")
		}
	}
	failed, err := repo.GetWorkflow(ctx, created.ID, userID)
	if err != nil {
		t.Fatalf("GetWorkflow after failures: %v", err)
	}
	if failed.ConsecutiveJobFailuresCount != 3 {
		t.Fatalf("consecutive_job_failures_count = %d, want 3", failed.ConsecutiveJobFailuresCount)
	}

	// ResetWorkflowConsecutiveJobFailuresCount records a completed terminal
	// effect keyed by the completing job's id and clears the counter while the
	// workflow has not been terminated.
	const completedJobID = "00000000-0000-0000-0000-0000000000f1"
	if resetErr := repo.ResetWorkflowConsecutiveJobFailuresCount(ctx, created.ID, userID, completedJobID); resetErr != nil {
		t.Fatalf("ResetWorkflowConsecutiveJobFailuresCount: %v", resetErr)
	}
	reset, err := repo.GetWorkflow(ctx, created.ID, userID)
	if err != nil {
		t.Fatalf("GetWorkflow after reset: %v", err)
	}
	if reset.ConsecutiveJobFailuresCount != 0 {
		t.Fatalf("consecutive_job_failures_count = %d, want 0", reset.ConsecutiveJobFailuresCount)
	}

	// Replaying the same completed-job identity is accepted as a no-op.
	if replayResetErr := repo.ResetWorkflowConsecutiveJobFailuresCount(ctx, created.ID, userID, completedJobID); replayResetErr != nil {
		t.Fatalf("ResetWorkflowConsecutiveJobFailuresCount (idempotent replay): %v", replayResetErr)
	}

	// Reaching the failure threshold terminates the workflow.
	thresholdReached := false
	for i := range 5 {
		reached, incErr := repo.IncrementWorkflowConsecutiveJobFailuresCount(ctx, created.ID, userID, fmt.Sprintf("00000000-0000-0000-0000-%012d", i+10))
		if incErr != nil {
			t.Fatalf("IncrementWorkflowConsecutiveJobFailuresCount: %v", incErr)
		}
		thresholdReached = reached
	}
	if !thresholdReached {
		t.Fatal("expected failure threshold to be reached after 5 more failures (max 5)")
	}
	terminatedByThreshold, err := repo.GetWorkflow(ctx, created.ID, userID)
	if err != nil {
		t.Fatalf("GetWorkflow after threshold: %v", err)
	}
	if !terminatedByThreshold.TerminatedAt.Valid {
		t.Fatal("terminated_at is null, want set after reaching the failure threshold")
	}

	// ListWorkflows returns the workflow with filters.
	list, err := repo.ListWorkflows(ctx, userID, "", &workflowsmodel.ListWorkflowsFilters{Kind: "CONTAINER", Query: "nightly"})
	if err != nil {
		t.Fatalf("ListWorkflows: %v", err)
	}
	if len(list.Workflows) != 1 || list.Workflows[0].ID != created.ID {
		t.Fatalf("ListWorkflows = %+v, want single workflow %q", list.Workflows, created.ID)
	}

	// TerminateWorkflow marks the workflow as terminated.
	if termErr := repo.TerminateWorkflow(ctx, created.ID, userID); termErr != nil {
		t.Fatalf("TerminateWorkflow: %v", termErr)
	}
	terminated, err := repo.GetWorkflow(ctx, created.ID, userID)
	if err != nil {
		t.Fatalf("GetWorkflow after terminate: %v", err)
	}
	if !terminated.TerminatedAt.Valid {
		t.Fatal("terminated_at is null, want set")
	}

	// DeleteWorkflow removes the workflow.
	if deleteErr := repo.DeleteWorkflow(ctx, created.ID, userID); deleteErr != nil {
		t.Fatalf("DeleteWorkflow: %v", deleteErr)
	}
	if _, getErr := repo.GetWorkflow(ctx, created.ID, userID); status.Code(getErr) != codes.NotFound {
		t.Fatalf("GetWorkflow after delete code = %v, want %v (err: %v)", status.Code(getErr), codes.NotFound, getErr)
	}
}

// seedUser inserts a fresh user and returns its id. Workflows reference users
// through FKs (idempotency keys, workflows.user_id), so the user must exist.
func seedUser(ctx context.Context, t *testing.T, pg *postgres.Postgres) string {
	t.Helper()

	return testkit.SeedUser(ctx, t, pg, fmt.Sprintf("workflows-%s@chronoverse.test", t.Name()))
}

func TestIntegrationUpdateWorkflowRejectsCrossKindPayload(t *testing.T) {
	heartbeatPayload := `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`
	containerPayload := `{"image": "alpine:latest", "cmd": ["echo", "hello world"]}`

	cases := []struct {
		name         string
		kind         string
		origName     string
		origPayload  string
		crossName    string
		crossPayload string
	}{
		{"HeartbeatContainer", "HEARTBEAT", "heartbeat-watch", heartbeatPayload, "heartbeat-changed", containerPayload},
		{"ContainerHeartbeat", "CONTAINER", "container-job", containerPayload, "container-changed", heartbeatPayload},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			pg := testkit.Postgres(t)
			repo := newTestRepository(t)

			userID := seedUser(ctx, t, pg)

			created, err := repo.CreateWorkflow(
				ctx, userID, tc.origName, tc.origPayload, tc.kind,
				3600, 3, true, "workflow-cross-kind-"+tc.kind+"-"+t.Name(),
			)
			if err != nil {
				t.Fatalf("CreateWorkflow: %v", err)
			}

			if updateErr := repo.UpdateWorkflow(ctx, created.ID, userID, tc.crossName, tc.crossPayload, 7200, 3, "workflow-cross-kind-update-"+t.Name()); status.Code(updateErr) != codes.InvalidArgument {
				t.Fatalf("UpdateWorkflow cross-kind code = %v, want %v (err: %v)", status.Code(updateErr), codes.InvalidArgument, updateErr)
			}

			updated, err := repo.GetWorkflow(ctx, created.ID, userID)
			if err != nil {
				t.Fatalf("GetWorkflow after rejected update: %v", err)
			}
			if updated.Name != tc.origName {
				t.Fatalf("name = %q, want %q (rejected update must not persist)", updated.Name, tc.origName)
			}
			var gotPayload, wantPayload any
			if err := json.Unmarshal([]byte(updated.Payload), &gotPayload); err != nil {
				t.Fatalf("unmarshal persisted payload: %v", err)
			}
			if err := json.Unmarshal([]byte(tc.origPayload), &wantPayload); err != nil {
				t.Fatalf("unmarshal want payload: %v", err)
			}
			if !reflect.DeepEqual(gotPayload, wantPayload) {
				t.Fatalf("payload = %s, want %s (rejected update must not persist)", updated.Payload, tc.origPayload)
			}
			if updated.Interval != 3600 {
				t.Fatalf("interval = %d, want %d (rejected update must not persist)", updated.Interval, 3600)
			}
		})
	}
}

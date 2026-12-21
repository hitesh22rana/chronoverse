//nolint:testpackage // Integration tests share package-internal helpers and constructors.
package workflows

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/crypto"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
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
	payload := `{"env":{"API_KEY":"super-secret-value"},"image":"alpine:3.24.2"}`
	created, err := repo.CreateWorkflow(ctx, userID, "secret-payload", payload, "CONTAINER",
		workflowsmodel.Schedule{CronExpression: "0 * * * *", Timezone: "UTC"},
		3, true, "payload-encryption-"+t.Name())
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
	other, err := repo.CreateWorkflow(ctx, userID, "other-payload", `{"image":"alpine:3.24.2"}`, "CONTAINER",
		workflowsmodel.Schedule{CronExpression: "0 * * * *", Timezone: "UTC"},
		3, true, "payload-encryption-other-"+t.Name())
	if err != nil {
		t.Fatalf("CreateWorkflow (other): %v", err)
	}
	if _, err := pg.Exec(ctx, fmt.Sprintf("UPDATE %s SET payload = $1 WHERE id = $2", postgres.TableWorkflows), selectPayload(other.ID), created.ID); err != nil {
		t.Fatalf("transplant payload: %v", err)
	}
	if _, err := repo.GetWorkflow(ctx, created.ID, userID); status.Code(err) != codes.DataLoss {
		t.Fatalf("GetWorkflow after transplant code = %v, want DataLoss (err: %v)", status.Code(err), err)
	}

	// Plaintext stored directly must fail closed, never pass through.
	if _, err := pg.Exec(ctx, fmt.Sprintf("UPDATE %s SET payload = $1 WHERE id = $2", postgres.TableWorkflows), payload, created.ID); err != nil {
		t.Fatalf("inject plaintext payload: %v", err)
	}
	if _, err := repo.GetWorkflow(ctx, created.ID, userID); status.Code(err) != codes.DataLoss {
		t.Fatalf("GetWorkflow with plaintext stored code = %v, want DataLoss (err: %v)", status.Code(err), err)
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
	payload := `{"env":{"API_KEY":"super-secret-value"},"image":"alpine:3.24.2"}`
	created, err := repo.CreateWorkflow(ctx, userID, "secret-payload", payload, "CONTAINER",
		workflowsmodel.Schedule{CronExpression: "0 * * * *", Timezone: "UTC"},
		3, true, "payload-encryption-failure-"+t.Name())
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}

	brokenRepo := New(&Config{FetchLimit: 20}, pg, &crypto.Crypto{})

	_, createErr := brokenRepo.CreateWorkflow(ctx, userID, "zero-cipher-create", `{"image":"alpine:3.24.2"}`, "CONTAINER",
		workflowsmodel.Schedule{CronExpression: "0 * * * *", Timezone: "UTC"},
		3, true, "payload-encryption-zero-"+t.Name())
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

	_, updateErr := brokenRepo.UpdateWorkflow(ctx, created.ID, userID, "secret-payload", payload,
		workflowsmodel.Schedule{CronExpression: "0 * * * *", Timezone: "UTC"},
		3, created.ConfigRevision, "payload-encryption-zero-update-"+t.Name())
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
	if _, err := repo.GetWorkflowByID(ctx, created.ID); status.Code(err) != codes.DataLoss {
		t.Fatalf("GetWorkflowByID with plaintext stored code = %v, want DataLoss (err: %v)", status.Code(err), err)
	}
	if _, err := repo.ListWorkflows(ctx, userID, "", nil); status.Code(err) != codes.DataLoss {
		t.Fatalf("ListWorkflows with plaintext stored code = %v, want DataLoss (err: %v)", status.Code(err), err)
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

	_, err := repo.CreateWorkflow(ctx, userID, "tampered-payload", `{"image":"alpine:3.24.2"}`, "CONTAINER",
		workflowsmodel.Schedule{CronExpression: "0 * * * *", Timezone: "UTC"},
		3, true, "payload-tamper-"+t.Name())
	if status.Code(err) != codes.DataLoss {
		t.Fatalf("CreateWorkflow with tampered payload code = %v, want DataLoss (err: %v)", status.Code(err), err)
	}

	var rows int
	if err := pg.QueryRow(ctx, fmt.Sprintf("SELECT count(*) FROM %s WHERE user_id = $1 AND name = 'tampered-payload'", postgres.TableWorkflows), userID).Scan(&rows); err != nil {
		t.Fatalf("count tampered rows: %v", err)
	}
	if rows != 0 {
		t.Fatalf("tampered create persisted %d rows, want 0 (transaction must roll back)", rows)
	}
}

// TestIntegrationUpdateRepairsUndecryptablePayloadDuringBuild proves an
// owner update that replaces a corrupt stored payload forces a rebuild
// even when the image (build hash) is unchanged and a build is in flight:
// the generation bump fences the stale build's late failure transition and
// a build event is emitted for the repaired payload.
func TestIntegrationUpdateRepairsUndecryptablePayloadDuringBuild(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)

	userID := seedUser(ctx, t, pg)
	payload := `{"image":"alpine:3.24.2","cmd":["echo","hello"]}`
	created, err := repo.CreateWorkflow(ctx, userID, "repair-payload", payload, "CONTAINER", workflowsmodel.Schedule{CronExpression: "0 * * * *", Timezone: "UTC"}, 3, true, "payload-repair-"+t.Name())
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}
	if statusErr := repo.UpdateWorkflowBuildStatus(ctx, created.ID, userID, workflowsmodel.WorkflowBuildStatusStarted.ToString(), created.Generation, "", ""); statusErr != nil {
		t.Fatalf("UpdateWorkflowBuildStatus(STARTED): %v", statusErr)
	}

	// Corrupt the stored payload while the build is in flight: reseal it
	// under a foreign key so the stored form stays structurally valid
	// ciphertext (>= nonce+tag length, valid base64) that only fails
	// authentication, the wrong-key corruption shape.
	otherCipher, cipherErr := crypto.New("fedcba9876543210fedcba9876543210")
	if cipherErr != nil {
		t.Fatal(cipherErr)
	}
	foreignPayload, sealErr := otherCipher.EncryptAtRest(payload, created.ID)
	if sealErr != nil {
		t.Fatal(sealErr)
	}
	if _, execErr := pg.Exec(ctx, fmt.Sprintf("UPDATE %s SET payload = $1 WHERE id = $2", postgres.TableWorkflows), foreignPayload, created.ID); execErr != nil {
		t.Fatalf("corrupt payload: %v", execErr)
	}

	// The owner re-saves the same workflow (same image): this repairs the
	// stored ciphertext and must queue a fresh build at a new generation.
	if _, updateErr := repo.UpdateWorkflow(ctx, created.ID, userID, "repair-payload", payload,
		workflowsmodel.Schedule{CronExpression: "0 * * * *", Timezone: "UTC"},
		3, created.ConfigRevision, "payload-repair-update-"+t.Name()); updateErr != nil {
		t.Fatalf("UpdateWorkflow(repair): %v", updateErr)
	}

	state := readWorkflowMutationState(ctx, t, pg, created.ID)
	// Repairing an undecryptable payload replaces a configuration that
	// cannot be compared, so it counts as a change and moves the revision.
	if state.ConfigRevision != created.ConfigRevision+1 {
		t.Fatalf("config_revision after repair = %d, want %d", state.ConfigRevision, created.ConfigRevision+1)
	}
	if state.Generation != created.Generation+1 {
		t.Fatalf("generation after repair = %d, want %d", state.Generation, created.Generation+1)
	}
	if state.BuildStatus != workflowsmodel.WorkflowBuildStatusQueued.ToString() {
		t.Fatalf("build_status after repair = %q, want QUEUED", state.BuildStatus)
	}
	buildAction := workflowsmodel.ActionBuild.ToString()
	assertEventKeys(
		t,
		"build events",
		workflowActionEventKeys(ctx, t, pg, created.ID, buildAction),
		idempotency.WorkflowEventKey(created.ID, buildAction, created.Generation),
		idempotency.WorkflowEventKey(created.ID, buildAction, state.Generation),
	)

	got, err := repo.GetWorkflow(ctx, created.ID, userID)
	if err != nil {
		t.Fatalf("GetWorkflow after repair: %v", err)
	}
	if want := `{"cmd":["echo","hello"],"image":"alpine:3.24.2"}`; got.Payload != want {
		t.Fatalf("payload after repair = %q, want canonical %q", got.Payload, want)
	}

	// The stale in-flight build's late failure is fenced by generation.
	err = repo.UpdateWorkflowBuildStatus(ctx, created.ID, userID, workflowsmodel.WorkflowBuildStatusFailed.ToString(), created.Generation, "", "")
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("stale build failure code = %v, want FailedPrecondition (err: %v)", status.Code(err), err)
	}
	if after := readWorkflowMutationState(ctx, t, pg, created.ID); after.BuildStatus != workflowsmodel.WorkflowBuildStatusQueued.ToString() {
		t.Fatalf("build_status after stale failure = %q, want QUEUED", after.BuildStatus)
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
	olderPayload := `{"env":{"API_KEY":"older-secret"},"image":"alpine:3.24.2"}`
	newerPayload := `{"env":{"API_KEY":"newer-secret"},"image":"alpine:3.24.2"}`
	older, err := repo.CreateWorkflow(ctx, userID, "page-older-payload", olderPayload, "CONTAINER",
		workflowsmodel.Schedule{CronExpression: "0 * * * *", Timezone: "UTC"},
		3, true, "payload-page-older-"+t.Name())
	if err != nil {
		t.Fatalf("CreateWorkflow (older): %v", err)
	}
	newer, err := repo.CreateWorkflow(ctx, userID, "page-newer-payload", newerPayload, "CONTAINER",
		workflowsmodel.Schedule{CronExpression: "0 * * * *", Timezone: "UTC"},
		3, true, "payload-page-newer-"+t.Name())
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

// TestIntegrationWorkflowPayloadCanonicalizesEscapedJSON proves the sealed
// representation is the canonical JSON the request hash covers: unicode
// escapes normalize to their UTF-8 characters and object keys are sorted,
// so escape-heavy payloads cannot inflate stored rows or list responses the
// way they did when the previous JSONB column normalized them on write.
func TestIntegrationWorkflowPayloadCanonicalizesEscapedJSON(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)

	userID := seedUser(ctx, t, pg)
	payload := `{"image":"alpine:3.24.2","env":{"GREETING":"\u0048\u0065\u006c\u006c\u006f"}}`
	want := `{"env":{"GREETING":"Hello"},"image":"alpine:3.24.2"}`
	created, err := repo.CreateWorkflow(ctx, userID, "escaped-payload", payload, "CONTAINER",
		workflowsmodel.Schedule{CronExpression: "0 * * * *", Timezone: "UTC"},
		3, true, "payload-canonical-"+t.Name())
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}
	if created.Payload != want {
		t.Fatalf("created payload = %q, want canonical %q", created.Payload, want)
	}

	got, err := repo.GetWorkflow(ctx, created.ID, userID)
	if err != nil {
		t.Fatalf("GetWorkflow: %v", err)
	}
	if got.Payload != want {
		t.Fatalf("fetched payload = %q, want canonical %q", got.Payload, want)
	}

	// Literal HTML-significant characters must stay literal in the sealed
	// form, never expand to six-byte Unicode escapes.
	htmlPayload := `{"env":{"HTML":"<b>&amp;</b>"},"image":"alpine:3.24.2"}`
	htmlCreated, err := repo.CreateWorkflow(ctx, userID, "html-payload", htmlPayload, "CONTAINER",
		workflowsmodel.Schedule{CronExpression: "0 * * * *", Timezone: "UTC"},
		3, true, "payload-canonical-html-"+t.Name())
	if err != nil {
		t.Fatalf("CreateWorkflow (html): %v", err)
	}
	if htmlCreated.Payload != htmlPayload {
		t.Fatalf("created html payload = %q, want literal %q", htmlCreated.Payload, htmlPayload)
	}
	var stored string
	if scanErr := pg.QueryRow(ctx, fmt.Sprintf("SELECT payload FROM %s WHERE id = $1", postgres.TableWorkflows), htmlCreated.ID).Scan(&stored); scanErr != nil {
		t.Fatalf("select stored html payload: %v", scanErr)
	}
	decryptedStored, err := testkit.WorkflowPayloadCipher().DecryptAtRest(stored, htmlCreated.ID)
	if err != nil {
		t.Fatalf("decrypt stored html payload: %v", err)
	}
	if decryptedStored != htmlPayload {
		t.Fatalf("decrypted stored html payload = %q, want literal %q", decryptedStored, htmlPayload)
	}
}

// TestIntegrationGetWorkflowMetadataIgnoresCorruptPayload proves lifecycle
// metadata stays readable when the stored payload cannot be decrypted, so
// termination and cleanup can proceed while payload reads fail closed.
func TestIntegrationGetWorkflowMetadataIgnoresCorruptPayload(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)

	userID := seedUser(ctx, t, pg)
	var workflowID string
	if err := pg.QueryRow(ctx, fmt.Sprintf(`
		INSERT INTO %s (user_id, name, payload, kind, cron_expression, timezone, log_retention, generation)
		VALUES ($1, 'metadata-only', 'not-ciphertext', 'CONTAINER', '0 * * * *', 'UTC', TRUE, 7)
		RETURNING id::text
	`, postgres.TableWorkflows), userID).Scan(&workflowID); err != nil {
		t.Fatalf("seed corrupt-payload workflow: %v", err)
	}

	got, err := repo.GetWorkflowMetadata(ctx, workflowID, "")
	if err != nil {
		t.Fatalf("GetWorkflowMetadata: %v", err)
	}
	if got.ID != workflowID || got.UserID != userID || got.Name != "metadata-only" ||
		got.Kind != "CONTAINER" || !got.LogRetention || got.Generation != 7 || got.TerminatedAt.Valid {
		t.Fatalf("GetWorkflowMetadata = %+v, want stored lifecycle metadata", got)
	}

	_, workflowErr := repo.GetWorkflow(ctx, workflowID, userID)
	if status.Code(workflowErr) != codes.DataLoss {
		t.Fatalf("GetWorkflow with corrupt payload code = %v, want DataLoss (err: %v)", status.Code(workflowErr), workflowErr)
	}

	_, ownerErr := repo.GetWorkflowMetadata(ctx, workflowID, "00000000-0000-0000-0000-000000000002")
	if status.Code(ownerErr) != codes.NotFound {
		t.Fatalf("GetWorkflowMetadata wrong owner code = %v, want NotFound (err: %v)", status.Code(ownerErr), ownerErr)
	}
	owned, err := repo.GetWorkflowMetadata(ctx, workflowID, userID)
	if err != nil || owned.ID != workflowID {
		t.Fatalf("GetWorkflowMetadata owner = (%+v, %v), want the workflow", owned, err)
	}
}

// TestIntegrationGetWorkflowMetadataErrors proves missing workflows and
// canceled contexts surface the same read errors as the payload read paths.
func TestIntegrationGetWorkflowMetadataErrors(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)

	userID := seedUser(ctx, t, pg)
	created, err := repo.CreateWorkflow(ctx, userID, "metadata-errors", `{"image":"alpine:3.24.2"}`, "CONTAINER",
		workflowsmodel.Schedule{CronExpression: "0 * * * *", Timezone: "UTC"},
		3, true, "metadata-errors-"+t.Name())
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}

	_, missingErr := repo.GetWorkflowMetadata(ctx, "00000000-0000-0000-0000-000000000001", "")
	if status.Code(missingErr) != codes.NotFound {
		t.Fatalf("GetWorkflowMetadata missing code = %v, want NotFound (err: %v)", status.Code(missingErr), missingErr)
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	_, canceledErr := repo.GetWorkflowMetadata(cancelCtx, created.ID, "")
	if status.Code(canceledErr) != codes.Canceled {
		t.Fatalf("GetWorkflowMetadata canceled code = %v, want Canceled (err: %v)", status.Code(canceledErr), canceledErr)
	}
}

// TestIntegrationWorkflowPayloadSizeLimit proves oversized canonical
// payloads are rejected on create and update before anything is written, so
// no accepted workflow can become unfetchable over gRPC response limits.
func TestIntegrationWorkflowPayloadSizeLimit(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)

	userID := seedUser(ctx, t, pg)
	oversized := `{"env":{"DATA":"` + strings.Repeat("a", maxWorkflowPayloadBytes) + `"},"image":"alpine:3.24.2"}`

	if _, err := repo.CreateWorkflow(ctx, userID, "oversized-payload", oversized, "CONTAINER",
		workflowsmodel.Schedule{CronExpression: "0 * * * *", Timezone: "UTC"},
		3, true, "payload-size-"+t.Name()); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("CreateWorkflow oversized code = %v, want InvalidArgument (err: %v)", status.Code(err), err)
	}

	small := `{"image":"alpine:3.24.2"}`
	created, err := repo.CreateWorkflow(ctx, userID, "small-payload", small, "CONTAINER", workflowsmodel.Schedule{CronExpression: "0 * * * *", Timezone: "UTC"}, 3, true, "payload-size-small-"+t.Name())
	if err != nil {
		t.Fatalf("CreateWorkflow small: %v", err)
	}
	_, updateErr := repo.UpdateWorkflow(ctx, created.ID, userID, "small-payload", oversized,
		workflowsmodel.Schedule{CronExpression: "0 * * * *", Timezone: "UTC"},
		3, created.ConfigRevision, "payload-size-update-"+t.Name())
	if status.Code(updateErr) != codes.InvalidArgument {
		t.Fatalf("UpdateWorkflow oversized code = %v, want InvalidArgument (err: %v)", status.Code(updateErr), updateErr)
	}

	got, err := repo.GetWorkflow(ctx, created.ID, userID)
	if err != nil {
		t.Fatalf("GetWorkflow after rejected update: %v", err)
	}
	if got.Payload != small {
		t.Fatalf("payload after rejected update = %q, want unchanged %q", got.Payload, small)
	}
}

func insertBigWorkflows(ctx context.Context, t *testing.T, pg *postgres.Postgres, cipher *crypto.Crypto, userID, plain string, count int) {
	t.Helper()

	for i := 0; i < count; i++ {
		id := uuid.Must(uuid.NewV7()).String()
		encrypted, encErr := cipher.EncryptAtRest(plain, id)
		if encErr != nil {
			t.Fatalf("encrypt big payload %d: %v", i, encErr)
		}
		if _, execErr := pg.Exec(ctx, fmt.Sprintf(`
			INSERT INTO
				%s (id, user_id, name, payload, kind, cron_expression, timezone)
			VALUES
				($1, $2, $3, $4, 'CONTAINER', '0 * * * *', 'UTC')
		`, postgres.TableWorkflows), id, userID, fmt.Sprintf("big-%d", i), encrypted); execErr != nil {
			t.Fatalf("insert big workflow %d: %v", i, execErr)
		}
	}
}

// TestIntegrationListTrimsByCiphertextSize proves list pagination stays
// within the response size budget: with ten workflows whose stored payloads
// cannot all fit one response, the first page is trimmed by size and the
// cursor walks the remainder without skipping or repeating rows.
func TestIntegrationListTrimsByCiphertextSize(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)

	userID := seedUser(ctx, t, pg)
	bigPlain := `{"env":{"DATA":"` + strings.Repeat("a", 300000) + `"},"image":"alpine:3.24.2"}`
	cipher := testkit.WorkflowPayloadCipher()
	insertBigWorkflows(ctx, t, pg, cipher, userID, bigPlain, 10)

	pageRepo := New(&Config{FetchLimit: 10}, pg, cipher)
	seen := make(map[string]struct{})
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 10 {
			t.Fatal("pagination did not terminate")
		}
		listed, err := pageRepo.ListWorkflows(ctx, userID, cursor, nil)
		if err != nil {
			t.Fatalf("ListWorkflows page %d: %v", pages, err)
		}
		if pages == 0 && (len(listed.Workflows) >= 10 || len(listed.Workflows) == 0) {
			t.Fatalf("first page = %d workflows, want a size-trimmed partial page", len(listed.Workflows))
		}
		for _, w := range listed.Workflows {
			if _, dup := seen[w.ID]; dup {
				t.Fatalf("workflow %s returned twice", w.ID)
			}
			seen[w.ID] = struct{}{}
			if w.Payload != bigPlain {
				t.Fatalf("payload for %s = %d bytes, want the big payload", w.ID, len(w.Payload))
			}
		}
		if listed.Cursor == "" {
			break
		}
		// The repository takes the raw cursor; the service layer normally
		// base64-decodes the response cursor before passing it back.
		decodedCursor, err := base64.StdEncoding.DecodeString(listed.Cursor)
		if err != nil {
			t.Fatalf("decode page cursor: %v", err)
		}
		cursor = string(decodedCursor)
	}
	if len(seen) != 10 {
		t.Fatalf("seen = %d workflows across pages, want 10", len(seen))
	}
}

// TestIntegrationWorkflowPayloadRejectsMalformedSurrogates proves payloads
// with unpaired Unicode surrogate escapes are rejected on create and update
// instead of being silently rewritten with replacement characters.
func TestIntegrationWorkflowPayloadRejectsMalformedSurrogates(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)

	userID := seedUser(ctx, t, pg)
	malformed := `{"env":{"GREETING":"a\ud800b"},"image":"alpine:3.24.2"}`

	if _, err := repo.CreateWorkflow(ctx, userID, "surrogate-payload", malformed, "CONTAINER",
		workflowsmodel.Schedule{CronExpression: "0 * * * *", Timezone: "UTC"},
		3, true, "payload-surrogate-"+t.Name()); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("CreateWorkflow malformed surrogate code = %v, want InvalidArgument (err: %v)", status.Code(err), err)
	}

	created, err := repo.CreateWorkflow(ctx, userID, "small-payload", `{"image":"alpine:3.24.2"}`, "CONTAINER",
		workflowsmodel.Schedule{CronExpression: "0 * * * *", Timezone: "UTC"},
		3, true, "payload-surrogate-small-"+t.Name())
	if err != nil {
		t.Fatalf("CreateWorkflow small: %v", err)
	}
	_, updateErr := repo.UpdateWorkflow(ctx, created.ID, userID, "small-payload", malformed,
		workflowsmodel.Schedule{CronExpression: "0 * * * *", Timezone: "UTC"},
		3, created.ConfigRevision, "payload-surrogate-update-"+t.Name())
	if status.Code(updateErr) != codes.InvalidArgument {
		t.Fatalf("UpdateWorkflow malformed surrogate code = %v, want InvalidArgument (err: %v)", status.Code(updateErr), updateErr)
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
		ctx, userID, "nightly-backup", `{"image":"alpine:3.25.1"}`, "CONTAINER",
		workflowsmodel.Schedule{CronExpression: "0 0 * * *", Timezone: "UTC"}, 3, true, idempotencyKey,
	)
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}
	if created.ID == "" {
		t.Fatal("expected a workflow id")
	}
	if created.ConfigRevision != 1 {
		t.Fatalf("config_revision = %d, want the initial 1", created.ConfigRevision)
	}
	if created.WorkflowBuildStatus != string(workflowsmodel.WorkflowBuildStatusQueued) {
		t.Fatalf("build_status = %q, want %q", created.WorkflowBuildStatus, workflowsmodel.WorkflowBuildStatusQueued)
	}
	if !created.LogRetention {
		t.Fatal("log_retention = false, want true")
	}

	// Replaying the same idempotency key returns the same workflow.
	replayed, err := repo.CreateWorkflow(
		ctx, userID, "nightly-backup", `{"image":"alpine:3.25.1"}`, "CONTAINER",
		workflowsmodel.Schedule{CronExpression: "0 0 * * *", Timezone: "UTC"}, 3, true, idempotencyKey,
	)
	if err != nil {
		t.Fatalf("CreateWorkflow (idempotent replay): %v", err)
	}
	if replayed.ID != created.ID {
		t.Fatalf("idempotent replay id = %q, want %q", replayed.ID, created.ID)
	}
	if replayed.ConfigRevision != created.ConfigRevision {
		t.Fatalf("idempotent replay config_revision = %d, want %d", replayed.ConfigRevision, created.ConfigRevision)
	}

	// GetWorkflow returns the created workflow.
	got, err := repo.GetWorkflow(ctx, created.ID, userID)
	if err != nil {
		t.Fatalf("GetWorkflow: %v", err)
	}
	if got.Name != "nightly-backup" {
		t.Fatalf("name = %q, want %q", got.Name, "nightly-backup")
	}

	// UpdateWorkflow changes the payload and schedule.
	if _, updateErr := repo.UpdateWorkflow(
		ctx, created.ID, userID, "nightly-backup", `{"image":"alpine:3.25.1","tag":"v2"}`,
		workflowsmodel.Schedule{CronExpression: "0 0 * * 0", Timezone: "UTC"}, 5, created.ConfigRevision, idempotencyKey,
	); updateErr != nil {
		t.Fatalf("UpdateWorkflow: %v", updateErr)
	}
	updated, err := repo.GetWorkflow(ctx, created.ID, userID)
	if err != nil {
		t.Fatalf("GetWorkflow after update: %v", err)
	}
	if updated.ConfigRevision != created.ConfigRevision+1 {
		t.Fatalf("config_revision after update = %d, want %d", updated.ConfigRevision, created.ConfigRevision+1)
	}
	if updated.CronExpression != "0 0 * * 0" || updated.Timezone != "UTC" {
		t.Fatalf("schedule = %q %q, want %q UTC", updated.CronExpression, updated.Timezone, "0 0 * * 0")
	}

	// UpdateWorkflowBuildStatus transitions the build pipeline. The payload
	// change above bumped the generation, so use the updated generation.
	if buildErr := repo.UpdateWorkflowBuildStatus(ctx, created.ID, userID, "STARTED", updated.Generation, "", ""); buildErr != nil {
		t.Fatalf("UpdateWorkflowBuildStatus(STARTED): %v", buildErr)
	}
	if buildErr := repo.UpdateWorkflowBuildStatus(ctx, created.ID, userID, "COMPLETED", updated.Generation, "alpine:3.25.1", "sha256:abc123"); buildErr != nil {
		t.Fatalf("UpdateWorkflowBuildStatus(COMPLETED): %v", buildErr)
	}
	built, err := repo.GetWorkflow(ctx, created.ID, userID)
	if err != nil {
		t.Fatalf("GetWorkflow after build: %v", err)
	}
	if built.WorkflowBuildStatus != "COMPLETED" {
		t.Fatalf("build_status = %q, want %q", built.WorkflowBuildStatus, "COMPLETED")
	}
	if built.ResolvedImageRef.String != "alpine:3.25.1" {
		t.Fatalf("resolved_image_ref = %q, want %q", built.ResolvedImageRef.String, "alpine:3.25.1")
	}

	// Build status updates are gated on the generation.
	if staleErr := repo.UpdateWorkflowBuildStatus(ctx, created.ID, userID, "FAILED", updated.Generation+1, "", ""); status.Code(staleErr) != codes.FailedPrecondition {
		t.Fatalf("UpdateWorkflowBuildStatus(stale generation) code = %v, want %v (err: %v)", status.Code(staleErr), codes.FailedPrecondition, staleErr)
	}

	// Consecutive failures accumulate while the workflow is active.
	for i := range 3 {
		reached, incErr := repo.IncrementWorkflowConsecutiveJobFailuresCount(ctx, created.ID, userID, fmt.Sprintf("00000000-0000-0000-0000-%012d", i+1), built.Generation)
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
		reached, incErr := repo.IncrementWorkflowConsecutiveJobFailuresCount(ctx, created.ID, userID, fmt.Sprintf("00000000-0000-0000-0000-%012d", i+10), built.Generation)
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
				workflowsmodel.Schedule{CronExpression: "0 0 * * *", Timezone: "UTC"}, 3, true, "workflow-cross-kind-"+tc.kind+"-"+t.Name(),
			)
			if err != nil {
				t.Fatalf("CreateWorkflow: %v", err)
			}

			_, updateErr := repo.UpdateWorkflow(
				ctx, created.ID, userID, tc.crossName, tc.crossPayload,
				workflowsmodel.Schedule{CronExpression: "0 0 * * 0", Timezone: "UTC"}, 3, created.ConfigRevision, "workflow-cross-kind-update-"+t.Name(),
			)
			if status.Code(updateErr) != codes.InvalidArgument {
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
			if updated.CronExpression != "0 0 * * *" {
				t.Fatalf("cron_expression = %q, want %q (rejected update must not persist)", updated.CronExpression, "0 0 * * *")
			}
		})
	}
}

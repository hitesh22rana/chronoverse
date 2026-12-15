package testkit

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/hitesh22rana/chronoverse/internal/pkg/crypto"
	postgrespkg "github.com/hitesh22rana/chronoverse/internal/pkg/postgres"
)

// WorkflowPayloadCipher returns the fixed-key cipher tests use for workflow
// payloads at rest. Workflow rows seeded directly and rows read back through
// the workflows repository must share it (and the per-workflow AAD below).
func WorkflowPayloadCipher() *crypto.Crypto {
	cipher, err := crypto.New("0123456789abcdef0123456789abcdef")
	if err != nil {
		panic(err)
	}
	return cipher
}

// encryptSeedPayload encrypts a fixture payload with the fixed test key,
// which cannot fail; an error here is a programming error, not a test failure.
func encryptSeedPayload(payload, workflowID string) string {
	encrypted, err := WorkflowPayloadCipher().EncryptAtRest(payload, workflowID)
	if err != nil {
		panic(err)
	}
	return encrypted
}

// SeedUser inserts a user row into the shared PostgreSQL instance and returns
// its id. Many repository schemas reference users(id), so integration tests
// need a real row before inserting dependent rows (workflows, jobs, ...).
func SeedUser(ctx context.Context, t *testing.T, pg *postgrespkg.Postgres, email string) string {
	t.Helper()

	var userID string
	if err := pg.QueryRow(ctx, `
		INSERT INTO users (email, password)
		VALUES ($1, 'hash')
		RETURNING id
	`, email).Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	return userID
}

// SeedWorkflow inserts a workflow row owned by the given user with a default
// CONTAINER payload and COMPLETED build status, returning its id. The payload
// is stored encrypted with WorkflowPayloadCipher, bound to the generated ID,
// exactly as the workflows repository stores it.
func SeedWorkflow(ctx context.Context, t *testing.T, pg *postgrespkg.Postgres, userID, name string) string {
	t.Helper()

	workflowID := uuid.Must(uuid.NewV7()).String()
	payload := encryptSeedPayload(`{}`, workflowID)

	if err := pg.QueryRow(ctx, `
		INSERT INTO
			workflows (
				id,
				user_id,
				name,
				payload,
				kind,
				build_status,
				interval,
				log_retention
			)
		VALUES
			($1, $2, $3, $4, 'CONTAINER', 'COMPLETED', 1, TRUE)
		RETURNING
			id
	`, workflowID, userID, name, payload).Scan(&workflowID); err != nil {
		t.Fatalf("seed workflow: %v", err)
	}
	return workflowID
}

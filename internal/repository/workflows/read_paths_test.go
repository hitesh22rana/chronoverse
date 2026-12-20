//nolint:testpackage // Tests unexported read-error and replay helpers without widening production API.
package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/commandidempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/crypto"
	"github.com/hitesh22rana/chronoverse/internal/pkg/testkit"
)

// TestMapWorkflowReadErrorReportsEveryOutcome proves a read distinguishes a
// missing workflow, a malformed identity and a real database failure.
func TestMapWorkflowReadErrorReportsEveryOutcome(t *testing.T) {
	t.Parallel()

	repo := New(&Config{}, nil, nil)
	fault := errors.New("connection lost")
	for _, tc := range []struct {
		name, message string
		err           error
		wantCode      codes.Code
	}{
		{name: "Missing", err: pgx.ErrNoRows, wantCode: codes.NotFound, message: "workflow not found or not owned by user"},
		{name: "MalformedIdentity", err: &pgconn.PgError{Code: "22P02"}, wantCode: codes.InvalidArgument, message: "invalid workflow ID"},
		{name: "DatabaseFailure", err: fault, wantCode: codes.Internal, message: "failed to get workflow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := repo.mapWorkflowReadError(tc.err, "workflow not found or not owned by user")
			if status.Code(err) != tc.wantCode || !strings.Contains(status.Convert(err).Message(), tc.message) {
				t.Fatalf("mapWorkflowReadError(%v) = %v, want %s containing %q", tc.err, err, tc.wantCode, tc.message)
			}
		})
	}
}

type replayCommitTx struct {
	pgx.Tx
	commitErr error
}

func (tx *replayCommitTx) Commit(context.Context) error { return tx.commitErr }

func trimTestRow(id string, payloadLen, nameRunes int) *workflowsmodel.WorkflowByUserIDResponse {
	return &workflowsmodel.WorkflowByUserIDResponse{
		ID:                  id,
		Name:                strings.Repeat("é", nameRunes),
		Payload:             strings.Repeat("a", payloadLen),
		Kind:                "CONTAINER",
		WorkflowBuildStatus: "COMPLETED",
		CreatedAt:           time.Date(2026, time.December, 15, 12, 0, 0, 0, time.UTC),
	}
}

func TestTrimListPage(t *testing.T) {
	t.Parallel()

	cursorOf := func(row *workflowsmodel.WorkflowByUserIDResponse) string {
		return fmt.Sprintf("%s%c%s", row.ID, delimiter, row.CreatedAt.Format(time.RFC3339Nano))
	}

	t.Run("count trim points cursor at first excluded row", func(t *testing.T) {
		t.Parallel()

		rows := []*workflowsmodel.WorkflowByUserIDResponse{trimTestRow("id-0", 10, 1), trimTestRow("id-1", 10, 1), trimTestRow("id-2", 10, 1)}
		page, cursor := trimListPage(rows, 2)
		if len(page) != 2 || page[1].ID != "id-1" {
			t.Fatalf("page = %d rows, want first two", len(page))
		}
		if cursor != cursorOf(rows[2]) {
			t.Fatalf("cursor = %q, want %q", cursor, cursorOf(rows[2]))
		}
	})

	t.Run("metadata lengths count towards the budget", func(t *testing.T) {
		t.Parallel()

		rows := make([]*workflowsmodel.WorkflowByUserIDResponse, 10)
		for i := range rows {
			rows[i] = trimTestRow(fmt.Sprintf("id-%d", i), 314000, 255)
		}
		page, cursor := trimListPage(rows, 10)
		if len(page) != 9 {
			t.Fatalf("page = %d rows, want 9 after metadata-aware size trim", len(page))
		}
		if cursor != cursorOf(rows[9]) {
			t.Fatalf("cursor = %q, want %q", cursor, cursorOf(rows[9]))
		}
	})

	t.Run("first row always kept", func(t *testing.T) {
		t.Parallel()

		rows := []*workflowsmodel.WorkflowByUserIDResponse{trimTestRow("id-0", 4000000, 1)}
		page, cursor := trimListPage(rows, 10)
		if len(page) != 1 || cursor != "" {
			t.Fatalf("page = %d rows cursor %q, want the single row and no cursor", len(page), cursor)
		}
	})

	t.Run("no trim within budget", func(t *testing.T) {
		t.Parallel()

		rows := []*workflowsmodel.WorkflowByUserIDResponse{trimTestRow("id-0", 10, 1), trimTestRow("id-1", 10, 1)}
		page, cursor := trimListPage(rows, 10)
		if len(page) != 2 || cursor != "" {
			t.Fatalf("page = %d rows cursor %q, want both rows and no cursor", len(page), cursor)
		}
	})
}

// TestReplayCreatedWorkflowDecryptsStoredPayload proves a replay returns the
// plaintext payload for stored ciphertext and fails closed for stored
// plaintext, which no writer produces anymore.
func TestReplayCreatedWorkflowDecryptsStoredPayload(t *testing.T) {
	t.Parallel()

	repo := &Repository{payloadCipher: testkit.WorkflowPayloadCipher()}
	plain := `{"image":"alpine:3.24.2"}`
	encrypted, err := repo.payloadCipher.EncryptAtRest(plain, testWorkflowID)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name    string
		stored  string
		want    string
		wantErr bool
	}{
		{name: "Ciphertext", stored: encrypted, want: plain},
		{name: "PlaintextRejected", stored: plain, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			response, err := json.Marshal(workflowsmodel.GetWorkflowResponse{ID: testWorkflowID, Payload: tc.stored})
			if err != nil {
				t.Fatal(err)
			}
			res, err := repo.replayCreatedWorkflow(context.Background(), &replayCommitTx{}, &commandidempotency.Reservation{ResourceID: testWorkflowID, Response: response})
			if tc.wantErr {
				if res != nil || status.Code(err) != codes.DataLoss {
					t.Fatalf("replay = (%+v, %v), want nil and DataLoss", res, err)
				}
				return
			}
			if err != nil || res.Payload != tc.want {
				t.Fatalf("replay = (%+v, %v), want payload %q", res, err, tc.want)
			}
		})
	}
}

// TestDecryptPayloadRejectsEmptyStoredPayload proves an empty stored payload
// is treated as tampering, not as a legitimate empty workflow: every write
// path seals its payload, even an empty plaintext seals to non-empty
// ciphertext, so an empty stored value can only come from tampering.
func TestDecryptPayloadRejectsEmptyStoredPayload(t *testing.T) {
	t.Parallel()

	repo := &Repository{payloadCipher: testkit.WorkflowPayloadCipher()}
	payload, err := repo.decryptPayload("", testWorkflowID)
	if status.Code(err) != codes.DataLoss || payload != "" {
		t.Fatalf("decryptPayload(empty) = (%q, %v), want empty and DataLoss", payload, err)
	}
}

// TestReplayCreatedWorkflowWrongKeyReturnsRecordedID proves an idempotent
// create replay under a wrong key still returns the recorded workflow ID
// (the only result the create operation exposes), while payload reads stay
// fail-closed and non-decryption failures still surface.
func TestReplayCreatedWorkflowWrongKeyReturnsRecordedID(t *testing.T) {
	t.Parallel()

	encrypted, err := testkit.WorkflowPayloadCipher().EncryptAtRest(`{"image":"alpine:3.22"}`, testWorkflowID)
	if err != nil {
		t.Fatal(err)
	}
	response, err := json.Marshal(workflowsmodel.GetWorkflowResponse{ID: testWorkflowID, Payload: encrypted})
	if err != nil {
		t.Fatal(err)
	}
	reservation := &commandidempotency.Reservation{ResourceID: testWorkflowID, Response: response}

	otherCipher, err := crypto.New("fedcba9876543210fedcba9876543210")
	if err != nil {
		t.Fatal(err)
	}
	res, err := (&Repository{payloadCipher: otherCipher}).replayCreatedWorkflow(context.Background(), &replayCommitTx{}, reservation)
	if err != nil || res.ID != testWorkflowID || res.Payload != "" {
		t.Fatalf("wrong-key replay = (%+v, %v), want recorded ID with empty payload and no error", res, err)
	}

	res2, err := (&Repository{payloadCipher: &crypto.Crypto{}}).replayCreatedWorkflow(context.Background(), &replayCommitTx{}, reservation)
	if res2 != nil || status.Code(err) != codes.Internal {
		t.Fatalf("zero-cipher replay = (%+v, %v), want nil and Internal", res2, err)
	}
}

// TestReplayCreatedWorkflowRejectsDamagedSnapshots proves identity mismatch
// and malformed ciphertext snapshots fail closed instead of falling back to
// the recorded ID.
func TestReplayCreatedWorkflowRejectsDamagedSnapshots(t *testing.T) {
	t.Parallel()

	repo := &Repository{payloadCipher: testkit.WorkflowPayloadCipher()}

	otherEncrypted, err := testkit.WorkflowPayloadCipher().EncryptAtRest(`{"image":"alpine:3.22"}`, "other-id")
	if err != nil {
		t.Fatal(err)
	}
	mismatchResponse, err := json.Marshal(workflowsmodel.GetWorkflowResponse{ID: "other-id", Payload: otherEncrypted})
	if err != nil {
		t.Fatal(err)
	}
	mismatchReservation := &commandidempotency.Reservation{ResourceID: testWorkflowID, Response: mismatchResponse}
	res, err := repo.replayCreatedWorkflow(context.Background(), &replayCommitTx{}, mismatchReservation)
	if res != nil || status.Code(err) != codes.Internal {
		t.Fatalf("mismatched replay = (%+v, %v), want nil and Internal", res, err)
	}

	// Truncated ciphertext is valid base64 but too short to hold a nonce
	// plus tag, so it is damaged data rather than wrong-key ciphertext and
	// must not fall back to the recorded ID.
	for _, stored := range []string{"v1:not-base64!", "v1:", "v1:AAAA"} {
		garbageResponse, err := json.Marshal(workflowsmodel.GetWorkflowResponse{ID: testWorkflowID, Payload: stored})
		if err != nil {
			t.Fatal(err)
		}
		garbageReservation := &commandidempotency.Reservation{ResourceID: testWorkflowID, Response: garbageResponse}
		res, err = repo.replayCreatedWorkflow(context.Background(), &replayCommitTx{}, garbageReservation)
		if res != nil || status.Code(err) != codes.DataLoss {
			t.Fatalf("damaged replay (%q) = (%+v, %v), want nil and DataLoss", stored, res, err)
		}
	}
}

// TestReplayCreatedWorkflowTransplantedCiphertextReturnsRecordedIDOnly pins
// the documented weaker guarantee of create-replay recovery: ciphertext
// transplanted from another workflow while the snapshot ID matches the ledger
// is indistinguishable from wrong-key ciphertext under GCM, so the replay
// returns the recorded ID with an empty payload and never the foreign
// plaintext. A future tightening of the fallback must fail this test and make
// the change deliberate.
func TestReplayCreatedWorkflowTransplantedCiphertextReturnsRecordedIDOnly(t *testing.T) {
	t.Parallel()

	repo := &Repository{payloadCipher: testkit.WorkflowPayloadCipher()}
	foreign, err := testkit.WorkflowPayloadCipher().EncryptAtRest(`{"image":"alpine:3.22"}`, "other-id")
	if err != nil {
		t.Fatal(err)
	}
	response, err := json.Marshal(workflowsmodel.GetWorkflowResponse{ID: testWorkflowID, Payload: foreign})
	if err != nil {
		t.Fatal(err)
	}
	res, err := repo.replayCreatedWorkflow(context.Background(), &replayCommitTx{}, &commandidempotency.Reservation{ResourceID: testWorkflowID, Response: response})
	if err != nil || res.ID != testWorkflowID || res.Payload != "" {
		t.Fatalf("transplanted replay = (%+v, %v), want the recorded ID with an empty payload", res, err)
	}
}

// TestReplayCreatedWorkflowReportsCommitAndDecodeFailures proves a replay does
// not report success when the transaction cannot commit or the stored snapshot
// cannot be decoded.
func TestReplayCreatedWorkflowReportsCommitAndDecodeFailures(t *testing.T) {
	t.Parallel()

	fault := errors.New("connection lost")
	for _, tc := range []struct {
		name        string
		tx          *replayCommitTx
		reservation *commandidempotency.Reservation
		message     string
	}{
		{
			name:        "CommitRefused",
			tx:          &replayCommitTx{commitErr: fault},
			reservation: &commandidempotency.Reservation{ResourceID: testWorkflowID},
			message:     "failed to commit idempotency replay",
		},
		{
			name:        "CorruptSnapshot",
			tx:          &replayCommitTx{},
			reservation: &commandidempotency.Reservation{ResourceID: testWorkflowID, Response: json.RawMessage("{")},
			message:     "failed to decode workflow replay",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res, err := (&Repository{}).replayCreatedWorkflow(context.Background(), tc.tx, tc.reservation)
			if res != nil || status.Code(err) != codes.Internal || !strings.Contains(status.Convert(err).Message(), tc.message) {
				t.Fatalf("replay = (%+v, %v), want nil and Internal containing %q", res, err, tc.message)
			}
		})
	}
}

// TestReplayUpdatedWorkflowConfigRevisionReportsEveryOutcome proves the
// update replay returns the recorded revision and fails closed on commit
// failure, malformed ledger JSON, and a missing or non-positive revision.
func TestReplayUpdatedWorkflowConfigRevisionReportsEveryOutcome(t *testing.T) {
	t.Parallel()

	fault := errors.New("connection lost")
	for _, tc := range []struct {
		name        string
		tx          *replayCommitTx
		reservation *commandidempotency.Reservation
		want        int64
		message     string
	}{
		{
			name:        "Recorded",
			tx:          &replayCommitTx{},
			reservation: &commandidempotency.Reservation{Response: json.RawMessage(`{"id":"w1","config_revision":7}`)},
			want:        7,
		},
		{
			name:        "CommitRefused",
			tx:          &replayCommitTx{commitErr: fault},
			reservation: &commandidempotency.Reservation{Response: json.RawMessage(`{"config_revision":7}`)},
			message:     "failed to commit idempotency replay",
		},
		{
			name:        "MalformedJSON",
			tx:          &replayCommitTx{},
			reservation: &commandidempotency.Reservation{Response: json.RawMessage("{")},
			message:     "failed to decode workflow update replay",
		},
		{
			name:        "MissingRevision",
			tx:          &replayCommitTx{},
			reservation: &commandidempotency.Reservation{Response: json.RawMessage(`{"id":"w1"}`)},
			message:     "missing its config revision",
		},
		{
			name:        "ZeroRevision",
			tx:          &replayCommitTx{},
			reservation: &commandidempotency.Reservation{Response: json.RawMessage(`{"config_revision":0}`)},
			message:     "missing its config revision",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := replayUpdatedWorkflowConfigRevision(context.Background(), tc.tx, tc.reservation)
			if tc.message == "" {
				if err != nil || got != tc.want {
					t.Fatalf("replay = (%d, %v), want (%d, nil)", got, err, tc.want)
				}
				return
			}
			if got != 0 || status.Code(err) != codes.Internal || !strings.Contains(status.Convert(err).Message(), tc.message) {
				t.Fatalf("replay = (%d, %v), want 0 and Internal containing %q", got, err, tc.message)
			}
		})
	}
}

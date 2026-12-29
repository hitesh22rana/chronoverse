//nolint:testpackage // Tests the unexported stale-event helper without widening production API.
package workflows

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
)

func TestWorkflowRequestHashCanonicalizesPayload(t *testing.T) {
	t.Parallel()

	canonicalA, err := workflowRequestHash(map[string]any{"payload": `{ "image": "alpine" }`, "name": "workflow"})
	if err != nil {
		t.Fatalf("workflowRequestHashes() error = %v", err)
	}
	canonicalB, err := workflowRequestHash(map[string]any{"payload": `{"image":"alpine"}`, "name": "workflow"})
	if err != nil {
		t.Fatalf("workflowRequestHashes() canonical input error = %v", err)
	}
	if canonicalA != canonicalB {
		t.Fatalf("canonical hashes differ: %q != %q", canonicalA, canonicalB)
	}
}

func TestEscapeLikeQueryNeutralizesWildcards(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		`%_%`:   `\%\_\%`,
		`100%`:  `100\%`,
		`a_b`:   `a\_b`,
		`a\b`:   `a\\b`,
		`plain`: `plain`,
	}
	for query, want := range cases {
		if got := escapeLikeQuery(query); got != want {
			t.Fatalf("escapeLikeQuery(%q) = %q, want %q", query, got, want)
		}
	}
}

func TestDecideWorkflowUpdateAction(t *testing.T) {
	t.Parallel()

	const (
		currentGeneration     int64 = 3
		currentConfigRevision int64 = 5
		currentCron                 = "*/5 * * * *"
		newCron                     = "*/10 * * * *"
		currentTimezone             = "UTC"
		newTimezone                 = "America/New_York"
		buildHash                   = "build-hash"
	)

	tests := []struct {
		name                           string
		currentBuildHash               sql.NullString
		currentBuildStatus             string
		reactivatingTerminatedWorkflow bool
		currentPayloadUndecryptable    bool
		otherFieldsChanged             bool
		newBuildHash                   string
		newBuildHashValid              bool
		newCronExpression              string
		newTimezone                    string
		want                           updateWorkflowActionDecision
	}{
		{
			name: "terminated started workflow queues build",
			currentBuildHash: sql.NullString{
				String: buildHash,
				Valid:  true,
			},
			currentBuildStatus:             workflowsmodel.WorkflowBuildStatusStarted.ToString(),
			reactivatingTerminatedWorkflow: true,
			newBuildHash:                   buildHash,
			newBuildHashValid:              true,
			newCronExpression:              currentCron,
			want: updateWorkflowActionDecision{
				buildRequired:            true,
				rescheduleRequired:       false,
				resetConsecutiveFailures: true,
				nextGeneration:           currentGeneration + 1,
				// Pure reactivation: identical configuration, but the
				// lifecycle transition itself moves the revision once,
				// so editors holding the terminated revision conflict.
				nextConfigRevision: currentConfigRevision + 1,
				buildStatus:        workflowsmodel.WorkflowBuildStatusQueued.ToString(),
			},
		},
		{
			name: "terminated completed workflow queues build",
			currentBuildHash: sql.NullString{
				String: buildHash,
				Valid:  true,
			},
			currentBuildStatus:             workflowsmodel.WorkflowBuildStatusCompleted.ToString(),
			reactivatingTerminatedWorkflow: true,
			newBuildHash:                   buildHash,
			newBuildHashValid:              true,
			newCronExpression:              currentCron,
			want: updateWorkflowActionDecision{
				buildRequired:            true,
				rescheduleRequired:       false,
				resetConsecutiveFailures: true,
				nextGeneration:           currentGeneration + 1,
				nextConfigRevision:       currentConfigRevision + 1,
				buildStatus:              workflowsmodel.WorkflowBuildStatusQueued.ToString(),
			},
		},
		{
			name: "active completed schedule change reschedules",
			currentBuildHash: sql.NullString{
				String: buildHash,
				Valid:  true,
			},
			currentBuildStatus:             workflowsmodel.WorkflowBuildStatusCompleted.ToString(),
			reactivatingTerminatedWorkflow: false,
			newBuildHash:                   buildHash,
			newBuildHashValid:              true,
			newCronExpression:              newCron,
			want: updateWorkflowActionDecision{
				buildRequired:            false,
				rescheduleRequired:       true,
				resetConsecutiveFailures: true,
				nextGeneration:           currentGeneration + 1,
				nextConfigRevision:       currentConfigRevision + 1,
			},
		},
		{
			name: "active started schedule change waits for build completion",
			currentBuildHash: sql.NullString{
				String: buildHash,
				Valid:  true,
			},
			currentBuildStatus:             workflowsmodel.WorkflowBuildStatusStarted.ToString(),
			reactivatingTerminatedWorkflow: false,
			newBuildHash:                   buildHash,
			newBuildHashValid:              true,
			newCronExpression:              newCron,
			want: updateWorkflowActionDecision{
				buildRequired:            false,
				rescheduleRequired:       false,
				resetConsecutiveFailures: true,
				nextGeneration:           currentGeneration,
				nextConfigRevision:       currentConfigRevision + 1,
			},
		},
		{
			name: "active build hash change queues build",
			currentBuildHash: sql.NullString{
				String: buildHash,
				Valid:  true,
			},
			currentBuildStatus:             workflowsmodel.WorkflowBuildStatusCompleted.ToString(),
			reactivatingTerminatedWorkflow: false,
			newBuildHash:                   "new-build-hash",
			newBuildHashValid:              true,
			newCronExpression:              currentCron,
			want: updateWorkflowActionDecision{
				buildRequired:            true,
				rescheduleRequired:       false,
				resetConsecutiveFailures: true,
				nextGeneration:           currentGeneration + 1,
				nextConfigRevision:       currentConfigRevision,
				buildStatus:              workflowsmodel.WorkflowBuildStatusQueued.ToString(),
			},
		},
		{
			// Repairing a corrupt payload during an in-flight build must
			// fence the stale build by generation, even though the image
			// (and therefore the build hash) is unchanged.
			name: "undecryptable payload repair during started build queues build",
			currentBuildHash: sql.NullString{
				String: buildHash,
				Valid:  true,
			},
			currentBuildStatus:             workflowsmodel.WorkflowBuildStatusStarted.ToString(),
			reactivatingTerminatedWorkflow: false,
			currentPayloadUndecryptable:    true,
			newBuildHash:                   buildHash,
			newBuildHashValid:              true,
			newCronExpression:              currentCron,
			want: updateWorkflowActionDecision{
				buildRequired:            true,
				rescheduleRequired:       false,
				resetConsecutiveFailures: true,
				nextGeneration:           currentGeneration + 1,
				nextConfigRevision:       currentConfigRevision + 1,
				buildStatus:              workflowsmodel.WorkflowBuildStatusQueued.ToString(),
			},
		},
		{
			name: "undecryptable payload repair after completion queues build",
			currentBuildHash: sql.NullString{
				String: buildHash,
				Valid:  true,
			},
			currentBuildStatus:             workflowsmodel.WorkflowBuildStatusCompleted.ToString(),
			reactivatingTerminatedWorkflow: false,
			currentPayloadUndecryptable:    true,
			newBuildHash:                   buildHash,
			newBuildHashValid:              true,
			newCronExpression:              currentCron,
			want: updateWorkflowActionDecision{
				buildRequired:            true,
				rescheduleRequired:       false,
				resetConsecutiveFailures: true,
				nextGeneration:           currentGeneration + 1,
				nextConfigRevision:       currentConfigRevision + 1,
				buildStatus:              workflowsmodel.WorkflowBuildStatusQueued.ToString(),
			},
		},
		{
			name: "active completed timezone change reschedules",
			currentBuildHash: sql.NullString{
				String: buildHash,
				Valid:  true,
			},
			currentBuildStatus:             workflowsmodel.WorkflowBuildStatusCompleted.ToString(),
			reactivatingTerminatedWorkflow: false,
			newBuildHash:                   buildHash,
			newBuildHashValid:              true,
			newCronExpression:              currentCron,
			newTimezone:                    newTimezone,
			want: updateWorkflowActionDecision{
				buildRequired:            false,
				rescheduleRequired:       true,
				resetConsecutiveFailures: true,
				nextGeneration:           currentGeneration + 1,
				nextConfigRevision:       currentConfigRevision + 1,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if tt.newTimezone == "" {
				tt.newTimezone = currentTimezone
			}
			if got := decideWorkflowUpdateAction(
				tt.currentBuildHash,
				currentGeneration,
				currentConfigRevision,
				workflowsmodel.Schedule{CronExpression: currentCron, Timezone: currentTimezone},
				tt.currentBuildStatus,
				tt.reactivatingTerminatedWorkflow,
				tt.currentPayloadUndecryptable,
				tt.otherFieldsChanged,
				tt.newBuildHash,
				tt.newBuildHashValid,
				workflowsmodel.Schedule{CronExpression: tt.newCronExpression, Timezone: tt.newTimezone},
			); got != tt.want {
				t.Fatalf("decideWorkflowUpdateAction() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestValidateWorkflowPayloadKind(t *testing.T) {
	t.Parallel()

	const (
		heartbeatPayload = `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`
		containerPayload = `{"image": "alpine:latest", "cmd": ["echo", "hello world"]}`
	)

	tests := []struct {
		name    string
		kind    string
		payload string
		wantErr bool
	}{
		{
			name:    "heartbeat kind accepts heartbeat payload",
			kind:    workflowsmodel.KindHeartbeat.ToString(),
			payload: heartbeatPayload,
		},
		{
			name:    "container kind accepts container payload",
			kind:    workflowsmodel.KindContainer.ToString(),
			payload: containerPayload,
		},
		{
			name:    "heartbeat kind rejects container payload",
			kind:    workflowsmodel.KindHeartbeat.ToString(),
			payload: containerPayload,
			wantErr: true,
		},
		{
			name:    "container kind rejects heartbeat payload",
			kind:    workflowsmodel.KindContainer.ToString(),
			payload: heartbeatPayload,
			wantErr: true,
		},
		{
			name:    "unknown kind rejects any payload",
			kind:    "CRON",
			payload: heartbeatPayload,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if err := validateWorkflowPayloadKind(tt.kind, tt.payload); (err != nil) != tt.wantErr {
				t.Fatalf("validateWorkflowPayloadKind() err = %v, wantErr = %v", err, tt.wantErr)
			}
		})
	}
}

func TestUpdateWorkflowBuildStatusRejectsMalformedUUIDsBeforeDatabase(t *testing.T) {
	t.Parallel()
	repo := New(&Config{FetchLimit: 20}, nil, nil)
	for _, tc := range []struct {
		name, workflowID, userID string
	}{
		{name: "workflow", workflowID: "not-a-workflow", userID: "11111111-1111-4111-8111-111111111111"},
		{name: "user", workflowID: "550e8400-e29b-41d4-a716-446655440000", userID: "not-a-user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := repo.UpdateWorkflowBuildStatus(t.Context(), tc.workflowID, tc.userID, "STARTED", 1, "", "")
			if got := status.Code(err); got != codes.InvalidArgument {
				t.Fatalf("UpdateWorkflowBuildStatus() code = %v, want %v (err: %v)", got, codes.InvalidArgument, err)
			}
		})
	}
}

func TestMapTerminalLookupError(t *testing.T) {
	t.Parallel()

	internalErr := mapTerminalLookupError(t.Context(), errors.New("lookup failed"))
	if got := status.Code(internalErr); got != codes.Internal {
		t.Fatalf("mapTerminalLookupError() code = %v, want %v (err: %v)", got, codes.Internal, internalErr)
	}
	if !strings.Contains(internalErr.Error(), "failed to check terminal workflow: lookup failed") {
		t.Fatalf("mapTerminalLookupError() message = %q", internalErr)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	canceledErr := mapTerminalLookupError(ctx, errors.New("lookup failed"))
	if got := status.Code(canceledErr); got != codes.Canceled {
		t.Fatalf("mapTerminalLookupError() code = %v, want %v (err: %v)", got, codes.Canceled, canceledErr)
	}
	if !strings.Contains(canceledErr.Error(), context.Canceled.Error()) {
		t.Fatalf("mapTerminalLookupError() message = %q", canceledErr)
	}
}

func TestWorkflowRequestHashCanonicalizesSchedule(t *testing.T) {
	t.Parallel()

	hash := func(cronExpression, timezone string) string {
		t.Helper()
		got, err := workflowRequestHash(map[string]any{
			"payload":  `{"image":"alpine"}`,
			"schedule": map[string]any{"cron_expression": cronExpression, "timezone": timezone},
		})
		if err != nil {
			t.Fatalf("workflowRequestHash(%q, %q): %v", cronExpression, timezone, err)
		}
		return got
	}

	equivalent := [][2][2]string{
		{{"@daily", "UTC"}, {"0 0 * * *", "Etc/UTC"}},
		{{"0 0 * * MON", "UTC"}, {"0 0 * * 1", ""}},
		{{"0 9 * * MON-FRI", "US/Eastern"}, {"00 09 * * 1-5", "America/New_York"}},
		// Merged timezone names are aliases in the deployment tzdata
		// profile, so Accra and Abidjan hash as the same schedule and
		// a same-key retry respelling one as the other replays.
		{{"0 9 * * *", "Africa/Accra"}, {"0 9 * * *", "Africa/Abidjan"}},
		{{"0 9 * * *", "Africa/Freetown"}, {"0 9 * * *", "Africa/Abidjan"}},
		// All-covering and OR-simplified spellings of the same calendar
		// predicate replay under the same idempotency key.
		{{"0 0 1-31 * *", "UTC"}, {"@daily", "UTC"}},
		{{"0 0 * * SUN-SAT", "UTC"}, {"0 0 * * *", "UTC"}},
		{{"0 0 1-31 * MON", "UTC"}, {"0 0 * * *", "UTC"}},
		{{"0 0 1-29 2 *", "UTC"}, {"0 0 * 2 *", "UTC"}},
		{{"0 0 31 4 MON", "UTC"}, {"0 0 * 4 MON", "UTC"}},
		{{"0 0 */2 * MON", "UTC"}, {"0 0 */2 * 1", "UTC"}},
	}
	for _, pair := range equivalent {
		if a, b := hash(pair[0][0], pair[0][1]), hash(pair[1][0], pair[1][1]); a != b {
			t.Errorf("hash(%q, %q) != hash(%q, %q), want equivalent schedules to hash identically",
				pair[0][0], pair[0][1], pair[1][0], pair[1][1])
		}
	}
	if a, b := hash("0 0 * * 1", "UTC"), hash("0 0 1-31 * 1", "UTC"); a == b {
		t.Errorf("hash of star and restricted day-of-month schedules collide: %q", a)
	}
	// Stepped-star AND (odd-date Mondays) must not alias the restricted
	// OR spelling of the same value sets (odd dates or Mondays).
	if a, b := hash("0 0 */2 * MON", "UTC"), hash("0 0 1-31/2 * MON", "UTC"); a == b {
		t.Errorf("hash of stepped-star AND and restricted OR schedules collide: %q", a)
	}

	// A request without a timezone field hashes as the default timezone,
	// matching an explicit empty or UTC spelling.
	withoutTimezone, err := workflowRequestHash(map[string]any{
		"payload":  `{"image":"alpine"}`,
		"schedule": map[string]any{"cron_expression": "@daily"},
	})
	if err != nil {
		t.Fatalf("workflowRequestHash without timezone: %v", err)
	}
	if want := hash("@daily", "UTC"); withoutTimezone != want {
		t.Errorf("hash without timezone = %q, want %q (UTC default)", withoutTimezone, want)
	}

	// An unparseable schedule is rejected rather than hashed verbatim, so
	// it can never alias a stored schedule's idempotency hash.
	if _, err := workflowRequestHash(map[string]any{
		"schedule": map[string]any{"cron_expression": "not a cron expression", "timezone": "UTC"},
	}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("workflowRequestHash invalid schedule code = %s, want %s: %v", status.Code(err), codes.InvalidArgument, err)
	}
}

func TestSchedulesEquivalentInvalidSchedule(t *testing.T) {
	t.Parallel()

	// An invalid schedule is never equivalent, not even to itself
	// verbatim: every case counts as a change and takes the update path.
	tests := []struct {
		name                                               string
		currentCron, currentTimezone, newCron, newTimezone string
		want                                               bool
	}{
		{"identical unparseable schedule", "not-a-cron-expression", "UTC", "not-a-cron-expression", "UTC", false},
		{"unparseable schedule respelled timezone", "not-a-cron-expression", "UTC", "not-a-cron-expression", "Etc/UTC", false},
		{"unparseable schedule replaced", "not-a-cron-expression", "UTC", "0 0 * * *", "UTC", false},
		{"valid schedule replaced by unparseable", "0 0 * * *", "UTC", "not-a-cron-expression", "UTC", false},
		{"identical invalid timezone", "0 0 * * *", "Mars/Olympus", "0 0 * * *", "Mars/Olympus", false},
		{"invalid timezone corrected", "0 0 * * *", "Mars/Olympus", "0 0 * * *", "UTC", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := schedulesEquivalent(workflowsmodel.Schedule{CronExpression: tc.currentCron, Timezone: tc.currentTimezone},
				workflowsmodel.Schedule{CronExpression: tc.newCron, Timezone: tc.newTimezone}); got != tc.want {
				t.Fatalf("schedulesEquivalent(%q, %q, %q, %q) = %v, want %v",
					tc.currentCron, tc.currentTimezone, tc.newCron, tc.newTimezone, got, tc.want)
			}
		})
	}
}

//nolint:gocyclo // One matrix pins respelling, reactivation, repair and revision outcomes across every build state.
func TestDecideWorkflowUpdateActionEquivalentSchedule(t *testing.T) {
	t.Parallel()

	queued := workflowsmodel.WorkflowBuildStatusQueued.ToString()
	started := workflowsmodel.WorkflowBuildStatusStarted.ToString()
	completed := workflowsmodel.WorkflowBuildStatusCompleted.ToString()
	failed := workflowsmodel.WorkflowBuildStatusFailed.ToString()
	canceled := workflowsmodel.WorkflowBuildStatusCanceled.ToString()
	allStatuses := []string{queued, started, completed, failed, canceled}

	decide := func(
		buildStatus string,
		reactivatingTerminatedWorkflow bool,
		currentPayloadUndecryptable bool,
		otherFieldsChanged bool,
		currentCron, currentTimezone, newCron, newTimezone string,
	) updateWorkflowActionDecision {
		return decideWorkflowUpdateAction(
			sql.NullString{String: "build-hash", Valid: true},
			3,
			5,
			workflowsmodel.Schedule{CronExpression: currentCron, Timezone: currentTimezone},
			buildStatus,
			reactivatingTerminatedWorkflow,
			currentPayloadUndecryptable,
			otherFieldsChanged,
			"build-hash",
			true,
			workflowsmodel.Schedule{CronExpression: newCron, Timezone: newTimezone},
		)
	}
	// noop also pins resetConsecutiveFailures false and the config
	// revision unchanged: a pure respelling keeps both the consecutive
	// failure count and the revision, in every build state.
	noop := updateWorkflowActionDecision{nextGeneration: 3, nextConfigRevision: 5}
	// A genuine change that queues neither a build nor a reschedule
	// (started/completed workflow) still resets the failure count and
	// moves the config revision.
	resetOnly := updateWorkflowActionDecision{resetConsecutiveFailures: true, nextGeneration: 3, nextConfigRevision: 6}
	build := updateWorkflowActionDecision{
		buildRequired:            true,
		resetConsecutiveFailures: true,
		nextGeneration:           4,
		nextConfigRevision:       6,
		buildStatus:              queued,
	}
	// Reactivation with only a respelling queues the build, resets the
	// count and moves the config revision once: the caller carried the
	// current (post-termination) revision past the check in
	// UpdateWorkflow, so the revival is intentional, and the move fences
	// out editors still holding the terminated revision.
	reactivationBuild := build

	// Equivalent spellings must not reschedule or bump the generation:
	// with neither build nor reschedule required, the update path leaves
	// the pending automatic job in place.
	for _, tc := range []struct{ currentCron, currentTimezone, newCron, newTimezone string }{
		{"@daily", "UTC", "@daily", "UTC"},
		{"@daily", "UTC", "0 0 * * *", "Etc/UTC"},
		{"0 0 * * MON", "UTC", "0 0 * * 1", "GMT"},
		{"0 9 * * MON-FRI", "US/Eastern", "0 9 * * 1-5", "America/New_York"},
		// Alias-only timezone respelling: Accra is a link to Abidjan
		// in the deployment tzdata profile.
		{"0 9 * * *", "Africa/Abidjan", "0 9 * * *", "Africa/Accra"},
		{"0 0 1-31 * *", "UTC", "@daily", "UTC"},
		{"0 0 * * *", "UTC", "0 0 * * SUN-SAT", "UTC"},
		{"0 0 1-29 2 *", "UTC", "0 0 * 2 *", "UTC"},
		{"0 0 */2 * MON", "UTC", "0 0 */2 * 1", "UTC"},
	} {
		got := decide(completed, false, false, false, tc.currentCron, tc.currentTimezone, tc.newCron, tc.newTimezone)
		if got != noop {
			t.Errorf("decide(%q/%q -> %q/%q) = %+v, want %+v (no reschedule, no generation bump)",
				tc.currentCron, tc.currentTimezone, tc.newCron, tc.newTimezone, got, noop)
		}
	}

	// A pure respelling with nothing else changed must not rebuild, bump
	// the generation, reschedule or clear the consecutive failure count
	// in any build state: on a queued workflow it would otherwise
	// replace the pending build intent and fence it with a new
	// generation, and on a failed or canceled one it would silently
	// retry a build the edit never asked for.
	for _, buildStatus := range allStatuses {
		got := decide(buildStatus, false, false, false, "@daily", "UTC", "0 0 1-31 * *", "Etc/UTC")
		if got != noop {
			t.Errorf("decide(pure respelling, %s) = %+v, want %+v (no rebuild, no generation bump, no reschedule)",
				buildStatus, got, noop)
		}
		// An alias-only timezone respelling is likewise a no-op in
		// every state, failure count included (noop pins the reset
		// flag false).
		got = decide(buildStatus, false, false, false,
			"0 9 * * *", "Africa/Abidjan", "0 9 * * *", "Africa/Accra")
		if got != noop {
			t.Errorf("decide(alias-only respelling, %s) = %+v, want %+v (no rebuild, no generation bump, no reschedule)",
				buildStatus, got, noop)
		}
	}

	// Controls: reactivating a terminated workflow and repairing an
	// undecryptable payload are genuine changes even when the schedule
	// is only respelled, so both still queue a build, reset the
	// consecutive failure count and move the config revision in every
	// state.
	for _, buildStatus := range allStatuses {
		if got := decide(buildStatus, true, false, false, "@daily", "UTC", "0 0 * * *", "Etc/UTC"); got != reactivationBuild {
			t.Errorf("decide(terminated respelling, %s) = %+v, want %+v (reactivation build)", buildStatus, got, reactivationBuild)
		}
		if got := decide(buildStatus, false, true, false, "@daily", "UTC", "0 0 * * *", "Etc/UTC"); got != build {
			t.Errorf("decide(undecryptable respelling, %s) = %+v, want %+v (repair build)", buildStatus, got, build)
		}
	}

	// A reactivation that also edits the configuration or repairs the
	// payload still moves the revision exactly once: it is one update
	// landing on one new state, not one move per reason.
	for _, buildStatus := range allStatuses {
		if got := decide(buildStatus, true, false, true, "@daily", "UTC", "0 1 * * *", "UTC"); got != build {
			t.Errorf("decide(reactivation with schedule and field changes, %s) = %+v, want %+v (single revision move)", buildStatus, got, build)
		}
		if got := decide(buildStatus, true, true, true, "@daily", "UTC", "0 1 * * *", "UTC"); got != build {
			t.Errorf("decide(reactivation with repair and field changes, %s) = %+v, want %+v (single revision move)", buildStatus, got, build)
		}
	}

	// A real schedule change keeps its per-state behavior: queued,
	// failed and canceled workflows queue a build, a started build
	// finishes first, and a completed workflow reschedules.
	for buildStatus, want := range map[string]updateWorkflowActionDecision{
		queued:    build,
		started:   resetOnly,
		completed: {rescheduleRequired: true, resetConsecutiveFailures: true, nextGeneration: 4, nextConfigRevision: 6},
		failed:    build,
		canceled:  build,
	} {
		if got := decide(buildStatus, false, false, false, "@daily", "UTC", "0 1 * * *", "UTC"); got != want {
			t.Errorf("decide(real schedule change, %s) = %+v, want %+v", buildStatus, got, want)
		}
	}

	// Another meaningful change alongside a respelling keeps its
	// per-state behavior too: queued, failed and canceled workflows
	// queue a build, while a started or completed workflow neither
	// rebuilds nor reschedules on that change alone.
	for buildStatus, want := range map[string]updateWorkflowActionDecision{
		queued:    build,
		started:   resetOnly,
		completed: resetOnly,
		failed:    build,
		canceled:  build,
	} {
		if got := decide(buildStatus, false, false, true, "@daily", "UTC", "0 0 * * *", "Etc/UTC"); got != want {
			t.Errorf("decide(other change with respelling, %s) = %+v, want %+v", buildStatus, got, want)
		}
	}

	// The star/restricted distinction is semantic: it must reschedule.
	got := decide(completed, false, false, false, "0 0 * * 1", "UTC", "0 0 1-31 * 1", "UTC")
	want := updateWorkflowActionDecision{rescheduleRequired: true, resetConsecutiveFailures: true, nextGeneration: 4, nextConfigRevision: 6}
	if got != want {
		t.Errorf("decide(star -> restricted) = %+v, want %+v", got, want)
	}
	// So is stepped-star AND versus restricted OR over the same sets.
	got = decide(completed, false, false, false, "0 0 */2 * MON", "UTC", "0 0 1-31/2 * MON", "UTC")
	if got != want {
		t.Errorf("decide(stepped-star AND -> restricted OR) = %+v, want %+v", got, want)
	}
}

func TestWorkflowUpdateOtherFieldsChanged(t *testing.T) {
	t.Parallel()

	// The current payload is the canonical stored form, as decryption
	// returns it; only a respelling of the same JSON compares equal.
	const currentPayload = `{"cmd":["echo","hello"],"image":"alpine:3.24.2"}`

	tests := []struct {
		name                        string
		currentPayloadUndecryptable bool
		newName                     string
		payload                     string
		maxConsecutiveFailures      int32
		want                        bool
	}{
		{
			name:                   "identical fields",
			newName:                "workflow",
			payload:                currentPayload,
			maxConsecutiveFailures: 3,
		},
		{
			name:                   "payload JSON respelled",
			newName:                "workflow",
			payload:                `{ "image" : "alpine:3.24.2", "cmd" : [ "echo", "hello" ] }`,
			maxConsecutiveFailures: 3,
		},
		{
			name:                   "name changed",
			newName:                "renamed",
			payload:                currentPayload,
			maxConsecutiveFailures: 3,
			want:                   true,
		},
		{
			name:                   "payload command changed",
			newName:                "workflow",
			payload:                `{"cmd":["echo","goodbye"],"image":"alpine:3.24.2"}`,
			maxConsecutiveFailures: 3,
			want:                   true,
		},
		{
			name:                   "payload image changed",
			newName:                "workflow",
			payload:                `{"cmd":["echo","hello"],"image":"alpine:3.23.0"}`,
			maxConsecutiveFailures: 3,
			want:                   true,
		},
		{
			name:                   "failure threshold changed",
			newName:                "workflow",
			payload:                currentPayload,
			maxConsecutiveFailures: 5,
			want:                   true,
		},
		{
			name:                        "undecryptable current payload",
			currentPayloadUndecryptable: true,
			newName:                     "workflow",
			payload:                     currentPayload,
			maxConsecutiveFailures:      3,
			want:                        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			currentPayloadArg := currentPayload
			if tt.currentPayloadUndecryptable {
				currentPayloadArg = ""
			}
			if got := workflowUpdateOtherFieldsChanged(
				"workflow",
				currentPayloadArg,
				tt.currentPayloadUndecryptable,
				3,
				tt.newName,
				tt.payload,
				tt.maxConsecutiveFailures,
			); got != tt.want {
				t.Fatalf("workflowUpdateOtherFieldsChanged() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestWorkflowBuildTransitionAllowed(t *testing.T) {
	t.Parallel()

	container := workflowsmodel.KindContainer.ToString()
	heartbeat := workflowsmodel.KindHeartbeat.ToString()
	queued := workflowsmodel.WorkflowBuildStatusQueued.ToString()
	started := workflowsmodel.WorkflowBuildStatusStarted.ToString()
	completed := workflowsmodel.WorkflowBuildStatusCompleted.ToString()
	failed := workflowsmodel.WorkflowBuildStatusFailed.ToString()
	canceled := workflowsmodel.WorkflowBuildStatusCanceled.ToString()

	tests := []struct {
		name          string
		kind          string
		currentStatus string
		buildStatus   string
		want          bool
	}{
		{"queued container starts", container, queued, started, true},
		{"queued container cannot complete before starting", container, queued, completed, false},
		{"queued container fails", container, queued, failed, true},
		{"queued container cancels", container, queued, canceled, true},
		{"queued container cannot requeue", container, queued, queued, false},
		{"queued heartbeat completes", heartbeat, queued, completed, true},
		{"queued heartbeat cannot start", heartbeat, queued, started, false},
		{"queued heartbeat fails", heartbeat, queued, failed, true},
		{"queued heartbeat cancels", heartbeat, queued, canceled, true},
		{"started container completes", container, started, completed, true},
		{"started container fails", container, started, failed, true},
		{"started container cancels", container, started, canceled, true},
		{"started container cannot restart", container, started, started, false},
		{"started container cannot requeue", container, started, queued, false},
		{"started heartbeat cannot transition", heartbeat, started, completed, false},
		{"completed build is terminal", container, completed, failed, false},
		{"failed build is terminal", container, failed, started, false},
		{"canceled build is terminal", heartbeat, canceled, completed, false},
		{"unknown current status is rejected", container, "UNKNOWN", started, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := workflowBuildTransitionAllowed(tc.kind, tc.currentStatus, tc.buildStatus); got != tc.want {
				t.Fatalf(
					"workflowBuildTransitionAllowed(%q, %q, %q) = %v, want %v",
					tc.kind, tc.currentStatus, tc.buildStatus, got, tc.want,
				)
			}
		})
	}
}

func TestCheckExpectedConfigRevision(t *testing.T) {
	t.Parallel()

	if err := checkExpectedConfigRevision(5, 5); err != nil {
		t.Fatalf("checkExpectedConfigRevision(5, 5) = %v, want nil", err)
	}
	err := checkExpectedConfigRevision(5, 6)
	if status.Code(err) != codes.Aborted {
		t.Fatalf("checkExpectedConfigRevision(5, 6) code = %v, want %v (err: %v)", status.Code(err), codes.Aborted, err)
	}
	if !strings.Contains(err.Error(), "expected config revision 5, current 6") {
		t.Fatalf("checkExpectedConfigRevision(5, 6) message = %q, want both revisions named", err)
	}
	// A revision from the future is just as stale a view as an old one.
	if err := checkExpectedConfigRevision(7, 6); status.Code(err) != codes.Aborted {
		t.Fatalf("checkExpectedConfigRevision(7, 6) code = %v, want %v", status.Code(err), codes.Aborted)
	}
}

func TestUpdateWorkflowRejectsMissingExpectedConfigRevisionBeforeDatabase(t *testing.T) {
	t.Parallel()

	repo := New(&Config{FetchLimit: 20}, nil, nil)
	for _, expected := range []int64{0, -1} {
		_, err := repo.UpdateWorkflow(
			t.Context(),
			"550e8400-e29b-41d4-a716-446655440000",
			"11111111-1111-4111-8111-111111111111",
			"workflow",
			`{"image":"alpine"}`,
			workflowsmodel.Schedule{CronExpression: "0 * * * *", Timezone: "UTC"},
			3,
			expected,
			"missing-revision-key",
		)
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("UpdateWorkflow(expected %d) code = %v, want %v (err: %v)", expected, status.Code(err), codes.InvalidArgument, err)
		}
	}
}

func TestWorkflowRequestHashIncludesExpectedConfigRevision(t *testing.T) {
	t.Parallel()

	hash := func(expectedConfigRevision int64, cronExpression, timezone string) string {
		t.Helper()
		got, err := workflowRequestHash(map[string]any{
			"payload":                  `{"image":"alpine"}`,
			"schedule":                 map[string]any{"cron_expression": cronExpression, "timezone": timezone},
			"expected_config_revision": expectedConfigRevision,
		})
		if err != nil {
			t.Fatalf("workflowRequestHash(%d, %q, %q): %v", expectedConfigRevision, cronExpression, timezone, err)
		}
		return got
	}

	// Same key, same configuration, different expectation: a different
	// request intent, so the hashes must differ and the ledger refuses
	// the reuse instead of replaying.
	if a, b := hash(5, "@daily", "UTC"), hash(6, "@daily", "UTC"); a == b {
		t.Errorf("hashes for different expected config revisions collide: %q", a)
	}
	// Same expectation with an equivalent schedule respelling is the
	// same command and must replay.
	if a, b := hash(5, "@daily", "UTC"), hash(5, "0 0 * * *", "Etc/UTC"); a != b {
		t.Errorf("hash(5, @daily, UTC) != hash(5, 0 0 * * *, Etc/UTC), want respelling to replay")
	}
}

func TestApplyQuiescedScheduleRecovery(t *testing.T) {
	t.Parallel()
	base := updateWorkflowActionDecision{nextGeneration: 4, nextConfigRevision: 7}
	completed := workflowsmodel.WorkflowBuildStatusCompleted.ToString()

	got := applyQuiescedScheduleRecovery(base, true, completed, false)
	if !got.rescheduleRequired || got.nextGeneration != 5 || got.nextConfigRevision != 7 || got.resetConsecutiveFailures {
		t.Fatalf("quiesced equivalent save = %+v, want reschedule at generation 5, revision/failures untouched", got)
	}
	for name, decision := range map[string]updateWorkflowActionDecision{
		"not quiesced":       applyQuiescedScheduleRecovery(base, false, completed, false),
		"terminated":         applyQuiescedScheduleRecovery(base, true, completed, true),
		"not completed":      applyQuiescedScheduleRecovery(base, true, workflowsmodel.WorkflowBuildStatusQueued.ToString(), false),
		"build required":     applyQuiescedScheduleRecovery(updateWorkflowActionDecision{buildRequired: true, nextGeneration: 4}, true, completed, false),
		"already reschedule": applyQuiescedScheduleRecovery(updateWorkflowActionDecision{rescheduleRequired: true, nextGeneration: 5}, true, completed, false),
	} {
		if decision.nextGeneration > 5 || (name != "already reschedule" && decision.rescheduleRequired) {
			t.Fatalf("%s = %+v, want unchanged decision", name, decision)
		}
	}
}

// TestValidateScheduleOccurrence pins the new-command gate the replay
// ordering defers to: a schedule that can occur passes, and one that
// cannot — impossible date or a wall time always in a daylight-saving
// gap — is InvalidArgument with the same message shape the service
// produced when it ran this check before the replay decision.
func TestValidateScheduleOccurrence(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ expression, timezone string }{
		{"0 0 * * *", "UTC"},
		{"0 0 29 2 *", "UTC"},
		{"@daily", "America/New_York"},
	} {
		if err := validateScheduleOccurrence(workflowsmodel.Schedule{CronExpression: tc.expression, Timezone: tc.timezone}); err != nil {
			t.Errorf("validateScheduleOccurrence(%q, %q): %v, want success", tc.expression, tc.timezone, err)
		}
	}
	// A malformed schedule is the same InvalidArgument shape, even
	// though normalization normally rejects it before this gate.
	if err := validateScheduleOccurrence(workflowsmodel.Schedule{CronExpression: "not a cron expression", Timezone: "UTC"}); status.Code(err) != codes.InvalidArgument ||
		!strings.HasPrefix(status.Convert(err).Message(), "invalid schedule: ") {
		t.Errorf("validateScheduleOccurrence(malformed) = %v, want InvalidArgument invalid-schedule", err)
	}
	for _, tc := range []struct{ expression, timezone string }{
		{"0 0 30 2 *", "UTC"},
		{"0 0 31 4 *", "UTC"},
		{"* 2 1-7 10 */7", "Australia/Sydney"},
	} {
		err := validateScheduleOccurrence(workflowsmodel.Schedule{CronExpression: tc.expression, Timezone: tc.timezone})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("validateScheduleOccurrence(%q, %q) code = %v, want InvalidArgument (err: %v)",
				tc.expression, tc.timezone, status.Code(err), err)
		}
		if message := status.Convert(err).Message(); !strings.HasPrefix(message, "invalid schedule: ") || !strings.Contains(message, "no occurrence") {
			t.Errorf("validateScheduleOccurrence(%q, %q) message = %q, want invalid-schedule no-occurrence", tc.expression, tc.timezone, message)
		}
	}
}

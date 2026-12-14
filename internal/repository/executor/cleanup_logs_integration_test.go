//nolint:testpackage // Exercises cleanup and settlement through the durable executor fixture.
package executor

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	analyticsmodel "github.com/hitesh22rana/chronoverse/internal/model/analytics"
	jobsmodel "github.com/hitesh22rana/chronoverse/internal/model/jobs"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	containerpkg "github.com/hitesh22rana/chronoverse/internal/pkg/kind/container"
	"github.com/hitesh22rana/chronoverse/internal/pkg/testkit"
	jobspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/jobs"
)

type interruptedRelease struct {
	jobspb.JobsServiceClient
}

func (interruptedRelease) ReleaseJobForRetry(
	context.Context,
	*jobspb.ReleaseJobForRetryRequest,
	...grpc.CallOption,
) (*jobspb.ReleaseJobForRetryResponse, error) {
	return nil, status.Error(codes.Unavailable, "release interrupted")
}

type replayingRuntime struct {
	recoveryContainer
}

func (r *replayingRuntime) Logs(_ context.Context, id string) (lines <-chan *jobsmodel.JobLog, errs <-chan error, err error) {
	r.calls = append(r.calls, "logs:"+id)
	logs := make(chan *jobsmodel.JobLog, 2)
	logs <- &jobsmodel.JobLog{Message: "first", SequenceNum: 1}
	logs <- &jobsmodel.JobLog{Message: "last", SequenceNum: 2}
	close(logs)
	return logs, nil, nil
}

func TestIntegrationCleanupPreservesCapturedLogs(t *testing.T) {
	pg := testkit.Postgres(t)
	for _, outcome := range []string{"cancel before cleanup", "cancel after cleanup", "claimed cancellation", "recover retry", "recover failure"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := t.Context()
			jobs, workflows := newDurableRepositories(pg)
			fixture, expired := seedDurableRecovery(t, pg, jobs, 1, false)
			repo := newDurableExecutor(fixture, jobs, workflows, nil, &rejectingContainerSvc{})
			runtime := &replayingRuntime{recoveryContainer: recoveryContainer{state: containerpkg.State{Running: true, Status: "running"}}}
			repo.svc.CsvcForEndpoint = func(string, string) (ContainerSvc, error) { return runtime, nil }
			cancel := func() {
				_, err := jobs.CancelJob(ctx, fixture.JobID, uuid.NewString(), "OPERATOR_REQUEST", 0)
				require.NoError(t, err)
			}
			attemptKey := idempotency.JobAttemptLogsEventKey(fixture.JobID, expired.GetAttempts())
			terminalKey := idempotency.JobCompletedAnalyticsEventKey(fixture.JobID)
			const events = " FROM outbox_events WHERE event_key IN ($1, $2)"
			if outcome == "cancel before cleanup" {
				cancel()
				err := repo.failClaimedJob(ctx, fixture.claim(), runtime, context.Canceled, fixture.ContainerID, 2)
				require.Equal(t, codes.FailedPrecondition, status.Code(err))
			} else {
				client := repo.svc.Jobs
				repo.svc.Jobs = interruptedRelease{client}
				require.ErrorContains(t, repo.recoverExpiredLease(ctx, expired), "release interrupted")
				repo.svc.Jobs = client
				require.Contains(t, runtime.calls, "logs:"+fixture.ContainerID)
				require.Contains(t, runtime.calls, "remove:"+fixture.ContainerID)
				var pending int
				require.NoError(t, pg.QueryRow(ctx, "SELECT count(*)"+events, attemptKey, terminalKey).Scan(&pending))
				require.Zero(t, pending, "cleanup must not settle a running job")
				switch outcome {
				case "cancel after cleanup":
					cancel()
				case "claimed cancellation":
					require.NoError(t, jobs.CancelClaimedJob(ctx, fixture.JobID, fixture.LeaseToken, "WORKFLOW_TERMINATED", uuid.NewString()))
				default:
					_, err := pg.Exec(ctx, "UPDATE jobs SET lease_expires_at = now() AT TIME ZONE 'utc' - interval '1 second' WHERE id=$1", fixture.JobID)
					require.NoError(t, err)
					leases, err := jobs.RecoverExpiredJobLeases(ctx, 1, "new-worker", uuid.NewString(), uuid.NewString(), time.Minute)
					require.NoError(t, err)
					require.Len(t, leases, 1)
					require.NotEqual(t, fixture.LeaseToken, leases[0].LeaseToken)
					repo.svc.CsvcForEndpoint = func(string, string) (ContainerSvc, error) {
						t.Fatal("reopened a removed container")
						return runtime, nil
					}
					if outcome == "recover failure" {
						repo.cfg.SystemRetryLimit = 1
						require.Equal(t, codes.Unavailable, status.Code(repo.recoverExpiredLease(ctx, leases[0].ToProto())))
					} else {
						require.NoError(t, repo.recoverExpiredLease(ctx, leases[0].ToProto()))
					}
				}
			}
			if outcome == "cancel before cleanup" {
				// Cancellation settled the terminal event before the cleanup
				// receipt recovered the lines: two events, logs only on the
				// attempt event, which credits the job as logged.
				var terminal, attempt analyticsmodel.Envelope[analyticsmodel.EventTypeJobsData]
				require.NoError(t, pg.QueryRow(ctx, "SELECT payload FROM outbox_events WHERE event_key = $1", terminalKey).Scan(&terminal))
				require.NoError(t, pg.QueryRow(ctx, "SELECT payload FROM outbox_events WHERE event_key = $1", attemptKey).Scan(&attempt))
				require.Equal(t, terminalKey, terminal.EventKey)
				require.False(t, terminal.Data.LogsOnly)
				require.Zero(t, terminal.Data.LogsCount)
				require.Equal(t, attemptKey, attempt.EventKey)
				require.True(t, attempt.Data.LogsOnly)
				require.True(t, attempt.Data.CountLoggedJob)
				require.Equal(t, uint64(2), attempt.Data.LogsCount)
				return
			}
			var event analyticsmodel.Envelope[analyticsmodel.EventTypeJobsData]
			var count int
			require.NoError(t, pg.QueryRow(ctx, "SELECT payload, count(*) OVER ()"+events, attemptKey, terminalKey).Scan(&event, &count))
			require.Equal(t, 1, count)
			require.Equal(t, uint64(2), event.Data.LogsCount)
			require.Equal(t, outcome == "recover retry", event.Data.LogsOnly)
			require.False(t, event.Data.CountLoggedJob)
			if event.Data.LogsOnly {
				require.Equal(t, attemptKey, event.EventKey)
			} else {
				require.Equal(t, terminalKey, event.EventKey)
			}
		})
	}
}

// A concurrent cleanup can confirm absence before the executor checks for
// proof, or after its check but before it records the streamed count.
func TestIntegrationExecutorReportsLogsAfterEmptyReceipt(t *testing.T) {
	pg := testkit.Postgres(t)
	for _, phase := range []string{"before receipt check", "during removal"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			jobs, workflows := newDurableRepositories(pg)
			fixture, expired := seedDurableRecovery(t, pg, jobs, 1, false)
			repo := newDurableExecutor(fixture, jobs, workflows, nil, &rejectingContainerSvc{})
			_, err := jobs.CancelJob(ctx, fixture.JobID, uuid.NewString(), "OPERATOR_REQUEST", 0)
			require.NoError(t, err)

			identity := jobsmodel.CleanupIdentity{
				JobID: fixture.JobID, ContainerID: fixture.ContainerID,
				RuntimeInstance: fixture.RuntimeInstance, IntentID: fixture.IntentID,
			}
			runtime := &recoveryContainer{}
			if phase == "before receipt check" {
				require.NoError(t, jobs.RecordContainerCleanupReceipt(ctx, identity, 0))
			} else {
				runtime.onRemove = func(ctx context.Context, _ string) error {
					return jobs.RecordContainerCleanupReceipt(ctx, identity, 0)
				}
			}

			err = repo.failClaimedJob(ctx, fixture.claim(), runtime, context.Canceled, fixture.ContainerID, 2)
			require.Equal(t, codes.FailedPrecondition, status.Code(err), "cancellation revoked the lease")
			if phase == "before receipt check" {
				require.Empty(t, runtime.calls, "the executor must not remove a confirmed container twice")
			} else {
				require.Equal(t, []string{"remove:" + fixture.ContainerID}, runtime.calls)
			}
			key := idempotency.JobAttemptLogsEventKey(fixture.JobID, expired.GetAttempts())
			var event analyticsmodel.Envelope[analyticsmodel.EventTypeJobsData]
			require.NoError(t, pg.QueryRow(ctx, "SELECT payload FROM outbox_events WHERE event_key = $1", key).Scan(&event))
			require.True(t, event.Data.LogsOnly)
			require.True(t, event.Data.CountLoggedJob, "logs recovered after cancellation credit the started job as logged")
			require.Equal(t, uint64(2), event.Data.LogsCount)
		})
	}
}

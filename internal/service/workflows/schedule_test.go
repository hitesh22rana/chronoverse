package workflows_test

import (
	"fmt"
	"testing"

	"github.com/go-playground/validator/v10"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/service/workflows"
	workflowsmock "github.com/hitesh22rana/chronoverse/internal/service/workflows/mock"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

const scheduleHeartbeatPayload = `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`

func TestCreateWorkflowScheduleValidation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		cronExpression string
		timezone       string
	}{
		{name: "every descriptor", cronExpression: "@every 1h", timezone: "UTC"},
		{name: "tz prefix", cronExpression: "TZ=UTC 0 9 * * *", timezone: "UTC"},
		{name: "seconds field", cronExpression: "0 0 9 * * *", timezone: "UTC"},
		{name: "invalid expression", cronExpression: "61 * * * *", timezone: "UTC"},
		{name: "invalid timezone", cronExpression: "0 9 * * *", timezone: "Mars/Olympus"},
		{name: "local timezone", cronExpression: "0 9 * * *", timezone: "Local"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := workflowsmock.NewMockRepository(gomock.NewController(t))
			svc := workflows.New(validator.New(), repo)
			_, err := svc.CreateWorkflow(t.Context(), &workflowspb.CreateWorkflowRequest{
				UserId:                           "user1",
				Name:                             "workflow1",
				Payload:                          scheduleHeartbeatPayload,
				Kind:                             "HEARTBEAT",
				Schedule:                         &workflowspb.Schedule{CronExpression: tc.cronExpression, Timezone: tc.timezone},
				MaxConsecutiveJobFailuresAllowed: 5,
				IdempotencyKey:                   "workflow-key",
			})
			if status.Code(err) != codes.InvalidArgument {
				t.Fatalf("code = %v, want InvalidArgument (err: %v)", status.Code(err), err)
			}
		})
	}
}

func TestCreateWorkflowNormalizesSchedule(t *testing.T) {
	t.Parallel()

	repo := workflowsmock.NewMockRepository(gomock.NewController(t))
	repo.EXPECT().CreateWorkflow(
		gomock.Any(), "user1", "workflow1", scheduleHeartbeatPayload, "HEARTBEAT",
		workflowsmodel.Schedule{CronExpression: "*/15 9-17 * * MON-FRI", Timezone: "UTC"},
		int32(5), false, "workflow-key",
	).Return(&workflowsmodel.GetWorkflowResponse{ID: "workflow_id", ConfigRevision: 1}, nil)

	svc := workflows.New(validator.New(), repo)
	created, err := svc.CreateWorkflow(t.Context(), &workflowspb.CreateWorkflowRequest{
		UserId:                           "user1",
		Name:                             "workflow1",
		Payload:                          scheduleHeartbeatPayload,
		Kind:                             "HEARTBEAT",
		Schedule:                         &workflowspb.Schedule{CronExpression: "  */15   9-17  * *  MON-FRI ", Timezone: ""},
		MaxConsecutiveJobFailuresAllowed: 5,
		IdempotencyKey:                   "workflow-key",
	})
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}
	if created.ID != "workflow_id" || created.ConfigRevision != 1 {
		t.Fatalf("created = %+v, want id workflow_id at config revision 1", created)
	}
}

func TestUpdateWorkflowScheduleValidation(t *testing.T) {
	t.Parallel()

	repo := workflowsmock.NewMockRepository(gomock.NewController(t))
	svc := workflows.New(validator.New(), repo)
	_, err := svc.UpdateWorkflow(t.Context(), &workflowspb.UpdateWorkflowRequest{
		Id:                               "workflow1",
		UserId:                           "user1",
		Name:                             "workflow1",
		Payload:                          scheduleHeartbeatPayload,
		Schedule:                         &workflowspb.Schedule{CronExpression: "@daily", Timezone: "Not/AZone"},
		MaxConsecutiveJobFailuresAllowed: 5,
		ExpectedConfigRevision:           1,
		IdempotencyKey:                   "workflow-key",
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("code = %v, want InvalidArgument (err: %v)", status.Code(err), err)
	}
}

func TestCreateWorkflowAcceptsWhitespacePaddedSchedule(t *testing.T) {
	t.Parallel()

	// Raw length caps must not reject input whose normalized form fits:
	// padding beyond 256/64 raw characters is accepted and stored
	// normalized (with the timezone canonicalized).
	padding := ""
	for len(padding) < 300 {
		padding += " "
	}
	repo := workflowsmock.NewMockRepository(gomock.NewController(t))
	repo.EXPECT().CreateWorkflow(
		gomock.Any(), "user1", "workflow1", scheduleHeartbeatPayload, "HEARTBEAT",
		workflowsmodel.Schedule{CronExpression: "0 0 * * *", Timezone: "UTC"}, int32(5), false, "workflow-key",
	).Return(&workflowsmodel.GetWorkflowResponse{ID: "workflow_id"}, nil)

	svc := workflows.New(validator.New(), repo)
	_, err := svc.CreateWorkflow(t.Context(), &workflowspb.CreateWorkflowRequest{
		UserId:                           "user1",
		Name:                             "workflow1",
		Payload:                          scheduleHeartbeatPayload,
		Kind:                             "HEARTBEAT",
		Schedule:                         &workflowspb.Schedule{CronExpression: padding + "0   0 * * *" + padding, Timezone: padding + "Etc/UTC" + padding},
		MaxConsecutiveJobFailuresAllowed: 5,
		IdempotencyKey:                   "workflow-key",
	})
	if err != nil {
		t.Fatalf("CreateWorkflow(padded schedule): %v", err)
	}
}

func TestUpdateWorkflowAcceptsWhitespacePaddedSchedule(t *testing.T) {
	t.Parallel()

	padding := ""
	for len(padding) < 300 {
		padding += " "
	}
	repo := workflowsmock.NewMockRepository(gomock.NewController(t))
	repo.EXPECT().UpdateWorkflow(
		gomock.Any(), "workflow1", "user1", "workflow1", scheduleHeartbeatPayload,
		workflowsmodel.Schedule{CronExpression: "@daily", Timezone: "UTC"}, int32(5), int64(1), "workflow-key",
	).Return(int64(2), nil)

	svc := workflows.New(validator.New(), repo)
	revision, err := svc.UpdateWorkflow(t.Context(), &workflowspb.UpdateWorkflowRequest{
		Id:                               "workflow1",
		UserId:                           "user1",
		Name:                             "workflow1",
		Payload:                          scheduleHeartbeatPayload,
		Schedule:                         &workflowspb.Schedule{CronExpression: padding + "@daily" + padding, Timezone: padding + "GMT" + padding},
		MaxConsecutiveJobFailuresAllowed: 5,
		ExpectedConfigRevision:           1,
		IdempotencyKey:                   "workflow-key",
	})
	if err != nil {
		t.Fatalf("UpdateWorkflow(padded schedule): %v", err)
	}
	if revision != 2 {
		t.Fatalf("config revision = %d, want 2", revision)
	}
}

func TestUpdateWorkflowRequiresExpectedConfigRevision(t *testing.T) {
	t.Parallel()

	for _, expected := range []int64{0, -1} {
		repo := workflowsmock.NewMockRepository(gomock.NewController(t))
		svc := workflows.New(validator.New(), repo)
		_, err := svc.UpdateWorkflow(t.Context(), &workflowspb.UpdateWorkflowRequest{
			Id:                               "workflow1",
			UserId:                           "user1",
			Name:                             "workflow1",
			Payload:                          scheduleHeartbeatPayload,
			Schedule:                         &workflowspb.Schedule{CronExpression: "@daily", Timezone: "UTC"},
			MaxConsecutiveJobFailuresAllowed: 5,
			ExpectedConfigRevision:           expected,
			IdempotencyKey:                   "workflow-key",
		})
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("expected revision %d: code = %v, want InvalidArgument (err: %v)", expected, status.Code(err), err)
		}
	}
}

// TestCreateWorkflowDefersOccurrenceCheckToRepository pins the replay
// ordering: syntax errors are still refused before the repository is
// reached, but a syntactically valid schedule with no future
// occurrence is forwarded, because only the repository knows whether
// the idempotency key replays a command accepted when the schedule
// still occurred. A replay returns the recorded workflow; a new
// command surfaces the repository's InvalidArgument.
func TestCreateWorkflowDefersOccurrenceCheckToRepository(t *testing.T) {
	t.Parallel()

	for _, expression := range []string{"? * * * *", "*/10001 * * * *"} {
		repo := workflowsmock.NewMockRepository(gomock.NewController(t))
		svc := workflows.New(validator.New(), repo)
		_, err := svc.CreateWorkflow(t.Context(), &workflowspb.CreateWorkflowRequest{
			UserId:                           "user1",
			Name:                             "workflow1",
			Payload:                          scheduleHeartbeatPayload,
			Kind:                             "HEARTBEAT",
			Schedule:                         &workflowspb.Schedule{CronExpression: expression, Timezone: "UTC"},
			MaxConsecutiveJobFailuresAllowed: 5,
			IdempotencyKey:                   "workflow-key",
		})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("CreateWorkflow(%q) code = %v, want InvalidArgument (err: %v)", expression, status.Code(err), err)
		}
	}

	for _, expression := range []string{"0 0 30 2 *", "0 0 31 4 *"} {
		replayRepo := workflowsmock.NewMockRepository(gomock.NewController(t))
		replayRepo.EXPECT().CreateWorkflow(
			gomock.Any(), "user1", "workflow1", scheduleHeartbeatPayload, "HEARTBEAT",
			workflowsmodel.Schedule{CronExpression: expression, Timezone: "UTC"}, int32(5), false, "workflow-key",
		).Return(&workflowsmodel.GetWorkflowResponse{ID: "workflow_id", ConfigRevision: 1}, nil)
		created, err := workflows.New(validator.New(), replayRepo).CreateWorkflow(t.Context(), &workflowspb.CreateWorkflowRequest{
			UserId:                           "user1",
			Name:                             "workflow1",
			Payload:                          scheduleHeartbeatPayload,
			Kind:                             "HEARTBEAT",
			Schedule:                         &workflowspb.Schedule{CronExpression: expression, Timezone: "UTC"},
			MaxConsecutiveJobFailuresAllowed: 5,
			IdempotencyKey:                   "workflow-key",
		})
		if err != nil {
			t.Errorf("CreateWorkflow(%q) replay: %v, want the recorded workflow", expression, err)
		} else if created.ID != "workflow_id" {
			t.Errorf("CreateWorkflow(%q) replay id = %q, want workflow_id", expression, created.ID)
		}

		newRepo := workflowsmock.NewMockRepository(gomock.NewController(t))
		newRepo.EXPECT().CreateWorkflow(
			gomock.Any(), "user1", "workflow1", scheduleHeartbeatPayload, "HEARTBEAT",
			workflowsmodel.Schedule{CronExpression: expression, Timezone: "UTC"}, int32(5), false, "workflow-key",
		).Return(nil, status.Error(codes.InvalidArgument, "invalid schedule: no occurrence"))
		_, err = workflows.New(validator.New(), newRepo).CreateWorkflow(t.Context(), &workflowspb.CreateWorkflowRequest{
			UserId:                           "user1",
			Name:                             "workflow1",
			Payload:                          scheduleHeartbeatPayload,
			Kind:                             "HEARTBEAT",
			Schedule:                         &workflowspb.Schedule{CronExpression: expression, Timezone: "UTC"},
			MaxConsecutiveJobFailuresAllowed: 5,
			IdempotencyKey:                   "workflow-key",
		})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("CreateWorkflow(%q) new command code = %v, want InvalidArgument (err: %v)", expression, status.Code(err), err)
		}
	}
}

// TestUpdateWorkflowDefersOccurrenceCheckToRepository is the update
// counterpart: a no-occurrence schedule reaches the repository so a
// recorded update can replay its recorded config revision, while a
// new update is refused there with InvalidArgument.
func TestUpdateWorkflowDefersOccurrenceCheckToRepository(t *testing.T) {
	t.Parallel()

	const expression = "0 0 30 2 *"
	replayRepo := workflowsmock.NewMockRepository(gomock.NewController(t))
	replayRepo.EXPECT().UpdateWorkflow(
		gomock.Any(), "workflow1", "user1", "workflow1", scheduleHeartbeatPayload,
		workflowsmodel.Schedule{CronExpression: expression, Timezone: "UTC"}, int32(5), int64(1), "workflow-key",
	).Return(int64(2), nil)
	revision, err := workflows.New(validator.New(), replayRepo).UpdateWorkflow(t.Context(), &workflowspb.UpdateWorkflowRequest{
		Id:                               "workflow1",
		UserId:                           "user1",
		Name:                             "workflow1",
		Payload:                          scheduleHeartbeatPayload,
		Schedule:                         &workflowspb.Schedule{CronExpression: expression, Timezone: "UTC"},
		MaxConsecutiveJobFailuresAllowed: 5,
		ExpectedConfigRevision:           1,
		IdempotencyKey:                   "workflow-key",
	})
	if err != nil {
		t.Fatalf("UpdateWorkflow replay: %v, want the recorded revision", err)
	}
	if revision != 2 {
		t.Fatalf("config revision = %d, want the recorded 2", revision)
	}

	newRepo := workflowsmock.NewMockRepository(gomock.NewController(t))
	newRepo.EXPECT().UpdateWorkflow(
		gomock.Any(), "workflow1", "user1", "workflow1", scheduleHeartbeatPayload,
		workflowsmodel.Schedule{CronExpression: expression, Timezone: "UTC"}, int32(5), int64(1), "workflow-key",
	).Return(int64(0), status.Error(codes.InvalidArgument, "invalid schedule: no occurrence"))
	_, err = workflows.New(validator.New(), newRepo).UpdateWorkflow(t.Context(), &workflowspb.UpdateWorkflowRequest{
		Id:                               "workflow1",
		UserId:                           "user1",
		Name:                             "workflow1",
		Payload:                          scheduleHeartbeatPayload,
		Schedule:                         &workflowspb.Schedule{CronExpression: expression, Timezone: "UTC"},
		MaxConsecutiveJobFailuresAllowed: 5,
		ExpectedConfigRevision:           1,
		IdempotencyKey:                   "workflow-key",
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("UpdateWorkflow new command code = %v, want InvalidArgument (err: %v)", status.Code(err), err)
	}
}

func TestUpdateWorkflowRequiresTimezone(t *testing.T) {
	t.Parallel()
	repo := workflowsmock.NewMockRepository(gomock.NewController(t))
	svc := workflows.New(validator.New(), repo)
	for _, timezone := range []string{"", "   "} {
		_, err := svc.UpdateWorkflow(t.Context(), &workflowspb.UpdateWorkflowRequest{
			Id: "workflow1", UserId: "user1", Name: "workflow1",
			Payload: scheduleHeartbeatPayload, Schedule: &workflowspb.Schedule{CronExpression: "@daily", Timezone: timezone}, MaxConsecutiveJobFailuresAllowed: 5,
			ExpectedConfigRevision: 1, IdempotencyKey: "workflow-key",
		})
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("timezone %q: code = %v, want InvalidArgument (err: %v)", timezone, status.Code(err), err)
		}
	}
}

// TestWorkflowWritesRejectMissingScheduleObject pins the gRPC JSON
// spellings of a missing nested schedule. Omitted and null decode to
// a nil Schedule, while an empty object decodes to a non-nil zero
// Schedule; create and update reject all three before the repository.
func TestWorkflowWritesRejectMissingScheduleObject(t *testing.T) {
	t.Parallel()

	variants := []struct {
		name         string
		scheduleJSON string
		wantNil      bool
	}{
		{name: "omitted", scheduleJSON: "", wantNil: true},
		{name: "null", scheduleJSON: `,"schedule":null`, wantNil: true},
		{name: "empty object", scheduleJSON: `,"schedule":{}`},
	}

	for _, variant := range variants {
		t.Run("create/"+variant.name, func(t *testing.T) {
			t.Parallel()

			req := &workflowspb.CreateWorkflowRequest{}
			body := fmt.Sprintf(
				`{"user_id":"user1","name":"workflow1","payload":%q,"kind":"HEARTBEAT"%s,`+
					`"max_consecutive_job_failures_allowed":5,"idempotency_key":"workflow-key"}`,
				scheduleHeartbeatPayload, variant.scheduleJSON,
			)
			if err := protojson.Unmarshal([]byte(body), req); err != nil {
				t.Fatalf("protojson.Unmarshal(create): %v", err)
			}
			if gotNil := req.GetSchedule() == nil; gotNil != variant.wantNil {
				t.Fatalf("decoded schedule nil = %v, want %v (schedule: %v)", gotNil, variant.wantNil, req.GetSchedule())
			}
			if !variant.wantNil && (req.GetSchedule().GetCronExpression() != "" || req.GetSchedule().GetTimezone() != "") {
				t.Fatalf("decoded empty schedule = %v, want zero fields", req.GetSchedule())
			}

			repo := workflowsmock.NewMockRepository(gomock.NewController(t))
			svc := workflows.New(validator.New(), repo)
			_, err := svc.CreateWorkflow(t.Context(), req)
			if status.Code(err) != codes.InvalidArgument {
				t.Fatalf("code = %v, want InvalidArgument (err: %v)", status.Code(err), err)
			}
		})

		t.Run("update/"+variant.name, func(t *testing.T) {
			t.Parallel()

			req := &workflowspb.UpdateWorkflowRequest{}
			body := fmt.Sprintf(
				`{"id":"workflow1","user_id":"user1","name":"workflow1","payload":%q%s,`+
					`"max_consecutive_job_failures_allowed":5,"idempotency_key":"workflow-key","expected_config_revision":1}`,
				scheduleHeartbeatPayload, variant.scheduleJSON,
			)
			if err := protojson.Unmarshal([]byte(body), req); err != nil {
				t.Fatalf("protojson.Unmarshal(update): %v", err)
			}
			if gotNil := req.GetSchedule() == nil; gotNil != variant.wantNil {
				t.Fatalf("decoded schedule nil = %v, want %v (schedule: %v)", gotNil, variant.wantNil, req.GetSchedule())
			}
			if !variant.wantNil && (req.GetSchedule().GetCronExpression() != "" || req.GetSchedule().GetTimezone() != "") {
				t.Fatalf("decoded empty schedule = %v, want zero fields", req.GetSchedule())
			}

			repo := workflowsmock.NewMockRepository(gomock.NewController(t))
			svc := workflows.New(validator.New(), repo)
			_, err := svc.UpdateWorkflow(t.Context(), req)
			if status.Code(err) != codes.InvalidArgument {
				t.Fatalf("code = %v, want InvalidArgument (err: %v)", status.Code(err), err)
			}
		})
	}
}

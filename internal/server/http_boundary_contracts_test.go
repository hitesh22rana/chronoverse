//nolint:testpackage // Verifies HTTP handlers and authenticated route composition.
package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/hitesh22rana/chronoverse/internal/pkg/auth"
	authmock "github.com/hitesh22rana/chronoverse/internal/pkg/auth/mock"
	jobspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/jobs"
	userspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/users"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

const (
	boundaryUserID     = "00000000-0000-4000-8000-000000000031"
	boundaryWorkflowID = "00000000-0000-4000-8000-000000000032"
	boundaryCreateJSON = `{"name":"health check","payload":"{\"url\":\"https://example.com\"}","kind":"HEARTBEAT",` +
		`"schedule":{"cron_expression":"0 * * * *","timezone":"UTC"},"max_consecutive_job_failures_allowed":3}`
	boundaryUpdateJSON = `{"name":"updated check","payload":"{\"url\":\"https://example.org\"}",` +
		`"schedule":{"cron_expression":"0 */2 * * *","timezone":"UTC"},"max_consecutive_job_failures_allowed":5,"expected_config_revision":3}`
)

type boundaryWorkflowClient struct {
	workflowspb.WorkflowsServiceClient
	call func(context.Context, proto.Message) error
}
type boundaryUserClient struct {
	userspb.UsersServiceClient
	call func(context.Context, proto.Message) error
}

func (c *boundaryWorkflowClient) CreateWorkflow(
	ctx context.Context,
	req *workflowspb.CreateWorkflowRequest,
	_ ...grpc.CallOption,
) (
	*workflowspb.CreateWorkflowResponse,
	error,
) {
	if err := c.call(ctx, req); err != nil {
		return nil, err
	}
	return &workflowspb.CreateWorkflowResponse{Id: boundaryWorkflowID, ConfigRevision: 1}, nil
}

func (c *boundaryWorkflowClient) UpdateWorkflow(
	ctx context.Context,
	req *workflowspb.UpdateWorkflowRequest,
	_ ...grpc.CallOption,
) (
	*workflowspb.UpdateWorkflowResponse,
	error,
) {
	if err := c.call(ctx, req); err != nil {
		return nil, err
	}
	return &workflowspb.UpdateWorkflowResponse{ConfigRevision: 4}, nil
}

func (c *boundaryWorkflowClient) GetWorkflow(
	ctx context.Context,
	req *workflowspb.GetWorkflowRequest,
	_ ...grpc.CallOption,
) (
	*workflowspb.GetWorkflowResponse,
	error,
) {
	if err := c.call(ctx, req); err != nil {
		return nil, err
	}
	return &workflowspb.GetWorkflowResponse{
		Id: boundaryWorkflowID, Name: "health check", Kind: "HEARTBEAT", Schedule: &workflowspb.Schedule{CronExpression: "0 * * * *", Timezone: "UTC"},
		ConfigRevision: 4,
	}, nil
}

func (c *boundaryWorkflowClient) TerminateWorkflow(
	ctx context.Context,
	req *workflowspb.TerminateWorkflowRequest,
	_ ...grpc.CallOption,
) (
	*workflowspb.TerminateWorkflowResponse,
	error,
) {
	if err := c.call(ctx, req); err != nil {
		return nil, err
	}
	return &workflowspb.TerminateWorkflowResponse{}, nil
}

func (c *boundaryWorkflowClient) DeleteWorkflow(
	ctx context.Context,
	req *workflowspb.DeleteWorkflowRequest,
	_ ...grpc.CallOption,
) (
	*workflowspb.DeleteWorkflowResponse,
	error,
) {
	if err := c.call(ctx, req); err != nil {
		return nil, err
	}
	return &workflowspb.DeleteWorkflowResponse{}, nil
}

func (c *boundaryWorkflowClient) ListWorkflows(
	ctx context.Context,
	req *workflowspb.ListWorkflowsRequest,
	_ ...grpc.CallOption,
) (
	*workflowspb.ListWorkflowsResponse,
	error,
) {
	if err := c.call(ctx, req); err != nil {
		return nil, err
	}
	return &workflowspb.ListWorkflowsResponse{
		Workflows: []*workflowspb.WorkflowsByUserIDResponse{
			{
				Id:                               boundaryWorkflowID,
				Name:                             "health check",
				Payload:                          `{"url":"https://example.com"}`,
				Kind:                             "HEARTBEAT",
				BuildStatus:                      "COMPLETED",
				Schedule:                         &workflowspb.Schedule{CronExpression: "0 9 * * MON-FRI", Timezone: "America/New_York"},
				ConsecutiveJobFailuresCount:      2,
				MaxConsecutiveJobFailuresAllowed: 5,
				CreatedAt:                        "2026-12-21T01:02:03.000000004Z",
				UpdatedAt:                        "2026-12-21T02:03:04.000000005Z",
				TerminatedAt:                     "2026-12-21T03:04:05.000000006Z",
				LogRetention:                     true,
				ResolvedImageRef:                 "registry.example.com/health-check:latest",
				ResolvedImageDigest:              "sha256:0123456789abcdef",
				ConfigRevision:                   7,
				ScheduleQuiescedAt:               "2026-12-21T04:05:06.000000007Z",
			},
		},
		Cursor: "next-page",
	}, nil
}

func (c *boundaryUserClient) GetUser(
	ctx context.Context,
	req *userspb.GetUserRequest,
	_ ...grpc.CallOption,
) (
	*userspb.GetUserResponse,
	error,
) {
	if err := c.call(ctx, req); err != nil {
		return nil, err
	}
	return &userspb.GetUserResponse{Email: "boundary@example.com", NotificationPreference: "ALL"}, nil
}

func (c *boundaryUserClient) UpdateUser(
	ctx context.Context,
	req *userspb.UpdateUserRequest,
	_ ...grpc.CallOption,
) (
	*userspb.UpdateUserResponse,
	error,
) {
	if err := c.call(ctx, req); err != nil {
		return nil, err
	}
	return &userspb.UpdateUserResponse{}, nil
}

type boundaryEndpoint struct {
	name, method, path, body, json string
	status                         int
	request                        proto.Message
	handler                        func(*Server, http.ResponseWriter, *http.Request)
}

func boundaryEndpoints(userID string) []boundaryEndpoint {
	return []boundaryEndpoint{
		{
			"create", http.MethodPost, "/workflows", boundaryCreateJSON, `{"id":"` + boundaryWorkflowID + `","config_revision":1}`, http.StatusCreated,
			&workflowspb.CreateWorkflowRequest{
				UserId: userID, Name: "health check", Payload: `{"url":"https://example.com"}`, Kind: "HEARTBEAT",
				Schedule: &workflowspb.Schedule{CronExpression: "0 * * * *", Timezone: "UTC"}, MaxConsecutiveJobFailuresAllowed: 3, IdempotencyKey: "boundary-command",
			}, (*Server).handleCreateWorkflow,
		},
		{
			"update", http.MethodPut, "/workflows/" + boundaryWorkflowID, boundaryUpdateJSON, `{"config_revision":4}`, http.StatusOK,
			&workflowspb.UpdateWorkflowRequest{
				Id: boundaryWorkflowID, UserId: userID, Name: "updated check", Payload: `{"url":"https://example.org"}`,
				Schedule: &workflowspb.Schedule{CronExpression: "0 */2 * * *", Timezone: "UTC"}, MaxConsecutiveJobFailuresAllowed: 5,
				ExpectedConfigRevision: 3, IdempotencyKey: "boundary-command",
			}, (*Server).handleUpdateWorkflow,
		},
		{
			"get", http.MethodGet, "/workflows/" + boundaryWorkflowID, "",
			`{"id":"` + boundaryWorkflowID + `","name":"health check","kind":"HEARTBEAT","schedule":{"cron_expression":"0 * * * *","timezone":"UTC"},"config_revision":4}`,
			http.StatusOK,
			&workflowspb.GetWorkflowRequest{Id: boundaryWorkflowID, UserId: userID}, (*Server).handleGetWorkflow,
		},
		{
			"terminate", http.MethodPatch, "/workflows/" + boundaryWorkflowID, "", "", http.StatusNoContent,
			&workflowspb.TerminateWorkflowRequest{Id: boundaryWorkflowID, UserId: userID}, (*Server).handleTerminateWorkflow,
		},
		{
			"delete", http.MethodDelete, "/workflows/" + boundaryWorkflowID, "", "", http.StatusNoContent,
			&workflowspb.DeleteWorkflowRequest{Id: boundaryWorkflowID, UserId: userID}, (*Server).handleDeleteWorkflow,
		},
		{
			"user get", http.MethodGet, "/users", "", `{"email":"boundary@example.com","notification_preference":"ALL"}`, http.StatusOK,
			&userspb.GetUserRequest{Id: userID}, (*Server).handleGetUser,
		},
		{
			"user update", http.MethodPut, "/users", `{"notification_preference":"ALERTS"}`, "", http.StatusNoContent,
			&userspb.UpdateUserRequest{Id: userID, NotificationPreference: "ALERTS"}, (*Server).handleUpdateUser,
		},
		{
			"list", http.MethodGet, "/workflows", "",
			`{"workflows":[{"id":"` + boundaryWorkflowID + `","name":"health check","payload":"{\"url\":\"https://example.com\"}",` +
				`"kind":"HEARTBEAT","build_status":"COMPLETED","schedule":{"cron_expression":"0 9 * * MON-FRI","timezone":"America/New_York"},` +
				`"consecutive_job_failures_count":2,"max_consecutive_job_failures_allowed":5,` +
				`"created_at":"2026-12-21T01:02:03.000000004Z","updated_at":"2026-12-21T02:03:04.000000005Z",` +
				`"terminated_at":"2026-12-21T03:04:05.000000006Z","log_retention":true,` +
				`"resolved_image_ref":"registry.example.com/health-check:latest","resolved_image_digest":"sha256:0123456789abcdef",` +
				`"config_revision":7,"schedule_quiesced_at":"2026-12-21T04:05:06.000000007Z"}],"cursor":"next-page"}`,
			http.StatusOK,
			&workflowspb.ListWorkflowsRequest{UserId: userID, Filters: &workflowspb.ListWorkflowsFilters{}}, (*Server).handleListWorkflows,
		},
	}
}

func boundaryServer(call func(context.Context, proto.Message) error) *Server {
	return &Server{workflowsClient: &boundaryWorkflowClient{call: call}, usersClient: &boundaryUserClient{call: call}}
}

func boundaryRequest(t *testing.T, endpoint *boundaryEndpoint) *http.Request {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), endpoint.method, endpoint.path, strings.NewReader(endpoint.body))
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set(idempotencyKeyHeader, "boundary-command")
	req.SetPathValue("workflow_id", boundaryWorkflowID)
	return req.WithContext(context.WithValue(req.Context(), userIDKey{}, boundaryUserID))
}

func assertBoundaryResponse(t *testing.T, response *httptest.ResponseRecorder, endpoint *boundaryEndpoint) {
	t.Helper()
	if response.Code != endpoint.status {
		t.Fatalf("status=%d body=%q; want %d", response.Code, response.Body.String(), endpoint.status)
	}
	if strings.TrimSpace(response.Body.String()) != endpoint.json {
		t.Fatalf("body=%q; want %q", response.Body.String(), endpoint.json)
	}
	if endpoint.json != "" && response.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("content type=%q", response.Header().Get("Content-Type"))
	}
}

func TestBoundaryHandlersForwardRequestsAndResponses(t *testing.T) {
	for _, endpoint := range boundaryEndpoints(boundaryUserID) {
		t.Run(endpoint.name, func(t *testing.T) {
			calls := 0
			req := boundaryRequest(t, &endpoint)
			s := boundaryServer(func(ctx context.Context, got proto.Message) error {
				calls++
				if !proto.Equal(got, endpoint.request) {
					t.Errorf("RPC request=%v; want %v", got, endpoint.request)
				}
				if ctx != req.Context() {
					t.Error("handler replaced caller context")
				}
				return nil
			})
			response := httptest.NewRecorder()
			endpoint.handler(s, response, req)
			assertBoundaryResponse(t, response, &endpoint)
			if calls != 1 {
				t.Fatalf("RPC calls=%d; want 1", calls)
			}
		})
	}
}

func TestBoundaryCreatePreservesExplicitRetention(t *testing.T) {
	for _, retain := range []bool{false, true} {
		t.Run(map[bool]string{false: "disabled", true: "enabled"}[retain], func(t *testing.T) {
			endpoint := boundaryEndpoints(boundaryUserID)[0]
			suffix := `,"log_retention":false}`
			if retain {
				suffix = `,"log_retention":true}`
			}
			endpoint.body = strings.TrimSuffix(endpoint.body, "}") + suffix
			want, ok := proto.Clone(endpoint.request).(*workflowspb.CreateWorkflowRequest)
			if !ok {
				t.Fatal("create endpoint has the wrong request type")
			}
			want.LogRetention = proto.Bool(retain)
			calls := 0
			s := boundaryServer(func(_ context.Context, got proto.Message) error {
				calls++
				if !proto.Equal(got, want) {
					t.Errorf("RPC request=%v; want %v", got, want)
				}
				return nil
			})
			response := httptest.NewRecorder()
			endpoint.handler(s, response, boundaryRequest(t, &endpoint))
			assertBoundaryResponse(t, response, &endpoint)
			if calls != 1 {
				t.Fatalf("RPC calls=%d", calls)
			}
		})
	}
}

// TestBoundaryWorkflowWritesMapEmptyScheduleRejection pins the HTTP
// spelling of a missing schedule: omitted, null and empty-object
// schedule values all decode to the same explicit empty nested
// Schedule, which the workflows service rejects; the handler maps
// that rejection to 400 without leaking the backend detail.
func TestBoundaryWorkflowWritesMapEmptyScheduleRejection(t *testing.T) {
	endpoints := boundaryEndpoints(boundaryUserID)
	scheduleFields := []string{
		`"schedule":{"cron_expression":"0 * * * *","timezone":"UTC"},`,
		`"schedule":{"cron_expression":"0 */2 * * *","timezone":"UTC"},`,
	}
	variants := []struct {
		name        string
		replacement string
	}{
		{name: "omitted", replacement: ""},
		{name: "null", replacement: `"schedule":null,`},
		{name: "empty object", replacement: `"schedule":{},`},
	}

	for i, endpoint := range endpoints[:2] {
		for _, variant := range variants {
			t.Run(endpoint.name+"/"+variant.name, func(t *testing.T) {
				invalid := endpoint
				invalid.body = strings.Replace(endpoint.body, scheduleFields[i], variant.replacement, 1)
				if invalid.body == endpoint.body {
					t.Fatalf("schedule field %q not found in body %q", scheduleFields[i], endpoint.body)
				}

				want := proto.Clone(endpoint.request)
				switch req := want.(type) {
				case *workflowspb.CreateWorkflowRequest:
					req.Schedule = &workflowspb.Schedule{}
				case *workflowspb.UpdateWorkflowRequest:
					req.Schedule = &workflowspb.Schedule{}
				default:
					t.Fatalf("unexpected workflow write request type %T", want)
				}

				calls := 0
				s := boundaryServer(func(_ context.Context, got proto.Message) error {
					calls++
					if !proto.Equal(got, want) {
						t.Errorf("RPC request=%v; want %v", got, want)
					}
					return status.Error(codes.InvalidArgument, "private backend detail")
				})
				response := httptest.NewRecorder()
				invalid.handler(s, response, boundaryRequest(t, &invalid))
				if response.Code != http.StatusBadRequest {
					t.Fatalf("status=%d body=%q; want %d", response.Code, response.Body.String(), http.StatusBadRequest)
				}
				if strings.Contains(response.Body.String(), "private backend detail") {
					t.Fatal("backend detail leaked")
				}
				if calls != 1 {
					t.Fatalf("RPC calls=%d; want 1", calls)
				}
			})
		}
	}
}

func TestBoundaryHandlersMapServiceFailures(t *testing.T) {
	for _, endpoint := range boundaryEndpoints(boundaryUserID) {
		for _, failure := range []struct {
			name   string
			code   codes.Code
			status int
		}{
			{"invalid", codes.InvalidArgument, http.StatusBadRequest},
			{"missing", codes.NotFound, http.StatusNotFound},
			{"forbidden", codes.PermissionDenied, http.StatusForbidden},
			{"conflict", codes.Aborted, http.StatusConflict},
			{"unavailable", codes.Unavailable, http.StatusServiceUnavailable},
			{"deadline", codes.DeadlineExceeded, http.StatusGatewayTimeout},
			{"internal", codes.Internal, http.StatusInternalServerError},
		} {
			t.Run(endpoint.name+"/"+failure.name, func(t *testing.T) {
				calls := 0
				s := boundaryServer(func(_ context.Context, got proto.Message) error {
					calls++
					if !proto.Equal(got, endpoint.request) {
						t.Errorf("RPC request=%v; want %v", got, endpoint.request)
					}
					return status.Error(failure.code, "private backend detail")
				})
				response := httptest.NewRecorder()
				endpoint.handler(s, response, boundaryRequest(t, &endpoint))
				if response.Code != failure.status {
					t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
				}
				if strings.Contains(response.Body.String(), "private backend detail") {
					t.Fatal("backend detail leaked")
				}
				if calls != 1 {
					t.Fatalf("RPC calls=%d", calls)
				}
			})
		}
	}
}

func TestBoundaryHandlersRejectMissingUserBeforeRPC(t *testing.T) {
	for _, endpoint := range boundaryEndpoints(boundaryUserID) {
		t.Run(endpoint.name, func(t *testing.T) {
			s := boundaryServer(func(context.Context, proto.Message) error { t.Fatal("unauthenticated request reached RPC"); return nil })
			req := boundaryRequest(t, &endpoint).WithContext(t.Context())
			response := httptest.NewRecorder()
			endpoint.handler(s, response, req)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
			}
		})
	}
}

func TestBoundaryWorkflowHandlersRequirePath(t *testing.T) {
	for _, endpoint := range boundaryEndpoints(boundaryUserID)[1:5] {
		t.Run(endpoint.name, func(t *testing.T) {
			s := boundaryServer(func(context.Context, proto.Message) error { t.Fatal("missing workflow path reached RPC"); return nil })
			req := boundaryRequest(t, &endpoint)
			req.SetPathValue("workflow_id", "")
			response := httptest.NewRecorder()
			endpoint.handler(s, response, req)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
			}
		})
	}
}

func TestBoundaryMutationHandlersRejectMalformedBodies(t *testing.T) {
	endpoints := boundaryEndpoints(boundaryUserID)
	for _, endpoint := range []boundaryEndpoint{endpoints[0], endpoints[1], endpoints[6]} {
		for _, body := range []string{"", `{`, endpoint.body + `{}`, `{"name":"first","name":"second"}`, `[]`} {
			t.Run(endpoint.name+"/"+body, func(t *testing.T) {
				invalid := endpoint
				invalid.body = body
				s := boundaryServer(func(context.Context, proto.Message) error { t.Fatal("invalid JSON reached RPC"); return nil })
				response := httptest.NewRecorder()
				invalid.handler(s, response, boundaryRequest(t, &invalid))
				if response.Code != http.StatusBadRequest {
					t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
				}
			})
		}
	}
}

func TestBoundaryMutationHandlersRequireJSONContentType(t *testing.T) {
	endpoints := boundaryEndpoints(boundaryUserID)
	for _, endpoint := range []boundaryEndpoint{endpoints[0], endpoints[1], endpoints[6]} {
		t.Run(endpoint.name, func(t *testing.T) {
			s := boundaryServer(func(context.Context, proto.Message) error { t.Fatal("non-JSON request reached RPC"); return nil })
			req := boundaryRequest(t, &endpoint)
			req.Header.Set("Content-Type", "text/plain")
			response := httptest.NewRecorder()
			endpoint.handler(s, response, req)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
			}
		})
	}
}

func TestBoundaryWorkflowWritesRequireCommandIdentity(t *testing.T) {
	for _, endpoint := range boundaryEndpoints(boundaryUserID)[:2] {
		t.Run(endpoint.name, func(t *testing.T) {
			s := boundaryServer(func(context.Context, proto.Message) error {
				t.Fatal("missing command identity reached RPC")
				return nil
			})
			req := boundaryRequest(t, &endpoint)
			req.Header.Del(idempotencyKeyHeader)
			response := httptest.NewRecorder()
			endpoint.handler(s, response, req)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
			}
		})
	}
}

func assertReadNoStore(t *testing.T, method string, response *httptest.ResponseRecorder) {
	t.Helper()
	if method != http.MethodGet && method != http.MethodHead {
		return
	}
	if got := response.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
}

func TestIntegrationBoundaryRoutesAuthenticateAndForward(t *testing.T) {
	store := newSessionRedisStore(t.Context(), t)
	authService := authmock.NewMockIAuth(gomock.NewController(t))
	authService.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, _ string) (context.Context, any, error) { return ctx, nil, nil }).Times(9)
	authService.EXPECT().IssueToken(gomock.Any(), testSessionUserID, auth.ServiceNameWorkflows).Return("boundary-token", nil).Times(6)
	authService.EXPECT().IssueToken(gomock.Any(), testSessionUserID, auth.ServiceNameUsers).Return("boundary-token", nil).Times(2)
	var want proto.Message
	calls := 0
	s := boundaryServer(func(ctx context.Context, got proto.Message) error {
		calls++
		if !proto.Equal(got, want) {
			t.Errorf("RPC request=%v; want %v", got, want)
		}
		md, ok := metadata.FromOutgoingContext(ctx)
		if !ok || strings.Join(md.Get("authorization"), ",") != "Bearer boundary-token" {
			t.Errorf("RPC metadata=%v", md)
		}
		role, err := auth.ExtractRoleFromContext(ctx)
		if err != nil || role != auth.RoleUser.String() {
			t.Errorf("RPC role=%q err=%v", role, err)
		}
		return nil
	})
	s.rdb, s.crypto, s.auth = store, newTestCrypto(t), authService
	s.validationCfg = &ValidationConfig{RequestBodyLimit: 1024, CSRFHMACSecret: "boundary-secret", CSRFExpiry: time.Hour}
	session := mintSession(t.Context(), t, store, s)
	csrf := generateCSRFToken(session, s.validationCfg.CSRFHMACSecret)
	mux := http.NewServeMux()
	s.registerRoutes(mux)
	unauthenticated := httptest.NewRecorder()
	mux.ServeHTTP(unauthenticated, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/users", http.NoBody))
	if unauthenticated.Code != http.StatusUnauthorized || calls != 0 {
		t.Fatalf("missing session status=%d calls=%d", unauthenticated.Code, calls)
	}
	assertReadNoStore(t, http.MethodGet, unauthenticated)
	for _, endpoint := range boundaryEndpoints(testSessionUserID) {
		t.Run(endpoint.name, func(t *testing.T) {
			want = proto.Clone(endpoint.request)
			before := calls
			if endpoint.method != http.MethodGet {
				assertBoundaryRouteRequiresCSRF(t, mux, &endpoint, session)
				if calls != before {
					t.Fatal("missing CSRF token reached RPC")
				}
			}
			req := httptest.NewRequestWithContext(t.Context(), endpoint.method, endpoint.path, strings.NewReader(endpoint.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(idempotencyKeyHeader, "boundary-command")
			req.AddCookie(secureTestCookie(sessionCookieName, session))
			addCSRFValues(req, csrf, csrf)
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, req)
			assertBoundaryResponse(t, response, &endpoint)
			assertReadNoStore(t, req.Method, response)
			if calls-before != 1 {
				t.Fatalf("RPC calls=%d; want 1", calls-before)
			}
		})
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/auth/validate", http.NoBody)
	req.AddCookie(secureTestCookie(sessionCookieName, session))
	addCSRFValues(req, csrf, csrf)
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, req)
	if response.Code != http.StatusOK || response.Body.Len() != 0 {
		t.Fatalf("validate status=%d body=%q", response.Code, response.Body.String())
	}
	if calls != 8 {
		t.Fatalf("validation made an unexpected RPC: total calls=%d", calls)
	}
}

func TestIntegrationProtectedJobReadsDoNotStoreResponses(t *testing.T) {
	store := newSessionRedisStore(t.Context(), t)
	authService := authmock.NewMockIAuth(gomock.NewController(t))
	authService.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, _ string) (context.Context, any, error) { return ctx, nil, nil }).AnyTimes()
	authService.EXPECT().IssueToken(gomock.Any(), testSessionUserID, auth.ServiceNameJobs).Return("jobs-token", nil).AnyTimes()
	page := &jobspb.GetJobLogsResponse{Cursor: "next"}
	s := &Server{
		rdb: store, crypto: newTestCrypto(t), auth: authService,
		jobsClient: &fakeJobsServiceClient{getJobLogsResponse: page, searchJobLogsResponse: page},
	}
	session := mintSession(t.Context(), t, store, s)
	mux := http.NewServeMux()
	s.registerRoutes(mux)
	base := "/workflows/" + boundaryWorkflowID + "/jobs/550e8400-e29b-41d4-a716-446655440000"

	for _, test := range []struct {
		name, path string
		status     int
	}{
		{"terminal job", "", http.StatusOK},
		{"retained continuation", "/logs?cursor=current", http.StatusOK},
		{"search continuation", "/logs/search?cursor=current&q=error", http.StatusOK},
		{"raw invalid stream", "/logs/raw?stream=invalid", http.StatusBadRequest},
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			t.Run(method+" "+test.name, func(t *testing.T) {
				req := httptest.NewRequestWithContext(t.Context(), method, base+test.path, http.NoBody)
				req.AddCookie(secureTestCookie(sessionCookieName, session))
				response := httptest.NewRecorder()
				mux.ServeHTTP(response, req)
				require.Equal(t, test.status, response.Code, response.Body.String())
				assertReadNoStore(t, method, response)
			})
		}
	}
}

func assertBoundaryRouteRequiresCSRF(t *testing.T, mux *http.ServeMux, endpoint *boundaryEndpoint, session string) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), endpoint.method, endpoint.path, strings.NewReader(endpoint.body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(idempotencyKeyHeader, "boundary-command")
	req.AddCookie(secureTestCookie(sessionCookieName, session))
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, req)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("missing CSRF status=%d body=%q", response.Code, response.Body.String())
	}
}

//go:generate mockgen -source=$GOFILE -package=$GOPACKAGE -destination=./mock/$GOFILE

package workflows

import (
	"context"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	_ "google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"

	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	authpkg "github.com/hitesh22rana/chronoverse/internal/pkg/auth"
	grpcmiddlewares "github.com/hitesh22rana/chronoverse/internal/pkg/grpc/middlewares"
	grpcserverpkg "github.com/hitesh22rana/chronoverse/internal/pkg/grpcserver"
	loggerpkg "github.com/hitesh22rana/chronoverse/internal/pkg/logger"
	otelpkg "github.com/hitesh22rana/chronoverse/internal/pkg/otel"
	svcpkg "github.com/hitesh22rana/chronoverse/internal/pkg/svc"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

// internalAPIs contains the list of internal APIs that require admin role.
// These APIs are not exposed to the public and should only be used internally.
var internalAPIs = map[string]bool{
	"UpdateWorkflowBuildStatus":                    true,
	"GetWorkflowByID":                              true,
	"GetWorkflowMetadata":                          true,
	"IncrementWorkflowConsecutiveJobFailuresCount": true,
	"ResetWorkflowConsecutiveJobFailuresCount":     true,
	"SetWorkflowScheduleQuiesced":                  true,
}

// Service provides workflow related operations.
type Service interface {
	CreateWorkflow(ctx context.Context, req *workflowspb.CreateWorkflowRequest) (*workflowsmodel.GetWorkflowResponse, error)
	UpdateWorkflow(ctx context.Context, req *workflowspb.UpdateWorkflowRequest) (int64, error)
	UpdateWorkflowBuildStatus(ctx context.Context, req *workflowspb.UpdateWorkflowBuildStatusRequest) error
	GetWorkflow(ctx context.Context, req *workflowspb.GetWorkflowRequest) (*workflowsmodel.GetWorkflowResponse, error)
	GetWorkflowByID(ctx context.Context, req *workflowspb.GetWorkflowByIDRequest) (*workflowsmodel.GetWorkflowByIDResponse, error)
	GetWorkflowMetadata(ctx context.Context, req *workflowspb.GetWorkflowMetadataRequest) (*workflowsmodel.GetWorkflowMetadataResponse, error)
	IncrementWorkflowConsecutiveJobFailuresCount(ctx context.Context, req *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest) (bool, error)
	ResetWorkflowConsecutiveJobFailuresCount(ctx context.Context, req *workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest) error
	SetWorkflowScheduleQuiesced(ctx context.Context, req *workflowspb.SetWorkflowScheduleQuiescedRequest) (bool, error)
	TerminateWorkflow(ctx context.Context, req *workflowspb.TerminateWorkflowRequest) error
	DeleteWorkflow(ctx context.Context, req *workflowspb.DeleteWorkflowRequest) error
	ListWorkflows(ctx context.Context, req *workflowspb.ListWorkflowsRequest) (*workflowsmodel.ListWorkflowsResponse, error)
}

// TLSConfig holds the TLS configuration for gRPC server.
type TLSConfig struct {
	Enabled  bool
	CAFile   string
	CertFile string
	KeyFile  string
}

// Config represents the workflows-service configuration.
type Config struct {
	Deadline    time.Duration
	Environment string
	TLSConfig   *TLSConfig
}

// Workflows represents the workflows-service.
type Workflows struct {
	workflowspb.UnimplementedWorkflowsServiceServer
	tp   trace.Tracer
	auth authpkg.IAuth
	cfg  *Config
	svc  Service
}

// authTokenInterceptor extracts and validates the authToken from the metadata.
// ValidateToken enforces the JWT issuer/audience/role claims and writes them
// into context; the metadata "Role" / "Audience" headers are intentionally
// never consulted for authorization.
func (w *Workflows) authTokenInterceptor(logger *zap.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if isHealthCheckRoute(info.FullMethod) {
			return handler(ctx, req)
		}

		authToken, err := authpkg.ExtractAuthorizationTokenFromMetadata(ctx)
		if err != nil {
			grpcmiddlewares.LogAuthenticationFailure(ctx, logger, err)
			return nil, err
		}

		ctx = authpkg.WithAuthorizationToken(ctx, authToken)
		newCtx, _, err := w.auth.ValidateToken(ctx, authpkg.ServiceNameWorkflows)
		if err != nil {
			grpcmiddlewares.LogAuthenticationFailure(ctx, logger, err)
			return nil, err
		}

		if !isInternalAPI(info.FullMethod) {
			if err := grpcmiddlewares.RequireRequestOwner(newCtx, req); err != nil {
				return nil, err
			}
		}

		return handler(newCtx, req)
	}
}

// isHealthCheckRoute checks if the method is a health check route.
func isHealthCheckRoute(method string) bool {
	return strings.Contains(method, grpc_health_v1.Health_ServiceDesc.ServiceName)
}

// isInternalAPI checks if the full method is an internal API.
func isInternalAPI(fullMethod string) bool {
	parts := strings.Split(fullMethod, "/")
	if len(parts) < 3 {
		return false
	}

	return internalAPIs[parts[2]]
}

// isProduction checks if the environment is production.
func isProduction(environment string) bool {
	return strings.EqualFold(environment, "production")
}

// New creates a new workflows server.
func New(ctx context.Context, cfg *Config, auth authpkg.IAuth, svc Service) *grpc.Server {
	workflows := &Workflows{
		tp:   otel.Tracer(svcpkg.Info().GetName()),
		auth: auth,
		cfg:  cfg,
		svc:  svc,
	}

	var serverOpts []grpc.ServerOption
	serverOpts = append(serverOpts,
		grpc.StatsHandler(otelpkg.GRPCServerHandler()),
		//nolint:contextcheck // The interceptor wraps the authenticated stream context.
		grpc.StreamInterceptor(grpcmiddlewares.AuthenticatedStreamInterceptor(
			loggerpkg.FromContext(ctx), auth, authpkg.ServiceNameWorkflows,
		)),
		grpc.ChainUnaryInterceptor(
			// authToken must run before the audience/role interceptors so
			// the JWT-validated audience/role are in context when the
			// downstream interceptors read them.
			workflows.authTokenInterceptor(loggerpkg.FromContext(ctx)),
			grpcmiddlewares.UnaryLoggingInterceptor(loggerpkg.FromContext(ctx)),
			grpcmiddlewares.UnaryAudienceInterceptor(),
			grpcmiddlewares.UnaryRoleInterceptor(func(method, role string) bool {
				return isInternalAPI(method) && role != authpkg.RoleAdmin.String()
			}),
		),
	)

	if cfg.TLSConfig != nil && cfg.TLSConfig.Enabled {
		config, err := grpcserverpkg.LoadTLSConfig(cfg.TLSConfig.CAFile, cfg.TLSConfig.CertFile, cfg.TLSConfig.KeyFile)
		if err != nil {
			loggerpkg.FromContext(ctx).Fatal("failed to load TLS credentials", zap.Error(err))
		}

		serverOpts = append(serverOpts, grpc.Creds(credentials.NewTLS(config)))
	}

	server := grpc.NewServer(serverOpts...)
	workflowspb.RegisterWorkflowsServiceServer(server, workflows)

	healthServer := health.NewServer()

	healthServer.SetServingStatus(
		svcpkg.Info().GetName(),
		grpc_health_v1.HealthCheckResponse_SERVING,
	)

	grpc_health_v1.RegisterHealthServer(server, healthServer)

	// Only register reflection for non-production environments.
	if !isProduction(cfg.Environment) {
		reflection.Register(server)
	}
	return server
}

// CreateWorkflow creates a new workflow.
func (w *Workflows) CreateWorkflow(
	ctx context.Context,
	req *workflowspb.CreateWorkflowRequest,
) (
	res *workflowspb.CreateWorkflowResponse,
	err error,
) {
	ctx, span := w.tp.Start(
		ctx,
		"App.CreateWorkflow",
		trace.WithAttributes(
			attribute.String("user_id", req.GetUserId()),
			attribute.String("name", req.GetName()),
			attribute.String("kind", req.GetKind()),
			attribute.Int("max_consecutive_job_failures_allowed", int(req.GetMaxConsecutiveJobFailuresAllowed())),
			attribute.Bool("log_retention_set", req.LogRetention != nil),
			attribute.Bool("log_retention", req.GetLogRetention()),
		),
	)
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	ctx, cancel := context.WithTimeout(ctx, w.cfg.Deadline)
	defer cancel()

	created, err := w.svc.CreateWorkflow(ctx, req)
	if err != nil {
		return nil, err
	}

	return &workflowspb.CreateWorkflowResponse{Id: created.ID, ConfigRevision: created.ConfigRevision}, nil
}

// UpdateWorkflow updates an existing workflow.
func (w *Workflows) UpdateWorkflow(
	ctx context.Context,
	req *workflowspb.UpdateWorkflowRequest,
) (
	res *workflowspb.UpdateWorkflowResponse,
	err error,
) {
	ctx, span := w.tp.Start(
		ctx,
		"App.UpdateWorkflow",
		trace.WithAttributes(
			attribute.String("id", req.GetId()),
			attribute.String("user_id", req.GetUserId()),
			attribute.String("name", req.GetName()),
			attribute.Int("max_consecutive_job_failures_allowed", int(req.GetMaxConsecutiveJobFailuresAllowed())),
		),
	)
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	ctx, cancel := context.WithTimeout(ctx, w.cfg.Deadline)
	defer cancel()

	configRevision, err := w.svc.UpdateWorkflow(ctx, req)
	if err != nil {
		return nil, err
	}

	return &workflowspb.UpdateWorkflowResponse{ConfigRevision: configRevision}, nil
}

// UpdateWorkflowBuildStatus updates the workflow build status.
// Internal only; not public API.
func (w *Workflows) UpdateWorkflowBuildStatus(
	ctx context.Context,
	req *workflowspb.UpdateWorkflowBuildStatusRequest,
) (res *workflowspb.UpdateWorkflowBuildStatusResponse, err error) {
	ctx, span := w.tp.Start(
		ctx,
		"App.UpdateWorkflowBuildStatus",
		trace.WithAttributes(
			attribute.String("id", req.GetId()),
			attribute.String("user_id", req.GetUserId()),
			attribute.String("build_status", req.GetBuildStatus()),
		),
	)
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	ctx, cancel := context.WithTimeout(ctx, w.cfg.Deadline)
	defer cancel()

	err = w.svc.UpdateWorkflowBuildStatus(ctx, req)
	if err != nil {
		return nil, err
	}

	return &workflowspb.UpdateWorkflowBuildStatusResponse{}, nil
}

// GetWorkflow returns the workflow details by ID and user ID.
func (w *Workflows) GetWorkflow(
	ctx context.Context,
	req *workflowspb.GetWorkflowRequest,
) (
	res *workflowspb.GetWorkflowResponse,
	err error,
) {
	ctx, span := w.tp.Start(
		ctx,
		"App.GetWorkflow",
		trace.WithAttributes(
			attribute.String("id", req.GetId()),
			attribute.String("user_id", req.GetUserId()),
		),
	)
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	ctx, cancel := context.WithTimeout(ctx, w.cfg.Deadline)
	defer cancel()

	workflow, err := w.svc.GetWorkflow(ctx, req)
	if err != nil {
		return nil, err
	}

	return workflow.ToProto(), nil
}

// GetWorkflowByID returns a workflow by ID. Internal only; not public API.
func (w *Workflows) GetWorkflowByID(
	ctx context.Context,
	req *workflowspb.GetWorkflowByIDRequest,
) (
	res *workflowspb.GetWorkflowByIDResponse,
	err error,
) {
	ctx, span := w.tp.Start(
		ctx,
		"App.GetWorkflowByID",
		trace.WithAttributes(
			attribute.String("id", req.GetId()),
		),
	)
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	ctx, cancel := context.WithTimeout(ctx, w.cfg.Deadline)
	defer cancel()

	workflow, err := w.svc.GetWorkflowByID(ctx, req)
	if err != nil {
		return nil, err
	}

	return workflow.ToProto(), nil
}

// GetWorkflowMetadata returns workflow lifecycle metadata by ID without the payload. Internal only; not public API.
func (w *Workflows) GetWorkflowMetadata(
	ctx context.Context,
	req *workflowspb.GetWorkflowMetadataRequest,
) (
	res *workflowspb.GetWorkflowMetadataResponse,
	err error,
) {
	ctx, span := w.tp.Start(
		ctx,
		"App.GetWorkflowMetadata",
		trace.WithAttributes(
			attribute.String("id", req.GetId()),
		),
	)
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	ctx, cancel := context.WithTimeout(ctx, w.cfg.Deadline)
	defer cancel()

	workflow, err := w.svc.GetWorkflowMetadata(ctx, req)
	if err != nil {
		return nil, err
	}

	return workflow.ToProto(), nil
}

// IncrementWorkflowConsecutiveJobFailuresCount increments the consecutive job failures count.
// Internal only; not public API.
func (w *Workflows) IncrementWorkflowConsecutiveJobFailuresCount(
	ctx context.Context,
	req *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest,
) (res *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountResponse, err error) {
	ctx, span := w.tp.Start(
		ctx,
		"App.IncrementWorkflowConsecutiveJobFailuresCount",
		trace.WithAttributes(
			attribute.String("id", req.GetId()),
			attribute.String("user_id", req.GetUserId()),
		),
	)
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	ctx, cancel := context.WithTimeout(ctx, w.cfg.Deadline)
	defer cancel()

	thresholdReached, err := w.svc.IncrementWorkflowConsecutiveJobFailuresCount(ctx, req)
	if err != nil {
		return nil, err
	}

	return &workflowspb.IncrementWorkflowConsecutiveJobFailuresCountResponse{
		ThresholdReached: thresholdReached,
	}, nil
}

// ResetWorkflowConsecutiveJobFailuresCount resets the consecutive job failures count.
// Internal only; not public API.
func (w *Workflows) ResetWorkflowConsecutiveJobFailuresCount(
	ctx context.Context,
	req *workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest,
) (res *workflowspb.ResetWorkflowConsecutiveJobFailuresCountResponse, err error) {
	ctx, span := w.tp.Start(
		ctx,
		"App.ResetWorkflowConsecutiveJobFailuresCount",
		trace.WithAttributes(
			attribute.String("id", req.GetId()),
			attribute.String("user_id", req.GetUserId()),
		),
	)
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	ctx, cancel := context.WithTimeout(ctx, w.cfg.Deadline)
	defer cancel()

	err = w.svc.ResetWorkflowConsecutiveJobFailuresCount(ctx, req)
	if err != nil {
		return nil, err
	}

	return &workflowspb.ResetWorkflowConsecutiveJobFailuresCountResponse{}, nil
}

// SetWorkflowScheduleQuiesced records quiescence (record-only). Internal only.
func (w *Workflows) SetWorkflowScheduleQuiesced(
	ctx context.Context,
	req *workflowspb.SetWorkflowScheduleQuiescedRequest,
) (res *workflowspb.SetWorkflowScheduleQuiescedResponse, err error) {
	ctx, span := w.tp.Start(
		ctx,
		"App.SetWorkflowScheduleQuiesced",
		trace.WithAttributes(
			attribute.String("id", req.GetId()),
			attribute.String("user_id", req.GetUserId()),
		),
	)
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()
	ctx, cancel := context.WithTimeout(ctx, w.cfg.Deadline)
	defer cancel()
	applied, err := w.svc.SetWorkflowScheduleQuiesced(ctx, req)
	if err != nil {
		return nil, err
	}
	return &workflowspb.SetWorkflowScheduleQuiescedResponse{Applied: applied}, nil
}

// TerminateWorkflow terminates a workflow.
func (w *Workflows) TerminateWorkflow(
	ctx context.Context,
	req *workflowspb.TerminateWorkflowRequest,
) (
	res *workflowspb.TerminateWorkflowResponse,
	err error,
) {
	ctx, span := w.tp.Start(
		ctx,
		"App.TerminateWorkflow",
		trace.WithAttributes(
			attribute.String("id", req.GetId()),
			attribute.String("user_id", req.GetUserId()),
		),
	)

	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	ctx, cancel := context.WithTimeout(ctx, w.cfg.Deadline)
	defer cancel()

	err = w.svc.TerminateWorkflow(ctx, req)
	if err != nil {
		return nil, err
	}

	return &workflowspb.TerminateWorkflowResponse{}, nil
}

// DeleteWorkflow deletes a workflow.
func (w *Workflows) DeleteWorkflow(
	ctx context.Context,
	req *workflowspb.DeleteWorkflowRequest,
) (
	res *workflowspb.DeleteWorkflowResponse,
	err error,
) {
	ctx, span := w.tp.Start(
		ctx,
		"App.DeleteWorkflow",
		trace.WithAttributes(
			attribute.String("id", req.GetId()),
			attribute.String("user_id", req.GetUserId()),
		),
	)

	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	ctx, cancel := context.WithTimeout(ctx, w.cfg.Deadline)
	defer cancel()

	err = w.svc.DeleteWorkflow(ctx, req)
	if err != nil {
		return nil, err
	}

	return &workflowspb.DeleteWorkflowResponse{}, nil
}

// ListWorkflows returns the workflows by user ID.
func (w *Workflows) ListWorkflows(
	ctx context.Context,
	req *workflowspb.ListWorkflowsRequest,
) (
	res *workflowspb.ListWorkflowsResponse,
	err error,
) {
	ctx, span := w.tp.Start(
		ctx,
		"App.ListWorkflows",
		trace.WithAttributes(
			attribute.String("user_id", req.GetUserId()),
			attribute.String("cursor", req.GetCursor()),
			attribute.String("filters", req.GetFilters().String()),
		),
	)
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	ctx, cancel := context.WithTimeout(ctx, w.cfg.Deadline)
	defer cancel()

	workflows, err := w.svc.ListWorkflows(ctx, req)
	if err != nil {
		return nil, err
	}

	return workflows.ToProto(), nil
}

package workflows

import (
	"database/sql"
	"time"

	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

// Kind represents the kind of the job.
type Kind string

// Kinds for the job.
const (
	KindHeartbeat Kind = "HEARTBEAT"
	KindContainer Kind = "CONTAINER"
)

// ToString converts the Kind to its string representation.
func (k Kind) ToString() string {
	return string(k)
}

// WorkflowBuildStatus represents the status of the job build.
type WorkflowBuildStatus string

// WorkflowBuildStatuses for the job build.
const (
	WorkflowBuildStatusQueued    WorkflowBuildStatus = "QUEUED"
	WorkflowBuildStatusStarted   WorkflowBuildStatus = "STARTED"
	WorkflowBuildStatusCompleted WorkflowBuildStatus = "COMPLETED"
	WorkflowBuildStatusFailed    WorkflowBuildStatus = "FAILED"
	WorkflowBuildStatusCanceled  WorkflowBuildStatus = "CANCELED"
)

// ToString converts the WorkflowBuildStatus to its string representation.
func (j WorkflowBuildStatus) ToString() string {
	return string(j)
}

// GetWorkflowResponse represents the response of GetWorkflow.
type GetWorkflowResponse struct {
	ID                               string         `db:"id"`
	Name                             string         `db:"name"`
	Payload                          string         `db:"payload"`
	Kind                             string         `db:"kind"`
	WorkflowBuildStatus              string         `db:"build_status"`
	CronExpression                   string         `db:"cron_expression"`
	Timezone                         string         `db:"timezone"`
	ConsecutiveJobFailuresCount      int32          `db:"consecutive_job_failures_count"`
	MaxConsecutiveJobFailuresAllowed int32          `db:"max_consecutive_job_failures_allowed"`
	CreatedAt                        time.Time      `db:"created_at"`
	UpdatedAt                        time.Time      `db:"updated_at"`
	TerminatedAt                     sql.NullTime   `db:"terminated_at,omitempty"`
	LogRetention                     bool           `db:"log_retention"`
	Generation                       int64          `db:"generation"`
	BuildHash                        sql.NullString `db:"build_hash,omitempty"`
	ResolvedImageRef                 sql.NullString `db:"resolved_image_ref,omitempty"`
	ResolvedImageDigest              sql.NullString `db:"resolved_image_digest,omitempty"`
	ConfigRevision                   int64          `db:"config_revision"`
	ScheduleQuiescedAt               sql.NullTime   `db:"schedule_quiesced_at,omitempty"`
}

// ToProto converts the GetWorkflowResponse to its protobuf representation.
func (r *GetWorkflowResponse) ToProto() *workflowspb.GetWorkflowResponse {
	var terminatedAt string
	if r.TerminatedAt.Valid {
		terminatedAt = r.TerminatedAt.Time.Format(time.RFC3339Nano)
	}

	return &workflowspb.GetWorkflowResponse{
		Id:                               r.ID,
		Name:                             r.Name,
		Payload:                          r.Payload,
		Kind:                             r.Kind,
		BuildStatus:                      r.WorkflowBuildStatus,
		CronExpression:                   r.CronExpression,
		Timezone:                         r.Timezone,
		ConsecutiveJobFailuresCount:      r.ConsecutiveJobFailuresCount,
		MaxConsecutiveJobFailuresAllowed: r.MaxConsecutiveJobFailuresAllowed,
		CreatedAt:                        r.CreatedAt.Format(time.RFC3339Nano),
		UpdatedAt:                        r.UpdatedAt.Format(time.RFC3339Nano),
		TerminatedAt:                     terminatedAt,
		LogRetention:                     r.LogRetention,
		Generation:                       r.Generation,
		ResolvedImageRef:                 r.ResolvedImageRef.String,
		ResolvedImageDigest:              r.ResolvedImageDigest.String,
		ConfigRevision:                   r.ConfigRevision,
		ScheduleQuiescedAt:               formatNullTime(r.ScheduleQuiescedAt),
	}
}

// GetWorkflowByIDResponse represents the response of GetWorkflowByID.
type GetWorkflowByIDResponse struct {
	ID                               string         `db:"id"`
	UserID                           string         `db:"user_id"`
	Name                             string         `db:"name"`
	Payload                          string         `db:"payload"`
	Kind                             string         `db:"kind"`
	WorkflowBuildStatus              string         `db:"build_status"`
	CronExpression                   string         `db:"cron_expression"`
	Timezone                         string         `db:"timezone"`
	ConsecutiveJobFailuresCount      int32          `db:"consecutive_job_failures_count"`
	MaxConsecutiveJobFailuresAllowed int32          `db:"max_consecutive_job_failures_allowed"`
	CreatedAt                        time.Time      `db:"created_at"`
	UpdatedAt                        time.Time      `db:"updated_at"`
	TerminatedAt                     sql.NullTime   `db:"terminated_at,omitempty"`
	LogRetention                     bool           `db:"log_retention"`
	Generation                       int64          `db:"generation"`
	BuildHash                        sql.NullString `db:"build_hash,omitempty"`
	ResolvedImageRef                 sql.NullString `db:"resolved_image_ref,omitempty"`
	ResolvedImageDigest              sql.NullString `db:"resolved_image_digest,omitempty"`
	ConfigRevision                   int64          `db:"config_revision"`
	ScheduleQuiescedAt               sql.NullTime   `db:"schedule_quiesced_at,omitempty"`
}

// ToProto converts the GetWorkflowByIDResponse to its protobuf representation.
func (r *GetWorkflowByIDResponse) ToProto() *workflowspb.GetWorkflowByIDResponse {
	var terminatedAt string
	if r.TerminatedAt.Valid {
		terminatedAt = r.TerminatedAt.Time.Format(time.RFC3339Nano)
	}

	return &workflowspb.GetWorkflowByIDResponse{
		Id:                               r.ID,
		UserId:                           r.UserID,
		Name:                             r.Name,
		Payload:                          r.Payload,
		Kind:                             r.Kind,
		BuildStatus:                      r.WorkflowBuildStatus,
		CronExpression:                   r.CronExpression,
		Timezone:                         r.Timezone,
		ConsecutiveJobFailuresCount:      r.ConsecutiveJobFailuresCount,
		MaxConsecutiveJobFailuresAllowed: r.MaxConsecutiveJobFailuresAllowed,
		CreatedAt:                        r.CreatedAt.Format(time.RFC3339Nano),
		UpdatedAt:                        r.UpdatedAt.Format(time.RFC3339Nano),
		TerminatedAt:                     terminatedAt,
		LogRetention:                     r.LogRetention,
		Generation:                       r.Generation,
		ResolvedImageRef:                 r.ResolvedImageRef.String,
		ResolvedImageDigest:              r.ResolvedImageDigest.String,
		ConfigRevision:                   r.ConfigRevision,
		ScheduleQuiescedAt:               formatNullTime(r.ScheduleQuiescedAt),
	}
}

// GetWorkflowMetadataResponse represents the response of GetWorkflowMetadata.
// It deliberately excludes the payload so lifecycle operations such as
// termination never depend on payload decryption succeeding.
type GetWorkflowMetadataResponse struct {
	ID                               string       `db:"id"`
	UserID                           string       `db:"user_id"`
	Name                             string       `db:"name"`
	Kind                             string       `db:"kind"`
	TerminatedAt                     sql.NullTime `db:"terminated_at,omitempty"`
	LogRetention                     bool         `db:"log_retention"`
	Generation                       int64        `db:"generation"`
	WorkflowBuildStatus              string       `db:"build_status"`
	CronExpression                   string       `db:"cron_expression"`
	Timezone                         string       `db:"timezone"`
	MaxConsecutiveJobFailuresAllowed int32        `db:"max_consecutive_job_failures_allowed"`
	ConfigRevision                   int64        `db:"config_revision"`
	ScheduleQuiescedAt               sql.NullTime `db:"schedule_quiesced_at,omitempty"`
}

// ToProto converts the GetWorkflowMetadataResponse to its protobuf representation.
func (r *GetWorkflowMetadataResponse) ToProto() *workflowspb.GetWorkflowMetadataResponse {
	var terminatedAt string
	if r.TerminatedAt.Valid {
		terminatedAt = r.TerminatedAt.Time.Format(time.RFC3339Nano)
	}

	return &workflowspb.GetWorkflowMetadataResponse{
		Id:                               r.ID,
		UserId:                           r.UserID,
		Name:                             r.Name,
		Kind:                             r.Kind,
		TerminatedAt:                     terminatedAt,
		LogRetention:                     r.LogRetention,
		Generation:                       r.Generation,
		BuildStatus:                      r.WorkflowBuildStatus,
		CronExpression:                   r.CronExpression,
		Timezone:                         r.Timezone,
		MaxConsecutiveJobFailuresAllowed: r.MaxConsecutiveJobFailuresAllowed,
		ConfigRevision:                   r.ConfigRevision,
		ScheduleQuiescedAt:               formatNullTime(r.ScheduleQuiescedAt),
	}
}

// WorkflowByUserIDResponse represents the response of ListWorkflowsByUserID.
type WorkflowByUserIDResponse struct {
	ID                               string         `db:"id"`
	Name                             string         `db:"name"`
	Payload                          string         `db:"payload"`
	Kind                             string         `db:"kind"`
	WorkflowBuildStatus              string         `db:"build_status"`
	CronExpression                   string         `db:"cron_expression"`
	Timezone                         string         `db:"timezone"`
	ConsecutiveJobFailuresCount      int32          `db:"consecutive_job_failures_count"`
	MaxConsecutiveJobFailuresAllowed int32          `db:"max_consecutive_job_failures_allowed"`
	CreatedAt                        time.Time      `db:"created_at"`
	UpdatedAt                        time.Time      `db:"updated_at"`
	TerminatedAt                     sql.NullTime   `db:"terminated_at,omitempty"`
	LogRetention                     bool           `db:"log_retention"`
	Generation                       int64          `db:"generation"`
	BuildHash                        sql.NullString `db:"build_hash,omitempty"`
	ResolvedImageRef                 sql.NullString `db:"resolved_image_ref,omitempty"`
	ResolvedImageDigest              sql.NullString `db:"resolved_image_digest,omitempty"`
	ConfigRevision                   int64          `db:"config_revision"`
	ScheduleQuiescedAt               sql.NullTime   `db:"schedule_quiesced_at,omitempty"`
}

// ListWorkflowsResponse represents the response of ListWorkflowsByUserID.
type ListWorkflowsResponse struct {
	Workflows []*WorkflowByUserIDResponse
	Cursor    string
}

// ToProto converts the ListWorkflowsResponse to its protobuf representation.
func (r *ListWorkflowsResponse) ToProto() *workflowspb.ListWorkflowsResponse {
	jobs := make([]*workflowspb.WorkflowsByUserIDResponse, len(r.Workflows))
	for i := range r.Workflows {
		j := r.Workflows[i]

		var terminatedAt string
		if j.TerminatedAt.Valid {
			terminatedAt = j.TerminatedAt.Time.Format(time.RFC3339Nano)
		}

		jobs[i] = &workflowspb.WorkflowsByUserIDResponse{
			Id:                               j.ID,
			Name:                             j.Name,
			Payload:                          j.Payload,
			Kind:                             j.Kind,
			BuildStatus:                      j.WorkflowBuildStatus,
			CronExpression:                   j.CronExpression,
			Timezone:                         j.Timezone,
			ConsecutiveJobFailuresCount:      j.ConsecutiveJobFailuresCount,
			MaxConsecutiveJobFailuresAllowed: j.MaxConsecutiveJobFailuresAllowed,
			CreatedAt:                        j.CreatedAt.Format(time.RFC3339Nano),
			UpdatedAt:                        j.UpdatedAt.Format(time.RFC3339Nano),
			TerminatedAt:                     terminatedAt,
			LogRetention:                     j.LogRetention,
			ResolvedImageRef:                 j.ResolvedImageRef.String,
			ResolvedImageDigest:              j.ResolvedImageDigest.String,
			ConfigRevision:                   j.ConfigRevision,
			ScheduleQuiescedAt:               formatNullTime(j.ScheduleQuiescedAt),
		}
	}

	return &workflowspb.ListWorkflowsResponse{
		Workflows: jobs,
		Cursor:    r.Cursor,
	}
}

// ListWorkflowsFilters represents the filters for listing workflows.
type ListWorkflowsFilters struct {
	Query        string `validate:"omitempty"`
	Kind         string `validate:"omitempty"`
	BuildStatus  string `validate:"omitempty"`
	IsTerminated bool   `validate:"omitempty"`
}

// formatNullTime renders an optional timestamp as RFC3339Nano, empty when unset.
func formatNullTime(t sql.NullTime) string {
	if !t.Valid {
		return ""
	}
	return t.Time.Format(time.RFC3339Nano)
}

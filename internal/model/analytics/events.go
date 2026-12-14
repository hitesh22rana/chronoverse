package analytics

import "encoding/json"

// EventType represents the type of analytic event.
// It is used to categorize events for analytics processing.
type EventType string

// Types of analytic events.
const (
	EventTypeWorkflows EventType = "WORKFLOWS"
	EventTypeJobs      EventType = "JOBS"
)

// ToString converts the EventType to its string representation.
func (t EventType) ToString() string {
	return string(t)
}

// EventTypeWorkflowsData represents the data structure for workflows analytics events.
type EventTypeWorkflowsData struct {
	Kind string `json:"kind"` // Kind of workflow (e.g., "HEARTBEAT", "CONTAINER", etc.)
}

// EventTypeJobsData represents the data structure for jobs analytics events.
type EventTypeJobsData struct {
	LogsCount              uint64 `json:"logs_count"`
	LogsOnly               bool   `json:"logs_only,omitempty"`        // Attempt settled without counting a job; logs/duration advance all-attempts totals. Credited cleanup recovery joins terminal logs.
	CountLoggedJob         bool   `json:"count_logged_job,omitempty"` // Lines settled on an earlier event (cleanup recovery or final released attempt) credit this job as logged.
	JobExecutionDurationMs uint64 `json:"job_execution_duration_ms"`  // Attempt execution duration in milliseconds
	// Non-logs-only terminal events carry the final attempt's values for the
	// terminal-scoped aggregates. Between attempts the attempt's own
	// logs/duration are 0 (already settled logs-only at release) and these
	// carry the released attempt's values instead. Cleanup-recovery
	// logs-only events carry 0 here; the processor derives their terminal
	// logs from LogsCount when CountLoggedJob is set.
	TerminalDurationMs uint64 `json:"terminal_duration_ms,omitempty"`
	TerminalLogsCount  uint64 `json:"terminal_logs_count,omitempty"`
}

// Envelope carries a typed payload until the outbox serializes the entire event.
type Envelope[T any] struct {
	EventKey   string
	UserID     string
	WorkflowID string
	EventType  EventType
	Data       T
}

// AnalyticEvent defers decoding the payload until the consumer knows its event type.
type AnalyticEvent = Envelope[json.RawMessage]

// NewAnalyticEventBytesWithKey encodes a keyed event for direct publication.
func NewAnalyticEventBytesWithKey(eventKey, userID, workflowID string, eventType EventType, data any) ([]byte, error) {
	return json.Marshal(&Envelope[any]{
		EventKey:   eventKey,
		UserID:     userID,
		WorkflowID: workflowID,
		EventType:  eventType,
		Data:       data,
	})
}

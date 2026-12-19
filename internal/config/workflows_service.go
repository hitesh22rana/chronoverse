package config

import (
	"errors"

	"github.com/kelseyhightower/envconfig"
)

// WorkflowsConfig holds the workflows service configuration.
type WorkflowsConfig struct {
	Environment

	Grpc
	Postgres
	WorkflowsServiceConfig
	WorkflowPayloadEncryption
}

// WorkflowsServiceConfig holds the configuration for the workflows service.
type WorkflowsServiceConfig struct {
	FetchLimit int `envconfig:"WORKFLOWS_SERVICE_CONFIG_FETCH_LIMIT" default:"10"`
}

// WorkflowPayloadEncryption holds the key that encrypts workflow payloads at rest.
// It is intentionally separate from the HTTP server session key: losing or
// rotating it must never affect sessions, and vice versa.
type WorkflowPayloadEncryption struct {
	Secret string `envconfig:"WORKFLOW_PAYLOAD_ENCRYPTION_SECRET" required:"true"`
}

// InitWorkflowsServiceConfig initializes the workflows service configuration.
func InitWorkflowsServiceConfig() (*WorkflowsConfig, error) {
	var cfg WorkflowsConfig
	if err := envconfig.Process(envPrefix, &cfg); err != nil {
		return nil, err
	}
	if len(cfg.WorkflowPayloadEncryption.Secret) != 32 {
		return nil, errors.New("WORKFLOW_PAYLOAD_ENCRYPTION_SECRET must be 32 bytes long")
	}
	// The fetch limit bounds how many stored payloads one list call loads
	// into memory before size trimming; keep that working set bounded.
	if cfg.FetchLimit < 1 || cfg.FetchLimit > 100 {
		return nil, errors.New("WORKFLOWS_SERVICE_CONFIG_FETCH_LIMIT must be between 1 and 100")
	}
	return &cfg, nil
}

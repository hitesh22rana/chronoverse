package container

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	containerWorkflowDefaultExecutionTimeout = 30 * time.Second
	containerWorkflowMaxExecutionTimeout     = 1 * time.Hour
)

// Details defines the configuration for executing a container-based workflow step.
// It specifies the maximum execution timeout, the container image to use, the command to run
// inside the container, and any environment variables to set for the container process.
type Details struct {
	TimeOut time.Duration // Maximum duration to allow the container to run
	Image   string        // Name and tag of the container image to execute
	Cmd     []string      // Command and arguments to run inside the container
	Env     []string      // Environment variables to set in the container (in "KEY=VALUE" format)
}

// ExtractAndValidateContainerDetails extracts the container details from the workflow payload.
func ExtractAndValidateContainerDetails(payload string) (*Details, error) {
	var (
		details = &Details{
			TimeOut: containerWorkflowDefaultExecutionTimeout,
			Image:   "",
			Cmd:     []string{},
			Env:     []string{},
		}
		err  error
		data map[string]any
	)

	if err = json.Unmarshal([]byte(payload), &data); err != nil {
		return details, status.Error(codes.InvalidArgument, "invalid payload format")
	}

	timeout, ok := data["timeout"].(string)
	if ok {
		details.TimeOut, err = time.ParseDuration(timeout)
		if err != nil {
			return details, status.Error(codes.InvalidArgument, "timeout is invalid")
		}
	}

	if details.TimeOut <= 0 {
		return details, status.Error(codes.InvalidArgument, "timeout is invalid")
	}

	if details.TimeOut > containerWorkflowMaxExecutionTimeout {
		return details, status.Errorf(codes.FailedPrecondition, "timeout exceeds maximum limit of %.0f minutes", containerWorkflowMaxExecutionTimeout.Minutes())
	}

	image, ok := data["image"].(string)
	if !ok || image == "" {
		return details, status.Error(codes.InvalidArgument, "image is missing or invalid")
	}
	if err := validateContainerImage(image); err != nil {
		return details, err
	}
	details.Image = image

	cmd, ok := data["cmd"].([]any)
	if ok {
		parsedCmd, cmdErr := parseContainerCmd(cmd)
		if cmdErr != nil {
			return details, cmdErr
		}
		details.Cmd = parsedCmd
	}

	env, ok := data["env"].(map[string]any)
	if ok {
		parsedEnv, envErr := parseContainerEnv(env)
		if envErr != nil {
			return details, envErr
		}
		details.Env = parsedEnv
	}

	return details, nil
}

func parseContainerCmd(cmd []any) ([]string, error) {
	parsed := make([]string, 0, len(cmd))
	for _, c := range cmd {
		cStr, ok := c.(string)
		if !ok {
			return nil, status.Error(codes.InvalidArgument, "cmd contains non-string elements")
		}
		if strings.ContainsRune(cStr, '\x00') {
			return nil, status.Error(codes.InvalidArgument, "cmd contains embedded NUL")
		}
		parsed = append(parsed, cStr)
	}
	return parsed, nil
}

func parseContainerEnv(env map[string]any) ([]string, error) {
	parsed := make([]string, 0, len(env))
	for key, value := range env {
		valueStr, ok := value.(string)
		if !ok {
			return nil, status.Error(codes.InvalidArgument, "env contains non-string values")
		}
		if strings.ContainsRune(key, '\x00') || strings.ContainsRune(valueStr, '\x00') {
			return nil, status.Error(codes.InvalidArgument, "env contains embedded NUL")
		}
		parsed = append(parsed, fmt.Sprintf("%s=%s", key, valueStr))
	}
	return parsed, nil
}

package kafka

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

const (
	// TopicWorkflows is the name of the Kafka topic for workflow events.
	TopicWorkflows = "workflows"

	// TopicWorkflowAlerts carries alert-only retries (a schedule with no
	// future occurrence) on their own lane, so a notifications outage
	// retrying an alert cannot stall build/reschedule events.
	TopicWorkflowAlerts = "workflow_alerts"
	// TopicJobs is the name of the Kafka topic for job events.
	TopicJobs = "jobs"
	// TopicJobLogs is the name of the Kafka topic for job log events.
	TopicJobLogs = "job_logs"
	// TopicAnalytics is the name of the Kafka topic for analytics events.
	TopicAnalytics = "analytics"

	// maxCreateTopicsAttempts bounds EnsureTopics retries (2s apart, so at
	// most ~1 minute of waiting for the broker to answer admin requests).
	maxCreateTopicsAttempts = 30

	// createTopicsTimeoutMillis bounds a single CreateTopics admin request.
	createTopicsTimeoutMillis = 10000
)

// EnsureTopics creates the given topics with a single partition, retrying until
// the broker is ready to serve admin requests. It is safe to call repeatedly;
// topics that already exist are left untouched.
func EnsureTopics(ctx context.Context, client *kgo.Client, topics ...string) error {
	return ensureTopics(ctx, client, topics...)
}

type topicRequester interface {
	Request(context.Context, kmsg.Request) (kmsg.Response, error)
}

func ensureTopics(ctx context.Context, client topicRequester, topics ...string) error {
	var lastErr error
	for attempt := range maxCreateTopicsAttempts {
		lastErr = createTopicsOnce(ctx, client, topics...)
		if lastErr == nil {
			return nil
		}
		// Do not sleep after the final attempt: startup is about to fail
		// with lastErr anyway.
		if attempt == maxCreateTopicsAttempts-1 {
			break
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return lastErr
}

// createTopicsOnce issues a single CreateTopics request.
func createTopicsOnce(ctx context.Context, client topicRequester, topics ...string) error {
	req := &kmsg.CreateTopicsRequest{TimeoutMillis: createTopicsTimeoutMillis}
	for _, topic := range topics {
		req.Topics = append(req.Topics, kmsg.CreateTopicsRequestTopic{
			Topic:             topic,
			NumPartitions:     1,
			ReplicationFactor: 1,
		})
	}

	resp, err := client.Request(ctx, req)
	if err != nil {
		return err
	}

	createResp, ok := resp.(*kmsg.CreateTopicsResponse)
	if !ok {
		return fmt.Errorf("unexpected response type %T", resp)
	}

	for _, topicResult := range createResp.Topics {
		topicErr := kerr.ErrorForCode(topicResult.ErrorCode)
		if topicErr == nil || errors.Is(topicErr, kerr.TopicAlreadyExists) {
			continue
		}
		return fmt.Errorf("create topic %s: %w", topicResult.Topic, topicErr)
	}

	return nil
}

DROP TYPE IF EXISTS WORKFLOW_BUILD_STATUS;

CREATE TYPE WORKFLOW_BUILD_STATUS AS ENUM ('QUEUED', 'STARTED', 'COMPLETED', 'FAILED', 'CANCELED');

CREATE TABLE IF NOT EXISTS workflows (
    id UUID PRIMARY KEY DEFAULT uuidv7(),
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name VARCHAR(255) NOT NULL,
    payload TEXT NOT NULL, -- versioned ciphertext; see workflows repository
    kind TEXT NOT NULL,
    build_status WORKFLOW_BUILD_STATUS DEFAULT 'QUEUED' NOT NULL,
    cron_expression TEXT NOT NULL CHECK (char_length(cron_expression) BETWEEN 1 AND 256), -- five-field cron expression or descriptor
    timezone TEXT NOT NULL DEFAULT 'UTC' CHECK (char_length(timezone) BETWEEN 1 AND 64), -- IANA timezone for cron_expression
    consecutive_job_failures_count INTEGER DEFAULT 0 NOT NULL CHECK (consecutive_job_failures_count >= 0),
    max_consecutive_job_failures_allowed INTEGER DEFAULT 3 NOT NULL CHECK (max_consecutive_job_failures_allowed > 0),
    created_at TIMESTAMP WITHOUT TIME ZONE DEFAULT (now() AT TIME ZONE 'utc') NOT NULL,
    updated_at TIMESTAMP WITHOUT TIME ZONE DEFAULT (now() AT TIME ZONE 'utc') NOT NULL,
    log_retention BOOLEAN NOT NULL DEFAULT TRUE,
    generation BIGINT NOT NULL DEFAULT 1,
    -- Optimistic-concurrency revision of the editable configuration
    -- (name, payload, schedule, failure threshold). Starts at 1 and moves
    -- by one per canonically changed configuration and on termination and
    -- reactivation; build-status and failure-count writes never move it.
    config_revision BIGINT NOT NULL DEFAULT 1 CHECK (config_revision > 0),
    build_hash TEXT DEFAULT NULL,
    resolved_image_ref TEXT DEFAULT NULL,
    resolved_image_digest TEXT DEFAULT NULL,
    terminated_at TIMESTAMP WITHOUT TIME ZONE DEFAULT NULL,
    -- Server-recorded automatic-scheduling quiescence: set (with the
    -- generation it applies to) when a worker finds no future occurrence
    -- for the current generation, cleared when scheduling is
    -- re-established. Authoritative scheduling state; browser previews
    -- are advisory only.
    schedule_quiesced_at TIMESTAMP WITHOUT TIME ZONE DEFAULT NULL,
    schedule_quiesced_generation BIGINT DEFAULT NULL,
    CHECK (
        (schedule_quiesced_at IS NULL AND schedule_quiesced_generation IS NULL)
        OR (schedule_quiesced_at IS NOT NULL AND schedule_quiesced_generation IS NOT NULL AND schedule_quiesced_generation > 0)
    )
);

CREATE INDEX IF NOT EXISTS idx_workflows_user_id ON workflows (user_id);
CREATE INDEX IF NOT EXISTS idx_workflows_created_at_desc_id_desc ON workflows (created_at DESC, id DESC);

-- Auto-update updated_at on row updates
CREATE OR REPLACE FUNCTION update_workflows_updated_at()
RETURNS TRIGGER AS $$
BEGIN
    NEW.updated_at = now() AT TIME ZONE 'utc';
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trigger_update_workflows
BEFORE UPDATE ON workflows
FOR EACH ROW
EXECUTE FUNCTION update_workflows_updated_at();

CREATE TABLE workflow_terminal_effects (
    job_id UUID PRIMARY KEY,
    workflow_id UUID NOT NULL REFERENCES workflows(id) ON DELETE CASCADE,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    effect TEXT NOT NULL CHECK (effect IN ('COMPLETED', 'FAILED')),
    threshold_reached BOOLEAN DEFAULT NULL,
    created_at TIMESTAMP WITHOUT TIME ZONE DEFAULT (clock_timestamp() AT TIME ZONE 'utc') NOT NULL,
    CHECK (
        (effect = 'FAILED' AND threshold_reached IS NOT NULL)
        OR (effect = 'COMPLETED' AND threshold_reached IS NULL)
    )
);

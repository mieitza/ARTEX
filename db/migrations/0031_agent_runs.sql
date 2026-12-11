-- Agent runs (docs/artex-agent-runs.md): one external agent (exo) working one
-- claimed intent of a task through the /mcp/runs/{id} endpoint. Only the
-- SHA-256 of the run token is stored.

CREATE TABLE IF NOT EXISTS agent_runs (
    id             UUID PRIMARY KEY,
    task_id        BIGINT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    exploration_id BIGINT NOT NULL,
    intent_id      BIGINT NOT NULL,
    role           TEXT NOT NULL CHECK (role IN ('worker', 'planner', 'main')),
    token_hash     BYTEA NOT NULL UNIQUE,
    created_by     TEXT NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at     TIMESTAMPTZ NOT NULL,
    last_used_at   TIMESTAMPTZ,
    ended_at       TIMESTAMPTZ,
    end_reason     TEXT CHECK (end_reason IN ('deleted', 'expired', 'paused', 'killed', 'task_deleted', 'completed'))
);

CREATE INDEX IF NOT EXISTS agent_runs_task_idx ON agent_runs (task_id, created_at DESC);
CREATE INDEX IF NOT EXISTS agent_runs_open_idx ON agent_runs (expires_at) WHERE ended_at IS NULL;

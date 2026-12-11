package db

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Agent runs (migration 0031, docs/artex-agent-runs.md). A run scopes one
// external agent to one claimed intent of one task; it authenticates with an
// opaque token of which only the SHA-256 is stored.

// AgentRunTokenPrefix starts every run token.
const AgentRunTokenPrefix = "artx_run_"

// Run end reasons (agent_runs.end_reason).
const (
	AgentRunDeleted     = "deleted"
	AgentRunExpired     = "expired"
	AgentRunPaused      = "paused"
	AgentRunKilled      = "killed"
	AgentRunTaskDeleted = "task_deleted"
	AgentRunCompleted   = "completed"
)

var (
	// ErrAgentRunNotFound: no run with that id.
	ErrAgentRunNotFound = errors.New("agent run not found")
	// ErrAgentRunBadToken: the token does not belong to the run.
	ErrAgentRunBadToken = errors.New("agent run token invalid")
	// ErrAgentRunEnded: the run ended or expired.
	ErrAgentRunEnded = errors.New("agent run ended")
)

// AgentRun is one agent_runs row. The token hash never leaves this package.
type AgentRun struct {
	ID            string     `json:"run_id"`
	TaskID        int64      `json:"task_id"`
	ExplorationID int64      `json:"exploration_id"`
	IntentID      int64      `json:"intent_id"`
	Role          string     `json:"role"`
	CreatedBy     string     `json:"created_by"`
	CreatedAt     time.Time  `json:"created_at"`
	ExpiresAt     time.Time  `json:"expires_at"`
	LastUsedAt    *time.Time `json:"last_used_at,omitempty"`
	EndedAt       *time.Time `json:"ended_at,omitempty"`
	EndReason     string     `json:"end_reason,omitempty"`
}

// NewAgentRunToken returns a fresh token: 32 random bytes, base64url without
// padding, prefixed with AgentRunTokenPrefix.
func NewAgentRunToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return AgentRunTokenPrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// HashAgentRunToken is the stored form of a token.
func HashAgentRunToken(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

const agentRunCols = `id::text, task_id, exploration_id, intent_id, role, created_by, created_at, expires_at, last_used_at, ended_at, COALESCE(end_reason,'')`

func scanAgentRun(row interface{ Scan(...any) error }) (*AgentRun, error) {
	var r AgentRun
	var last, ended sql.NullTime
	if err := row.Scan(&r.ID, &r.TaskID, &r.ExplorationID, &r.IntentID, &r.Role, &r.CreatedBy, &r.CreatedAt, &r.ExpiresAt, &last, &ended, &r.EndReason); err != nil {
		return nil, err
	}
	if last.Valid {
		r.LastUsedAt = &last.Time
	}
	if ended.Valid {
		r.EndedAt = &ended.Time
	}
	return &r, nil
}

// CreateAgentRun inserts a run and returns it with its token, which is not
// stored and cannot be read back.
func (d *DB) CreateAgentRun(ctx context.Context, taskID, explorationID, intentID int64, role, createdBy string, expires time.Time) (*AgentRun, string, error) {
	token, err := NewAgentRunToken()
	if err != nil {
		return nil, "", err
	}
	r, err := scanAgentRun(d.QueryRowContext(ctx, `
INSERT INTO agent_runs (id, task_id, exploration_id, intent_id, role, token_hash, created_by, expires_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
RETURNING `+agentRunCols,
		uuid.NewString(), taskID, explorationID, intentID, role, HashAgentRunToken(token), createdBy, expires))
	if err != nil {
		return nil, "", err
	}
	return r, token, nil
}

// GetAgentRun reads one run by id.
func (d *DB) GetAgentRun(ctx context.Context, id string) (*AgentRun, error) {
	if _, err := uuid.Parse(id); err != nil {
		return nil, ErrAgentRunNotFound
	}
	r, err := scanAgentRun(d.QueryRowContext(ctx, `SELECT `+agentRunCols+` FROM agent_runs WHERE id=$1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAgentRunNotFound
	}
	return r, err
}

// ListAgentRuns lists a task's runs, newest first.
func (d *DB) ListAgentRuns(ctx context.Context, taskID int64, limit int) ([]AgentRun, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	rows, err := d.QueryContext(ctx, `SELECT `+agentRunCols+` FROM agent_runs WHERE task_id=$1 ORDER BY created_at DESC LIMIT $2`, taskID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AgentRun{}
	for rows.Next() {
		r, err := scanAgentRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// AuthenticateAgentRun checks token against run id. It returns
// ErrAgentRunNotFound for an unknown run, ErrAgentRunBadToken for a token that
// does not match (constant-time compare of the hashes), and ErrAgentRunEnded
// (with the run) for a run that ended or expired; an expired run is ended
// with AgentRunExpired on the way. On success last_used_at is stamped.
func (d *DB) AuthenticateAgentRun(ctx context.Context, id, token string) (*AgentRun, error) {
	if _, err := uuid.Parse(id); err != nil {
		return nil, ErrAgentRunNotFound
	}
	var hash []byte
	row := d.QueryRowContext(ctx, `SELECT `+agentRunCols+`, token_hash FROM agent_runs WHERE id=$1`, id)
	var run AgentRun
	var last, ended sql.NullTime
	err := row.Scan(&run.ID, &run.TaskID, &run.ExplorationID, &run.IntentID, &run.Role, &run.CreatedBy, &run.CreatedAt, &run.ExpiresAt, &last, &ended, &run.EndReason, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAgentRunNotFound
	}
	if err != nil {
		return nil, err
	}
	if last.Valid {
		run.LastUsedAt = &last.Time
	}
	if ended.Valid {
		run.EndedAt = &ended.Time
	}
	if !strings.HasPrefix(token, AgentRunTokenPrefix) || subtle.ConstantTimeCompare(HashAgentRunToken(token), hash) != 1 {
		return nil, ErrAgentRunBadToken
	}
	if run.EndedAt != nil {
		return &run, ErrAgentRunEnded
	}
	if !time.Now().Before(run.ExpiresAt) {
		_, _ = d.EndAgentRun(ctx, id, AgentRunExpired)
		return &run, ErrAgentRunEnded
	}
	if _, err := d.ExecContext(ctx, `UPDATE agent_runs SET last_used_at=now() WHERE id=$1`, id); err != nil {
		return nil, err
	}
	return &run, nil
}

// EndAgentRun ends an open run with reason. ended reports whether this call
// ended it (false: unknown or already ended, the first reason stays).
func (d *DB) EndAgentRun(ctx context.Context, id, reason string) (ended bool, err error) {
	res, err := d.ExecContext(ctx, `UPDATE agent_runs SET ended_at=now(), end_reason=$2 WHERE id=$1 AND ended_at IS NULL`, id, reason)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// EndOpenAgentRuns ends every open run with reason and returns how many. The
// server calls it at startup: a run's tool runtime lives in the process that
// started it, and the restart already returned its intent to the queue.
func (d *DB) EndOpenAgentRuns(ctx context.Context, reason string) (int64, error) {
	res, err := d.ExecContext(ctx, `UPDATE agent_runs SET ended_at=now(), end_reason=$1 WHERE ended_at IS NULL`, reason)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

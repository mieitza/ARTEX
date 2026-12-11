package db

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestAgentRunTokenShape(t *testing.T) {
	tok, err := NewAgentRunToken()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok, AgentRunTokenPrefix) {
		t.Fatalf("token %q lacks the prefix", tok)
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(tok, AgentRunTokenPrefix))
	if err != nil || len(raw) != 32 {
		t.Fatalf("token body is not 32 bytes of unpadded base64url: %v (%d bytes)", err, len(raw))
	}
	sum := sha256.Sum256([]byte(tok))
	if !bytes.Equal(HashAgentRunToken(tok), sum[:]) {
		t.Fatal("hash is not the SHA-256 of the token")
	}
	other, _ := NewAgentRunToken()
	if other == tok {
		t.Fatal("two tokens are equal")
	}
}

func TestAgentRunLifecycle(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		SkipPGUnavailable(t, err)
	}
	defer d.Close()
	task, err := d.CreateTask("agent runs", "", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	ctx := context.Background()

	run, token, err := d.CreateAgentRun(ctx, task.ID, task.ExplorationID, 42, "worker", "tester", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var stored []byte
	if err := d.QueryRow(`SELECT token_hash FROM agent_runs WHERE id=$1`, run.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, HashAgentRunToken(token)) || bytes.Contains(stored, []byte(token)) {
		t.Fatal("the stored value is not the token's hash")
	}
	got, err := d.AuthenticateAgentRun(ctx, run.ID, token)
	if err != nil || got.IntentID != 42 || got.TaskID != task.ID || got.Role != "worker" || got.CreatedBy != "tester" {
		t.Fatalf("authenticate: %+v %v", got, err)
	}
	if _, err := d.AuthenticateAgentRun(ctx, run.ID, token+"x"); !errors.Is(err, ErrAgentRunBadToken) {
		t.Fatalf("bad token: %v", err)
	}
	if _, err := d.AuthenticateAgentRun(ctx, run.ID, ""); !errors.Is(err, ErrAgentRunBadToken) {
		t.Fatalf("empty token: %v", err)
	}
	if _, err := d.AuthenticateAgentRun(ctx, "00000000-0000-0000-0000-000000000000", token); !errors.Is(err, ErrAgentRunNotFound) {
		t.Fatalf("unknown run: %v", err)
	}
	if _, err := d.AuthenticateAgentRun(ctx, "not-a-uuid", token); !errors.Is(err, ErrAgentRunNotFound) {
		t.Fatalf("malformed id: %v", err)
	}
	// A second run's token is refused on the first run.
	run2, token2, err := d.CreateAgentRun(ctx, task.ID, task.ExplorationID, 43, "worker", "tester", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.AuthenticateAgentRun(ctx, run.ID, token2); !errors.Is(err, ErrAgentRunBadToken) {
		t.Fatalf("run B's token on run A: %v", err)
	}
	if ok, err := d.EndAgentRun(ctx, run.ID, AgentRunDeleted); !ok || err != nil {
		t.Fatalf("end: %v %v", ok, err)
	}
	if ok, _ := d.EndAgentRun(ctx, run.ID, AgentRunKilled); ok {
		t.Fatal("a run ended twice")
	}
	if r, err := d.AuthenticateAgentRun(ctx, run.ID, token); !errors.Is(err, ErrAgentRunEnded) || r.EndReason != AgentRunDeleted {
		t.Fatalf("ended run: %+v %v", r, err)
	}
	// Expiry ends the run on the next use.
	if _, err := d.Exec(`UPDATE agent_runs SET expires_at=now()-interval '1 second' WHERE id=$1`, run2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AuthenticateAgentRun(ctx, run2.ID, token2); !errors.Is(err, ErrAgentRunEnded) {
		t.Fatalf("expired run: %v", err)
	}
	r2, _ := d.GetAgentRun(ctx, run2.ID)
	if r2 == nil || r2.EndReason != AgentRunExpired || r2.EndedAt == nil {
		t.Fatalf("expired run row: %+v", r2)
	}
	runs, err := d.ListAgentRuns(ctx, task.ID, 0)
	if err != nil || len(runs) != 2 {
		t.Fatalf("list: %d %v", len(runs), err)
	}
}

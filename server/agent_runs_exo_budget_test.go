package server

import (
	"os"
	"path/filepath"
	"testing"
)

// TestExoWorkerUsageFeedsBudget drives one worker intent with a fake exo binary
// (ARTEX_EXO_BIN) that reports a known token usage and turn count, and asserts
// the task budget ledger recorded exactly that spend — so a budget set for exo
// runs is enforced the same way it is for the Go path (the run's usage now
// decrements the task budget; before this change exo spend was invisible to it).
func TestExoWorkerUsageFeedsBudget(t *testing.T) {
	t.Setenv("ARTEX_UNTRUSTED_BOUNDARY", "")

	// Fake exo: ignore every arg, print one JSON result line with the usage and
	// turn count under test, exit cleanly.
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-exo")
	const script = "#!/bin/sh\n" +
		`echo '{"reason":"Completed","text":"done","turns":5,"usage":{"input_tokens":1000,"output_tokens":50}}'` + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("ARTEX_TASK_BUDGET_TOKENS", "1000000")
	t.Setenv("ARTEX_TASK_BUDGET_TURNS", "1000")
	t.Setenv("ARTEX_WORKER_RUNTIME", "exo")
	t.Setenv("ARTEX_EXO_BIN", bin)
	t.Setenv("ARTEX_EXO_ARGS", "--provider openai --base-url http://127.0.0.1:0/v1 --model m")
	t.Setenv("OPENAI_API_KEY", "sk-test")

	env := newAgentRunEnv(t)
	intentID := env.addIntent("Probe the login form")
	env.s.engine.SetMCPListenAddr(env.srv.Listener.Addr().String())

	// Create/cache the ledger before the run so the before/after deltas read the
	// same instance budgetIntent meters into. Delta cancels the constant wrap-up
	// reserve, so the assertion holds regardless of how Remaining accounts for it.
	l := env.s.engine.budgetFor(env.task.ID)
	if l == nil {
		t.Fatal("no budget ledger for a budgeted task")
	}
	before := l.State().Remaining

	_, worker := env.s.engine.snapshotFor(env.task)
	token, err := env.task.Store.ClaimIntentToken(intentID, "work#1")
	if err != nil || token == "" {
		t.Fatalf("claim: %q %v", token, err)
	}
	intent, _ := env.task.Store.GetNode(intentID)
	if !env.s.engine.beginTaskOperation(env.task.ID) {
		t.Fatal("beginTaskOperation")
	}
	env.s.engine.runIntent(env.ctx, env.task, "work#1", worker, intent, token, "", "")
	env.s.engine.decInflight(env.task.ID)

	after := l.State().Remaining
	if got := before.Tokens - after.Tokens; got != 1050 {
		t.Errorf("task budget recorded %d tokens from the exo run, want 1050 (1000 in + 50 out)", got)
	}
	if got := before.Turns - after.Turns; got != 5 {
		t.Errorf("task budget recorded %d turns from the exo run, want 5 (exo's real turn count, not +1)", got)
	}
}

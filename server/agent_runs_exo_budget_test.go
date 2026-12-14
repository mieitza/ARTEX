package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Autumn-27/artex/agent"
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

// runExoWorkerIntent drives one claimed worker intent of env through runIntent
// with the fake exo script, and returns the task ledger's spend delta.
func runExoWorkerIntent(t *testing.T, script string) (*agentRunEnv, int64, agent.Budget, agent.Budget) {
	t.Helper()
	t.Setenv("ARTEX_UNTRUSTED_BOUNDARY", "")
	bin := filepath.Join(t.TempDir(), "fake-exo")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARTEX_TASK_BUDGET_TOKENS", "1000000")
	t.Setenv("ARTEX_TASK_BUDGET_TURNS", "1000")
	t.Setenv("ARTEX_WORKER_RUNTIME", "exo")
	t.Setenv("ARTEX_EXO_BIN", bin)
	t.Setenv("ARTEX_EXO_ARGS", "--provider openai --base-url http://127.0.0.1:0/v1 --model fake-model")
	t.Setenv("OPENAI_API_KEY", "sk-test")
	env := newAgentRunEnv(t)
	intentID := env.addIntent("Probe the login form")
	env.s.engine.SetMCPListenAddr(env.srv.Listener.Addr().String())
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
	return env, intentID, before, l.State().Remaining
}

// TestExoWorkerStreamedUsagePersisted: a stream-json exo run is metered turn by
// turn into the task budget AND into llm_usage, so the spend survives a
// restart (seedBudget restores from llm_usage) and shows per model.
func TestExoWorkerStreamedUsagePersisted(t *testing.T) {
	script := "#!/bin/sh\n" +
		`echo '{"type":"usage","usage":{"input_tokens":100,"output_tokens":10}}'` + "\n" +
		`echo '{"type":"usage","usage":{"input_tokens":300,"output_tokens":20}}'` + "\n" +
		`echo '{"type":"result","reason":"Completed","text":"done","turns":2,"usage":{"input_tokens":300,"output_tokens":20}}'` + "\n"
	env, _, before, after := runExoWorkerIntent(t, script)
	if got := before.Tokens - after.Tokens; got != 320 {
		t.Errorf("budget recorded %d tokens, want 320", got)
	}
	if got := before.Turns - after.Turns; got != 2 {
		t.Errorf("budget recorded %d turns, want 2", got)
	}
	tokens, turns, err := env.m.pg.TaskLLMSpend(env.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if tokens != 320 || turns != 2 {
		t.Errorf("llm_usage holds %d tokens / %d rows for the task, want 320 / 2 (what a restart restores)", tokens, turns)
	}
}

// TestExoWorkerCrashKeepsSpendAndRetries: an exo that streams usage and then
// dies without a result keeps its spend metered, and the intent is retried
// under the model-error retry policy like a Go worker whose provider failed.
func TestExoWorkerCrashKeepsSpendAndRetries(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran-once")
	script := "#!/bin/sh\n" +
		"if [ ! -e " + marker + " ]; then\n" +
		"  touch " + marker + "\n" +
		`  echo '{"type":"usage","usage":{"input_tokens":500,"output_tokens":50}}'` + "\n" +
		"  exit 3\n" +
		"fi\n" +
		`echo '{"type":"usage","usage":{"input_tokens":40,"output_tokens":4}}'` + "\n" +
		`echo '{"type":"result","reason":"Completed","text":"done","turns":1,"usage":{"input_tokens":40,"output_tokens":4}}'` + "\n"
	env, intentID, before, after := runExoWorkerIntent(t, script)
	if got := before.Tokens - after.Tokens; got != 594 {
		t.Errorf("budget recorded %d tokens, want 594 (550 from the crashed run + 44 from the retry)", got)
	}
	if got := before.Turns - after.Turns; got != 2 {
		t.Errorf("budget recorded %d turns, want 2", got)
	}
	acts, _, err := env.task.Store.ActivityList(&intentID, 0, 200)
	if err != nil {
		t.Fatal(err)
	}
	var results int
	for _, a := range acts {
		if a.Kind == "result" && !a.IsError && a.Summary == "done" {
			results++
		}
	}
	if results != 1 {
		t.Errorf("want the retried run to finish once, got %d clean results", results)
	}
}

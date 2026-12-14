package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
)

// fakeExoPlanner stands in for the server's exo runner: it plays a planning
// round by calling the hooks and emitting activity the way the /mcp/runs
// endpoint does for exo's tool calls.
type fakeExoPlanner struct {
	mu     sync.Mutex
	rounds int
	play   func(ctx context.Context, hooks harness.HookRunner, emit func(db.Activity))
}

func (f *fakeExoPlanner) RunPlannerRound(ctx context.Context, taskID int64, ts *db.ExplorationStore, kit *RunToolKit, hooks harness.HookRunner, input string, emit func(db.Activity)) (harness.TerminalReason, error) {
	f.mu.Lock()
	f.rounds++
	f.mu.Unlock()
	f.play(ctx, hooks, emit)
	return harness.ReasonCompleted, nil
}

func noLLM() *progressProbeProvider {
	return &progressProbeProvider{response: func(int, llm.CompletionRequest) (llm.Message, string, error) {
		return llm.Message{}, "", errors.New("the exo planner path must not call the in-process provider")
	}}
}

// TestExoPlannerWrapupRoundRefusesNewIntents: a forced budget wrap-up round run
// on exo gets the same tool rules as the Go planner's: no add_intent (it would
// dispatch work the budget cannot pay for), goal judgment still allowed.
func TestExoPlannerWrapupRoundRefusesNewIntents(t *testing.T) {
	p, s, id := progressFixture(t, noLLM())
	blocked := map[string]bool{}
	p.SetExoRunner(&fakeExoPlanner{play: func(ctx context.Context, hooks harness.HookRunner, _ func(db.Activity)) {
		if hooks == nil {
			t.Error("exo planner round got no hooks in a wrap-up round")
			return
		}
		for _, name := range []string{"add_intent", "set_goals", "Bash", "prove_goal", "report_finding"} {
			deny, _, _ := hooks.PreToolUse(ctx, name, []byte(`{}`))
			blocked[name] = deny
		}
	}})
	ctx := WithBudgetRound(t.Context(), BudgetRound{WrapUp: true})
	if _, _, err := p.Plan(ctx, id, nil, s, "comparison", nil, nil, nil); err != nil {
		t.Fatalf("wrap-up round: %v", err)
	}
	for name, want := range map[string]bool{"add_intent": true, "set_goals": true, "Bash": true, "prove_goal": false, "report_finding": false} {
		if blocked[name] != want {
			t.Errorf("wrap-up round on exo: %s blocked=%v, want %v", name, blocked[name], want)
		}
	}
}

// TestExoPlannerExhaustedRoundAllowsOnlyJudgment: once a normal round's budget
// is spent mid-round, exo's further tool calls are limited to goal judgment
// and finding write-back, as the Go planner's are.
func TestExoPlannerExhaustedRoundAllowsOnlyJudgment(t *testing.T) {
	p, s, id := progressFixture(t, noLLM())
	ledger := NewBudgetLedger(NewBudget(100000, 100), NewBudget(0, 0))
	meter := ledger.StartPlannerRound(false)
	blocked := map[string]bool{}
	p.SetExoRunner(&fakeExoPlanner{play: func(ctx context.Context, hooks harness.HookRunner, _ func(db.Activity)) {
		meter.RecordSpend(Spend{Tokens: 200000, Turns: 1}) // the round blew the task budget
		for _, name := range []string{"add_intent", "prove_goal"} {
			deny, _, _ := hooks.PreToolUse(ctx, name, []byte(`{}`))
			blocked[name] = deny
		}
	}})
	ctx := WithBudgetRound(t.Context(), BudgetRound{Meter: meter})
	_, _, _ = p.Plan(ctx, id, nil, s, "comparison", nil, nil, nil)
	if !blocked["add_intent"] || blocked["prove_goal"] {
		t.Fatalf("exhausted round on exo: add_intent blocked=%v (want true), prove_goal blocked=%v (want false)", blocked["add_intent"], blocked["prove_goal"])
	}
}

// TestExoPlannerToolFailuresReachProgressCheck: a round whose add_intent calls
// failed and that dispatched nothing reports those failures to the next round,
// as the Go planner's rounds do.
func TestExoPlannerToolFailuresReachProgressCheck(t *testing.T) {
	p, s, id := progressFixture(t, noLLM())
	p.SetExoRunner(&fakeExoPlanner{play: func(_ context.Context, _ harness.HookRunner, emit func(db.Activity)) {
		emit(db.Activity{Kind: "tool_result", Tool: "add_intent", IsError: true, Summary: "summary must not be empty", Detail: "summary must not be empty"})
	}})
	_, _, err := p.Plan(t.Context(), id, nil, s, "comparison", nil, nil, nil)
	var np *PlanningNoProgressError
	if !errors.As(err, &np) {
		t.Fatalf("an exo round that dispatched nothing must fail the progress check, got %v", err)
	}
	if !strings.Contains(np.Detail, "Tool failures: add_intent: summary must not be empty") {
		t.Fatalf("progress feedback lacks the round's tool failure: %s", np.Detail)
	}
}

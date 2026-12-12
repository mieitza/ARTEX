package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"sync"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/norma/harness"
)

// Agent runs (docs/artex-agent-runs.md): an external agent (exo) works one
// claimed intent through the /mcp/runs/{id} endpoint. The intent is claimed
// and settled by Engine.runIntent like any worker's; only the executor
// differs. A run's tool runtime (agentRunRuntime) lives in this process while
// runIntent holds the claim.

const (
	agentRunDefaultTTL = 2 * time.Hour
	agentRunMaxTTL     = 24 * time.Hour
)

// errAgentRunReleased: the run ended (DELETE or expiry) without writing
// anything; runIntent returns the intent to the queue.
var errAgentRunReleased = errors.New("agent run released its intent")

// agentRunRuntime is the live part of a run: the tool kit built for its
// intent, the run context (the worker's work context plus the run deadline)
// and the hooks every tool call goes through.
type agentRunRuntime struct {
	run     *db.AgentRun
	kit     *agent.RunToolKit
	ctx     context.Context
	cancel  context.CancelFunc
	hooks   harness.HookRunner
	emit    func(db.Activity)
	trace   *intercept.Trace
	release chan struct{}
	relOnce sync.Once
	closed  chan struct{}
	// settled, when set, closes once runIntent has settled the intent.
	settled <-chan struct{}
}

// releaseRun ends the run on the operator's request (DELETE).
// The run context is cancelled too, which stops exo and in-flight calls.
func (rt *agentRunRuntime) releaseRun() {
	rt.relOnce.Do(func() {
		close(rt.release)
		rt.cancel()
	})
}

func (rt *agentRunRuntime) released() bool {
	select {
	case <-rt.release:
		return true
	default:
		return false
	}
}

// operatorRun goes from the operator API to executeIntent, keyed by intent id
// in Engine.operatorRuns (not on the context: runIntent's work context derives
// from the task's cached execution context). The run row exists, and the API
// waits on ready for the runtime before it answers.
type operatorRun struct {
	run      *db.AgentRun
	ready    chan *agentRunRuntime
	finished chan struct{} // closed when runIntent returned
}

// agentRunExpiry is created+ttl, clamped to the task deadline.
func (e *Engine) agentRunExpiry(t *Task, ttl time.Duration) time.Time {
	exp := time.Now().Add(ttl)
	if dl := e.taskDeadline(t); dl > 0 && time.Unix(dl, 0).Before(exp) {
		exp = time.Unix(dl, 0)
	}
	return exp
}

// executeIntent runs a claimed intent with the executor runIntent was asked
// for: an operator run, exo (ARTEX_WORKER_RUNTIME=exo) or the Go worker.
func (e *Engine) executeIntent(ctx context.Context, t *Task, name string, worker *agent.Worker, taskID int64, intent *db.Node, hooks harness.HookRunner, emit func(db.Activity), requestID, message string) (harness.TerminalReason, agent.WriteCounts, error) {
	if v, ok := e.operatorRuns.LoadAndDelete(intent.ID); ok {
		op := v.(*operatorRun)
		return e.serveOperatorRun(ctx, t, name, worker, taskID, intent, hooks, emit, op)
	}
	if message != "" {
		return worker.ExecuteWithMessage(ctx, name, taskID, e.m.assets, t.Store, intent, hooks, emit, e.m.enrich, t.NotifyFinding, requestID, message)
	}
	if workerRuntimeExo() && e.m.pg != nil {
		return e.executeExo(ctx, t, name, worker, taskID, intent, hooks, emit)
	}
	return worker.Execute(ctx, name, taskID, e.m.assets, t.Store, intent, hooks, emit, e.m.enrich, t.NotifyFinding)
}

// openAgentRun builds run's tool kit for intent under the work context ctx
// and registers it for the MCP endpoint.
func (e *Engine) openAgentRun(ctx context.Context, t *Task, name string, worker *agent.Worker, taskID int64, intent *db.Node, hooks harness.HookRunner, emit func(db.Activity), run *db.AgentRun) *agentRunRuntime {
	kit := worker.RunToolKit(ctx, name, taskID, e.m.assets, t.Store, intent, e.m.enrich, t.NotifyFinding)
	deadline := run.ExpiresAt
	if dl := e.taskDeadline(t); dl > 0 && time.Unix(dl, 0).Before(deadline) {
		deadline = time.Unix(dl, 0)
	}
	rctx, cancel := context.WithDeadline(kit.Context(), deadline)
	rctx, trace := intercept.WithTrace(rctx, agent.IntentPromptText(intent), nil)
	iid := intent.ID
	rt := &agentRunRuntime{
		run:    run,
		kit:    kit,
		ctx:    rctx,
		cancel: cancel,
		hooks:  agent.SpillHooks(hooks, kit.OutputDir()),
		emit: func(a db.Activity) {
			if emit != nil {
				a.NodeID, a.Worker = &iid, name
				emit(a)
			}
		},
		trace:   trace,
		release: make(chan struct{}),
		closed:  make(chan struct{}),
	}
	e.agentRuns.Store(run.ID, rt)
	return rt
}

// closeAgentRun unregisters rt, stops its in-flight calls and ends the run
// row with the reason its end had; workCtx is the work context runIntent
// gave the executor. It returns that reason.
func (e *Engine) closeAgentRun(rt *agentRunRuntime, workCtx context.Context, done bool) string {
	reason := db.AgentRunCompleted
	switch {
	case rt.released():
		reason = db.AgentRunDeleted
	case workCtx.Err() != nil:
		reason = agentRunCancelReason(context.Cause(workCtx))
	case errors.Is(rt.ctx.Err(), context.DeadlineExceeded) && !done:
		reason = db.AgentRunExpired
	}
	e.agentRuns.Delete(rt.run.ID)
	rt.cancel()
	rt.trace.Finish()
	close(rt.closed)
	endCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := e.m.pg.EndAgentRun(endCtx, rt.run.ID, reason); err != nil {
		log.Printf("[agent-run %s] end failed: %v", rt.run.ID, err)
	}
	return reason
}

// agentRunCancelReason names the end of a run whose work context was
// cancelled: task deletion, a pause (task or intent), anything else a kill.
func agentRunCancelReason(cause error) string {
	var abort *agent.AbortCause
	if errors.As(cause, &abort) {
		switch {
		case abort.Code == agent.AbortTaskDeleted.Code:
			return db.AgentRunTaskDeleted
		case taskExecutionPaused(cause), errors.Is(cause, agent.AbortWorkPausedByUser), errors.Is(cause, agent.AbortOperatorHandoff):
			return db.AgentRunPaused
		}
	}
	return db.AgentRunKilled
}

// agentRunOutcome is what an ended run hands runIntent: a run that wrote
// nothing returns its intent to the queue, one that wrote completed it.
func agentRunOutcome(wrote agent.WriteCounts) (harness.TerminalReason, error) {
	if wrote.Total() == 0 {
		return "", errAgentRunReleased
	}
	return harness.ReasonCompleted, nil
}

// serveOperatorRun keeps an operator-created run's intent claimed while the
// external agent calls tools, until DELETE, expiry, or a pause/kill/delete of
// the work.
func (e *Engine) serveOperatorRun(ctx context.Context, t *Task, name string, worker *agent.Worker, taskID int64, intent *db.Node, hooks harness.HookRunner, emit func(db.Activity), op *operatorRun) (harness.TerminalReason, agent.WriteCounts, error) {
	rt := e.openAgentRun(ctx, t, name, worker, taskID, intent, hooks, emit, op.run)
	rt.settled = op.finished
	op.ready <- rt
	select {
	case <-rt.release:
	case <-rt.ctx.Done():
	}
	wrote := rt.kit.Writes()
	reason := e.closeAgentRun(rt, ctx, false)
	log.Printf("[agent-run %s] task %s intent #%d ended: %s (wrote back %s)", op.run.ID, t.ID, intent.ID, reason, wrote)
	if ctx.Err() != nil {
		return "", wrote, ctx.Err() // pause / kill / delete: runIntent's branches settle it
	}
	r, err := agentRunOutcome(wrote)
	return r, wrote, err
}

// agentRun returns the live runtime of run id.
func (e *Engine) agentRun(id string) *agentRunRuntime {
	v, ok := e.agentRuns.Load(id)
	if !ok {
		return nil
	}
	return v.(*agentRunRuntime)
}

// startOperatorRun claims an intent of t (intentID 0: the next runnable one,
// as the worker pool claims) and serves it as a run created by createdBy.
// It returns once the run's tools are ready.
func (e *Engine) startOperatorRun(root context.Context, t *Task, intentID int64, ttl time.Duration, createdBy string) (*db.AgentRun, string, error) {
	if e.m.pg == nil {
		return nil, "", errors.New("agent runs need PostgreSQL")
	}
	if e.IsPaused(t.ID) || e.IsDeleting(t.ID) || isTerminalStatus(e.m.TaskStatus(t.ID)) {
		return nil, "", fmt.Errorf("%w: task is paused, finished or being deleted", db.ErrIntentStateConflict)
	}
	_, worker := e.snapshotFor(t)
	if worker == nil {
		return nil, "", errAgentRunNoWorker
	}
	if !e.beginTaskOperation(t.ID) {
		return nil, "", fmt.Errorf("%w: task is not accepting work", db.ErrIntentStateConflict)
	}
	release := true
	defer func() {
		if release {
			e.decInflight(t.ID)
		}
	}()
	const name = "agent-run"
	var intent *db.Node
	var token string
	if intentID > 0 {
		node, err := t.Store.GetNode(intentID)
		if err != nil {
			return nil, "", err
		}
		if node == nil || node.Kind != db.KindIntent {
			return nil, "", errAgentRunNoIntent
		}
		tok, err := t.Store.ClaimIntentToken(intentID, name)
		if err != nil {
			return nil, "", err
		}
		if tok == "" {
			return nil, "", fmt.Errorf("%w: intent is not claimable (held by another worker or not open)", db.ErrIntentStateConflict)
		}
		intent, token = node, tok
		intent.State, intent.Owner = "running", name
	} else {
		intent, token = e.claimNext(t, name)
		if intent == nil {
			return nil, "", fmt.Errorf("%w: no runnable intent", db.ErrIntentStateConflict)
		}
	}
	taskID, _ := strconv.ParseInt(t.ID, 10, 64)
	run, runToken, err := e.m.pg.CreateAgentRun(root, taskID, t.Store.ID(), intent.ID, "worker", createdBy, e.agentRunExpiry(t, ttl))
	if err != nil {
		if serr := t.Store.SettleIntentClaim(intent.ID, token, "open"); serr != nil {
			log.Printf("[agent-run] task %s intent #%d claim rollback failed: %v", t.ID, intent.ID, serr)
		}
		return nil, "", err
	}
	finished := make(chan struct{})
	op := &operatorRun{run: run, ready: make(chan *agentRunRuntime, 1), finished: finished}
	release = false // the goroutine owns the admission
	e.operatorRuns.Store(intent.ID, op)
	go func() {
		defer close(finished)
		defer e.decInflight(t.ID)
		defer e.operatorRuns.CompareAndDelete(intent.ID, op)
		e.runIntent(root, t, name, worker, intent, token, "", "")
	}()
	select {
	case <-op.ready:
		return run, runToken, nil
	case <-finished:
		_, _ = e.m.pg.EndAgentRun(context.Background(), run.ID, db.AgentRunKilled)
		return nil, "", fmt.Errorf("%w: the task stopped before the run started", db.ErrIntentStateConflict)
	}
}

var (
	errAgentRunNoWorker = errors.New("worker not ready: no LLM configured for this task")
	errAgentRunNoIntent = errors.New("intent not found")
)

// endAgentRun ends run id on the operator's request: a live run releases its
// intent (settled by runIntent) and is waited for; a run without a runtime is
// only marked ended.
func (e *Engine) endAgentRun(ctx context.Context, id string) error {
	if rt := e.agentRun(id); rt != nil {
		rt.releaseRun()
		wait := rt.settled
		if wait == nil {
			wait = rt.closed
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
		return nil
	}
	_, err := e.m.pg.EndAgentRun(ctx, id, db.AgentRunDeleted)
	return err
}

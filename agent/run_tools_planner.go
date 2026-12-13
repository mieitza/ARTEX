package agent

import (
	"context"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/norma/harness"
	actool "github.com/Autumn-27/norma/tool"
)

// ExoPlannerRunner runs one planning round with exo instead of the in-process
// Norma session. The server implements it (mint a planner agent-run, serve kit
// over the run's /mcp/runs/{id} endpoint, exec exo with input as the prompt and
// --workflow pentest-planner); the planner's decisions land as kit tool calls
// (add_intent, prove_goal, …), so the engine derives the outcome from the graph
// afterward. nil leaves the Go planner path unchanged.
type ExoPlannerRunner interface {
	RunPlannerRound(ctx context.Context, taskID int64, ts *db.ExplorationStore, kit *RunToolKit, hooks harness.HookRunner, input string, emit func(db.Activity)) (harness.TerminalReason, error)
}

// RunToolKit builds the planner role's tool set for a planner agent-run, wired
// exactly as planOnce wires its ToolSet, served to an external agent (exo) over
// the /mcp/runs/{id} endpoint instead of to a Norma session. A planner run has
// no single intent: its owner is the task's origin fact and its working
// directory is the task main dir (EnsureRunDir(base, task, 0)).
//
// It mirrors Worker.RunToolKit but for the planner role; the two kits share the
// RunToolKit struct and Call path (hooks, argv rules, target gate, provenance,
// untrusted-output framing all apply identically). The planner-only wiring is
// SetTrafficProofChecker (so prove_goal's server-verified bound-traffic check
// runs — without it prove_goal fails closed) and the kill_work/steer_work
// engine callbacks.
func (p *Planner) RunToolKit(ctx context.Context, name string, taskID int64, as *db.AssetStore, ts *db.ExplorationStore, enr EnrichTrigger, notifyFinding func(int64, string)) *RunToolKit {
	tsx := NewToolSet(ts, name)
	tsx.SetFindingRecorder(p.findingRecorder)
	tsx.SetTriageClient(p.triage)
	// prove_goal / goal-closing findings are verified against the live traffic
	// capture inside the tool's Call; wire the checker or prove_goal fails closed.
	if c, ok := p.findingRecorder.(TrafficCaptureChecker); ok {
		tsx.SetTrafficProofChecker(c.TrafficExists)
	}
	tsx.SetTaskID(taskID)
	tsx.SetStatefulGuard(intercept.StatefulGuardFromContext(ctx))
	tsx.SetCoverageEnabled(coverageOn(as, taskID))
	if as != nil {
		tsx.SetAssetStore(as, as.Companies())
	}
	tsx.SetWorkBase(p.workDir)
	tsx.killWork = p.killWork
	tsx.steerWork = p.steerWork
	// The planner anchors its writes to the task root (origin fact), not an intent.
	if origin, _ := ts.OriginFactID(); origin > 0 {
		tsx.SetOwnerNode(origin)
	}
	tsx.SetEnrich(enr)
	tsx.SetNotifyFinding(notifyFinding)
	if swn := seedWriteNotifyFrom(ctx); swn != nil {
		tsx.SetNotify(swn)
	}
	// The full planner tool set (parity with planOnce), then the tools-table
	// disable/binding filter the Go agents apply (ToolResolve): a disabled or
	// unbound tool is dropped, so it is hidden from tools/list and refused on call.
	// Filter by the role key "planner" (the Go planner's agentKey), not name.
	tools := filterRunTools("planner", p.plannerBaseTools(tsx))
	byName := make(map[string]actool.CoreTool, len(tools))
	for _, t := range tools {
		byName[t.Name()] = t
	}
	ctx = WithRunInfo(ctx, RunInfo{TaskID: taskID, ExplorationID: explorationID(ts)}) // planner: no IntentID
	runDir := ensureRunDir(p.workDir, taskID, 0)
	ctx = intercept.WithReviewContext(ctx, runDir, intercept.ReviewBackground{})
	return &RunToolKit{
		ctx:       ctx,
		tools:     tools,
		byName:    byName,
		runDir:    runDir,
		outputDir: TaskToolOutputDir(p.workDir, taskID, runDir),
		env:       append(proxyEnv(p.proxyAddr, p.proxyCACert), taskEnv(taskID)),
		tsx:       tsx,
	}
}

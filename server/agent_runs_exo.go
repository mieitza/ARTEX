package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
)

// Worker runtime exo (docs/artex-agent-runs.md, "Engine runtime exo"): with
// ARTEX_WORKER_RUNTIME=exo the engine runs each claimed worker intent with the
// exo binary, which reaches the intent's tools over /mcp/runs/{id}.

// exoDisallowedTools are exo's own tools that ARTEX's (served over MCP) replace.
// Every name the worker tool set reuses must be here: with tool_prefix off, an
// MCP tool whose name equals one exo still offers fails the server at startup,
// leaving the run with no ARTEX tools. "sleep" joined the list when the worker
// set grew past the pilot subset to the full set (it serves ARTEX's sleep).
const exoDisallowedTools = "Bash,Read,Write,Edit,MultiEdit,LS,Glob,Grep,WebFetch,WebSearch,sleep"

// exoAllowedTools lets the run's own tools through --permission-mode dont-ask:
// exo's rules name an MCP tool by its prefixed name even when tool_prefix is
// off, and dont-ask denies every MCP tool that is not read-only without a rule.
const exoAllowedTools = "mcp__artex__*"

// exoKillGrace is how long exo gets between SIGTERM and SIGKILL.
var exoKillGrace = 10 * time.Second

// exoDefaultMaxTurns caps an exo worker run's model turns when
// ARTEX_EXO_MAX_TURNS is unset. Pilot worker intents ran ~16–36 turns, with a
// few exploratory ones past 40; 40 guards that tail without clipping normal
// runs. A capped run ends cleanly (exo reports MaxTurns and settles) and its
// facts are already written back as it goes.
const exoDefaultMaxTurns = 40

// exoMaxTurns is the configured exo worker turn cap (ARTEX_EXO_MAX_TURNS), or
// exoDefaultMaxTurns when the variable is unset or invalid. An explicit 0
// disables the cap.
func exoMaxTurns() int {
	v := strings.TrimSpace(os.Getenv("ARTEX_EXO_MAX_TURNS"))
	if v == "" {
		return exoDefaultMaxTurns
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return exoDefaultMaxTurns
	}
	return n
}

// exoRequestTimeoutMS is the MCP request timeout exo is configured with: an
// approval can hold a tools/call response this long.
const exoRequestTimeoutMS = 1_800_000

func workerRuntimeExo() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("ARTEX_WORKER_RUNTIME")), "exo")
}

func exoBinary() string {
	if b := strings.TrimSpace(os.Getenv("ARTEX_EXO_BIN")); b != "" {
		return b
	}
	return "exo"
}

// SetMCPListenAddr derives the loopback base URL exo uses for the MCP endpoint
// from the server's listen address (host:port).
func (e *Engine) SetMCPListenAddr(addr string) {
	_, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return
	}
	e.mcpBaseURL = "http://127.0.0.1:" + port
}

// exoResult is the JSON object exo prints on stdout with --output-format json.
type exoResult struct {
	Reason string          `json:"reason"`
	Text   string          `json:"text"`
	Turns  int             `json:"turns"`
	Usage  json.RawMessage `json:"usage"`
}

type exoUsage struct {
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	CacheReadTokens  int `json:"cache_read_tokens"`
	CacheWriteTokens int `json:"cache_write_tokens"`
	// exo's own name for cache writes.
	CacheCreationTokens int `json:"cache_creation_tokens"`
	// Anthropic-style names, accepted as well.
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
}

// parseExoResult reads the last JSON object exo printed on stdout.
func parseExoResult(stdout []byte) (*exoResult, error) {
	lines := strings.Split(strings.TrimSpace(string(stdout)), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var r exoResult
		if err := json.Unmarshal([]byte(line), &r); err == nil && r.Reason != "" {
			return &r, nil
		}
	}
	var r exoResult
	if err := json.Unmarshal(bytes.TrimSpace(stdout), &r); err == nil && r.Reason != "" {
		return &r, nil
	}
	return nil, errors.New("exo printed no JSON result")
}

// exoTerminalReason maps exo's reason onto the worker's TerminalReason. exo
// prints CamelCase reasons (Completed, MaxTurns, Timeout, ...); snake_case is
// accepted too.
func exoTerminalReason(reason string) harness.TerminalReason {
	switch snakeReason(reason) {
	case "completed", "complete", "end_turn", "success", "done", "stop":
		return harness.ReasonCompleted
	case "max_turns", "max_cost", "max_output_tokens", "max_tokens_budget":
		return harness.ReasonMaxTurns
	case "timeout", "max_duration", "deadline":
		return harness.ReasonTimeout
	case "prompt_too_long":
		return harness.ReasonPromptTooLong
	case "aborted", "aborted_tools", "aborted_streaming", "interrupted", "cancelled", "canceled",
		// The run ended on its own terms without a model failure: settle it like an
		// aborted worker (the intent is done; what it wrote stays).
		"refused", "permission_denied", "invalid_output", "stop_hook_prevented", "hook_stopped":
		return harness.ReasonAbortedTools
	default:
		return harness.ReasonModelError
	}
}

// snakeReason turns "MaxTurns" into "max_turns" and lowercases the rest.
func snakeReason(reason string) string {
	var b strings.Builder
	for i, r := range strings.TrimSpace(reason) {
		if unicode.IsUpper(r) {
			if i > 0 {
				b.WriteByte('_')
			}
			r = unicode.ToLower(r)
		}
		b.WriteRune(r)
	}
	return b.String()
}

// exoMCPConfig is the private MCP config file exo reads (--mcp-config).
func exoMCPConfig(url, token string) ([]byte, error) {
	return json.MarshalIndent(map[string]any{
		"mcpServers": map[string]any{
			"artex": map[string]any{
				"type":                  "http",
				"url":                   url,
				"headers":               map[string]string{"Authorization": "Bearer " + token},
				"tool_prefix":           false,
				"use_instructions":      true,
				"trust_read_only_hints": true,
				"request_timeout_ms":    exoRequestTimeoutMS,
			},
		},
	}, "", "  ")
}

// exoArgs is exo's command line after the binary. workflow is the --workflow
// value for the role ("pentest" for a worker, "pentest-planner" for a planner).
func exoArgs(prompt, cfgPath, workflow string, maxTurns int, maxTokensBudget int64, maxDur time.Duration, model []string) []string {
	args := []string{"-p", prompt, "--workflow", workflow, "--mcp-config", cfgPath,
		"--disallowed-tools", exoDisallowedTools, "--allowed-tools", exoAllowedTools,
		"--permission-mode", "dont-ask", "--no-memory", "--output-format", "json"}
	if maxTurns > 0 {
		args = append(args, "--max-turns", strconv.Itoa(maxTurns))
	}
	// Cumulative input+output token budget for this run: the remaining task/intent
	// budget, so exo settles the run when the budget would be exceeded (exo's
	// MaxTokensBudget → ReasonMaxTurns, a clean self-stop). 0 = no cap.
	if maxTokensBudget > 0 {
		args = append(args, "--max-tokens-budget", strconv.FormatInt(maxTokensBudget, 10))
	}
	secs := int(maxDur / time.Second)
	if secs < 1 {
		secs = 1
	}
	args = append(args, "--max-duration", strconv.Itoa(secs))
	return append(args, model...)
}

// recordExoRun folds a finished exo run's token usage and turn count into the
// active budget meter (the worker IntentMeter or the planner round PlannerMeter),
// so the task budget sees exo's spend the same way it sees the Go path's. No
// budget configured → no meter on ctx → no-op.
func recordExoRun(ctx context.Context, u exoUsage, turns int) {
	usage := llm.Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens}
	if m := agent.IntentMeterFrom(ctx); m != nil {
		m.RecordRun(usage, turns)
		return
	}
	if m := agent.BudgetRoundFrom(ctx).Meter; m != nil {
		m.RecordRun(usage, turns)
	}
}

// exoTokenBudget is the remaining token budget to pass exo as --max-tokens-budget:
// the meter's remaining tokens, or 0 (no cap) when there is no budget or it is
// unlimited. rem is the active meter's Remaining().Tokens.
func exoTokenBudget(rem int64) int64 {
	if rem <= 0 || rem == agent.Unlimited {
		return 0
	}
	return rem
}

// exoModelArgs returns exo's model arguments and environment: ARTEX_EXO_ARGS
// when set (split like a shell; the key is then exo's own business), else
// the task's resolved LLM profile.
func (e *Engine) exoModelArgs(ctx context.Context, t *Task) ([]string, []string, error) {
	if raw := strings.TrimSpace(os.Getenv("ARTEX_EXO_ARGS")); raw != "" {
		args, err := splitShellWords(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("ARTEX_EXO_ARGS: %w", err)
		}
		return args, nil, nil
	}
	if e.exoModel == nil {
		return nil, nil, nil
	}
	args, env := e.exoModel(ctx, t)
	return args, env, nil
}

// exoModelFromConfig turns a resolved LLM profile into exo's arguments and
// environment.
func exoModelFromConfig(cfg agent.Config) (args, env []string) {
	// exo's wire format; it defaults to anthropic. Ollama speaks the OpenAI API.
	switch cfg.Format {
	case llm.FormatAnthropic:
		args = append(args, "--provider", "anthropic")
	case llm.FormatOpenAIResponses:
		args = append(args, "--provider", "openai-responses")
	default:
		args = append(args, "--provider", "openai")
	}
	if cfg.BaseURL != "" {
		args = append(args, "--base-url", cfg.BaseURL)
	}
	if cfg.Model != "" {
		args = append(args, "--model", cfg.Model)
	}
	if cfg.APIKey != "" {
		if cfg.Format == llm.FormatAnthropic {
			env = append(env, "ANTHROPIC_API_KEY="+cfg.APIKey)
		} else {
			env = append(env, "OPENAI_API_KEY="+cfg.APIKey)
		}
	}
	return args, env
}

// executeExo runs one claimed intent with exo. The run's tools are served
// while exo runs; the result's reason becomes the worker's TerminalReason.
func (e *Engine) executeExo(ctx context.Context, t *Task, name string, worker *agent.Worker, taskID int64, intent *db.Node, hooks harness.HookRunner, emit func(db.Activity)) (harness.TerminalReason, agent.WriteCounts, error) {
	maxTurns, maxDur := worker.RunLimits(ctx)
	// Cap exo worker turns (ARTEX_EXO_MAX_TURNS); a smaller RunLimits budget wins.
	if cap := exoMaxTurns(); cap > 0 && (maxTurns <= 0 || cap < maxTurns) {
		maxTurns = cap
	}
	// Token budget for this run: the intent meter's remaining tokens (0 = no cap).
	// RunLimits already clamped the turn cap to the same meter.
	var maxTokensBudget int64
	if m := agent.IntentMeterFrom(ctx); m != nil {
		maxTokensBudget = exoTokenBudget(m.Remaining().Tokens)
	}
	ttl := agentRunDefaultTTL
	if maxDur > 0 {
		ttl = maxDur + 5*time.Minute // room for exo's own wrap-up and shutdown
	}
	ttl = min(ttl, agentRunMaxTTL)
	if maxDur <= 0 {
		maxDur = agentRunDefaultTTL
	}
	run, token, err := e.m.pg.CreateAgentRun(ctx, taskID, t.Store.ID(), intent.ID, "worker", "engine", e.agentRunExpiry(t, ttl))
	if err != nil {
		return "", agent.WriteCounts{}, fmt.Errorf("create agent run: %w", err)
	}
	rt := e.openAgentRun(ctx, t, name, worker, taskID, intent, hooks, emit, run)
	finished := false
	defer func() {
		reason := e.closeAgentRun(rt, ctx, finished)
		log.Printf("[agent-run %s] exo run of task %s intent #%d ended: %s", run.ID, t.ID, intent.ID, reason)
	}()
	fail := func(err error) (harness.TerminalReason, agent.WriteCounts, error) {
		rt.emit(db.Activity{Kind: "result", IsError: true, Summary: "exo: " + firstLineOf(err.Error()), Detail: err.Error()})
		return "", rt.kit.Writes(), err
	}
	if e.mcpBaseURL == "" {
		return fail(errors.New("exo runtime: the server's listen address is unknown"))
	}
	model, modelEnv, err := e.exoModelArgs(ctx, t)
	if err != nil {
		return fail(err)
	}
	cfg, err := exoMCPConfig(e.mcpBaseURL+"/mcp/runs/"+run.ID, token)
	if err != nil {
		return fail(err)
	}
	cfgPath := filepath.Join(rt.kit.OutputDir(), "exo-mcp-"+run.ID+".json")
	if err := writeExoConfig(cfgPath, cfg, e.killExecPriv); err != nil {
		return fail(fmt.Errorf("write exo MCP config: %w", err))
	}
	defer os.Remove(cfgPath)

	cmd := exec.CommandContext(rt.ctx, exoBinary(), exoArgs(agent.IntentPromptText(intent), cfgPath, "pentest", maxTurns, maxTokensBudget, maxDur, model)...)
	cmd.Dir = rt.kit.RunDir()
	cmd.Env = append(agentProcessEnv(e.killExecPriv), agent.ExecTaskEnv+"="+strconv.FormatInt(taskID, 10))
	cmd.Env = append(cmd.Env, modelEnv...)
	applyExecCredential(cmd, e.killExecPriv)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = exoKillGrace
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &limitedBuffer{buf: &stderr, max: 64 << 10}
	rt.emit(db.Activity{Kind: "text", Summary: "exo started (agent run " + run.ID + ")", Detail: strings.Join(cmd.Args, " ")})
	runErr := cmd.Run()
	wrote := rt.kit.Writes()
	if ctx.Err() != nil {
		return "", wrote, ctx.Err() // pause / kill / delete / shutdown: runIntent settles it
	}
	if rt.released() {
		r, err := agentRunOutcome(wrote)
		return r, wrote, err
	}
	res, perr := parseExoResult(stdout.Bytes())
	if perr != nil {
		detail := strings.TrimSpace(stderr.String())
		if runErr != nil {
			return fail(fmt.Errorf("exo failed: %v: %s", runErr, detail))
		}
		return fail(fmt.Errorf("exo: %v: %s", perr, detail))
	}
	finished = true
	reason := exoTerminalReason(res.Reason)
	act := db.Activity{Kind: "result", IsError: reason == harness.ReasonModelError, Summary: firstLineOf(res.Text), Detail: res.Text}
	if act.Summary == "" {
		act.Summary = "exo finished: " + res.Reason
	}
	var u exoUsage
	if len(res.Usage) > 0 && json.Unmarshal(res.Usage, &u) == nil {
		cr, cw := max(u.CacheReadTokens, u.CacheReadInputTokens), max(u.CacheWriteTokens, u.CacheCreationTokens, u.CacheCreationInputTokens)
		act.InputTokens, act.OutputTokens, act.CacheReadTokens, act.CacheWriteTokens = &u.InputTokens, &u.OutputTokens, &cr, &cw
		recordExoRun(ctx, u, res.Turns) // feed the budget meter (no budget → no-op)
	}
	rt.emit(act)
	if reason == harness.ReasonModelError {
		return reason, wrote, fmt.Errorf("exo ended with %q: %s", res.Reason, firstLineOf(res.Text))
	}
	return reason, wrote, nil
}

// plannerRuntimeExo reports whether planning rounds run with exo
// (ARTEX_PLANNER_RUNTIME=exo; default go).
func plannerRuntimeExo() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("ARTEX_PLANNER_RUNTIME")), "exo")
}

// exoPlannerDefaultMaxTurns caps an exo planning round's model turns when
// ARTEX_PLANNER_MAX_TURNS is unset. Planning rounds are short.
const exoPlannerDefaultMaxTurns = 30

// plannerMaxTurns is the configured planner round turn cap
// (ARTEX_PLANNER_MAX_TURNS), or exoPlannerDefaultMaxTurns when unset/invalid.
// An explicit 0 disables the cap.
func plannerMaxTurns() int {
	v := strings.TrimSpace(os.Getenv("ARTEX_PLANNER_MAX_TURNS"))
	if v == "" {
		return exoPlannerDefaultMaxTurns
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return exoPlannerDefaultMaxTurns
	}
	return n
}

// registerAgentRunKit registers a pre-built tool kit for the MCP endpoint under
// run, tagging emitted activity with name and no node id (planner/main runs have
// no single intent). It mirrors openAgentRun for a role whose kit the caller
// already built.
func (e *Engine) registerAgentRunKit(t *Task, name string, kit *agent.RunToolKit, hooks harness.HookRunner, promptText string, emit func(db.Activity), run *db.AgentRun) *agentRunRuntime {
	deadline := run.ExpiresAt
	if dl := e.taskDeadline(t); dl > 0 && time.Unix(dl, 0).Before(deadline) {
		deadline = time.Unix(dl, 0)
	}
	rctx, cancel := context.WithDeadline(kit.Context(), deadline)
	rctx, trace := intercept.WithTrace(rctx, promptText, nil)
	rt := &agentRunRuntime{
		run:    run,
		kit:    kit,
		ctx:    rctx,
		cancel: cancel,
		hooks:  agent.SpillHooks(hooks, kit.OutputDir()),
		emit: func(a db.Activity) {
			if emit != nil {
				a.Worker = name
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

// RunPlannerRound runs one planning round with exo (implements
// agent.ExoPlannerRunner): it mints a role="planner" agent-run, serves kit over
// its /mcp/runs/{id} endpoint under the planner's hooks (target gate, argv rules,
// provenance, untrusted-output framing all apply), and execs exo with input as
// the prompt and --workflow pentest-planner. The planner's decisions land as kit
// tool calls (add_intent, prove_goal, …); the caller derives the round outcome
// from the graph. Returns exo's terminal reason.
func (e *Engine) RunPlannerRound(ctx context.Context, taskID int64, ts *db.ExplorationStore, kit *agent.RunToolKit, hooks harness.HookRunner, input string, emit func(db.Activity)) (harness.TerminalReason, error) {
	t, ok := e.m.Task(strconv.FormatInt(taskID, 10))
	if !ok {
		return "", fmt.Errorf("planner exo run: task %d not found", taskID)
	}
	if e.mcpBaseURL == "" {
		return "", errors.New("planner exo runtime: the server's listen address is unknown")
	}
	// Clamp the configured per-round turn cap to the task's remaining turn budget,
	// exactly as the in-process planner does (Planner.turnCap).
	maxTurns := agent.PlannerRoundTurnCap(ctx, plannerMaxTurns())
	var maxTokensBudget int64
	if m := agent.BudgetRoundFrom(ctx).Meter; m != nil {
		maxTokensBudget = exoTokenBudget(m.Remaining().Tokens)
	}
	maxDur := 15 * time.Minute // wall-clock backstop; the turn cap bounds a round normally
	if dl := e.taskDeadline(t); dl > 0 {
		if rem := time.Until(time.Unix(dl, 0)); rem > time.Second && rem < maxDur {
			maxDur = rem
		}
	}
	ttl := min(maxDur+5*time.Minute, agentRunMaxTTL)
	run, token, err := e.m.pg.CreateAgentRun(ctx, taskID, ts.ID(), 0, "planner", "engine", e.agentRunExpiry(t, ttl))
	if err != nil {
		return "", fmt.Errorf("create planner agent run: %w", err)
	}
	rt := e.registerAgentRunKit(t, "planner", kit, hooks, input, emit, run)
	finished := false
	defer func() {
		reason := e.closeAgentRun(rt, ctx, finished)
		log.Printf("[agent-run %s] exo planner round of task %s ended: %s", run.ID, t.ID, reason)
	}()
	fail := func(err error) (harness.TerminalReason, error) {
		rt.emit(db.Activity{Kind: "result", IsError: true, Summary: "exo planner: " + firstLineOf(err.Error()), Detail: err.Error()})
		return "", err
	}
	model, modelEnv, err := e.exoModelArgs(ctx, t)
	if err != nil {
		return fail(err)
	}
	cfg, err := exoMCPConfig(e.mcpBaseURL+"/mcp/runs/"+run.ID, token)
	if err != nil {
		return fail(err)
	}
	cfgPath := filepath.Join(rt.kit.OutputDir(), "exo-mcp-"+run.ID+".json")
	if err := writeExoConfig(cfgPath, cfg, e.killExecPriv); err != nil {
		return fail(fmt.Errorf("write exo MCP config: %w", err))
	}
	defer os.Remove(cfgPath)
	cmd := exec.CommandContext(rt.ctx, exoBinary(), exoArgs(input, cfgPath, "pentest-planner", maxTurns, maxTokensBudget, maxDur, model)...)
	cmd.Dir = rt.kit.RunDir()
	cmd.Env = append(agentProcessEnv(e.killExecPriv), agent.ExecTaskEnv+"="+strconv.FormatInt(taskID, 10))
	cmd.Env = append(cmd.Env, modelEnv...)
	applyExecCredential(cmd, e.killExecPriv)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = exoKillGrace
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &limitedBuffer{buf: &stderr, max: 64 << 10}
	rt.emit(db.Activity{Kind: "text", Summary: "exo planner started (agent run " + run.ID + ")", Detail: strings.Join(cmd.Args, " ")})
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	res, perr := parseExoResult(stdout.Bytes())
	if perr != nil {
		detail := strings.TrimSpace(stderr.String())
		if runErr != nil {
			return fail(fmt.Errorf("exo failed: %v: %s", runErr, detail))
		}
		return fail(fmt.Errorf("exo: %v: %s", perr, detail))
	}
	finished = true
	reason := exoTerminalReason(res.Reason)
	act := db.Activity{Kind: "result", IsError: reason == harness.ReasonModelError, Summary: firstLineOf(res.Text), Detail: res.Text}
	if act.Summary == "" {
		act.Summary = "exo planner finished: " + res.Reason
	}
	var u exoUsage
	if len(res.Usage) > 0 && json.Unmarshal(res.Usage, &u) == nil {
		cr, cw := max(u.CacheReadTokens, u.CacheReadInputTokens), max(u.CacheWriteTokens, u.CacheCreationTokens, u.CacheCreationInputTokens)
		act.InputTokens, act.OutputTokens, act.CacheReadTokens, act.CacheWriteTokens = &u.InputTokens, &u.OutputTokens, &cr, &cw
		recordExoRun(ctx, u, res.Turns) // feed the planner round meter (no budget → no-op)
	}
	rt.emit(act)
	if reason == harness.ReasonModelError {
		return reason, fmt.Errorf("exo planner ended with %q: %s", res.Reason, firstLineOf(res.Text))
	}
	return reason, nil
}

// writeExoConfig writes the config 0600, owned by the executor when exo runs
// as the executor.
func writeExoConfig(path string, data []byte, priv ExecPrivilege) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o770); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if priv.Enabled {
		if err := f.Chown(int(priv.UID), int(priv.GID)); err != nil {
			f.Close()
			return err
		}
	}
	return f.Close()
}

type limitedBuffer struct {
	buf *bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.max - l.buf.Len(); room > 0 {
		l.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func firstLineOf(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 400 {
		s = s[:400] + "…"
	}
	return s
}

// splitShellWords splits s like a POSIX shell: whitespace separates words,
// single quotes keep everything, double quotes keep everything but \" and \\,
// a backslash outside quotes escapes the next character.
func splitShellWords(s string) ([]string, error) {
	var out []string
	var cur strings.Builder
	inWord := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'':
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				return nil, errors.New("unterminated single quote")
			}
			cur.WriteString(s[i+1 : i+1+j])
			i += j + 1
			inWord = true
		case c == '"':
			i++
			for ; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' && i+1 < len(s) && (s[i+1] == '"' || s[i+1] == '\\') {
					i++
				}
				cur.WriteByte(s[i])
			}
			if i >= len(s) {
				return nil, errors.New("unterminated double quote")
			}
			inWord = true
		case c == '\\':
			if i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
			}
			inWord = true
		case c == ' ' || c == '\t' || c == '\n':
			if inWord {
				out = append(out, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteByte(c)
			inWord = true
		}
	}
	if inWord {
		out = append(out, cur.String())
	}
	return out, nil
}

// WithListenAddr tells the server its HTTP listen address (host:port), which
// the exo worker runtime needs to reach the MCP endpoint over loopback.
func WithListenAddr(addr string) Option {
	return func(s *Server) { s.listenAddr = addr }
}

// exoModelForTask resolves the LLM profile a Go worker of t would use (the
// worker's agent binding, else the run's rotation pin or the task chain's
// active profile, else the global provider) into exo's model arguments.
func (s *Server) exoModelForTask(ctx context.Context, t *Task) (args, env []string) {
	if _, cfg, _, ok := s.agentBindingProvider("worker"); ok {
		return exoModelFromConfig(cfg)
	}
	state := t.llmStateSnapshot()
	var id *int64
	if pin, ok := llmProfilePinFrom(ctx); ok {
		id = &pin
	} else if len(state.ProfileIDs) > 0 {
		id = state.ActiveID
	}
	if id != nil {
		if _, cfg, ok := s.providerForProfile(*id); ok {
			return exoModelFromConfig(cfg)
		}
		return nil, nil
	}
	if _, cfg, ok := s.globalProvider(); ok {
		return exoModelFromConfig(cfg)
	}
	return nil, nil
}

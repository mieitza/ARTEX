package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// Live metering of exo runs. exo runs with --output-format stream-json: one
// JSON event per line, among them a "usage" event after every model turn that
// carries the run's cumulative usage, and a final "result" object. Each usage
// event is metered as it arrives, so
//
//   - the task budget sees an exo run's spend while it runs (dispatch and
//     planning decisions, other runs' remaining budget, and the worker tool
//     hook's exhausted check all read live spend, as they do for Go workers);
//   - the spend of a run that is killed, expires or crashes before its result
//     is not lost;
//   - each turn lands in llm_usage, so the budget is restored after a restart
//     and exo's tokens show in the per-model token views like Go runs' do.
//
// An exo that prints only the final object (older binaries, --output-format
// json) is metered once from that object, as before.

// exoOutputMaxLine caps one buffered stdout line. Longer lines (a huge tool
// result echoed in a stream event) are dropped: only usage and result lines
// matter, and those are small.
const exoOutputMaxLine = 8 << 20

// exoUsageTotals is one normalized usage reading (exo's field names, with the
// Anthropic-style aliases folded in).
type exoUsageTotals struct{ In, Out, CacheRead, CacheWrite int }

func (u exoUsage) totals() exoUsageTotals {
	return exoUsageTotals{
		In: u.InputTokens, Out: u.OutputTokens,
		CacheRead:  max(u.CacheReadTokens, u.CacheReadInputTokens),
		CacheWrite: max(u.CacheWriteTokens, u.CacheCreationTokens, u.CacheCreationInputTokens),
	}
}

func (a exoUsageTotals) minus(b exoUsageTotals) exoUsageTotals {
	return exoUsageTotals{max(a.In-b.In, 0), max(a.Out-b.Out, 0), max(a.CacheRead-b.CacheRead, 0), max(a.CacheWrite-b.CacheWrite, 0)}
}

func (a exoUsageTotals) tokens() int64 { return int64(a.In + a.Out) }

// exoMeter meters one exo run as its usage streams in.
type exoMeter struct {
	record func(agent.Spend)    // budget meter; nil = no budget
	row    func(exoUsageTotals) // one llm_usage row; nil = none
	mu     sync.Mutex
	seen   exoUsageTotals // cumulative usage metered so far
	turns  int            // usage events seen (one per model turn)
}

// observe meters a cumulative usage reading: the delta since the last one, as
// one model turn.
func (m *exoMeter) observe(cum exoUsageTotals) {
	m.mu.Lock()
	d := cum.minus(m.seen)
	m.seen = exoUsageTotals{max(cum.In, m.seen.In), max(cum.Out, m.seen.Out), max(cum.CacheRead, m.seen.CacheRead), max(cum.CacheWrite, m.seen.CacheWrite)}
	m.turns++
	m.mu.Unlock()
	if m.record != nil {
		m.record(agent.Spend{Tokens: d.tokens(), Turns: 1})
	}
	if m.row != nil && d != (exoUsageTotals{}) {
		m.row(d)
	}
}

// finish reconciles the run's final usage and turn count with what was
// metered live: whatever the stream did not report (usage of the last turn
// when no usage event followed it, subagent usage, an exo that printed only
// the final object) is metered now. A run that streamed nothing counts at
// least one turn, as a one-shot run always did.
func (m *exoMeter) finish(final exoUsageTotals, finalTurns int) {
	m.mu.Lock()
	d := final.minus(m.seen)
	m.seen = final
	extraTurns := max(finalTurns-m.turns, 0)
	if m.turns == 0 {
		extraTurns = max(finalTurns, 1)
	}
	m.turns += extraTurns
	m.mu.Unlock()
	if m.record != nil {
		m.record(agent.Spend{Tokens: d.tokens(), Turns: int64(extraTurns)})
	}
	if m.row != nil && d != (exoUsageTotals{}) {
		m.row(d)
	}
}

// metered is the total metered so far (tests and logs).
func (m *exoMeter) metered() (exoUsageTotals, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.seen, m.turns
}

// exoStreamLine is the part of a stream-json line the engine reads.
type exoStreamLine struct {
	Type  string          `json:"type"`
	Usage json.RawMessage `json:"usage"`
}

// exoOutput consumes exo's stdout line by line: usage events feed the meter,
// the last result object is kept. Memory stays bounded however much exo
// prints.
type exoOutput struct {
	meter   *exoMeter
	mu      sync.Mutex
	partial []byte
	skip    bool // dropping the rest of an over-long line
	result  *exoResult
}

func (o *exoOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			o.appendPartial(p)
			break
		}
		o.appendPartial(p[:i])
		if !o.skip {
			o.line(o.partial)
		}
		o.partial, o.skip = o.partial[:0], false
		p = p[i+1:]
	}
	return n, nil
}

func (o *exoOutput) appendPartial(p []byte) {
	if o.skip {
		return
	}
	if len(o.partial)+len(p) > exoOutputMaxLine {
		o.partial, o.skip = o.partial[:0], true
		return
	}
	o.partial = append(o.partial, p...)
}

// line handles one complete stdout line (o.mu held).
func (o *exoOutput) line(b []byte) {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || b[0] != '{' {
		return
	}
	var ev exoStreamLine
	if json.Unmarshal(b, &ev) != nil {
		return
	}
	if ev.Type == "usage" {
		var u exoUsage
		if len(ev.Usage) > 0 && json.Unmarshal(ev.Usage, &u) == nil && o.meter != nil {
			o.meter.observe(u.totals())
		}
		return
	}
	if ev.Type != "" && ev.Type != "result" {
		return
	}
	var r exoResult
	if json.Unmarshal(b, &r) == nil && r.Reason != "" {
		o.result = &r
	}
}

// close handles a last line exo printed without a trailing newline.
func (o *exoOutput) close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.skip && len(o.partial) > 0 {
		o.line(o.partial)
	}
	o.partial, o.skip = nil, false
}

func (o *exoOutput) final() *exoResult {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.result
}

// exoRunMeter builds the live meter of one exo run of task t in lane
// ("worker" or "planner"): the active budget meter on ctx (the worker's
// IntentMeter or the planner round's PlannerMeter) and llm_usage rows.
func (e *Engine) exoRunMeter(ctx context.Context, t *Task, lane, model string) *exoMeter {
	m := &exoMeter{}
	if im := agent.IntentMeterFrom(ctx); im != nil {
		m.record = im.RecordSpend
	} else if pm := agent.BudgetRoundFrom(ctx).Meter; pm != nil {
		m.record = pm.RecordSpend
	}
	if e.m != nil && e.m.pg != nil && t != nil {
		var expID int64
		if t.Store != nil {
			expID = t.Store.ID()
		}
		pg, taskID := e.m.pg, t.ID
		m.row = func(d exoUsageTotals) {
			if err := pg.InsertLLMUsage(&db.LLMUsage{
				TaskID: taskID, ExplorationID: expID, Worker: lane, Model: model, ProfileName: "exo",
				InputTokens: d.In, OutputTokens: d.Out, CacheRead: d.CacheRead, CacheWrite: d.CacheWrite, Status: "ok",
			}); err != nil {
				log.Printf("[exo] task %s: llm_usage row not written: %v", taskID, err)
			}
		}
	}
	return m
}

// exoModelName is the --model value among exo's model arguments ("" if none).
func exoModelName(args []string) string {
	for i, a := range args {
		if a == "--model" && i+1 < len(args) {
			return args[i+1]
		}
		if v, ok := strings.CutPrefix(a, "--model="); ok {
			return v
		}
	}
	return ""
}

// exoProcessRan reports whether exo started and then exited or was killed
// (as opposed to never starting: a missing binary or a bad path). A run that
// ran and printed no result crashed or was cut off mid-turn; retrying it can
// help, retrying a binary that cannot start cannot.
func exoProcessRan(runErr error) bool {
	var exitErr *exec.ExitError
	return runErr == nil || errors.As(runErr, &exitErr)
}

// exoRun is one exo process run under an agent-run runtime.
type exoRun struct {
	result *exoResult
	stderr string
	runErr error
	meter  *exoMeter
}

// runExoProcess starts exo with args under rt, meters its usage as it
// streams, and waits for it. The usage of a run that ends without a result
// (killed, expired, crashed) stays metered.
func (e *Engine) runExoProcess(ctx context.Context, t *Task, rt *agentRunRuntime, taskID int64, lane string, args, modelEnv []string) exoRun {
	meter := e.exoRunMeter(ctx, t, lane, exoModelName(args))
	out := &exoOutput{meter: meter}
	cmd := exec.CommandContext(rt.ctx, exoBinary(), args...)
	cmd.Dir = rt.kit.RunDir()
	cmd.Env = append(agentProcessEnv(e.killExecPriv), agent.ExecTaskEnv+"="+strconv.FormatInt(taskID, 10))
	cmd.Env = append(cmd.Env, modelEnv...)
	applyExecCredential(cmd, e.killExecPriv)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = exoKillGrace
	var stderr bytes.Buffer
	cmd.Stdout = out
	cmd.Stderr = &limitedBuffer{buf: &stderr, max: 64 << 10}
	label := "exo"
	if lane == "planner" {
		label = "exo planner"
	}
	rt.emit(db.Activity{Kind: "text", Summary: label + " started (agent run " + rt.run.ID + ")", Detail: strings.Join(cmd.Args, " ")})
	runErr := cmd.Run()
	out.close()
	res := out.final()
	if res != nil {
		var u exoUsage
		if len(res.Usage) > 0 {
			_ = json.Unmarshal(res.Usage, &u)
		}
		meter.finish(u.totals(), res.Turns)
	}
	return exoRun{result: res, stderr: strings.TrimSpace(stderr.String()), runErr: runErr, meter: meter}
}

// exoResultActivity is the activity row for exo's final result, with the
// run's total usage.
func exoResultActivity(res *exoResult, label string, isErr bool) db.Activity {
	act := db.Activity{Kind: "result", IsError: isErr, Summary: firstLineOf(res.Text), Detail: res.Text}
	if act.Summary == "" {
		act.Summary = label + " finished: " + res.Reason
	}
	var u exoUsage
	if len(res.Usage) > 0 && json.Unmarshal(res.Usage, &u) == nil {
		tt := u.totals()
		act.InputTokens, act.OutputTokens, act.CacheReadTokens, act.CacheWriteTokens = &tt.In, &tt.Out, &tt.CacheRead, &tt.CacheWrite
	}
	return act
}

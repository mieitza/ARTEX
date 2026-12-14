package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent"
)

// TestExoOutputMetersUsageAsItStreams: usage events are metered one turn at a
// time from their cumulative totals, writes split anywhere are reassembled,
// an over-long line is dropped without losing the lines around it, and a last
// line without a newline still counts.
func TestExoOutputMetersUsageAsItStreams(t *testing.T) {
	var spends []agent.Spend
	var rows []exoUsageTotals
	m := &exoMeter{record: func(s agent.Spend) { spends = append(spends, s) }, row: func(d exoUsageTotals) { rows = append(rows, d) }}
	o := &exoOutput{meter: m}
	stream := `{"type":"text","text":"hi"}` + "\n" +
		`{"type":"usage","usage":{"input_tokens":100,"output_tokens":10,"cache_read_tokens":40}}` + "\n" +
		`{"type":"tool_result","id":"1","content":[{"type":"text","text":"` + strings.Repeat("x", exoOutputMaxLine+10) + `"}],"is_error":false}` + "\n" +
		`{"type":"usage","usage":{"input_tokens":300,"output_tokens":25,"cache_read_tokens":200}}` + "\n" +
		`{"type":"result","reason":"Completed","text":"done","turns":2,"usage":{"input_tokens":300,"output_tokens":25}}`
	for len(stream) > 0 { // odd-sized writes, as a pipe delivers them
		n := min(len(stream), 7919)
		if _, err := o.Write([]byte(stream[:n])); err != nil {
			t.Fatal(err)
		}
		stream = stream[n:]
	}
	o.close()
	if len(spends) != 2 || spends[0] != (agent.Spend{Tokens: 110, Turns: 1}) || spends[1] != (agent.Spend{Tokens: 215, Turns: 1}) {
		t.Fatalf("live spends = %+v, want 110/1 then 215/1", spends)
	}
	if len(rows) != 2 || rows[1] != (exoUsageTotals{In: 200, Out: 15, CacheRead: 160}) {
		t.Fatalf("llm_usage rows = %+v", rows)
	}
	res := o.final()
	if res == nil || res.Reason != "Completed" || res.Turns != 2 {
		t.Fatalf("result = %+v", res)
	}
	// The result agrees with the stream: nothing more to meter.
	m.finish(exoUsageTotals{In: 300, Out: 25, CacheRead: 200}, res.Turns)
	if len(spends) != 3 || spends[2] != (agent.Spend{}) || len(rows) != 2 {
		t.Fatalf("finish metered %+v / rows %d, want nothing new", spends[2:], len(rows))
	}
	if got, turns := m.metered(); got.tokens() != 325 || turns != 2 {
		t.Fatalf("metered %d tokens / %d turns, want 325 / 2", got.tokens(), turns)
	}
}

// TestExoMeterFinishReconciles: what the stream did not report is metered from
// the final object; a run that streamed nothing counts at least one turn.
func TestExoMeterFinishReconciles(t *testing.T) {
	var got agent.Spend
	m := &exoMeter{record: func(s agent.Spend) { got.Tokens += s.Tokens; got.Turns += s.Turns }}
	m.observe(exoUsageTotals{In: 100, Out: 10})
	m.finish(exoUsageTotals{In: 500, Out: 50}, 4) // a subagent's usage and two unreported turns
	if got != (agent.Spend{Tokens: 550, Turns: 4}) {
		t.Fatalf("metered %+v, want 550 tokens / 4 turns", got)
	}
	got = agent.Spend{}
	one := &exoMeter{record: func(s agent.Spend) { got.Tokens += s.Tokens; got.Turns += s.Turns }}
	one.finish(exoUsageTotals{In: 7, Out: 3}, 0)
	if got != (agent.Spend{Tokens: 10, Turns: 1}) {
		t.Fatalf("one-shot run metered %+v, want 10 tokens / 1 turn", got)
	}
}

func TestExoArgsStreamJSON(t *testing.T) {
	args := strings.Join(exoArgs("p", "/cfg", "pentest", 40, 0, 60e9, nil), " ")
	if !strings.Contains(args, "--output-format stream-json") {
		t.Fatalf("exo must stream its usage: %s", args)
	}
}

// TestExoModelFromConfigForwardsLimits: the profile's output cap and context
// window reach exo, as they reach the Go agents.
func TestExoModelFromConfigForwardsLimits(t *testing.T) {
	args, _ := exoModelFromConfig(agent.Config{BaseURL: "http://m/v1", Model: "qwen", MaxTokens: 8192, ContextWindowK: 256})
	s := strings.Join(args, " ")
	for _, want := range []string{"--model qwen", "--max-tokens 8192", "--context-window 256000"} {
		if !strings.Contains(s, want) {
			t.Errorf("exo args %q lack %q", s, want)
		}
	}
	if exoModelName(args) != "qwen" {
		t.Errorf("exoModelName = %q", exoModelName(args))
	}
	args, _ = exoModelFromConfig(agent.Config{Model: "qwen"})
	if s := strings.Join(args, " "); strings.Contains(s, "--max-tokens") || strings.Contains(s, "--context-window") {
		t.Errorf("unset limits must not be sent: %s", s)
	}
}

func TestExoProcessRan(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "x")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command(bin).Run(); !exoProcessRan(err) {
		t.Errorf("a process that exited 3 ran: %v", err)
	}
	if err := exec.Command(filepath.Join(dir, "missing")).Run(); exoProcessRan(err) {
		t.Errorf("a missing binary never ran: %v", err)
	}
}

package agent

import (
	"context"
	"testing"

	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/llm"
)

type stopRecorder struct {
	called bool
}

func (s *stopRecorder) PreToolUse(context.Context, string, []byte) (bool, string, []byte) {
	return false, "", nil
}
func (s *stopRecorder) PostToolUse(context.Context, string, []byte, []byte, bool) {}
func (s *stopRecorder) Stop(context.Context, []llm.Message) (bool, []string, string) {
	s.called = true
	return false, nil, ""
}

func asst(blocks ...llm.ContentBlock) llm.Message {
	return llm.Message{Role: llm.RoleAssistant, Content: blocks}
}

func TestNeedsEmptyReplyNudge(t *testing.T) {
	user := llm.UserText("scan the host")
	cases := []struct {
		name string
		msgs []llm.Message
		want bool
	}{
		{"no content", []llm.Message{user, asst()}, true},
		{"whitespace", []llm.Message{user, asst(llm.TextBlock(" \n\t"))}, true},
		{"thinking only", []llm.Message{user, asst(llm.ContentBlock{Type: llm.BlockThinking, Thinking: "hmm"})}, true},
		{"text", []llm.Message{user, asst(llm.TextBlock("done"))}, false},
		{"tool call", []llm.Message{user, asst(llm.ContentBlock{Type: llm.BlockToolUse, ID: "a", Name: "Bash"})}, false},
		{"after a nudge", []llm.Message{user, asst(), llm.UserText(emptyReplyNudge), asst()}, false},
		{"last is user", []llm.Message{user}, false},
		{"empty history", nil, false},
	}
	for _, c := range cases {
		if got := needsEmptyReplyNudge(c.msgs); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestEmptyReplyHooksStop(t *testing.T) {
	inner := &stopRecorder{}
	h := withEmptyReplyNudge(inner)
	prevent, blocking, _ := h.Stop(context.Background(), []llm.Message{llm.UserText("go"), asst()})
	if prevent || len(blocking) != 1 || blocking[0] != emptyReplyNudge || inner.called {
		t.Fatalf("empty reply: prevent=%v blocking=%v inner=%v", prevent, blocking, inner.called)
	}
	_, blocking, _ = h.Stop(context.Background(), []llm.Message{llm.UserText("go"), asst(llm.TextBlock("ok"))})
	if len(blocking) != 0 || !inner.called {
		t.Fatalf("real reply: blocking=%v inner=%v", blocking, inner.called)
	}
	// nil inner hooks are fine.
	if _, b, _ := withEmptyReplyNudge(nil).Stop(context.Background(), []llm.Message{asst(llm.TextBlock("ok"))}); len(b) != 0 {
		t.Fatal("nil inner")
	}
	t.Setenv("ARTEX_EMPTY_REPLY_NUDGE", "off")
	if withEmptyReplyNudge(inner) != inner {
		t.Fatal("nudge on while off")
	}
}

func TestEmptyReplyNudgeSessionRun(t *testing.T) {
	empty := func(llm.CompletionRequest) (llm.Message, string) {
		return llm.Message{Role: llm.RoleAssistant}, "end_turn"
	}
	run := func(steps ...scriptedStep) (string, int) {
		prov := &scriptedAdversarialProvider{steps: steps}
		s := newSession(agentcore.Options{Provider: prov, MaxTurns: 5, NonStreaming: true})
		defer s.Close()
		text, _, err := captureRunSession(context.Background(), s, "go", nil)
		if err != nil {
			t.Fatal(err)
		}
		return text, len(prov.reqs)
	}
	// One empty reply: nudged, then the real answer.
	text, reqs := run(empty, func(req llm.CompletionRequest) (llm.Message, string) {
		if last := req.Messages[len(req.Messages)-1]; last.Text() != emptyReplyNudge {
			t.Errorf("second request does not end with the nudge: %q", last.Text())
		}
		return textMsg("final answer")
	})
	if text != "final answer" || reqs != 2 {
		t.Fatalf("text=%q reqs=%d", text, reqs)
	}
	// Two empty replies: the second ends the run.
	if text, reqs := run(empty, empty); text != "" || reqs != 2 {
		t.Fatalf("text=%q reqs=%d", text, reqs)
	}
}

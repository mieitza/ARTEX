package agent

import (
	"context"
	"os"
	"strings"

	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
)

// Empty-reply nudge (ported from exo).
//
// A final answer with no tool call and no text (nothing, whitespace, or
// reasoning only) is not taken as the end of a run: the model is told that its
// reply was empty and to continue or give its final answer. It is given at most
// once in a row: Norma does not run the Stop hooks again until a tool turn has
// happened, and a reply that follows the nudge is never nudged again, so a
// second empty answer ends the run as before. Norma runs no Stop hook during
// the wrap-up (settlement) phase, so the wrap-up is never nudged.
//
// ARTEX_EMPTY_REPLY_NUDGE=0|false|off|no turns it off.

const emptyReplyNudge = "Your last reply was empty: it had no text and no tool call. " +
	"Continue the work with a tool call, or give your final answer now."

func emptyReplyNudgeEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ARTEX_EMPTY_REPLY_NUDGE"))) {
	case "0", "false", "off", "no":
		return false
	}
	return true
}

// withEmptyReplyNudge wraps hooks (which may be nil) so an empty final reply
// is nudged once before the inner Stop hooks run.
func withEmptyReplyNudge(hooks harness.HookRunner) harness.HookRunner {
	if !emptyReplyNudgeEnabled() {
		return hooks
	}
	return emptyReplyHooks{inner: hooks}
}

type emptyReplyHooks struct{ inner harness.HookRunner }

func (h emptyReplyHooks) PreToolUse(ctx context.Context, name string, input []byte) (bool, string, []byte) {
	if h.inner != nil {
		return h.inner.PreToolUse(ctx, name, input)
	}
	return false, "", nil
}

func (h emptyReplyHooks) PostToolUse(ctx context.Context, name string, input, result []byte, isErr bool) {
	if h.inner != nil {
		h.inner.PostToolUse(ctx, name, input, result, isErr)
	}
}

func (h emptyReplyHooks) Stop(ctx context.Context, messages []llm.Message) (bool, []string, string) {
	if needsEmptyReplyNudge(messages) {
		return false, []string{emptyReplyNudge}, ""
	}
	if h.inner != nil {
		return h.inner.Stop(ctx, messages)
	}
	return false, nil, ""
}

// needsEmptyReplyNudge reports whether the last message is an empty assistant
// reply that does not itself answer a nudge.
func needsEmptyReplyNudge(messages []llm.Message) bool {
	n := len(messages)
	if n == 0 {
		return false
	}
	last := messages[n-1]
	if last.Role != llm.RoleAssistant || len(last.ToolUses()) > 0 || strings.TrimSpace(last.Text()) != "" {
		return false
	}
	if n >= 2 {
		prev := messages[n-2]
		if prev.Role == llm.RoleUser && strings.TrimSpace(prev.Text()) == emptyReplyNudge {
			return false
		}
	}
	return true
}

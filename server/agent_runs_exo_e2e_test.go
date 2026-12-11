package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
)

// TestAgentRunRealExo runs the real exo binary (ARTEX_EXO_E2E_BIN) as the worker
// runtime against a scripted OpenAI-compatible model: it calls
// get_intent_context, then record_fact, then answers. It checks that exo
// reaches ARTEX's tools over MCP under the engine's exact command line.
// Skipped unless ARTEX_EXO_E2E_BIN names an exo build.
func TestAgentRunRealExo(t *testing.T) {
	bin := os.Getenv("ARTEX_EXO_E2E_BIN")
	if bin == "" {
		t.Skip("ARTEX_EXO_E2E_BIN not set")
	}
	t.Setenv("ARTEX_UNTRUSTED_BOUNDARY", "")
	env := newAgentRunEnv(t)
	intentID := env.addIntent("Grab the SSH banner of example.test")

	var mu sync.Mutex
	var reqs []map[string]any
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.NotFound(w, r) // e.g. exo's /models probe for the context window
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		reqs = append(reqs, req)
		n := len(reqs)
		mu.Unlock()
		var delta map[string]any
		finish := "tool_calls"
		switch n {
		case 1:
			delta = toolCallDelta("c1", "get_intent_context", `{}`)
		case 2:
			delta = toolCallDelta("c2", "record_fact", fmt.Sprintf(`{"intent_id":%d,"summary":"exo saw the banner","detail":"nc example.test 22","evidence":"SSH-2.0-OpenSSH_9.6","confidence":"observed","source":"target_response"}`, intentID))
		default:
			delta = map[string]any{"role": "assistant", "content": "Recorded the SSH banner."}
			finish = "stop"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		chunk := func(v map[string]any) {
			b, _ := json.Marshal(v)
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		chunk(map[string]any{"id": "x", "object": "chat.completion.chunk", "model": "mock-model", "choices": []any{map[string]any{"index": 0, "delta": delta}}})
		chunk(map[string]any{"id": "x", "object": "chat.completion.chunk", "model": "mock-model", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finish}}, "usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 10, "total_tokens": 110}})
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer model.Close()

	t.Setenv("ARTEX_WORKER_RUNTIME", "exo")
	t.Setenv("ARTEX_EXO_BIN", bin)
	t.Setenv("ARTEX_EXO_ARGS", "--provider openai --base-url "+model.URL+"/v1 --model mock-model")
	t.Setenv("OPENAI_API_KEY", "sk-test")
	env.s.engine.SetMCPListenAddr(env.srv.Listener.Addr().String())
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

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) < 3 {
		t.Fatalf("model saw %d requests", len(reqs))
	}
	tools, _ := reqs[0]["tools"].([]any)
	var names []string
	for _, tl := range tools {
		f, _ := tl.(map[string]any)["function"].(map[string]any)
		names = append(names, fmt.Sprint(f["name"]))
	}
	joined := " " + strings.Join(names, " ") + " "
	for _, want := range []string{"get_intent_context", "record_fact", "Bash", "Read"} {
		if !strings.Contains(joined, " "+want+" ") {
			t.Fatalf("exo offered %v, missing %s", names, want)
		}
	}
	for _, bad := range []string{"mcp__artex__", " Edit "} {
		if strings.Contains(joined, bad) {
			t.Fatalf("exo offered %v (has %q)", names, bad)
		}
	}
	// The record_fact result came back to the model without an error.
	msgs, _ := reqs[2]["messages"].([]any)
	last, _ := msgs[len(msgs)-1].(map[string]any)
	if last["role"] != "tool" || strings.Contains(fmt.Sprint(last["content"]), "denied") {
		t.Fatalf("record_fact result: %v", last)
	}
	n, _ := env.task.Store.GetNode(intentID)
	if n.State != "done" {
		t.Fatalf("intent state %q", n.State)
	}
}

func toolCallDelta(id, name, args string) map[string]any {
	return map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
		"index": 0, "id": id, "type": "function", "function": map[string]any{"name": name, "arguments": args},
	}}}
}

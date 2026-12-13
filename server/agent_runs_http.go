package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// HTTP side of agent runs (docs/artex-agent-runs.md): the operator API under
// /api and the per-run MCP endpoint /mcp/runs/{run_id}.

// --- operator API ---

type createAgentRunReq struct {
	Role       string `json:"role"`
	IntentID   int64  `json:"intent_id"`
	TTLSeconds int64  `json:"ttl_seconds"`
}

// POST /api/tasks/{id}/agent-runs
func (s *Server) createAgentRun(w http.ResponseWriter, r *http.Request) {
	t, ok := s.m.Task(r.PathValue("id"))
	if !ok {
		writeErr(w, 404, "task not found")
		return
	}
	var req createAgentRunReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, 400, "invalid JSON body")
		return
	}
	if req.Role == "" {
		req.Role = "worker"
	}
	if req.Role != "worker" {
		writeErr(w, 400, "role must be worker")
		return
	}
	ttl := agentRunDefaultTTL
	if req.TTLSeconds < 0 || time.Duration(req.TTLSeconds)*time.Second > agentRunMaxTTL {
		writeErr(w, 400, "ttl_seconds must be between 1 and 86400")
		return
	}
	if req.TTLSeconds > 0 {
		ttl = time.Duration(req.TTLSeconds) * time.Second
	}
	createdBy := s.approver(r)
	if createdBy == "" {
		createdBy = "operator"
	}
	run, token, err := s.engine.startOperatorRun(s.ctx, t, req.IntentID, ttl, createdBy)
	switch {
	case err == nil:
	case errors.Is(err, db.ErrIntentStateConflict):
		writeErr(w, 409, err.Error())
		return
	case errors.Is(err, errAgentRunNoIntent):
		writeErr(w, 404, err.Error())
		return
	case errors.Is(err, errAgentRunNoWorker):
		writeErr(w, 503, err.Error())
		return
	default:
		log.Printf("[agent-run] task %s create failed: %v", t.ID, err)
		writeErr(w, 500, "agent run could not be created")
		return
	}
	writeJSON(w, 201, map[string]any{
		"run_id":     run.ID,
		"mcp_url":    requestBaseURL(r) + "/mcp/runs/" + run.ID,
		"token":      token,
		"expires_at": run.ExpiresAt.UTC().Format(time.RFC3339),
		"intent_id":  run.IntentID,
		"task_id":    run.TaskID,
	})
}

// requestBaseURL is the panel URL the operator reached this server at.
func requestBaseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// GET /api/tasks/{id}/agent-runs
func (s *Server) listAgentRuns(w http.ResponseWriter, r *http.Request) {
	t, ok := s.m.Task(r.PathValue("id"))
	if !ok {
		writeErr(w, 404, "task not found")
		return
	}
	taskID, _ := strconv.ParseInt(t.ID, 10, 64)
	runs, err := s.m.pg.ListAgentRuns(r.Context(), taskID, 0)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, runs)
}

// DELETE /api/agent-runs/{run_id}
func (s *Server) deleteAgentRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("run_id")
	if _, err := s.m.pg.GetAgentRun(r.Context(), id); errors.Is(err, db.ErrAgentRunNotFound) {
		writeErr(w, 404, "agent run not found")
		return
	} else if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	if err := s.engine.endAgentRun(ctx, id); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- MCP endpoint ---

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

var mcpProtocolVersions = map[string]bool{"2025-11-25": true, "2025-06-18": true, "2025-03-26": true}

const mcpDefaultProtocolVersion = "2025-06-18"

func mcpHTTPError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

// mcpRun serves /mcp/runs/{run_id}: Streamable HTTP, one JSON-RPC request per
// POST, answered as application/json. Auth is the run token only.
func (s *Server) mcpRun(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		mcpHTTPError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	token := bearerToken(r)
	if token == "" {
		w.Header().Set("WWW-Authenticate", "Bearer")
		mcpHTTPError(w, http.StatusUnauthorized, "missing run token")
		return
	}
	if s.m.pg == nil {
		mcpHTTPError(w, http.StatusServiceUnavailable, "agent runs need PostgreSQL")
		return
	}
	run, err := s.m.pg.AuthenticateAgentRun(r.Context(), r.PathValue("run_id"), token)
	switch {
	case err == nil:
	case errors.Is(err, db.ErrAgentRunNotFound):
		mcpHTTPError(w, http.StatusNotFound, "unknown run")
		return
	case errors.Is(err, db.ErrAgentRunBadToken):
		w.Header().Set("WWW-Authenticate", "Bearer")
		mcpHTTPError(w, http.StatusUnauthorized, "invalid run token")
		return
	case errors.Is(err, db.ErrAgentRunEnded):
		mcpHTTPError(w, http.StatusGone, "run ended")
		return
	default:
		log.Printf("[agent-run] auth failed: %v", err)
		mcpHTTPError(w, http.StatusInternalServerError, "run lookup failed")
		return
	}
	rt := s.engine.agentRun(run.ID)
	if rt == nil {
		// The row is open but no runtime serves it (it ended a moment ago).
		mcpHTTPError(w, http.StatusGone, "run ended")
		return
	}
	var req jsonRPCRequest
	body, err := io.ReadAll(r.Body)
	if err != nil {
		mcpHTTPError(w, http.StatusBadRequest, "cannot read body")
		return
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Method == "" {
		writeJSON(w, 200, map[string]any{"jsonrpc": "2.0", "id": nil, "error": jsonRPCError{Code: -32700, Message: "parse error: one JSON-RPC request object per POST"}})
		return
	}
	if len(req.ID) == 0 || string(req.ID) == "null" {
		w.WriteHeader(http.StatusAccepted) // a notification: nothing to answer
		return
	}
	reply := func(result any) {
		writeJSON(w, 200, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		version := mcpDefaultProtocolVersion
		if mcpProtocolVersions[p.ProtocolVersion] {
			version = p.ProtocolVersion
		}
		w.Header().Set("Mcp-Session-Id", run.ID)
		reply(map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "artex", "version": BuildVersion},
			"instructions":    agentRunInstructions(run),
		})
	case "ping":
		reply(map[string]any{})
	case "tools/list":
		reply(map[string]any{"tools": mcpToolList(rt)})
	case "tools/call":
		reply(s.mcpToolCall(r.Context(), rt, req))
	default:
		writeJSON(w, 200, map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": jsonRPCError{Code: -32601, Message: "method not found: " + req.Method}})
	}
}

// agentRunInstructions is initialize.instructions: the untrusted-output note
// (when the boundary is on) and the run's identity.
func agentRunInstructions(run *db.AgentRun) string {
	var id string
	switch run.Role {
	case "planner":
		id = fmt.Sprintf("ARTEX planning round %s: task %d. The prompt carries this round's situation; review it, then plan.", run.ID, run.TaskID)
	default: // worker
		id = fmt.Sprintf("ARTEX run %s: task %d, intent %d. Call get_intent_context first.", run.ID, run.TaskID, run.IntentID)
	}
	if !agent.UntrustedBoundaryEnabled() {
		return id
	}
	return agent.UntrustedOutputNote + "\n\n" + id
}

func mcpToolList(rt *agentRunRuntime) []map[string]any {
	tools := rt.kit.Tools()
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		desc := t.Description()
		if p := t.Prompt(); p != "" {
			desc += "\n\n" + p
		}
		schema := t.InputSchema()
		if schema == nil {
			schema = map[string]any{"type": "object"}
		}
		entry := map[string]any{"name": t.Name(), "description": desc, "inputSchema": schema}
		if t.IsReadOnly(json.RawMessage(`{}`)) {
			entry["annotations"] = map[string]any{"readOnlyHint": true}
		}
		out = append(out, entry)
	}
	return out
}

// mcpToolUseID is the JSON-RPC id as a ToolUseID: a string id unquoted.
func mcpToolUseID(id json.RawMessage) string {
	var s string
	if json.Unmarshal(id, &s) == nil {
		return s
	}
	return string(id)
}

func (s *Server) mcpToolCall(reqCtx context.Context, rt *agentRunRuntime, req jsonRPCRequest) map[string]any {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	result := func(texts []string, isErr bool) map[string]any {
		content := make([]map[string]any, 0, len(texts))
		for _, t := range texts {
			content = append(content, map[string]any{"type": "text", "text": t})
		}
		return map[string]any{"content": content, "isError": isErr}
	}
	if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
		return result([]string{"Error: tools/call needs params.name"}, true)
	}
	known := false
	for _, t := range rt.kit.Tools() {
		if t.Name() == p.Name {
			known = true
			break
		}
	}
	if !known {
		return result([]string{fmt.Sprintf("Error: unknown tool %q", p.Name)}, true)
	}
	args := p.Arguments
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage(`{}`)
	}
	useID := mcpToolUseID(req.ID)
	// The call lives in the run context (task, scope, sandbox, hooks' values)
	// and also ends when the client goes away.
	ctx, cancel := context.WithCancel(rt.ctx)
	defer cancel()
	stop := context.AfterFunc(reqCtx, cancel)
	defer stop()
	in := string(args)
	rt.trace.Start(useID, p.Name, args)
	rt.emit(db.Activity{Kind: "tool_use", Tool: p.Name, ToolUseID: useID, Summary: p.Name + " " + firstLineOf(in), Detail: in})
	res := rt.kit.Call(ctx, rt.hooks, p.Name, args, useID)
	out := strings.Join(res.Texts, "\n")
	rt.trace.Complete(useID, out, res.IsError)
	rt.emit(db.Activity{Kind: "tool_result", Tool: p.Name, ToolUseID: useID, IsError: res.IsError, Summary: firstLineOf(out), Detail: out})
	return result(res.Texts, res.IsError)
}

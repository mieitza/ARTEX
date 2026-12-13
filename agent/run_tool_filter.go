package agent

import (
	"sync"

	actool "github.com/Autumn-27/norma/tool"
)

// RunToolFilterFunc drops the tools an agent is not allowed to use from an
// agent-run kit's tool list: the ones the tools table has disabled globally or
// unbound from this agent. It applies the SAME enable/binding filter the Go
// agents apply through ToolResolve (server/assembly.go), so a tool an operator
// disables is hidden from the /mcp/runs/{id} endpoint's tools/list and refused
// on call — just as it is for the in-process agents. Unlike ToolResolve it does
// NOT re-decorate descriptions/schemas from the DB, so the kit keeps serving the
// (trimmed) code schemas. nil (no server wired — e.g. unit tests) = no filtering.
type RunToolFilterFunc func(agentKey string, tools []actool.CoreTool) []actool.CoreTool

// Guarded like toolResolve: wiring can run while runs assemble their kits.
var (
	runToolFilterMu sync.RWMutex
	runToolFilter   RunToolFilterFunc
)

// SetRunToolFilter installs (or, with nil, removes) the agent-run tool filter.
// The server wires it from the tools table; see server/assembly.go.
func SetRunToolFilter(f RunToolFilterFunc) {
	runToolFilterMu.Lock()
	runToolFilter = f
	runToolFilterMu.Unlock()
}

// RunToolFilter returns the installed agent-run tool filter, or nil when none is set.
func RunToolFilter() RunToolFilterFunc {
	runToolFilterMu.RLock()
	defer runToolFilterMu.RUnlock()
	return runToolFilter
}

// filterRunTools applies the installed RunToolFilter to an agent-run kit's base
// tool list. It is the one shared code path both the worker and planner
// RunToolKit use, so the tools-table disable/binding filter reaches both roles
// identically. No filter installed → the list is returned unchanged.
func filterRunTools(agentKey string, tools []actool.CoreTool) []actool.CoreTool {
	if f := RunToolFilter(); f != nil {
		return f(agentKey, tools)
	}
	return tools
}

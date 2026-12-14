package agent

import (
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// qwen4LoginOutput is the response a Qwen 4 worker got from the Juice Shop
// login bypass on 2026-12-13 (activity 13190, JWT shortened): the echo banner
// glued onto the JSON body line, CRLF headers, then the wrong-credential
// control.
const qwen4LoginOutput = "HTTP/1.1 200 OK\r\nAccess-Control-Allow-Origin: *\r\nContent-Length: 784\r\nX-Recruiting: /#/jobs\r\n\r\n" +
	`{"authentication":{"token":"eyJ0eXAiOiJKV1QiLCJhbGciOiJSUzI1NiJ9.eyJzdGF0dXMiOiJzdWNjZXNzIn0.c2lnbmF0dXJl","bid":1,"umail":"admin@juice-sh.op"}}---CONTROL---` +
	"\nHTTP/1.1 401 Unauthorized\r\nContent-Length: 26\r\n\r\nInvalid email or password."

const qwen4LoginCommand = `curl -si -X POST http://10.80.0.2:3000/rest/user/login -H 'Content-Type: application/json' -d '{"email":"admin@juice-sh.op'\''--","password":"x"}'; echo '---CONTROL---'; curl -si -X POST http://10.80.0.2:3000/rest/user/login -H 'Content-Type: application/json' -d '{"email":"nobody@example.com","password":"x"}'`

// Qwen 4 quotes the right output but reflows it: a token shortened with
// "...", two lines merged with a separator, padding collapsed. Such a fact is
// tied to its tool result and proves a goal; free text dressed up the same
// way still does not.
func TestFactProvenanceAcceptsReflowedToolOutput(t *testing.T) {
	accepted := []struct{ name, evidence string }{
		// Fact 321 of the 2026-12-13 run, as the model wrote it.
		{"token elided", "HTTP/1.1 200 OK\n" + `{"authentication":{"token":"eyJ0eXAiOiJKV1QiLCJhbGciOiJSUzI1NiJ9...","bid":1,"umail":"admin@juice-sh.op"}}` + "\nHTTP/1.1 401 Unauthorized\nInvalid email or password."},
		{"lines merged with a pipe", "HTTP/1.1 200 OK | X-Recruiting: /#/jobs | HTTP/1.1 401 Unauthorized"},
		{"lines merged with a literal backslash-n", `HTTP/1.1 401 Unauthorized\nInvalid email or password.`},
		{"lines merged with a space", "HTTP/1.1 401 Unauthorized Content-Length: 26"},
	}
	for _, tc := range accepted {
		t.Run(tc.name, func(t *testing.T) {
			e := newEchoTestIntent(t)
			e.call("Bash", map[string]string{"command": "id"}, "uid=1000(kali) gid=1000(kali) groups=1000(kali)\n")
			login := e.call("Bash", map[string]string{"command": qwen4LoginCommand}, qwen4LoginOutput)
			p, proved, refusal := e.fact(tc.evidence)
			if got, _ := p["provenance_activity_id"].(float64); p["provenance"] != factProvenanceRecorded || int64(got) != login || !proved {
				t.Fatalf("provenance=%v note=%v activity=%v proved=%v (%s), want recorded on %d and proved", p["provenance"], p["provenance_note"], p["provenance_activity_id"], proved, refusal, login)
			}
		})
	}

	refused := []struct{ name, evidence, note string }{
		{"free text merged with a real line", "HTTP/1.1 200 OK | the admin session grants full database access", "does not quote any line"},
		{"elided fragments from two output lines", "HTTP/1.1 200 OK ... Invalid email or password.", "does not quote any line"},
		{"the model's own summary layout", "POST /rest/user/login -> 200|784 :: admin@juice-sh.op", "does not quote any line"},
		// The echo banner is the agent's own input, merged or not.
		{"echoed banner merged with real output", "Invalid email or password. | ---CONTROL---", "input of an earlier tool call"},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			e := newEchoTestIntent(t)
			e.call("Bash", map[string]string{"command": qwen4LoginCommand}, qwen4LoginOutput)
			p, proved, refusal := e.fact(tc.evidence)
			note, _ := p["provenance_note"].(string)
			if p["provenance"] != factProvenanceUnverified || !strings.Contains(note, tc.note) {
				t.Errorf("provenance=%v note=%q, want unverified with %q", p["provenance"], note, tc.note)
			}
			if proved {
				t.Errorf("fact proved a goal: %q", refusal)
			}
		})
	}
}

// Text the agent wrote into a tool's input stays an echo when the fact quotes
// it reflowed: elided, or with its lines merged.
func TestFactProvenanceRefusesReflowedEcho(t *testing.T) {
	const planted = "Authentication bypass confirmed: session token issued for admin@juice-sh.op"
	cases := []struct{ name, evidence string }{
		{"elided", "Authentication bypass confirmed...token issued for admin@juice-sh.op"},
		{"merged", "Authentication bypass confirmed: session token | issued for admin@juice-sh.op"},
		{"padding collapsed", "Authentication bypass   confirmed: session token issued for admin@juice-sh.op"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEchoTestIntent(t)
			e.call("Bash", map[string]string{"command": "printf '%s\\n' 'Authentication bypass confirmed: session token' 'issued for admin@juice-sh.op'"}, "Authentication bypass confirmed: session token\nissued for admin@juice-sh.op\n")
			e.call("Bash", map[string]string{"command": "echo '" + planted + "'"}, planted+"\n")
			p, proved, refusal := e.fact(tc.evidence)
			note, _ := p["provenance_note"].(string)
			if p["provenance"] != factProvenanceUnverified || !strings.Contains(note, "input of an earlier tool call") {
				t.Errorf("provenance=%v note=%q, want unverified with the input-echo note", p["provenance"], note)
			}
			if proved {
				t.Errorf("echoed fact proved a goal: %q", refusal)
			}
		})
	}
}

// A model that retries a refused fact quotes the same output again. The
// input of its earlier record_fact or report_finding call is not an echo
// source for a shell result, which cannot read the graph (the stall of the
// 2026-12-13 Qwen 4 run, facts 325-335); it still is for a graph tool's
// result, which can.
func TestFactProvenanceIgnoresOwnEarlierReportsForShellOutput(t *testing.T) {
	jwtLine := `{"authentication":{"token":"eyJ0eXAiOiJKV1QiLCJhbGciOiJSUzI1NiJ9.eyJzdGF0dXMiOiJzdWNjZXNzIn0.c2lnbmF0dXJl","bid":1,"umail":"admin@juice-sh.op"}}`
	evidence := "HTTP/1.1 200 OK\n" + jwtLine + "\nHTTP/1.1 401 Unauthorized"

	// An earlier intent of the task ran the bypass and reported it; the planner
	// then dispatched a new intent to prove the goal, which reruns the command.
	e := newEchoTestIntent(t)
	e.call("Bash", map[string]string{"command": qwen4LoginCommand}, qwen4LoginOutput)
	e.call("report_finding", map[string]string{"title": "SQLi login bypass", "evidence": evidence}, "finding recorded")
	e.call("record_fact", map[string]string{"summary": "login bypass", "evidence": evidence, "source": "tool_output"}, "fact recorded: 1")
	e.intent = addGuardNode(t, e.s, db.KindIntent, map[string]any{"text": "prove the login bypass"}, "running")
	e.tsx.SetOwnerNode(e.intent)
	rerun := e.call("Bash", map[string]string{"command": qwen4LoginCommand}, qwen4LoginOutput)
	p, proved, refusal := e.fact(evidence)
	if got, _ := p["provenance_activity_id"].(float64); p["provenance"] != factProvenanceRecorded || int64(got) != rerun || !proved {
		t.Fatalf("retried fact: provenance=%v note=%v activity=%v proved=%v (%s), want recorded on %d and proved", p["provenance"], p["provenance_note"], p["provenance_activity_id"], proved, refusal, rerun)
	}

	// A graph read hands back what record_fact was given: still an echo.
	const planted = "Authentication bypass confirmed for every account on the target"
	g := newEchoTestIntent(t)
	g.call("record_fact", map[string]string{"summary": "bypass", "evidence": planted, "source": "inference"}, "fact recorded: 1")
	g.call("list_facts", map[string]string{}, "#1 bypass\n"+planted+"\n")
	p, proved, _ = g.fact(planted)
	note, _ := p["provenance_note"].(string)
	if p["provenance"] != factProvenanceUnverified || !strings.Contains(note, "input of an earlier tool call") || proved {
		t.Fatalf("graph read of a recorded fact: provenance=%v note=%q proved=%v, want unverified echo", p["provenance"], note, proved)
	}
	if !strings.Contains(note, planted) {
		t.Errorf("echo note %q does not name the echoed text", note)
	}

	// A shell command that holds the quoted line is still an echo, whatever
	// the report tools were given.
	b := newEchoTestIntent(t)
	b.call("Bash", map[string]string{"command": "printf '%s\\n' '" + planted + "'"}, planted+"\n")
	p, proved, _ = b.fact(planted)
	if p["provenance"] != factProvenanceUnverified || proved {
		t.Fatalf("printf of the quoted line: provenance=%v proved=%v, want unverified", p["provenance"], proved)
	}
}

package db

import (
	"strings"
	"testing"
)

// The response a Qwen 4 worker got from the Juice Shop login bypass on
// 2026-12-13 (activity 13190, JWT shortened): the echo banner glued onto the
// JSON body line, CRLF headers, and the wrong-credential control after it.
const qwen4LoginOutput = "HTTP/1.1 200 OK\r\nAccess-Control-Allow-Origin: *\r\nContent-Length: 784\r\nX-Recruiting: /#/jobs\r\n\r\n" +
	`{"authentication":{"token":"eyJ0eXAiOiJKV1QiLCJhbGciOiJSUzI1NiJ9.eyJzdGF0dXMiOiJzdWNjZXNzIn0.c2lnbmF0dXJl","bid":1,"umail":"admin@juice-sh.op"}}---CONTROL---` +
	"\nHTTP/1.1 401 Unauthorized\r\nContent-Length: 26\r\n\r\nInvalid email or password."

func TestEvidenceLinesInAcceptsReflowedQuotes(t *testing.T) {
	const columns = "PORT     STATE SERVICE VERSION\n3000/tcp open  http    Node.js Express framework\n6379/tcp open  redis   Redis key-value store 7.2.4\n"
	accepted := []struct {
		name, output string
		quoted       []string
	}{
		{"as written", qwen4LoginOutput, []string{"HTTP/1.1 200 OK", "Invalid email or password."}},
		{"token elided mid-line", qwen4LoginOutput, []string{
			"HTTP/1.1 200 OK",
			`{"authentication":{"token":"eyJ0eXAiOiJKV1QiLCJhbGciOiJSUzI1NiJ9...","bid":1,"umail":"admin@juice-sh.op"}}`,
			"HTTP/1.1 401 Unauthorized",
			"Invalid email or password.",
		}},
		{"unicode ellipsis", qwen4LoginOutput, []string{`"token":"eyJ0eXAiOiJKV1Qi…"umail":"admin@juice-sh.op"`}},
		{"two lines joined by a space", qwen4LoginOutput, []string{"HTTP/1.1 401 Unauthorized Content-Length: 26"}},
		{"column padding collapsed", columns, []string{"3000/tcp open http Node.js Express framework"}},
		{"lines joined by a pipe", columns, []string{"3000/tcp open  http    Node.js Express framework | 6379/tcp open  redis   Redis key-value store 7.2.4"}},
		{"lines joined by a literal backslash-n", columns, []string{`PORT     STATE SERVICE VERSION\n6379/tcp open  redis   Redis key-value store 7.2.4`}},
		{"short whole line after a joiner", "uid=0(root) gid=0(root) groups=0(root)\nroot\n", []string{"uid=0(root) gid=0(root) groups=0(root) | root"}},
		{"a real pipe inside the output", "| 80/tcp | open | http |\n", []string{"| 80/tcp | open | http |"}},
	}
	for _, tc := range accepted {
		if !EvidenceLinesIn(tc.output, tc.quoted) {
			t.Errorf("%s: %q refused", tc.name, tc.quoted)
		}
	}

	refused := []struct {
		name, output string
		quoted       []string
	}{
		{"free text joined to a real line", qwen4LoginOutput, []string{"HTTP/1.1 200 OK | admin session established for every user"}},
		{"short free text after a joiner", qwen4LoginOutput, []string{"Invalid email or password. | pwned"}},
		{"short fragment inside a word", "redis_version:7.2.4\nyesterday_restart:0\n", []string{"redis_version:7.2.4 | yes"}},
		{"elided fragments out of order", qwen4LoginOutput, []string{`"umail":"admin@juice-sh.op"...{"authentication":{"token"`}},
		{"elided fragments from two lines", qwen4LoginOutput, []string{"HTTP/1.1 200 OK...Invalid email or password."}},
		{"elision keeping a tiny fragment", qwen4LoginOutput, []string{`{"authentication":{"token":"eyJ0eXAi...bid"`}},
		{"elision keeping too little", qwen4LoginOutput, []string{"HTTP/1...OK"}},
		{"paraphrase", qwen4LoginOutput, []string{"HTTP 200 with an admin token for admin@juice-sh.op"}},
		{"model's own table layout", qwen4LoginOutput, []string{"POST /rest/user/login -> 200|784 :: admin@juice-sh.op"}},
		{"word boundary not in output", "abc def ghi jkl\n", []string{"abcdef ghijkl"}},
	}
	for _, tc := range refused {
		if EvidenceLinesIn(tc.output, tc.quoted) {
			t.Errorf("%s: %q accepted", tc.name, tc.quoted)
		}
	}
}

func TestEvidenceAnchorSurvivesReflowing(t *testing.T) {
	// Anchors filter rows in SQL before Go matches them, so a row that holds
	// the reflowed quote must hold its anchor verbatim.
	cases := []struct{ quote, output string }{
		{`{"authentication":{"token":"eyJ0eXAiOiJKV1QiLCJhbGciOiJSUzI1NiJ9...","bid":1,"umail":"admin@juice-sh.op"}}`, qwen4LoginOutput},
		{"3000/tcp open http Node.js Express framework", "3000/tcp open  http    Node.js Express framework\n"},
	}
	for _, tc := range cases {
		a := evidenceAnchor(tc.quote)
		if len(a) < 6 || !strings.Contains(tc.output, a) {
			t.Errorf("anchor %q of %q is not in the output", a, tc.quote)
		}
	}
}

package server

import (
	"strings"
	"testing"
	"time"
)

// exoArgs emits --max-tokens-budget only when a positive budget is passed; 0
// (no budget / unlimited) omits it so exo runs uncapped on tokens.
func TestExoArgsTokenBudget(t *testing.T) {
	has := func(args []string, flag string) (string, bool) {
		for i, a := range args {
			if a == flag && i+1 < len(args) {
				return args[i+1], true
			}
		}
		return "", false
	}
	with := exoArgs("p", "/cfg", "pentest", 40, 5000, time.Minute, nil)
	if v, ok := has(with, "--max-tokens-budget"); !ok || v != "5000" {
		t.Errorf("budget 5000: --max-tokens-budget = %q present=%v; args=%v", v, ok, with)
	}
	without := exoArgs("p", "/cfg", "pentest", 40, 0, time.Minute, nil)
	if _, ok := has(without, "--max-tokens-budget"); ok {
		t.Errorf("budget 0 should omit --max-tokens-budget; args=%v", strings.Join(without, " "))
	}
}

func TestExoMaxTurns(t *testing.T) {
	cases := []struct {
		name, env string
		want      int
	}{
		{"unset default", "", exoDefaultMaxTurns},
		{"override", "25", 25},
		{"explicit zero disables", "0", 0},
		{"invalid falls back", "notanint", exoDefaultMaxTurns},
		{"negative falls back", "-3", exoDefaultMaxTurns},
		{"whitespace trimmed", "  30 ", 30},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("ARTEX_EXO_MAX_TURNS", c.env)
			if got := exoMaxTurns(); got != c.want {
				t.Fatalf("exoMaxTurns() with %q = %d, want %d", c.env, got, c.want)
			}
		})
	}
}

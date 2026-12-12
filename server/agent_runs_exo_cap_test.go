package server

import "testing"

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

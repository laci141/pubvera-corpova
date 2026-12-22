package main

import "testing"

func TestLLMWillRun(t *testing.T) {
	tests := []struct {
		name     string
		key      string
		endpoint string
		want     bool
	}{
		{"key on consensus", "k", "consensus", true},
		{"key on compare", "k", "compare", true},
		{"key on controversies", "k", "controversies", true},
		{"key on gaps", "k", "gaps", false},
		{"key on evidence", "k", "evidence", false},
		{"no key on consensus", "", "consensus", false},
		{"no key on gaps", "", "gaps", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := byok{provider: "anthropic", key: tc.key}
			if got := llmWillRun(b, tc.endpoint); got != tc.want {
				t.Errorf("llmWillRun(%+v, %q) = %v, want %v", b, tc.endpoint, got, tc.want)
			}
		})
	}
}

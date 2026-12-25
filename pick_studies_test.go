package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// pickCase builds a study list from "title|abstract" lines.
func pickCase(lines ...string) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(lines))
	for _, l := range lines {
		t, a, _ := strings.Cut(l, "|")
		b, _ := json.Marshal(map[string]string{"title": t, "abstract": a})
		out = append(out, b)
	}
	return out
}

func pickedTitles(t *testing.T, list []json.RawMessage) string {
	t.Helper()
	got := []string{}
	for _, raw := range list {
		var s struct{ Title string }
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatal(err)
		}
		got = append(got, s.Title)
	}
	return strings.Join(got, ",")
}

func TestPickStudiesForLLM(t *testing.T) {
	tests := []struct {
		name string
		list []json.RawMessage
		max  int
		want string
	}{
		{"short list untouched, repeats included", pickCase("A|", "B|x", "A|x"), 3, "A,B,A"},
		{"readable abstracts win over empty ones", pickCase("A|", "B|x", "C| ", "D|x"), 2, "B,D"},
		{"a source citation is not an abstract", pickCase("A|Source Citation Smith J. 2005", "B|SOURCE CITATION: Doe", "C|x", "D|x"), 2, "C,D"},
		{"free places go to studies without abstract, in relevance order", pickCase("A|", "B|", "C|x", "D|"), 3, "A,B,C"},
		{"a repeated title waits behind new studies", pickCase("Vitamin D|x", "VITAMIN-D|x", "B|x", "C|"), 3, "Vitamin D,B,C"},
		{"metaanalysis and meta-analysis are one title", pickCase("A Metaanalysis|x", "A Meta-analysis|x", "B|x"), 2, "A Metaanalysis,B"},
		{"the copy with the abstract keeps the place", pickCase("A|", "A|x", "B|"), 2, "A,B"},
		{"repeats still fill places nobody else needs", pickCase("A|x", "A|y", "A|z"), 2, "A,A"},
		{"untitled entries are not repeats of each other", pickCase("|x", "|y", "B|"), 2, ","},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := pickStudiesForLLM(tc.list, tc.max)
			if s := pickedTitles(t, got); s != tc.want {
				t.Errorf("picked %q, want %q", s, tc.want)
			}
			if tc.name == "the copy with the abstract keeps the place" && !strings.Contains(string(got[0]), `"abstract":"x"`) {
				t.Errorf("kept the copy without abstract: %s", got[0])
			}
		})
	}
	if got := pickStudiesForLLM([]json.RawMessage{[]byte(`1`), []byte(`{"title":"A","abstract":"x"}`), []byte(`null`)}, 1); string(got[0]) != `{"title":"A","abstract":"x"}` {
		t.Errorf("odd entries must count as studies without abstract, got %s", got[0])
	}
}

// TestCompactForLLMReadsLateStudiesWithAbstract is the live case of 2026-12-25
// in small: the readable studies rank behind the cap. llm_scope must keep
// reporting exactly the number that was sent, for both shapes.
func TestCompactForLLMReadsLateStudiesWithAbstract(t *testing.T) {
	build := func(n int) []byte {
		lines := []string{}
		for i := 0; i < n; i++ {
			a := ""
			if i >= n-5 {
				a = strings.Repeat("z", 1500)
			}
			lines = append(lines, fmt.Sprintf("Study %d|%s", i, a))
		}
		b, err := json.Marshal(map[string]any{"all_studies": pickCase(lines...)})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	raw := build(60)
	prompt := synthesisPrompt("consensus", []string{"c"}, raw)
	for i := 55; i < 60; i++ {
		if !strings.Contains(prompt, fmt.Sprintf(`"Study %d"`, i)) {
			t.Errorf("study %d has an abstract but is not in the prompt", i)
		}
	}
	if n, sc := llmStudyCount(raw), llmScopeFor(raw); n != maxStudiesForLLM || sc.Reviewed != n || sc.Available != 60 {
		t.Errorf("sent %d studies, scope %+v", n, sc)
	}
	cmp, _ := json.Marshal(map[string]json.RawMessage{"claim_a": build(60), "claim_b": build(60)})
	if p := synthesisPrompt("compare", []string{"a", "b"}, cmp); strings.Count(p, `"Study 59"`) != 2 {
		t.Error("compare: the late readable study must reach the LLM under both claims")
	}
}

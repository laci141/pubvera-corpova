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

// TestReadableAbstract uses the texts of the live run of 2026-12-25: the ones
// the AI set aside for having no results, and short ones it could use.
func TestReadableAbstract(t *testing.T) {
	tests := []struct {
		name, title, abstract string
		want                  bool
	}{
		{"empty", "A", " ", false},
		{"source citation", "A", "Source Citation Brugts JJ. BMJ. 2009;338:b2376. 19567909", false},
		{"bare reference", "A", "B Dawson-Hughes, SS Harris. Effect of calcium and vitamin D supplementation. N Engl J Med. 1997 Sep 4;337:670–6.", false},
		{"bare reference with issue", "A", "Moyer VA. Vitamin D and calcium supplementation to prevent fractures. Ann Intern Med. 2013; 158(9):691–696.", false},
		{"bare doi", "A", "The Back Letter: January 2015 - Volume 30 - Issue 1 - p 2 doi: 10.1097/01.BACK.0000459756.05135.53", false},
		{"title only", "New evidence in SBU report on vitamin D.", "[New evidence in SBU report on vitamin D]", false},
		{"retraction notice", "Vitamin D Reduces Falls", "[This retracts the article DOI: 10.2147/TCRM.S43811.].", false},
		{"retraction title", "Vitamin D Reduces Falls [Retraction]", "The editors retract the article.", false},
		{"expression of concern", "Vitamin D Reduces Falls [Expression of Concern]", strings.Repeat("Concerns were raised. ", 40), false},
		{"publisher page", "A", strings.Repeat("Mount Sinai Medical Center. Search for more papers by this author ", 20), false},
		{"affiliation only", "A", "Womack Army Medical Center, Fort Bragg, NC The corresponding author is Clint J Moore. The authors declare no conflicts of interest.", false},

		{"one sentence", "A", "The combination is more effective than vitamin D alone", true},
		{"title inside a longer text", "Vitamin D and falls", "Vitamin D and falls: the trial found no effect.", true},
		{"year inside a sentence", "A", "Trials up to 2013; 12 were pooled. Vitamin D alone did not reduce fractures.", true},
		{"reference first, results after", "A", "Dawson-Hughes B. N Engl J Med 1997 Sep 4; 337 : 670 –6. Fewer nonvertebral fractures occurred with treatment.", true},
		{"long abstract ending in a reference", "A", strings.Repeat("Fewer fractures occurred. ", 30) + "BMJ. 2009;338:b2376.", true},
		{"retracted paper itself", "RETRACTED: Vitamin D and falls", "Falls were reduced in the treated group.", true},
	}
	for _, tc := range tests {
		if got := readableAbstract(tc.title, tc.abstract); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// unscoredList is a study list with one work of each kind the CLI keeps out of
// the score. All have a readable abstract, so only the gate can hold them back.
func unscoredList() []json.RawMessage {
	return []json.RawMessage{
		[]byte(`{"title":"Study 1","abstract":"It reduced fractures."}`),
		[]byte(`{"title":"Retracted 1","abstract":"It reduced fractures.","retraction":"retracted-flagged"}`),
		[]byte(`{"title":"Notice 1","abstract":"The editors correct Table 2.","notice":"editorial-notice"}`),
		[]byte(`{"title":"Reply 1","abstract":"We thank the readers.","notice":"reader-reply"}`),
		[]byte(`{"title":"Study 2","abstract":"It did not reduce fractures.","retraction":"","notice":""}`),
	}
}

// Works kept out of the score are not evidence, so the LLM must not see them,
// also when the list is short enough not to be trimmed; llm_scope counts what
// was sent, and the client's JSON is not touched.
func TestUnscoredWorksDoNotReachLLM(t *testing.T) {
	one, _ := json.Marshal(map[string]any{"all_studies": unscoredList()})
	before := string(one)
	prompt := synthesisPrompt("consensus", []string{"c"}, one)
	for _, s := range []string{"Study 1", "Study 2"} {
		if !strings.Contains(prompt, `"`+s+`"`) {
			t.Errorf("%s is missing from the prompt", s)
		}
	}
	for _, s := range []string{"Retracted 1", "Notice 1", "Reply 1"} {
		if strings.Contains(prompt, s) {
			t.Errorf("%s was kept out of the score but reached the LLM", s)
		}
	}
	if string(one) != before {
		t.Error("the CLI JSON was changed")
	}
	if sc, n := llmScopeFor(one), llmStudyCount(one); sc.Available != 2 || sc.Reviewed != 2 || n != 2 {
		t.Errorf("scope %+v, sent %d, want 2 of 2", sc, n)
	}

	cmp, _ := json.Marshal(map[string]json.RawMessage{"claim_a": one, "claim_b": one})
	if p := synthesisPrompt("compare", []string{"a", "b"}, cmp); strings.Contains(p, "Notice 1") || strings.Count(p, `"Study 2"`) != 2 {
		t.Error("compare: the gate must hold for both claims")
	}
	if sc := llmScopeFor(cmp); sc.ClaimA.Available != 2 || sc.ClaimB.Available != 2 {
		t.Errorf("compare scope %+v %+v, want 2 each", sc.ClaimA, sc.ClaimB)
	}
}

func TestScoredStudiesKeepsOddEntries(t *testing.T) {
	got := scoredStudies([]json.RawMessage{[]byte(`1`), []byte(`null`), []byte(`{"notice":"x"}`)})
	if len(got) != 2 {
		t.Errorf("kept %d entries, want the 2 that carry no reason", len(got))
	}
}

// The MCP result names notices in the leading notice, counts them, and carries
// the reason on the study under notice_type, never under the name "notice".
func TestMCPNoticesExcluded(t *testing.T) {
	doc := `{"claim":"c","study_count":1,"retracted_excluded":1,"notices_excluded":2,"all_studies":[` +
		`{"title":"S"},{"title":"N","notice":"editorial-notice","notice_note":"why"}]}`
	text, _, err := mcpAssessText([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"notice":"` + mcpRetractedPrefix(1) + mcpNoticesPrefix(2) + mcpNoticeOK + `"`; !strings.HasPrefix(text, want) {
		t.Errorf("result starts with %.300q, want %q", text, want)
	}
	for _, want := range []string{`"notices_excluded":2`, `"notice_type":"editorial-notice","notice_note":"why"`} {
		if !strings.Contains(text, want) {
			t.Errorf("result lacks %s", want)
		}
	}
	if strings.Count(text, `"notice":`) != 1 || strings.Count(text, `"notice_type"`) != 1 {
		t.Errorf("notice must stay the leading field only, and an ordinary study carries no reason: %s", text)
	}
	plain, _, err := mcpAssessText([]byte(`{"claim":"c","study_count":1,"all_studies":[{"title":"S"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plain, "notices_excluded") || strings.Contains(plain, "📄") {
		t.Errorf("nothing was excluded, but the result says so: %s", plain)
	}
}

// compare_claims adds up the notices of both claims.
func TestMCPCompareCountsNoticesOfBothClaims(t *testing.T) {
	useMCPStub(t, `{"claim_a":{"claim":"a","notices_excluded":1,"all_studies":[{"title":"S"}]},"claim_b":{"claim":"b","notices_excluded":2,"all_studies":[{"title":"S"}]}}`, 0, "")
	cs := connectMCP(t, serveTest(t))
	_, notice, _ := callOK(t, cs, "compare_claims", map[string]any{"claim_a": "a", "claim_b": "b"})
	if want := mcpNoticesPrefix(3) + mcpNoticeOK; notice != want {
		t.Errorf("notice %q, want %q", notice, want)
	}
}

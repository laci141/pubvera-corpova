package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// bigWork is a study whose marshalled form is a little over titleBytes: the
// title is not clipped, so it sets the size.
func bigWork(i, titleBytes int, stance string) cliWork {
	w := fixtureWork(i, stance)
	w.Title = fmt.Sprintf("T%03d ", i) + strings.Repeat("x", titleBytes)
	return w
}

// T14: a result over the byte budget loses studies from the END until it
// fits; it says so with the cut notice and status cut, and stays valid JSON.
// compare_claims and check_controversy trim their two lists evenly.
func TestMCPBudgetCut(t *testing.T) {
	if mcpResultBudget != 80000 {
		t.Fatalf("mcpResultBudget = %d, want 80000", mcpResultBudget)
	}
	const titleBytes = 2500
	for _, c := range mcpToolCases {
		if !c.studies {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			var out string
			n := 60
			switch c.sub {
			case "consensus":
				k := fixtureConsensus("big claim", 0)
				for i := 0; i < n; i++ {
					k.AllStudies = append(k.AllStudies, bigWork(i, titleBytes, "supporting"))
				}
				k.StudyCount, k.RetractedExcluded = n, 2
				out = indented(t, k)
			case "controversies":
				k := cliControversy{Query: "big claim", StudyCount: n, SupportingSide: []cliWork{}, RefutingSide: []cliWork{}}
				for i := 0; i < n/2; i++ {
					k.SupportingSide = append(k.SupportingSide, bigWork(i, titleBytes, "supporting"))
					k.RefutingSide = append(k.RefutingSide, bigWork(100+i, titleBytes, "refuting"))
				}
				out = indented(t, k)
			case "compare":
				n = 40
				a, b := fixtureConsensus("big a", 0), fixtureConsensus("big b", 0)
				for i := 0; i < n; i++ {
					a.AllStudies = append(a.AllStudies, bigWork(i, titleBytes, "supporting"))
					b.AllStudies = append(b.AllStudies, bigWork(100+i, titleBytes, "refuting"))
				}
				out = indented(t, cliCompare{ClaimA: a, ClaimB: b, Stronger: "tie"})
			}
			useMCPStub(t, out, 0, "")
			cs := connectMCP(t, serveTest(t))
			text, notice, status := callOK(t, cs, c.name, c.args("big claim", nil))

			if len(text) > mcpResultBudget {
				t.Fatalf("result is %d bytes, over the %d budget", len(text), mcpResultBudget)
			}
			if !json.Valid([]byte(text)) {
				t.Fatalf("result is not valid JSON")
			}
			want := wantNoticeCut
			if c.sub == "consensus" {
				want = wantRetractedPrefix(2) + wantNoticeCut
			}
			if status != "cut" || notice != want {
				t.Errorf("status %q notice %q, want cut %q", status, notice, want)
			}
			lists := c.studyLists(t, text)
			kept := 0
			for li, l := range lists {
				kept += len(l)
				// Cut from the end: the studies kept are the first ones, in order.
				for i, s := range l {
					if wantDOI := fmt.Sprintf("10.1136/bmj.%d", 100*li+i); s.DOI != wantDOI {
						t.Fatalf("list %d study %d is %s, want %s: studies must be cut from the end", li, i, s.DOI, wantDOI)
					}
				}
			}
			if kept == 0 || kept >= n {
				t.Fatalf("kept %d of %d studies, want a cut list", kept, n)
			}
			if len(lists) == 2 {
				if d := len(lists[0]) - len(lists[1]); d < -1 || d > 1 {
					t.Errorf("the two lists keep %d and %d studies, want an even trim", len(lists[0]), len(lists[1]))
				}
			}
			// As many as fit: one more study would not have.
			if room := mcpResultBudget - len(text); room > titleBytes+600 {
				t.Errorf("%d bytes left under the budget, room for another study: cut too much", room)
			}
		})
	}
}

// T15: two MCP runs at a time. With two MCP calls held inside the fake CLI, a
// third MCP call of every tool is refused as busy after a short wait, without
// starting a process, and the web page is still served.
func TestMCPSlotsTwoRuns(t *testing.T) {
	if mcpSlots != 2 {
		t.Fatalf("mcpSlots = %d, want 2", mcpSlots)
	}
	if mcpSlotWait != 6*time.Second {
		t.Fatalf("mcpSlotWait = %v, want 6s", mcpSlotWait)
	}
	stub := useMCPStub(t, mcpToolCases[0].okFixture(t), 0, "")
	t.Setenv("CORPOVA_MCP_STUB_BLOCK_ON", "block-me")
	oldWait := mcpSlotWait
	mcpSlotWait = 100 * time.Millisecond
	t.Cleanup(func() { mcpSlotWait = oldWait })

	ts := serveTest(t)
	cs := connectMCP(t, ts)

	type result struct {
		text  string
		isErr bool
		err   error
	}
	held := make(chan result, 2)
	for i := 0; i < 2; i++ {
		go func(i int) {
			text, isErr, _, err := callToolErr(cs, "assess_claim", map[string]any{"claim": fmt.Sprintf("block-me %d", i)})
			held <- result{text, isErr, err}
		}(i)
	}
	release := func() { os.WriteFile(filepath.Join(stub.blockDir, "release"), nil, 0o600) }
	defer release()

	deadline := time.Now().Add(20 * time.Second)
	for {
		if m, _ := filepath.Glob(filepath.Join(stub.blockDir, "entered-*")); len(m) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the two MCP calls never reached the CLI")
		}
		time.Sleep(10 * time.Millisecond)
	}

	for _, c := range mcpToolCases {
		if text := callErr(t, cs, c.name, c.args("third call", nil)); text != wantErrBusy {
			t.Errorf("third MCP call %s: error %q, want %q", c.name, text, wantErrBusy)
		}
	}
	if n := stub.count(t); n != 2 {
		t.Errorf("CLI runs with both MCP slots held: %d, want 2 (the blocked ones)", n)
	}

	resp, err := http.Post(ts.URL+"/api/consensus", "application/json", strings.NewReader(`{"claim":"web claim"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("web /api/consensus with both MCP slots held: status %d, want 200", resp.StatusCode)
	}

	release()
	for i := 0; i < 2; i++ {
		r := <-held
		if r.err != nil || r.isErr {
			t.Fatalf("held MCP call: err=%v isError=%v text=%q", r.err, r.isErr, r.text)
		}
	}
	if n := stub.count(t); n != 3 {
		t.Errorf("CLI runs %d, want 3", n)
	}
	if len(mcpSem) != 0 {
		t.Errorf("%d MCP slot(s) still held after the calls returned", len(mcpSem))
	}
}

// The MCP slot is taken before the shared CLI slot, and a full shared
// semaphore is reported with the same busy message; the MCP slot is released.
func TestMCPSharedCLISlotsFull(t *testing.T) {
	stub := useMCPStub(t, fixtureGaps, 0, "")
	useSemaphore(t, 1, 50*time.Millisecond)
	if err := cliSem.acquire(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cliSem.release)
	cs := connectMCP(t, serveTest(t))
	var text string
	captureLog(t, func() { text = callErr(t, cs, "evidence_gaps", map[string]any{"claim": "x"}) })
	if text != wantErrBusy {
		t.Errorf("error %q, want %q", text, wantErrBusy)
	}
	if len(mcpSem) != 0 {
		t.Errorf("the MCP slot is still held after a busy call")
	}
	if n := stub.count(t); n != 0 {
		t.Errorf("CLI runs %d with every shared slot taken, want 0", n)
	}
}

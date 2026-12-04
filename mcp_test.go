package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The child CLI is faked the way retractis' mcp_test.go fakes it: a small Go
// program, compiled once, that CLI_BIN points at. Its behaviour comes from
// environment variables the test sets (buildChildEnv passes them on):
//
//   - CORPOVA_MCP_STUB_STDOUT: a file whose bytes it prints to stdout.
//   - CORPOVA_MCP_STUB_STDERR: a line it prints to stderr.
//   - CORPOVA_MCP_STUB_EXIT: its exit code.
//   - CORPOVA_MCP_STUB_ARGV: a file it appends its argv to, one JSON array per
//     run, so a test can read the exact argv and count the runs.
//   - CORPOVA_MCP_STUB_BLOCK_ON / _BLOCK_DIR: a run with an argv element that
//     contains that value creates a file <dir>/entered-* and waits until
//     <dir>/release exists.
const mcpStubSrc = `package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	if p := os.Getenv("CORPOVA_MCP_STUB_ARGV"); p != "" {
		b, _ := json.Marshal(os.Args[1:])
		if f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			f.Write(append(b, '\n'))
			f.Close()
		}
	}
	if blk := os.Getenv("CORPOVA_MCP_STUB_BLOCK_ON"); blk != "" {
		for _, a := range os.Args[1:] {
			if !strings.Contains(a, blk) {
				continue
			}
			dir := os.Getenv("CORPOVA_MCP_STUB_BLOCK_DIR")
			if f, err := os.CreateTemp(dir, "entered-"); err == nil {
				f.Close()
			}
			deadline := time.Now().Add(30 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(filepath.Join(dir, "release")); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			break
		}
	}
	if p := os.Getenv("CORPOVA_MCP_STUB_STDOUT"); p != "" {
		b, _ := os.ReadFile(p)
		os.Stdout.Write(b)
	}
	if s := os.Getenv("CORPOVA_MCP_STUB_STDERR"); s != "" {
		fmt.Fprintln(os.Stderr, s)
	}
	code := 0
	fmt.Sscanf(os.Getenv("CORPOVA_MCP_STUB_EXIT"), "%d", &code)
	os.Exit(code)
}
`

var (
	mcpStubOnce sync.Once
	mcpStubDir  string
	mcpStubBin  string
	mcpStubErr  error
)

// TestMain only removes the stub CLI that these tests build once.
func TestMain(m *testing.M) {
	code := m.Run()
	if mcpStubDir != "" {
		os.RemoveAll(mcpStubDir)
	}
	os.Exit(code)
}

func buildMCPStubCLI(t *testing.T) string {
	t.Helper()
	mcpStubOnce.Do(func() {
		dir, err := os.MkdirTemp("", "corpova-mcp-stub-")
		if err != nil {
			mcpStubErr = err
			return
		}
		mcpStubDir = dir
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(mcpStubSrc), 0o600); err != nil {
			mcpStubErr = err
			return
		}
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module mcpstub\n\ngo 1.26\n"), 0o600); err != nil {
			mcpStubErr = err
			return
		}
		bin := filepath.Join(dir, "mcpstub")
		if runtime.GOOS == "windows" {
			bin += ".exe"
		}
		cmd := exec.Command("go", "build", "-o", bin, ".")
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			mcpStubErr = fmt.Errorf("%v\n%s", err, out)
			return
		}
		mcpStubBin = bin
	})
	if mcpStubErr != nil {
		t.Fatalf("build MCP stub CLI: %v", mcpStubErr)
	}
	return mcpStubBin
}

// mcpStub is one test's fake CLI: what it prints and where it records argv.
type mcpStub struct {
	argvPath string
	blockDir string
}

// useMCPStub points CLI_BIN at the stub, which prints stdout, writes stderr and
// exits with code. The cache is switched off (a test that wants one sets it
// with useCache), usage recording is not configured, and the shared CLI
// semaphore and single-flight group are fresh for the test.
func useMCPStub(t *testing.T, stdout string, code int, stderr string) *mcpStub {
	t.Helper()
	bin := buildMCPStubCLI(t)
	dir := t.TempDir()
	outPath := filepath.Join(dir, "stdout")
	if err := os.WriteFile(outPath, []byte(stdout), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &mcpStub{argvPath: filepath.Join(dir, "argv.log"), blockDir: dir}
	t.Setenv("CLI_BIN", bin)
	t.Setenv("AUTH_RECORD_URL", "")
	t.Setenv("INTERNAL_RECORD_TOKEN", "")
	t.Setenv("CORPOVA_MCP_STUB_STDOUT", outPath)
	t.Setenv("CORPOVA_MCP_STUB_STDERR", stderr)
	t.Setenv("CORPOVA_MCP_STUB_EXIT", fmt.Sprint(code))
	t.Setenv("CORPOVA_MCP_STUB_ARGV", s.argvPath)
	t.Setenv("CORPOVA_MCP_STUB_BLOCK_ON", "")
	t.Setenv("CORPOVA_MCP_STUB_BLOCK_DIR", dir)
	useCache(t, nil)
	useSemaphore(t, defaultCLISlots, cliSlotWait)
	prevFlight := cliFlight
	cliFlight = newFlightGroup()
	t.Cleanup(func() { cliFlight = prevFlight })
	return s
}

// calls returns the argv of every stub run so far.
func (s *mcpStub) calls(t *testing.T) [][]string {
	t.Helper()
	raw, err := os.ReadFile(s.argvPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out [][]string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var argv []string
		if err := json.Unmarshal([]byte(line), &argv); err != nil {
			t.Fatalf("argv log line %q: %v", line, err)
		}
		out = append(out, argv)
	}
	return out
}

func (s *mcpStub) count(t *testing.T) int { t.Helper(); return len(s.calls(t)) }

func (s *mcpStub) lastArgv(t *testing.T) []string {
	t.Helper()
	c := s.calls(t)
	if len(c) == 0 {
		return nil
	}
	return c[len(c)-1]
}

// captureLog runs fn with the standard logger writing into a buffer and
// returns what was logged.
func captureLog(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	var mu sync.Mutex
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	}))
	log.SetFlags(0)
	defer func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	}()
	fn()
	mu.Lock()
	defer mu.Unlock()
	return buf.String()
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// wantArgv is the argv the CLI receives for one claim command, written out
// here rather than built with claimArgs/withPacingArgs so a change to either
// side fails a test.
func wantArgv(sub string, limit int, claims ...string) []string {
	argv := []string{sub, "--json", "--limit", fmt.Sprint(limit), "--rate-limit", "0.15", "--timeout", "100s", "--"}
	return append(argv, claims...)
}

// ---- CLI output fixtures, in the shapes of the pinned CLI (a6cab60) ---------

// cliWork mirrors the CLI's workBrief JSON.
type cliWork struct {
	Title             string   `json:"title"`
	Authors           []string `json:"authors,omitempty"`
	Journal           string   `json:"journal,omitempty"`
	Year              int      `json:"year,omitempty"`
	DOI               string   `json:"doi,omitempty"`
	CitedBy           int      `json:"cited_by_count"`
	Design            string   `json:"design"`
	Stance            string   `json:"stance"`
	StanceConf        float64  `json:"stance_confidence"`
	Abstract          string   `json:"abstract"`
	AbstractTruncated bool     `json:"abstract_truncated,omitempty"`
	Retraction        string   `json:"retraction,omitempty"`
	RetractionNote    string   `json:"retraction_note,omitempty"`
}

// cliConsensus mirrors the CLI's consensusOutput JSON.
type cliConsensus struct {
	Claim             string    `json:"claim"`
	Verdict           string    `json:"verdict"`
	ConsensusScore    float64   `json:"consensus_score"`
	Confidence        float64   `json:"confidence"`
	EvidenceStrength  string    `json:"evidence_strength"`
	NearUnanimous     bool      `json:"near_unanimous,omitempty"`
	ApexDesign        string    `json:"apex_design"`
	StudyCount        int       `json:"study_count"`
	Supporting        int       `json:"supporting"`
	Refuting          int       `json:"refuting"`
	Mixed             int       `json:"mixed"`
	Inconclusive      int       `json:"inconclusive"`
	TotalCitations    int       `json:"total_citations"`
	RetractedExcluded int       `json:"retracted_excluded,omitempty"`
	Method            string    `json:"stance_method"`
	RelevanceGate     string    `json:"relevance_gate,omitempty"`
	TopSupporting     []cliWork `json:"top_supporting"`
	TopRefuting       []cliWork `json:"top_refuting"`
	AllStudies        []cliWork `json:"all_studies"`
	Note              string    `json:"note,omitempty"`
}

// cliControversy mirrors the CLI's controversies JSON.
type cliControversy struct {
	Query            string    `json:"query"`
	StudyCount       int       `json:"study_count"`
	Supporting       int       `json:"supporting"`
	Refuting         int       `json:"refuting"`
	Mixed            int       `json:"mixed"`
	Inconclusive     int       `json:"inconclusive"`
	ControversyScore float64   `json:"controversy_score"`
	Contested        bool      `json:"contested"`
	RelevanceGate    string    `json:"relevance_gate,omitempty"`
	SupportingSide   []cliWork `json:"supporting_side"`
	RefutingSide     []cliWork `json:"refuting_side"`
	Note             string    `json:"note,omitempty"`
}

// cliCompare mirrors the CLI's compare JSON.
type cliCompare struct {
	ClaimA   cliConsensus `json:"claim_a"`
	ClaimB   cliConsensus `json:"claim_b"`
	Stronger string       `json:"stronger_support"`
	Note     string       `json:"note,omitempty"`
}

// indented marshals v the way the CLI prints it: indented, HTML characters
// kept, with a trailing newline.
func indented(t *testing.T, v any) string {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

// fixtureWork is one ordinary study.
func fixtureWork(i int, stance string) cliWork {
	return cliWork{
		Title:      fmt.Sprintf("Study %d of vitamin D & respiratory infection", i),
		Authors:    []string{"Ana Pérez", "Bo Li"},
		Journal:    "BMJ",
		Year:       2010 + i%10,
		DOI:        fmt.Sprintf("10.1136/bmj.%d", i),
		CitedBy:    100 + i,
		Design:     "randomized-controlled-trial",
		Stance:     stance,
		StanceConf: 0.8333333,
		Abstract:   fmt.Sprintf("Abstract %d: vitamin D supplementation reduced acute respiratory infection.", i),
	}
}

// fixtureConsensus is a consensus result over n ordinary studies.
func fixtureConsensus(claim string, n int) cliConsensus {
	c := cliConsensus{
		Claim: claim, Verdict: "evidence-supports", ConsensusScore: 0.71, Confidence: 0.62,
		EvidenceStrength: "moderate", ApexDesign: "meta-analysis", StudyCount: n,
		Supporting: n, TotalCitations: 1234, Method: "heuristic", RelevanceGate: "pico",
		TopSupporting: []cliWork{}, TopRefuting: []cliWork{}, AllStudies: []cliWork{},
	}
	for i := 0; i < n; i++ {
		w := fixtureWork(i, "supporting")
		c.AllStudies = append(c.AllStudies, w)
		if i < 3 {
			c.TopSupporting = append(c.TopSupporting, w)
		}
	}
	return c
}

const (
	fixtureEvidence = `{
  "query": "vitamin D reduces respiratory infections",
  "study_count": 50,
  "apex_design": "meta-analysis",
  "classified_by_pubtype": 12,
  "pyramid": [
    {"design": "meta-analysis", "count": 3, "pct": 6, "example": "Vitamin D & ARI: a meta-analysis", "example_doi": "10.1136/bmj.i6583", "example_year": 2017},
    {"design": "unclassified", "count": 47, "pct": 94}
  ],
  "note": "pyramid is heuristic"
}
`
	fixtureGaps = `{"query":"vitamin D reduces respiratory infections","total_matches":3120,"analyzed":60,"latest_year":2025,"has_rct_or_stronger":true,"findings":[{"kind":"population","detail":"few studies in children <5"}]}` + "\n"
)

// webCompact is what the web layer sends for the CLI's JSON: compacted, with
// <, > and & escaped by json.Encoder's default HTML escaping.
func webCompact(t *testing.T, cliOut string) string {
	t.Helper()
	var c, e bytes.Buffer
	if err := json.Compact(&c, []byte(cliOut)); err != nil {
		t.Fatal(err)
	}
	json.HTMLEscape(&e, c.Bytes())
	return e.String()
}

func webOK(t *testing.T, cliOut string) string {
	return `{"stance_source":"heuristic","divergence":false,"result":` + webCompact(t, cliOut) + "}\n"
}

func webErr(msg string) string {
	b, _ := json.Marshal(map[string]string{"error": msg})
	return string(b) + "\n"
}

// TestWebAPIPinnedBeforeMCP pins what /api/consensus, /api/evidence,
// /api/gaps, /api/controversies and /api/compare answer: status, every header,
// the exact body bytes and the exact argv. Written and run green BEFORE
// runSharedCLI was extracted from runCLIJSON and runCLIRaw, so it pins the old
// behaviour.
func TestWebAPIPinnedBeforeMCP(t *testing.T) {
	consensus := indented(t, fixtureConsensus("vitamin D reduces respiratory infections", 2))
	controversy := indented(t, cliControversy{
		Query: "statins cause diabetes", StudyCount: 2, Supporting: 1, Refuting: 1, ControversyScore: 1, Contested: true,
		RelevanceGate: "pico", SupportingSide: []cliWork{fixtureWork(1, "supporting")}, RefutingSide: []cliWork{fixtureWork(2, "refuting")},
	})
	compare := indented(t, cliCompare{
		ClaimA: fixtureConsensus("claim a", 1), ClaimB: fixtureConsensus("claim b", 1), Stronger: "tie",
	})
	okHeader := http.Header{
		"Access-Control-Allow-Origin":  {"*"},
		"Access-Control-Allow-Methods": {"POST, GET, OPTIONS"},
		"Access-Control-Allow-Headers": {"Content-Type, Authorization, X-LLM-Key, X-LLM-Provider"},
		"Content-Type":                 {"application/json; charset=utf-8"},
	}
	busyHeader := okHeader.Clone()
	busyHeader.Set("Retry-After", "30")
	handlers := map[string]http.HandlerFunc{
		"/api/consensus":     handleConsensus,
		"/api/evidence":      handleEvidence,
		"/api/gaps":          handleGaps,
		"/api/controversies": handleControversies,
		"/api/compare":       handleCompare,
	}
	const claim = "vitamin D reduces respiratory infections"
	cases := []struct {
		name, path, req string
		out             string
		code            int
		stderr          string
		wantStatus      int
		wantHeader      http.Header
		wantBody        string
		wantArgv        []string
	}{
		{"consensus ok", "/api/consensus", `{"claim":"  vitamin D   reduces respiratory infections "}`, consensus, 0, "", 200, okHeader, webOK(t, consensus),
			wantArgv("consensus", 40, claim)},
		{"consensus limit 60", "/api/consensus", `{"claim":"x","limit":60}`, consensus, 0, "", 200, okHeader, webOK(t, consensus),
			wantArgv("consensus", 60, "x")},
		{"consensus limit 201 is the default", "/api/consensus", `{"claim":"x","limit":201}`, consensus, 0, "", 200, okHeader, webOK(t, consensus),
			wantArgv("consensus", 40, "x")},
		{"consensus claim -x", "/api/consensus", `{"claim":"-x"}`, consensus, 0, "", 200, okHeader, webOK(t, consensus),
			wantArgv("consensus", 40, "-x")},
		{"evidence ok", "/api/evidence", `{"claim":"` + claim + `"}`, fixtureEvidence, 0, "", 200, okHeader, webOK(t, fixtureEvidence),
			wantArgv("evidence", 50, claim)},
		{"gaps ok", "/api/gaps", `{"claim":"` + claim + `","limit":100}`, fixtureGaps, 0, "", 200, okHeader, webOK(t, fixtureGaps),
			wantArgv("gaps", 100, claim)},
		{"controversies ok", "/api/controversies", `{"claim":"statins cause diabetes"}`, controversy, 0, "", 200, okHeader, webOK(t, controversy),
			wantArgv("controversies", 50, "statins cause diabetes")},
		{"compare ok", "/api/compare", `{"claim1":"claim a","claim2":" claim  b"}`, compare, 0, "", 200, okHeader, webOK(t, compare),
			wantArgv("compare", 40, "claim a", "claim b")},
		{"consensus CLI failure", "/api/consensus", `{"claim":"x"}`, "", 1, "boom on stderr", 502, okHeader, webErr("CLI failed: boom on stderr"),
			wantArgv("consensus", 40, "x")},
		{"evidence non-JSON", "/api/evidence", `{"claim":"x"}`, "not json\n", 0, "", 502, okHeader, webErr("CLI returned non-JSON output"),
			wantArgv("evidence", 50, "x")},
		{"gaps empty claim", "/api/gaps", `{"claim":"   "}`, fixtureGaps, 0, "", 400, okHeader, webErr("claim is required"), nil},
		{"controversies 501 runes", "/api/controversies", `{"claim":"` + strings.Repeat("é", 501) + `"}`, controversy, 0, "", 400, okHeader,
			webErr("claim is too long (max 500 characters)"), nil},
		{"compare one claim empty", "/api/compare", `{"claim1":"a","claim2":""}`, compare, 0, "", 400, okHeader,
			webErr("both claim1 and claim2 are required"), nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stub := useMCPStub(t, c.out, c.code, c.stderr)
			req := httptest.NewRequest(http.MethodPost, c.path, strings.NewReader(c.req))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			captureLog(t, func() { handlers[c.path](rec, req) })
			if rec.Code != c.wantStatus {
				t.Errorf("status %d, want %d", rec.Code, c.wantStatus)
			}
			if !reflect.DeepEqual(rec.Header(), c.wantHeader) {
				t.Errorf("headers %v, want %v", rec.Header(), c.wantHeader)
			}
			if rec.Body.String() != c.wantBody {
				t.Errorf("body %q, want %q", rec.Body.String(), c.wantBody)
			}
			if got := stub.calls(t); c.wantArgv == nil && len(got) != 0 || c.wantArgv != nil && (len(got) != 1 || !reflect.DeepEqual(got[0], c.wantArgv)) {
				t.Errorf("CLI runs %q, want %q", got, c.wantArgv)
			}
		})
	}

	// An "&" in the CLI output reaches the browser as &: pinned as a
	// literal, not only through webCompact.
	t.Run("html escaping literal", func(t *testing.T) {
		useMCPStub(t, `{"query":"a & b","pyramid":[]}`+"\n", 0, "")
		req := httptest.NewRequest(http.MethodPost, "/api/evidence", strings.NewReader(`{"claim":"a & b"}`))
		rec := httptest.NewRecorder()
		captureLog(t, func() { handleEvidence(rec, req) })
		if want := `{"stance_source":"heuristic","divergence":false,"result":{"query":"a \u0026 b","pyramid":[]}}` + "\n"; rec.Body.String() != want {
			t.Errorf("body %q, want %q", rec.Body.String(), want)
		}
	})

	// The shared CLI slots full: 503 with Retry-After, no CLI run.
	t.Run("busy", func(t *testing.T) {
		stub := useMCPStub(t, consensus, 0, "")
		useSemaphore(t, 1, 20*time.Millisecond)
		if err := cliSem.acquire(t.Context()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cliSem.release)
		req := httptest.NewRequest(http.MethodPost, "/api/consensus", strings.NewReader(`{"claim":"x"}`))
		rec := httptest.NewRecorder()
		captureLog(t, func() { handleConsensus(rec, req) })
		if rec.Code != 503 || !reflect.DeepEqual(rec.Header(), busyHeader) ||
			rec.Body.String() != webErr("server is busy running other analyses; please retry shortly") {
			t.Errorf("busy: status %d headers %v body %q", rec.Code, rec.Header(), rec.Body.String())
		}
		if n := stub.count(t); n != 0 {
			t.Errorf("CLI runs %d with every slot taken, want 0", n)
		}
	})

	// A miss stores the CLI bytes under cacheKey(sub, limit, normalized
	// claims); a hit answers with the same body and spawns no CLI.
	t.Run("cache miss then hit", func(t *testing.T) {
		stub := useMCPStub(t, compare, 0, "")
		rs := newStubRedis(t, "ok", "")
		useCache(t, &redisCache{addr: rs.addr()})
		post := func() *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/api/compare", strings.NewReader(`{"claim1":" claim a","claim2":"claim   b","limit":7}`))
			rec := httptest.NewRecorder()
			captureLog(t, func() { handleCompare(rec, req) })
			return rec
		}
		first := post()
		cacheStore.waitForWrites()
		key := cacheKey("compare", 7, []string{"claim a", "claim b"})
		rs.mu.Lock()
		stored, ok := rs.data[key]
		rs.mu.Unlock()
		if !ok || string(stored) != strings.TrimSpace(compare) {
			t.Fatalf("cache entry under %s: ok=%v %d bytes", key, ok, len(stored))
		}
		second := post()
		if first.Code != 200 || second.Code != 200 || first.Body.String() != second.Body.String() || first.Body.String() != webOK(t, compare) {
			t.Errorf("miss %d and hit %d bodies differ or are wrong:\n%s\n%s", first.Code, second.Code, first.Body.String(), second.Body.String())
		}
		if n := stub.count(t); n != 1 {
			t.Errorf("CLI runs %d, want 1 (the hit spawns none)", n)
		}
	})
}

// ---- /mcp ----------------------------------------------------------------------

// These tests talk to /mcp with the official SDK's own CLIENT, through newMux,
// so they measure what a real MCP host sees: the route, the protocol, the tool
// list and the tool results.

// serveTest serves newMux on a test server.
func serveTest(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(newMux())
	t.Cleanup(ts.Close)
	return ts
}

// connectMCP connects the SDK client to the /mcp route of ts.
func connectMCP(t *testing.T, ts *httptest.Server) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	client := mcp.NewClient(&mcp.Implementation{Name: "corpova-test", Version: "1"}, nil)
	cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp", MaxRetries: -1}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// callToolErr calls a tool and returns its single text content. It does not
// use t, so it can run in a goroutine.
func callToolErr(cs *mcp.ClientSession, name string, args map[string]any) (text string, isError bool, structured bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return "", false, false, err
	}
	if len(res.Content) != 1 {
		return "", false, false, fmt.Errorf("%s: got %d content blocks, want 1", name, len(res.Content))
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		return "", false, false, fmt.Errorf("%s: content is %T, want *mcp.TextContent", name, res.Content[0])
	}
	return tc.Text, res.IsError, res.StructuredContent != nil, nil
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	text, isErr, structured, err := callToolErr(cs, name, args)
	if err != nil {
		t.Fatalf("%s %.80v: %v", name, args, err)
	}
	if structured {
		t.Errorf("%s: structuredContent is set; the JSON must be sent once, as text", name)
	}
	return text, isErr
}

func callErr(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	text, isErr := callTool(t, cs, name, args)
	if !isErr {
		t.Fatalf("%s %.80v: isError is false, text %.300q", name, args, text)
	}
	return text
}

// callOK calls a tool that must succeed and returns its text and the decoded
// notice and status.
func callOK(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (text, notice, status string) {
	t.Helper()
	text, isErr := callTool(t, cs, name, args)
	if isErr {
		t.Fatalf("%s %.80v: isError, text %q", name, args, text)
	}
	var head struct {
		Notice string `json:"notice"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(text), &head); err != nil {
		t.Fatalf("%s: result is not JSON: %v (%.300q)", name, err, text)
	}
	if !strings.HasPrefix(text, `{"notice":`) {
		t.Errorf("%s: result does not start with {\"notice\": %.120q", name, text)
	}
	return text, head.Notice, head.Status
}

// The notices and error texts, written out here rather than taken from mcp.go
// so a change to either side fails a test.
const (
	wantNoticeOK   = "ℹ️ HEURISTIC RESULT — the stance labels and the score come from keyword rules on titles and abstracts, not from a human or an AI reading, and are not a peer-reviewed conclusion. Read the abstracts in studies yourself before saying what the evidence shows, and tell the user the score is heuristic."
	wantNoticeNone = "ℹ️ NO STUDIES — no relevant works were found for this claim. Absence of results is not evidence that nothing exists."
	wantNoticeCut  = "⚠️ RESULTS CUT — some studies were left out to fit the size limit. Tell the user the list is incomplete."
	wantBusyRule   = "An error \"server busy, retry shortly\" means wait a few seconds and call again."

	wantErrBusy     = "server busy, retry shortly"
	wantErrUpstream = "upstream data source failed, try again later"
	wantErrUnexpect = "unexpected data"
)

// wantNoticeCounts is the ok notice of evidence_pyramid and evidence_gaps,
// which return counts and labels but no study list.
const wantNoticeCounts = "ℹ️ HEURISTIC RESULT — these counts and labels come from keyword rules on titles and abstracts of the works found, not from a human or an AI reading, and are not a peer-reviewed conclusion. Tell the user the result is heuristic and describes only the works analyzed."

func wantRetractedPrefix(n int) string {
	return fmt.Sprintf("🚩 %d retracted work(s) were kept out of the score; see retraction in studies. ", n)
}

// mcpToolCase is one of the five tools and the CLI subcommand behind it.
type mcpToolCase struct {
	name, sub, webPath string
	def, max           int
	two                bool // compare_claims: claim_a and claim_b
	studies            bool // the result carries study lists
}

var mcpToolCases = []mcpToolCase{
	{"assess_claim", "consensus", "/api/consensus", 40, 60, false, true},
	{"evidence_pyramid", "evidence", "/api/evidence", 50, 100, false, false},
	{"evidence_gaps", "gaps", "/api/gaps", 60, 100, false, false},
	{"check_controversy", "controversies", "/api/controversies", 50, 60, false, true},
	{"compare_claims", "compare", "/api/compare", 40, 40, true, true},
}

// args builds the tool arguments for claim; limit nil means absent.
func (c mcpToolCase) args(claim string, limit any) map[string]any {
	a := map[string]any{"claim": claim}
	if c.two {
		a = map[string]any{"claim_a": claim, "claim_b": claim + " B"}
	}
	if limit != nil {
		a["limit"] = limit
	}
	return a
}

// claims is the normalized claim list the CLI and the cache key receive.
func (c mcpToolCase) claims(claim string) []string {
	n := normalizeClaim(claim)
	if c.two {
		return []string{n, normalizeClaim(claim + " B")}
	}
	return []string{n}
}

// webBody is the /api request body for the same claim and limit.
func (c mcpToolCase) webBody(claim string, limit int) string {
	var b []byte
	if c.two {
		b, _ = json.Marshal(map[string]any{"claim1": claim, "claim2": claim + " B", "limit": limit})
	} else {
		b, _ = json.Marshal(map[string]any{"claim": claim, "limit": limit})
	}
	return string(b)
}

// okFixture is a small successful CLI result for the tool, built around studies.
func (c mcpToolCase) okFixture(t *testing.T, studies ...cliWork) string {
	t.Helper()
	if len(studies) == 0 {
		studies = []cliWork{fixtureWork(1, "supporting"), fixtureWork(2, "refuting")}
	}
	consensus := func(claim string) cliConsensus {
		k := fixtureConsensus(claim, 0)
		k.StudyCount, k.AllStudies = len(studies), studies
		return k
	}
	switch c.sub {
	case "consensus":
		return indented(t, consensus("vitamin D reduces respiratory infections"))
	case "evidence":
		return fixtureEvidence
	case "gaps":
		return fixtureGaps
	case "controversies":
		return indented(t, cliControversy{Query: "statins cause diabetes", StudyCount: len(studies), Supporting: 1, Refuting: 1,
			ControversyScore: 0.9, Contested: true, RelevanceGate: "pico", SupportingSide: studies, RefutingSide: []cliWork{}})
	case "compare":
		return indented(t, cliCompare{ClaimA: consensus("claim a"), ClaimB: consensus("claim b"), Stronger: "claim_a"})
	}
	t.Fatalf("no fixture for %s", c.sub)
	return ""
}

// noneFixture is the CLI result for a claim with no relevant works. Some lists
// are null, as an older CLI prints them, to check the decoding is tolerant.
func (c mcpToolCase) noneFixture(t *testing.T) string {
	t.Helper()
	switch c.sub {
	case "consensus":
		k := fixtureConsensus("zzz qqq", 0)
		k.Verdict, k.Note = "insufficient-evidence", "no works found; try a broader claim or --data-source live"
		return indented(t, k)
	case "evidence":
		return `{"query":"zzz qqq","study_count":0,"apex_design":"unclassified","classified_by_pubtype":0,"pyramid":null,"note":"no works found; try a broader query or --data-source live"}`
	case "gaps":
		return `{"query":"zzz qqq","total_matches":0,"analyzed":0,"latest_year":0,"has_rct_or_stronger":false,"findings":null,"note":"no works found; this topic itself may be a gap, or the query is too narrow"}`
	case "controversies":
		return `{"query":"zzz qqq","study_count":0,"supporting":0,"refuting":0,"mixed":0,"inconclusive":0,"controversy_score":0,"contested":false,"supporting_side":null,"refuting_side":null,"note":"no works found; try a broader query"}`
	case "compare":
		return indented(t, cliCompare{ClaimA: fixtureConsensus("zzz", 0), ClaimB: fixtureConsensus("qqq", 0), Stronger: "tie",
			Note: "one or both claims returned no works; comparison may be unreliable"})
	}
	t.Fatalf("no fixture for %s", c.sub)
	return ""
}

// outStudy is one study in a tool result.
type outStudy struct {
	Title             string   `json:"title"`
	Authors           []string `json:"authors"`
	AuthorsTotal      int      `json:"authors_total"`
	Journal           string   `json:"journal"`
	Year              int      `json:"year"`
	DOI               string   `json:"doi"`
	CitedBy           int      `json:"cited_by"`
	Design            string   `json:"design"`
	Stance            string   `json:"stance"`
	StanceConfidence  float64  `json:"stance_confidence"`
	Abstract          string   `json:"abstract"`
	AbstractTruncated bool     `json:"abstract_truncated"`
	Retraction        *string  `json:"retraction"`
	RetractionNote    *string  `json:"retraction_note"`
}

// outClaim is the assess_claim data, also each side of compare_claims.
type outClaim struct {
	StudyCount        int        `json:"study_count"`
	RetractedExcluded int        `json:"retracted_excluded"`
	Studies           []outStudy `json:"studies"`
}

// studyLists returns the study lists of a result: studies for assess_claim,
// the two sides for check_controversy, both claims' studies for compare.
func (c mcpToolCase) studyLists(t *testing.T, text string) [][]outStudy {
	t.Helper()
	var v struct {
		Studies        []outStudy `json:"studies"`
		SupportingSide []outStudy `json:"supporting_side"`
		RefutingSide   []outStudy `json:"refuting_side"`
		ClaimA         outClaim   `json:"claim_a"`
		ClaimB         outClaim   `json:"claim_b"`
	}
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		t.Fatalf("%s: %v", c.name, err)
	}
	switch c.sub {
	case "consensus":
		return [][]outStudy{v.Studies}
	case "controversies":
		return [][]outStudy{v.SupportingSide, v.RefutingSide}
	case "compare":
		return [][]outStudy{v.ClaimA.Studies, v.ClaimB.Studies}
	}
	return nil
}

// T1: exactly the five tools, read-only, keyless, with the right required
// fields and a limit property, and no outputSchema.
func TestMCPListsFiveReadOnlyTools(t *testing.T) {
	useMCPStub(t, fixtureGaps, 0, "")
	cs := connectMCP(t, serveTest(t))
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	wantRequired := map[string][]string{
		"assess_claim":      {"claim"},
		"evidence_pyramid":  {"claim"},
		"evidence_gaps":     {"claim"},
		"check_controversy": {"claim"},
		"compare_claims":    {"claim_a", "claim_b"},
	}
	if len(res.Tools) != len(wantRequired) {
		t.Fatalf("got %d tools, want %d", len(res.Tools), len(wantRequired))
	}
	for _, tool := range res.Tools {
		want, ok := wantRequired[tool.Name]
		if !ok {
			t.Errorf("unexpected tool %q", tool.Name)
			continue
		}
		a := tool.Annotations
		switch {
		case a == nil:
			t.Errorf("%s: no annotations", tool.Name)
		case !a.ReadOnlyHint, !a.IdempotentHint:
			t.Errorf("%s: readOnlyHint=%v idempotentHint=%v, want both true", tool.Name, a.ReadOnlyHint, a.IdempotentHint)
		case a.OpenWorldHint == nil || !*a.OpenWorldHint:
			t.Errorf("%s: openWorldHint is not true", tool.Name)
		case a.DestructiveHint == nil || *a.DestructiveHint:
			t.Errorf("%s: destructiveHint is not false", tool.Name)
		}
		if tool.OutputSchema != nil {
			t.Errorf("%s: has an outputSchema; the result must not be duplicated as structuredContent", tool.Name)
		}
		b, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("%s: marshal schema: %v", tool.Name, err)
		}
		var schema struct {
			Required   []string                   `json:"required"`
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(b, &schema); err != nil {
			t.Fatalf("%s: read schema: %v", tool.Name, err)
		}
		got := append([]string(nil), schema.Required...)
		sort.Strings(got)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: required = %v, want %v", tool.Name, schema.Required, want)
		}
		if _, ok := schema.Properties["limit"]; !ok {
			t.Errorf("%s: no limit property in %s", tool.Name, b)
		}
	}
}

// The descriptions say heuristic, keyless and the claim cap, and end with the
// busy rule; the instructions tell the model to read the notice first.
func TestMCPToolDescriptions(t *testing.T) {
	useMCPStub(t, fixtureGaps, 0, "")
	cs := connectMCP(t, serveTest(t))
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		for _, w := range []string{"heuristic", "keyless", "up to 500 characters", `"notice"`} {
			if !strings.Contains(tool.Description, w) {
				t.Errorf("%s description does not contain %q: %q", tool.Name, w, tool.Description)
			}
		}
		if !strings.HasSuffix(tool.Description, wantBusyRule) {
			t.Errorf("%s description does not end with the busy rule: %q", tool.Name, tool.Description)
		}
	}
	init := cs.InitializeResult()
	if init == nil || !strings.Contains(init.Instructions, "notice") || !strings.Contains(init.Instructions, "server busy, retry shortly") {
		t.Errorf("instructions: %+v", init)
	}
}

// The instructions explain HEURISTIC RESULT for every tool: evidence_pyramid
// and evidence_gaps list no studies, so the sentence cannot tell the model to
// read the abstracts unconditionally. The whole text is pinned so the other
// sentences stay byte for byte.
const wantHeuristicInstruction = "\"ℹ️ HEURISTIC RESULT\" means the labels, counts and scores come from keyword rules, not from a human or an AI reading: tell the user so. Where a result lists studies, read their abstracts yourself before stating what the evidence shows."

func TestMCPInstructionsHeuristicSentence(t *testing.T) {
	useMCPStub(t, fixtureGaps, 0, "")
	cs := connectMCP(t, serveTest(t))
	init := cs.InitializeResult()
	if init == nil {
		t.Fatal("no initialize result")
	}
	got := init.Instructions
	if !strings.Contains(got, wantHeuristicInstruction) {
		t.Errorf("instructions do not contain the HEURISTIC RESULT sentence %q: %q", wantHeuristicInstruction, got)
	}
	if strings.Contains(got, "read the abstracts before stating what the evidence shows") {
		t.Errorf("instructions still tell the model to read the abstracts unconditionally: %q", got)
	}
	want := "Corpova assesses scientific claims against the published literature (OpenAlex) with keyword heuristics: no AI reads the studies and no key is used. " +
		"Every tool result starts with a notice field: read it first and follow it. " +
		wantHeuristicInstruction + " " +
		"\"⚠️ RESULTS CUT\" means the study list is incomplete and the user must be told. " +
		"An error \"server busy, retry shortly\" means wait a few seconds before calling again."
	if got != want {
		t.Errorf("instructions =\n%q\nwant\n%q", got, want)
	}
}

// T2: argv is exactly claimArgs(sub, limit, claims...) with the pacing flags
// runCLIOnce adds; the claim is normalized; limit absent or 0 is the default,
// above the maximum is the maximum. A claim starting with "-" runs after "--".
func TestMCPArgvAndLimits(t *testing.T) {
	for _, c := range mcpToolCases {
		t.Run(c.name, func(t *testing.T) {
			stub := useMCPStub(t, c.okFixture(t), 0, "")
			cs := connectMCP(t, serveTest(t))
			for _, k := range []struct {
				claim string
				limit any
				want  int
			}{
				{"  vitamin D \t reduces   infections ", nil, c.def},
				{"vitamin D", 0, c.def},
				{"vitamin D", -3, c.def},
				{"vitamin D", 1, 1},
				{"vitamin D", c.max, c.max},
				{"vitamin D", c.max + 1, c.max},
				{"vitamin D", 100000, c.max},
				{"-x", nil, c.def},
				{"--help", nil, c.def},
			} {
				_, _, status := callOK(t, cs, c.name, c.args(k.claim, k.limit))
				if status != "ok" {
					t.Errorf("claim %q limit %v: status %q, want ok", k.claim, k.limit, status)
				}
				want := wantArgv(c.sub, k.want, c.claims(k.claim)...)
				if got := stub.lastArgv(t); !reflect.DeepEqual(got, want) {
					t.Errorf("claim %q limit %v: argv %q, want %q", k.claim, k.limit, got, want)
				}
			}
		})
	}
}

// T3: an empty claim and a 501-rune claim are tool errors with the exact
// message and start no CLI; a 500-rune claim runs.
func TestMCPInvalidClaimStartsNoProcess(t *testing.T) {
	for _, c := range mcpToolCases {
		t.Run(c.name, func(t *testing.T) {
			stub := useMCPStub(t, c.okFixture(t), 0, "")
			cs := connectMCP(t, serveTest(t))
			long := strings.Repeat("é", 501)
			type bad struct {
				args map[string]any
				want string
			}
			cases := []bad{
				{c.args("", nil), "claim is required"},
				{c.args(" \t\n ", nil), "claim is required"},
				{c.args(long, nil), "claim is too long (max 500 characters)"},
			}
			if c.two {
				cases = []bad{
					{map[string]any{"claim_a": "", "claim_b": "b"}, "claim_a is required"},
					{map[string]any{"claim_a": "a", "claim_b": "   "}, "claim_b is required"},
					{map[string]any{"claim_a": long, "claim_b": "b"}, "claim_a is too long (max 500 characters)"},
					{map[string]any{"claim_a": "a", "claim_b": long}, "claim_b is too long (max 500 characters)"},
				}
			}
			for _, b := range cases {
				if got := callErr(t, cs, c.name, b.args); got != b.want {
					t.Errorf("%.60v: error %q, want %q", b.args, got, b.want)
				}
			}
			if n := stub.count(t); n != 0 {
				t.Fatalf("invalid claims started %d CLI run(s), want 0", n)
			}
			ok := strings.Repeat("é", 500)
			args := c.args(ok, nil)
			if c.two {
				args = map[string]any{"claim_a": ok, "claim_b": ok}
			}
			callOK(t, cs, c.name, args)
			if n := stub.count(t); n != 1 {
				t.Fatalf("a 500-rune claim: %d runs, want 1", n)
			}
		})
	}
}

// T4: the full assess_claim result, byte for byte: notice first, the 🚩
// prefix for retracted_excluded, the field order, the brief top lists, the
// study mapping (authors cap 6 + authors_total, cited_by, stance_confidence
// rounded to 2 decimals, retraction passed through, the CLI's own
// abstract_truncated kept), UTF-8 kept as it is, compact.
func TestMCPAssessClaimExactResult(t *testing.T) {
	s1 := cliWork{Title: "Vitamin D & ARI <trial>", Authors: []string{"A1", "A2", "A3", "A4", "A5", "A6", "A7", "Zoë Ångström"},
		Journal: "BMJ", Year: 2017, DOI: "10.1136/bmj.i6583", CitedBy: 900, Design: "meta-analysis", Stance: "supporting",
		StanceConf: 0.83333, Abstract: "Short abstract."}
	s2 := cliWork{Title: "Retracted trial", Design: "randomized-controlled-trial", Stance: "inconclusive",
		Abstract: "Cut by the CLI…", AbstractTruncated: true, Retraction: "retracted-declared", RetractionNote: "retracted (declared by the publisher)"}
	k := fixtureConsensus("vitamin D reduces respiratory infections", 0)
	k.NearUnanimous, k.StudyCount, k.TotalCitations, k.RetractedExcluded = true, 1, 900, 1
	k.Note = "1 retracted work(s) excluded from the score"
	k.TopSupporting, k.AllStudies = []cliWork{s1}, []cliWork{s1, s2}
	useMCPStub(t, indented(t, k), 0, "")
	cs := connectMCP(t, serveTest(t))
	text, _, _ := callOK(t, cs, "assess_claim", map[string]any{"claim": "vitamin D reduces respiratory infections"})
	want := `{"notice":"` + wantRetractedPrefix(1) + wantNoticeOK + `","status":"ok",` +
		`"claim":"vitamin D reduces respiratory infections","verdict":"evidence-supports","consensus_score":0.71,"confidence":0.62,` +
		`"evidence_strength":"moderate","apex_design":"meta-analysis","near_unanimous":true,"study_count":1,"supporting":0,"refuting":0,` +
		`"mixed":0,"inconclusive":0,"total_citations":900,"retracted_excluded":1,"stance_method":"heuristic","relevance_gate":"pico",` +
		`"cli_note":"1 retracted work(s) excluded from the score",` +
		`"top_supporting":[{"title":"Vitamin D & ARI <trial>","year":2017,"doi":"10.1136/bmj.i6583","stance":"supporting"}],"top_refuting":[],` +
		`"studies":[{"title":"Vitamin D & ARI <trial>","authors":["A1","A2","A3","A4","A5","A6"],"authors_total":8,"journal":"BMJ","year":2017,` +
		`"doi":"10.1136/bmj.i6583","cited_by":900,"design":"meta-analysis","stance":"supporting","stance_confidence":0.83,` +
		`"abstract":"Short abstract.","abstract_truncated":false,"retraction":""},` +
		`{"title":"Retracted trial","authors":[],"authors_total":0,"journal":"","year":0,"doi":"","cited_by":0,` +
		`"design":"randomized-controlled-trial","stance":"inconclusive","stance_confidence":0,"abstract":"Cut by the CLI…",` +
		`"abstract_truncated":true,"retraction":"retracted-declared","retraction_note":"retracted (declared by the publisher)"}]}`
	if text != want {
		t.Errorf("result:\n%s\nwant:\n%s", text, want)
	}
	if strings.Contains(text, "\\u") || strings.Contains(text, "\n") {
		t.Errorf("result is not compact UTF-8 JSON: %.200q", text)
	}
}

// T5: the exact results of the tools without study lists, and the head and
// shape of the two others.
func TestMCPOtherToolsExactResult(t *testing.T) {
	t.Run("evidence_pyramid", func(t *testing.T) {
		useMCPStub(t, fixtureEvidence, 0, "")
		cs := connectMCP(t, serveTest(t))
		text, _, _ := callOK(t, cs, "evidence_pyramid", map[string]any{"claim": "vitamin D reduces respiratory infections"})
		want := `{"notice":"` + wantNoticeCounts + `","status":"ok","query":"vitamin D reduces respiratory infections","study_count":50,` +
			`"apex_design":"meta-analysis","classified_by_pubtype":12,"pyramid":[` +
			`{"design":"meta-analysis","count":3,"pct":6,"example":"Vitamin D & ARI: a meta-analysis","example_doi":"10.1136/bmj.i6583","example_year":2017},` +
			`{"design":"unclassified","count":47,"pct":94,"example":"","example_doi":"","example_year":0}],"cli_note":"pyramid is heuristic"}`
		if text != want {
			t.Errorf("result:\n%s\nwant:\n%s", text, want)
		}
	})
	t.Run("evidence_gaps", func(t *testing.T) {
		useMCPStub(t, fixtureGaps, 0, "")
		cs := connectMCP(t, serveTest(t))
		text, _, _ := callOK(t, cs, "evidence_gaps", map[string]any{"claim": "vitamin D reduces respiratory infections"})
		want := `{"notice":"` + wantNoticeCounts + `","status":"ok","query":"vitamin D reduces respiratory infections","total_matches":3120,` +
			`"analyzed":60,"latest_year":2025,"has_rct_or_stronger":true,"findings":[{"kind":"population","detail":"few studies in children <5"}],"cli_note":""}`
		if text != want {
			t.Errorf("result:\n%s\nwant:\n%s", text, want)
		}
	})
	t.Run("check_controversy", func(t *testing.T) {
		c := mcpToolCases[3]
		useMCPStub(t, c.okFixture(t), 0, "")
		cs := connectMCP(t, serveTest(t))
		text, _, _ := callOK(t, cs, c.name, c.args("statins cause diabetes", nil))
		head := `{"notice":"` + wantNoticeOK + `","status":"ok","query":"statins cause diabetes","study_count":2,"supporting":1,"refuting":1,` +
			`"mixed":0,"inconclusive":0,"controversy_score":0.9,"contested":true,"relevance_gate":"pico","supporting_side":[{"title":`
		if !strings.HasPrefix(text, head) || !strings.HasSuffix(text, `],"refuting_side":[],"cli_note":""}`) {
			t.Errorf("result:\n%s", text)
		}
		if l := c.studyLists(t, text); len(l[0]) != 2 || l[0][1].DOI != "10.1136/bmj.2" || l[0][1].CitedBy != 102 || l[0][1].StanceConfidence != 0.83 {
			t.Errorf("supporting_side %+v", l[0])
		}
	})
	t.Run("compare_claims", func(t *testing.T) {
		c := mcpToolCases[4]
		useMCPStub(t, c.okFixture(t), 0, "")
		cs := connectMCP(t, serveTest(t))
		text, _, _ := callOK(t, cs, c.name, c.args("claim a", nil))
		head := `{"notice":"` + wantNoticeOK + `","status":"ok","claim_a":{"claim":"claim a","verdict":"evidence-supports",`
		if !strings.HasPrefix(text, head) || !strings.Contains(text, `},"claim_b":{"claim":"claim b",`) ||
			!strings.HasSuffix(text, `}]},"stronger_support":"claim_a","cli_note":""}`) {
			t.Errorf("result:\n%s", text)
		}
		if strings.Count(text, `"notice"`) != 1 {
			t.Errorf("the claims carry their own notice: %s", text)
		}
		if l := c.studyLists(t, text); len(l[0]) != 2 || len(l[1]) != 2 {
			t.Errorf("studies %d and %d, want 2 and 2", len(l[0]), len(l[1]))
		}
	})
}

// T5b: evidence_pyramid and evidence_gaps return no study list, so their ok
// notice must not send the model to "the abstracts in studies"; the three
// tools with study lists keep the study notice byte for byte.
func TestMCPNoticePerTool(t *testing.T) {
	for _, c := range mcpToolCases {
		t.Run(c.name, func(t *testing.T) {
			useMCPStub(t, c.okFixture(t), 0, "")
			cs := connectMCP(t, serveTest(t))
			text, notice, status := callOK(t, cs, c.name, c.args("vitamin D reduces respiratory infections", nil))
			want := wantNoticeOK
			if !c.studies {
				want = wantNoticeCounts
				if strings.Contains(text, "abstracts in studies") {
					t.Errorf("result without a study list points to the abstracts in studies: %.300s", text)
				}
			}
			if status != "ok" || notice != want {
				t.Errorf("status %q notice %q, want ok %q", status, notice, want)
			}
			if !strings.HasPrefix(text, `{"notice":"`+want+`","status":"ok",`) {
				t.Errorf("result does not start with the notice bytes: %.300s", text)
			}
		})
	}
}

// T6: no relevant works is a result with status none and the none notice,
// not an error, for every tool; null lists come out as [].
func TestMCPStatusNone(t *testing.T) {
	for _, c := range mcpToolCases {
		t.Run(c.name, func(t *testing.T) {
			useMCPStub(t, c.noneFixture(t), 0, "")
			cs := connectMCP(t, serveTest(t))
			text, notice, status := callOK(t, cs, c.name, c.args("zzz qqq", nil))
			if status != "none" || notice != wantNoticeNone {
				t.Errorf("status %q notice %q, want none %q", status, notice, wantNoticeNone)
			}
			if strings.Contains(text, "null") {
				t.Errorf("a list is null instead of []: %s", text)
			}
		})
	}
}

// T7: the abstract clip on a multi-byte abstract the CLI already cut at 1500
// runes: at most 400 runes, cut at a word boundary, ending with "…", valid
// UTF-8, a prefix of the original; abstract_truncated true. Authors are cut to
// 6 with authors_total, and the retraction fields pass through, in every
// study list of every tool that has one.
func TestMCPStudyMapping(t *testing.T) {
	word := "Ünïcödé 🧪 vérité "
	var b strings.Builder
	for utf8.RuneCountInString(b.String()) < 1499 {
		b.WriteString(word)
	}
	orig := string([]rune(b.String())[:1499]) + "…"
	authors := []string{"A1", "A2", "A3", "A4", "A5", "A6", "A7", "A8", "A9", "A10"}
	long := cliWork{Title: "Long", Authors: authors, Design: "cohort-study", Stance: "supporting", StanceConf: 0.456,
		Abstract: orig, AbstractTruncated: true, Retraction: "retracted-flagged", RetractionNote: "retracted (flagged by OpenAlex)"}
	short := cliWork{Title: "Short", Authors: authors[:6], Stance: "refuting", Abstract: "Exactly short."}
	for _, c := range mcpToolCases {
		if !c.studies {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			useMCPStub(t, c.okFixture(t, long, short), 0, "")
			cs := connectMCP(t, serveTest(t))
			text, _, _ := callOK(t, cs, c.name, c.args("vitamin D", nil))
			lists := c.studyLists(t, text)
			if len(lists) == 0 || len(lists[0]) != 2 {
				t.Fatalf("study lists %v", lists)
			}
			got, sh := lists[0][0], lists[0][1]
			a := got.Abstract
			if n := utf8.RuneCountInString(a); n > 400 || n < 300 {
				t.Errorf("abstract is %d runes, want at most 400 (and a cut near it)", n)
			}
			if !utf8.ValidString(a) || !strings.HasSuffix(a, "…") {
				t.Errorf("abstract is not valid UTF-8 ending with …: %q", a)
			}
			body := strings.TrimSuffix(a, "…")
			if !strings.HasPrefix(orig, body) {
				t.Errorf("abstract is not a prefix of the original: %q", a)
			}
			if next, _ := utf8.DecodeRuneInString(orig[len(body):]); !unicode.IsSpace(next) || strings.HasSuffix(body, " ") {
				t.Errorf("abstract is not cut at a word boundary: ends %q, next %q", body[len(body)-12:], next)
			}
			if !got.AbstractTruncated {
				t.Errorf("abstract_truncated is false after a cut")
			}
			if len(got.Authors) != 6 || got.Authors[5] != "A6" || got.AuthorsTotal != 10 {
				t.Errorf("authors %q total %d, want the first 6 and 10", got.Authors, got.AuthorsTotal)
			}
			if got.Retraction == nil || *got.Retraction != "retracted-flagged" || got.RetractionNote == nil || *got.RetractionNote != "retracted (flagged by OpenAlex)" {
				t.Errorf("retraction fields %v %v", got.Retraction, got.RetractionNote)
			}
			if got.StanceConfidence != 0.46 {
				t.Errorf("stance_confidence %v, want 0.46", got.StanceConfidence)
			}
			if sh.Abstract != "Exactly short." || sh.AbstractTruncated || len(sh.Authors) != 6 || sh.AuthorsTotal != 6 ||
				sh.Retraction == nil || *sh.Retraction != "" || sh.RetractionNote != nil {
				t.Errorf("short study %+v", sh)
			}
		})
	}
}

// The clip by itself: the edges of 400 runes, no whitespace at all, and the
// 4-byte runes at the cut.
func TestMCPClipAbstract(t *testing.T) {
	cases := []struct {
		in       string
		want     string
		wantTrue bool
	}{
		{"", "", false},
		{strings.Repeat("é", 400), strings.Repeat("é", 400), false},
		{strings.Repeat("🧪", 401), strings.Repeat("🧪", 399) + "…", true},
		{strings.Repeat("ab ", 200), strings.Repeat("ab ", 132) + "ab…", true},
	}
	for _, c := range cases {
		got, cut := mcpClipAbstract(c.in)
		if got != c.want || cut != c.wantTrue {
			t.Errorf("mcpClipAbstract(%d runes) = %d runes %v, want %d runes %v", utf8.RuneCountInString(c.in),
				utf8.RuneCountInString(got), cut, utf8.RuneCountInString(c.want), c.wantTrue)
		}
	}
}

// T8: retracted_excluded > 0 puts the 🚩 sentence in front of the notice; for
// compare_claims it counts both claims.
func TestMCPRetractedExcludedNotice(t *testing.T) {
	k := fixtureConsensus("x", 2)
	k.RetractedExcluded = 3
	useMCPStub(t, indented(t, k), 0, "")
	cs := connectMCP(t, serveTest(t))
	_, notice, _ := callOK(t, cs, "assess_claim", map[string]any{"claim": "x"})
	if want := wantRetractedPrefix(3) + wantNoticeOK; notice != want {
		t.Errorf("notice %q, want %q", notice, want)
	}

	a, b := fixtureConsensus("a", 1), fixtureConsensus("b", 1)
	a.RetractedExcluded, b.RetractedExcluded = 1, 2
	useMCPStub(t, indented(t, cliCompare{ClaimA: a, ClaimB: b, Stronger: "tie"}), 0, "")
	cs = connectMCP(t, serveTest(t))
	text, notice, _ := callOK(t, cs, "compare_claims", map[string]any{"claim_a": "a", "claim_b": "b"})
	if want := wantRetractedPrefix(3) + wantNoticeOK; notice != want {
		t.Errorf("compare notice %q, want %q", notice, want)
	}
	if !strings.Contains(text, `"retracted_excluded":1,`) || !strings.Contains(text, `"retracted_excluded":2,`) {
		t.Errorf("per-claim retracted_excluded missing: %s", text)
	}

	useMCPStub(t, indented(t, fixtureConsensus("x", 2)), 0, "")
	cs = connectMCP(t, serveTest(t))
	text, notice, _ = callOK(t, cs, "assess_claim", map[string]any{"claim": "x"})
	if notice != wantNoticeOK || strings.Contains(text, "retracted_excluded") {
		t.Errorf("without retractions: notice %q, retracted_excluded present: %v", notice, strings.Contains(text, "retracted_excluded"))
	}
}

// T9: a failed CLI run and output that is not JSON are the fixed upstream
// error; JSON of the wrong shape is "unexpected data". Neither stderr nor the
// output reaches the client.
func TestMCPCLIErrors(t *testing.T) {
	for _, c := range mcpToolCases {
		t.Run(c.name, func(t *testing.T) {
			for _, k := range []struct {
				out    string
				code   int
				stderr string
				want   string
			}{
				{"", 1, "SECRET-STDERR upstream said something private", wantErrUpstream},
				{"SECRET-STDOUT panic\n", 2, "SECRET-STDERR goroutine 1", wantErrUpstream},
				{"SECRET-STDOUT this is not JSON\n", 0, "", wantErrUpstream},
				{`["SECRET-STDOUT"]`, 0, "", wantErrUnexpect},
			} {
				useMCPStub(t, k.out, k.code, k.stderr)
				cs := connectMCP(t, serveTest(t))
				var text string
				captureLog(t, func() { text = callErr(t, cs, c.name, c.args("vitamin D", nil)) })
				if text != k.want {
					t.Errorf("out %.30q exit %d: error %q, want %q", k.out, k.code, text, k.want)
				}
				if strings.Contains(text, "SECRET") {
					t.Errorf("tool error carries CLI text: %q", text)
				}
			}
		})
	}
}

// T10: no log line written during a tool call contains the claim, on success
// and on failure; the MCP line names the tool.
func TestMCPLogNeverContainsClaim(t *testing.T) {
	const claim = "ZEBRA-CLAIM-7731 vitamin D"
	for _, c := range mcpToolCases {
		t.Run(c.name, func(t *testing.T) {
			for _, k := range []struct {
				out  string
				code int
			}{{c.okFixture(t), 0}, {"", 1}, {"not json", 0}} {
				useMCPStub(t, k.out, k.code, "")
				cs := connectMCP(t, serveTest(t))
				logged := captureLog(t, func() { callTool(t, cs, c.name, c.args(claim, nil)) })
				if strings.Contains(logged, "ZEBRA") {
					t.Errorf("the log contains the claim:\n%s", logged)
				}
				if !strings.Contains(logged, "mcp: tool="+c.name+" ") {
					t.Errorf("no mcp log line for %s:\n%s", c.name, logged)
				}
			}
		})
	}
}

// T11: /mcp and /api use the same cache key, so they share the Redis cache:
// an MCP miss stores its bytes under cacheKey(sub, limit, normalized claims)
// and the web endpoint then answers from them without a CLI run; a web miss
// serves the next MCP call the same way.
func TestMCPSharesTheWebCache(t *testing.T) {
	for _, c := range mcpToolCases {
		t.Run(c.name, func(t *testing.T) {
			out := c.okFixture(t)
			stub := useMCPStub(t, out, 0, "")
			rs := newStubRedis(t, "ok", "")
			useCache(t, &redisCache{addr: rs.addr()})
			ts := serveTest(t)
			cs := connectMCP(t, ts)
			const limit = 7

			callOK(t, cs, c.name, c.args("  shared   claim ", limit))
			cacheStore.waitForWrites()
			key := cacheKey(c.sub, limit, c.claims("shared claim"))
			rs.mu.Lock()
			stored, ok := rs.data[key]
			rs.mu.Unlock()
			if !ok || string(stored) != strings.TrimSpace(out) {
				t.Fatalf("no cache entry under the web key %s (ok=%v)", key, ok)
			}
			resp, err := http.Post(ts.URL+c.webPath, "application/json", strings.NewReader(c.webBody("shared claim", limit)))
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != 200 || stub.count(t) != 1 {
				t.Errorf("web after MCP: status %d, CLI runs %d, want 200 and 1", resp.StatusCode, stub.count(t))
			}

			resp, err = http.Post(ts.URL+c.webPath, "application/json", strings.NewReader(c.webBody("web first", 9)))
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			cacheStore.waitForWrites()
			callOK(t, cs, c.name, c.args("web   first", 9))
			if n := stub.count(t); n != 2 {
				t.Errorf("MCP after web: CLI runs %d, want 2 (the MCP call is a hit)", n)
			}
		})
	}
}

// T12: a cache hit spawns no CLI and its bytes are the result.
func TestMCPCacheHitSpawnsNoCLI(t *testing.T) {
	for _, c := range mcpToolCases {
		t.Run(c.name, func(t *testing.T) {
			stub := useMCPStub(t, "SHOULD-NOT-RUN", 1, "")
			rs := newStubRedis(t, "ok", "")
			useCache(t, &redisCache{addr: rs.addr()})
			rs.mu.Lock()
			rs.data[cacheKey(c.sub, c.def, c.claims("cached claim"))] = []byte(c.okFixture(t))
			rs.mu.Unlock()
			cs := connectMCP(t, serveTest(t))
			_, _, status := callOK(t, cs, c.name, c.args("cached claim", nil))
			if status != "ok" {
				t.Errorf("status %q, want ok", status)
			}
			if n := stub.count(t); n != 0 {
				t.Errorf("a cache hit ran the CLI %d time(s)", n)
			}
		})
	}
}

// T13: a browser POST from another origin is refused before the SDK.
func TestMCPCrossOriginPostIsRefused(t *testing.T) {
	stub := useMCPStub(t, fixtureGaps, 0, "")
	ts := serveTest(t)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"evidence_gaps","arguments":{"claim":"x"}}}`
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("status %d, want 403", resp.StatusCode)
	}
	if n := stub.count(t); n != 0 {
		t.Errorf("a refused request ran the CLI %d time(s)", n)
	}
}

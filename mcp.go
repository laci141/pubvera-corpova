package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The /mcp endpoint lets Claude (claude.ai, the desktop app, the mobile apps)
// call the five keyless analyses the web page offers, as MCP tools. Same design
// as pubvera-retractis' mcp.go.
//
// Tools (all read-only: they only read OpenAlex through the child CLI and
// change nothing anywhere; all keyless: the child CLI never gets a key, no LLM
// runs and no tier header is read):
//
//   - assess_claim {claim, limit}: runs consensus; limit default 40, max 60.
//   - evidence_pyramid {claim, limit}: runs evidence; default 50, max 100.
//   - evidence_gaps {claim, limit}: runs gaps; default 60, max 100.
//   - check_controversy {claim, limit}: runs controversies; default 50, max 60.
//   - compare_claims {claim_a, claim_b, limit}: runs compare; default 40, max 40.
//
// Every run builds its argv with claimArgs(sub, limit, claims...) and its cache
// key with cacheKey(sub, limit, claims) from claims normalized by
// normalizeClaim, exactly as the /api handlers do, and goes through
// runSharedCLI. So /mcp and /api share the Redis cache, the single-flight group
// and the four shared CLI slots (cliSem), and a claim starting with "-" is read
// as text after the "--".
//
// Cost (measured on the live server, 2026-12-04, CLI output bytes and time):
//
//   - consensus: 68363 bytes, 1 s; 47627 of those bytes were abstracts.
//   - evidence: 2211 bytes. gaps: 560 bytes. controversies: 13728 bytes.
//     (The others took 1 to 2 s.)
//   - compare: 127222 bytes, 8 s: over the 80000-byte budget on its own.
//
// So abstracts are clipped to mcpAbstractRunes at a word boundary, and the
// whole result is held to mcpResultBudget bytes, notice included: over it,
// studies are cut from the END (compare_claims and check_controversy trim
// their two lists evenly) and the notice says so (⚠️ RESULTS CUT, status cut).
//
// Why two slots: compare took 8 s, the others 1 to 2 s. With mcpSlots = 2 and
// mcpSlotWait = 6 s, a third call waits for one of two short runs to finish
// instead of failing at once. Each run also takes one of the four shared CLI
// slots in runSharedCLI, so /mcp can never hold more than two of them and the
// web page keeps at least two.
//
// Transport choices, all set in newMCPHandler:
//
//   - Stateless: no Mcp-Session-Id, no per-client state kept in memory. One
//     POST is one complete call, so a restart or a deploy loses nothing.
//   - JSONResponse: answers are application/json, not an event stream. Every
//     tool returns one result and never streams progress.
//   - MaxRequestBodyBytes: 64 KiB; a call is a few hundred bytes plus at most
//     two 500-character claims.
//
// Access control is NOT in this file: Caddy decides who reaches /mcp. What
// this file adds, in the order a call meets them: input validation, two MCP
// runs at a time (mcpSem), a byte budget per result, and cross-origin
// protection against browser requests.
//
// Logging: a claim is never logged. The log line names the tool, the limit,
// the status and the byte count; CLI stderr stays in runCLIOnce's own line and
// never reaches the client.

// mcpSlots is how many MCP tool calls may run at once. Two: see above.
const mcpSlots = 2

// mcpSem is the MCP slot. A call that finds it taken waits up to mcpSlotWait
// (a var so tests can shorten it) and then fails as busy.
var (
	mcpSem      = make(chan struct{}, mcpSlots)
	mcpSlotWait = 6 * time.Second
)

// mcpResultBudget caps the bytes of one tool result: the whole marshalled
// envelope, notice included.
const mcpResultBudget = 80000

// mcpAbstractRunes caps one abstract in a result, the "…" included.
// mcpAbstractCutWindow is how far back from the cap the clip looks for a word
// boundary before it cuts on a rune boundary instead.
const (
	mcpAbstractRunes     = 400
	mcpAbstractCutWindow = 80
)

// mcpAuthorsMax caps the authors listed per study; authors_total keeps the
// full count.
const mcpAuthorsMax = 6

// The fixed notices. Every successful result starts with one of them.
const (
	mcpNoticeOK   = "ℹ️ HEURISTIC RESULT — the stance labels and the score come from keyword rules on titles and abstracts, not from a human or an AI reading, and are not a peer-reviewed conclusion. Read the abstracts in studies yourself before saying what the evidence shows, and tell the user the score is heuristic."
	mcpNoticeNone = "ℹ️ NO STUDIES — no relevant works were found for this claim. Absence of results is not evidence that nothing exists."
	mcpNoticeCut  = "⚠️ RESULTS CUT — some studies were left out to fit the size limit. Tell the user the list is incomplete."
)

// mcpNoticeCountsOK is the ok notice of evidence_pyramid and evidence_gaps:
// they return counts and labels but no study list, so the notice cannot point
// to abstracts in studies.
const mcpNoticeCountsOK = "ℹ️ HEURISTIC RESULT — these counts and labels come from keyword rules on titles and abstracts of the works found, not from a human or an AI reading, and are not a peer-reviewed conclusion. Tell the user the result is heuristic and describes only the works analyzed."

// mcpRetractedPrefix starts the notice when works were kept out of the score.
func mcpRetractedPrefix(n int) string {
	return fmt.Sprintf("🚩 %d retracted work(s) were kept out of the score; see retraction in studies. ", n)
}

// mcpNoticesPrefix does the same for notices and replies about other papers.
func mcpNoticesPrefix(n int) string {
	return fmt.Sprintf("📄 %d notice(s) or replies about other papers were kept out of the score; see notice_type in studies. ", n)
}

// mcpInstructions is sent to the client at initialize.
const mcpInstructions = "Corpova assesses scientific claims against the published literature (OpenAlex) with keyword heuristics: no AI reads the studies and no key is used. " +
	"Every tool result starts with a notice field: read it first and follow it. " +
	"\"ℹ️ HEURISTIC RESULT\" means the labels, counts and scores come from keyword rules, not from a human or an AI reading: tell the user so. Where a result lists studies, read their abstracts yourself before stating what the evidence shows. " +
	"\"⚠️ RESULTS CUT\" means the study list is incomplete and the user must be told. " +
	"An error \"server busy, retry shortly\" means wait a few seconds before calling again."

// mcpBusyRule ends every tool description.
const mcpBusyRule = "An error \"server busy, retry shortly\" means wait a few seconds and call again."

// mcpCommon is said in every tool description.
const mcpCommon = "Results are heuristic and keyless: stance labels and scores come from keyword rules on titles and abstracts, no AI reads the studies. " +
	"Claims up to 500 characters. " +
	"Read the \"notice\" field first: if it says RESULTS CUT, the user must be told the list is incomplete. "

const (
	mcpAssessDescription = "Assess how far the published literature (OpenAlex) supports one scientific claim. " +
		"Returns verdict, consensus_score, confidence, evidence_strength, the study counts by stance, the top supporting and refuting works, " +
		"and the analyzed studies (title, authors, journal, year, doi, cited_by, design, stance, abstract clipped to 400 characters, retraction). " +
		"limit: works to analyze, default 40, max 60. " + mcpCommon + mcpBusyRule
	mcpPyramidDescription = "Show the evidence pyramid for one claim: how many of the matching works are meta-analyses, systematic reviews, RCTs, cohort studies and so on, with one example per design. " +
		"limit: works to classify, default 50, max 100. " + mcpCommon + mcpBusyRule
	mcpGapsDescription = "Find research gaps for one claim: what the matching literature lacks (designs, populations, recent work), from total_matches and the analyzed works. " +
		"limit: works to analyze, default 60, max 100. " + mcpCommon + mcpBusyRule
	mcpControversyDescription = "Check whether one claim is contested: the supporting and refuting sides with their studies, a controversy_score from 0 (settled) to 1 (contested) and contested. " +
		"limit: works to analyze, default 50, max 60. " + mcpCommon + mcpBusyRule
	mcpCompareDescription = "Compare two scientific claims: the same assessment as assess_claim for claim_a and for claim_b, and which has stronger_support. " +
		"Takes the longest of the tools, several seconds. " +
		"limit: works to analyze per claim, default 40, max 40. " + mcpCommon + mcpBusyRule
)

// Tool inputs. The jsonschema tags become the field descriptions Claude
// reads; a field without omitempty is required in the generated schema.

type mcpClaimInput struct {
	Claim string `json:"claim" jsonschema:"the scientific claim, for example vitamin D reduces respiratory infections; 1 to 500 characters"`
	Limit int    `json:"limit,omitempty" jsonschema:"how many works to analyze; 0 or absent means the default, above the maximum means the maximum"`
}

type mcpCompareInput struct {
	ClaimA string `json:"claim_a" jsonschema:"the first claim; 1 to 500 characters"`
	ClaimB string `json:"claim_b" jsonschema:"the second claim; 1 to 500 characters"`
	Limit  int    `json:"limit,omitempty" jsonschema:"how many works to analyze per claim, default 40, max 40"`
}

// readOnlyTool marks a tool as reading only. OpenWorldHint is true: the tools
// reach OpenAlex. DestructiveHint is set to false explicitly, because MCP reads
// a missing destructiveHint as true.
func readOnlyTool(name, title, description string) *mcp.Tool {
	openWorld, destructive := true, false
	return &mcp.Tool{
		Name:        name,
		Title:       title,
		Description: description,
		Annotations: &mcp.ToolAnnotations{
			Title:           title,
			ReadOnlyHint:    true,
			IdempotentHint:  true,
			DestructiveHint: &destructive,
			OpenWorldHint:   &openWorld,
		},
	}
}

// newMCPServer builds the MCP server with its five tools. One server serves
// every request: the handler is stateless and the tools keep no state.
func newMCPServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{
		Name:    "corpova",
		Title:   "Corpova",
		Version: appVersion,
	}, &mcp.ServerOptions{Instructions: mcpInstructions})

	mcp.AddTool(s, readOnlyTool("assess_claim", "Assess a scientific claim", mcpAssessDescription), mcpAssess)
	mcp.AddTool(s, readOnlyTool("evidence_pyramid", "Evidence pyramid for a claim", mcpPyramidDescription), mcpPyramid)
	mcp.AddTool(s, readOnlyTool("evidence_gaps", "Research gaps for a claim", mcpGapsDescription), mcpGaps)
	mcp.AddTool(s, readOnlyTool("check_controversy", "Check whether a claim is contested", mcpControversyDescription), mcpControversy)
	mcp.AddTool(s, readOnlyTool("compare_claims", "Compare two scientific claims", mcpCompareDescription), mcpCompare)
	return s
}

// newMCPHandler returns the HTTP handler for /mcp.
//
// The cross-origin wrapper refuses POSTs that a browser marks as coming from
// another site (Sec-Fetch-Site / Origin), so a web page cannot use a visitor's
// browser to call /mcp. Server-to-server calls, which is what Claude makes,
// carry neither header and pass.
func newMCPHandler() http.Handler {
	s := newMCPServer()
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		MaxRequestBodyBytes:          64 << 10,
		PropagateRequestCancellation: true,
	})
	return http.NewCrossOriginProtection().Handler(h)
}

// mcpClaimArg normalizes a claim the way the /api handlers do and checks it.
// field names the argument in the error ("claim", "claim_a", "claim_b").
func mcpClaimArg(field, v string) (string, error) {
	v = normalizeClaim(v)
	if v == "" {
		return "", errors.New(field + " is required")
	}
	if msg := claimTooLong(field, v); msg != "" {
		return "", errors.New(msg)
	}
	return v, nil
}

// mcpLimit turns the limit a tool was given into the --limit it sends: 0 or
// less is the default, above max is max.
func mcpLimit(limit, def, max int) int {
	if limit <= 0 {
		return def
	}
	if limit > max {
		return max
	}
	return limit
}

// Tool error messages. The CLI's own errors are never passed on: they carry
// stderr, which can hold upstream text.
var (
	errMCPBusy       = errors.New("server busy, retry shortly")
	errMCPStopped    = errors.New("request stopped, try again")
	errMCPUpstream   = errors.New("upstream data source failed, try again later")
	errMCPUnexpected = errors.New("unexpected data")
	errMCPTooLarge   = errors.New("result too large")
)

// mcpAcquire takes the MCP slot, waiting up to mcpSlotWait for it.
func mcpAcquire(ctx context.Context) error {
	select {
	case mcpSem <- struct{}{}:
		return nil
	default:
	}
	t := time.NewTimer(mcpSlotWait)
	defer t.Stop()
	select {
	case mcpSem <- struct{}{}:
		return nil
	case <-t.C:
		return errMCPBusy
	case <-ctx.Done():
		return ctx.Err()
	}
}

func mcpRelease() { <-mcpSem }

// mcpCLIError is the short message a tool error carries for a failed run. A
// full shared CLI semaphore (the 503 cliError) is busy like a full mcpSem.
func mcpCLIError(ctx context.Context, err error) error {
	var ce *cliError
	switch {
	case errors.Is(err, errMCPBusy), errors.As(err, &ce) && ce.status == http.StatusServiceUnavailable:
		return errMCPBusy
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), ctx.Err() != nil:
		return errMCPStopped
	default:
		return errMCPUpstream
	}
}

// mcpRun runs one CLI subcommand for a tool through runSharedCLI, inside an
// MCP slot and the same requestBudget a web request gets.
func mcpRun(ctx context.Context, tool, sub string, limit int, claims []string) ([]byte, error) {
	if err := mcpAcquire(ctx); err != nil {
		e := mcpCLIError(ctx, err)
		log.Printf("mcp: tool=%s limit=%d error=%q", tool, limit, e)
		return nil, e
	}
	defer mcpRelease()
	ctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	out, err := runSharedCLI(ctx, cacheKey(sub, limit, claims), claimArgs(sub, limit, claims...))
	if err != nil {
		e := mcpCLIError(ctx, err)
		log.Printf("mcp: tool=%s limit=%d error=%q", tool, limit, e)
		return nil, e
	}
	return out, nil
}

// mcpFinish logs the call and wraps a result text, or maps a build error.
func mcpFinish(tool string, limit int, start time.Time, status string, text string, err error) (*mcp.CallToolResult, any, error) {
	if err != nil {
		log.Printf("mcp: tool=%s limit=%d error=%q", tool, limit, err)
		return nil, nil, err
	}
	log.Printf("mcp: tool=%s limit=%d status=%s bytes=%d ms=%d", tool, limit, status, len(text), time.Since(start).Milliseconds())
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
}

// mcpMarshal writes v as compact JSON. The emoji and the dash stay UTF-8
// characters, and SetEscapeHTML(false) keeps "&", "<" and ">" in titles as
// they are.
func mcpMarshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// mcpDecode decodes the CLI's JSON into v. Unknown fields are ignored and
// missing ones stay zero; anything else that does not fit is unexpected data.
func mcpDecode(out []byte, v any) error {
	if err := json.Unmarshal(out, v); err != nil {
		return errMCPUnexpected
	}
	return nil
}

// mcpFit marshals env; while it is over mcpResultBudget and cut can still
// drop a study (cut returns false when nothing is left to drop), it cuts and
// tries again. cut sets the cut notice and status itself.
func mcpFit(env any, cut func() bool) (string, error) {
	for {
		b, err := mcpMarshal(env)
		if err != nil {
			return "", errMCPUnexpected
		}
		if len(b) <= mcpResultBudget {
			return string(b), nil
		}
		if !cut() {
			return "", errMCPTooLarge
		}
	}
}

// mcpNotice returns the notice for status, with the 🚩 sentence in front when
// retracted works, or notices and replies, were kept out of the score.
func mcpNotice(status string, retracted, notices int) string {
	n := mcpNoticeOK
	switch status {
	case "none":
		n = mcpNoticeNone
	case "cut":
		n = mcpNoticeCut
	}
	if notices > 0 {
		n = mcpNoticesPrefix(notices) + n
	}
	if retracted > 0 {
		n = mcpRetractedPrefix(retracted) + n
	}
	return n
}

// mcpCountsNotice is mcpNotice for the tools without a study list: the ok
// notice is mcpNoticeCountsOK, every other status keeps its notice.
func mcpCountsNotice(status string) string {
	if status == "ok" {
		return mcpNoticeCountsOK
	}
	return mcpNotice(status, 0, 0)
}

// mcpStatus is none when there is nothing to show, else ok.
func mcpStatus(empty bool) string {
	if empty {
		return "none"
	}
	return "ok"
}

// ------ studies ------

// cliStudy is one study as the CLI prints it (workBrief). Authors is raw:
// older CLI builds printed objects with a name field instead of strings.
type cliStudy struct {
	Title             string          `json:"title"`
	Authors           json.RawMessage `json:"authors"`
	Journal           string          `json:"journal"`
	Year              int             `json:"year"`
	DOI               string          `json:"doi"`
	CitedBy           int             `json:"cited_by_count"`
	Design            string          `json:"design"`
	Stance            string          `json:"stance"`
	StanceConf        float64         `json:"stance_confidence"`
	Abstract          string          `json:"abstract"`
	AbstractTruncated bool            `json:"abstract_truncated"`
	Retraction        string          `json:"retraction"`
	RetractionNote    string          `json:"retraction_note"`
	Notice            string          `json:"notice"`
	NoticeNote        string          `json:"notice_note"`
}

// mcpStudy is one study in a result, in this key order.
type mcpStudy struct {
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
	Retraction        string   `json:"retraction"`
	RetractionNote    string   `json:"retraction_note,omitempty"`
	// Not "notice": that is the field every result starts with.
	NoticeType string `json:"notice_type,omitempty"`
	NoticeNote string `json:"notice_note,omitempty"`
}

// mcpBrief is one entry of top_supporting or top_refuting.
type mcpBrief struct {
	Title  string `json:"title"`
	Year   int    `json:"year"`
	DOI    string `json:"doi"`
	Stance string `json:"stance"`
}

// mcpAuthors reads the CLI's author list: strings, or objects with a name.
func mcpAuthors(raw json.RawMessage) []string {
	var names []string
	if json.Unmarshal(raw, &names) == nil {
		return names
	}
	var objs []struct {
		Name       string `json:"name"`
		AuthorName string `json:"author_name"`
	}
	if json.Unmarshal(raw, &objs) != nil {
		return nil
	}
	for _, o := range objs {
		if o.Name != "" {
			names = append(names, o.Name)
		} else if o.AuthorName != "" {
			names = append(names, o.AuthorName)
		}
	}
	return names
}

// mcpClipAbstract caps an abstract at mcpAbstractRunes runes, the "…"
// included. A longer one is cut at the last whitespace within
// mcpAbstractCutWindow runes of the cap, or on a rune boundary when there is
// none, so a multi-byte character is never split. It reports whether it cut.
func mcpClipAbstract(s string) (string, bool) {
	if utf8.RuneCountInString(s) <= mcpAbstractRunes {
		return s, false
	}
	r := []rune(s)
	limit := mcpAbstractRunes - 1
	for i := limit; i > 0 && i >= limit-mcpAbstractCutWindow; i-- {
		if unicode.IsSpace(r[i]) {
			return strings.TrimRightFunc(string(r[:i]), unicode.IsSpace) + "…", true
		}
	}
	return string(r[:limit]) + "…", true
}

func mcpStudies(in []cliStudy) []mcpStudy {
	out := make([]mcpStudy, 0, len(in))
	for _, w := range in {
		authors := mcpAuthors(w.Authors)
		total := len(authors)
		if len(authors) > mcpAuthorsMax {
			authors = authors[:mcpAuthorsMax]
		}
		if authors == nil {
			authors = []string{}
		}
		abstract, clipped := mcpClipAbstract(w.Abstract)
		out = append(out, mcpStudy{
			Title:             w.Title,
			Authors:           authors,
			AuthorsTotal:      total,
			Journal:           w.Journal,
			Year:              w.Year,
			DOI:               w.DOI,
			CitedBy:           w.CitedBy,
			Design:            w.Design,
			Stance:            w.Stance,
			StanceConfidence:  math.Round(w.StanceConf*100) / 100,
			Abstract:          abstract,
			AbstractTruncated: clipped || w.AbstractTruncated,
			Retraction:        w.Retraction,
			RetractionNote:    w.RetractionNote,
			NoticeType:        w.Notice,
			NoticeNote:        w.NoticeNote,
		})
	}
	return out
}

func mcpBriefs(in []cliStudy) []mcpBrief {
	out := make([]mcpBrief, 0, len(in))
	for _, w := range in {
		out = append(out, mcpBrief{Title: w.Title, Year: w.Year, DOI: w.DOI, Stance: w.Stance})
	}
	return out
}

// mcpTrimPair drops one study from the end of the longer of two lists (the
// second on a tie), so both are trimmed evenly. It returns false when both
// are empty.
func mcpTrimPair(a, b *[]mcpStudy) bool {
	switch {
	case len(*a) == 0 && len(*b) == 0:
		return false
	case len(*a) > len(*b):
		*a = (*a)[:len(*a)-1]
	default:
		*b = (*b)[:len(*b)-1]
	}
	return true
}

// ------ assess_claim and compare_claims ------

// cliConsensusDoc is the CLI's consensus JSON, decoded tolerantly.
type cliConsensusDoc struct {
	Claim             string     `json:"claim"`
	Verdict           string     `json:"verdict"`
	ConsensusScore    float64    `json:"consensus_score"`
	Confidence        float64    `json:"confidence"`
	EvidenceStrength  string     `json:"evidence_strength"`
	NearUnanimous     bool       `json:"near_unanimous"`
	ApexDesign        string     `json:"apex_design"`
	StudyCount        int        `json:"study_count"`
	Supporting        int        `json:"supporting"`
	Refuting          int        `json:"refuting"`
	Mixed             int        `json:"mixed"`
	Inconclusive      int        `json:"inconclusive"`
	TotalCitations    int        `json:"total_citations"`
	RetractedExcluded int        `json:"retracted_excluded"`
	NoticesExcluded   int        `json:"notices_excluded"`
	StanceMethod      string     `json:"stance_method"`
	RelevanceGate     string     `json:"relevance_gate"`
	TopSupporting     []cliStudy `json:"top_supporting"`
	TopRefuting       []cliStudy `json:"top_refuting"`
	AllStudies        []cliStudy `json:"all_studies"`
	Note              string     `json:"note"`
}

// mcpClaimData is the assess_claim data, in this key order; compare_claims
// carries one per claim. The scores are the CLI's, never recomputed.
type mcpClaimData struct {
	Claim             string     `json:"claim"`
	Verdict           string     `json:"verdict"`
	ConsensusScore    float64    `json:"consensus_score"`
	Confidence        float64    `json:"confidence"`
	EvidenceStrength  string     `json:"evidence_strength"`
	ApexDesign        string     `json:"apex_design"`
	NearUnanimous     bool       `json:"near_unanimous,omitempty"`
	StudyCount        int        `json:"study_count"`
	Supporting        int        `json:"supporting"`
	Refuting          int        `json:"refuting"`
	Mixed             int        `json:"mixed"`
	Inconclusive      int        `json:"inconclusive"`
	TotalCitations    int        `json:"total_citations"`
	RetractedExcluded int        `json:"retracted_excluded,omitempty"`
	NoticesExcluded   int        `json:"notices_excluded,omitempty"`
	StanceMethod      string     `json:"stance_method"`
	RelevanceGate     string     `json:"relevance_gate"`
	CLINote           string     `json:"cli_note"`
	TopSupporting     []mcpBrief `json:"top_supporting"`
	TopRefuting       []mcpBrief `json:"top_refuting"`
	Studies           []mcpStudy `json:"studies"`
}

func mcpClaimDataOf(d cliConsensusDoc) mcpClaimData {
	return mcpClaimData{
		Claim:             d.Claim,
		Verdict:           d.Verdict,
		ConsensusScore:    d.ConsensusScore,
		Confidence:        d.Confidence,
		EvidenceStrength:  d.EvidenceStrength,
		ApexDesign:        d.ApexDesign,
		NearUnanimous:     d.NearUnanimous,
		StudyCount:        d.StudyCount,
		Supporting:        d.Supporting,
		Refuting:          d.Refuting,
		Mixed:             d.Mixed,
		Inconclusive:      d.Inconclusive,
		TotalCitations:    d.TotalCitations,
		RetractedExcluded: d.RetractedExcluded,
		NoticesExcluded:   d.NoticesExcluded,
		StanceMethod:      d.StanceMethod,
		RelevanceGate:     d.RelevanceGate,
		CLINote:           d.Note,
		TopSupporting:     mcpBriefs(d.TopSupporting),
		TopRefuting:       mcpBriefs(d.TopRefuting),
		Studies:           mcpStudies(d.AllStudies),
	}
}

// mcpAssessEnvelope is what assess_claim returns: notice, status, then the
// claim data, in this key order.
type mcpAssessEnvelope struct {
	Notice string `json:"notice"`
	Status string `json:"status"`
	mcpClaimData
}

func mcpAssess(ctx context.Context, _ *mcp.CallToolRequest, in mcpClaimInput) (*mcp.CallToolResult, any, error) {
	const tool, sub = "assess_claim", "consensus"
	start := time.Now()
	claim, err := mcpClaimArg("claim", in.Claim)
	if err != nil {
		return nil, nil, err
	}
	limit := mcpLimit(in.Limit, 40, 60)
	out, err := mcpRun(ctx, tool, sub, limit, []string{claim})
	if err != nil {
		return nil, nil, err
	}
	text, status, err := mcpAssessText(out)
	return mcpFinish(tool, limit, start, status, text, err)
}

func mcpAssessText(out []byte) (text, status string, err error) {
	var doc cliConsensusDoc
	if err := mcpDecode(out, &doc); err != nil {
		return "", "", err
	}
	env := mcpAssessEnvelope{mcpClaimData: mcpClaimDataOf(doc)}
	env.Status = mcpStatus(len(env.Studies) == 0)
	env.Notice = mcpNotice(env.Status, env.RetractedExcluded, env.NoticesExcluded)
	text, err = mcpFit(&env, func() bool {
		if len(env.Studies) == 0 {
			return false
		}
		env.Studies = env.Studies[:len(env.Studies)-1]
		env.Status = "cut"
		env.Notice = mcpNotice(env.Status, env.RetractedExcluded, env.NoticesExcluded)
		return true
	})
	return text, env.Status, err
}

// mcpCompareEnvelope is what compare_claims returns, in this key order.
type mcpCompareEnvelope struct {
	Notice          string       `json:"notice"`
	Status          string       `json:"status"`
	ClaimA          mcpClaimData `json:"claim_a"`
	ClaimB          mcpClaimData `json:"claim_b"`
	StrongerSupport string       `json:"stronger_support"`
	CLINote         string       `json:"cli_note"`
}

func mcpCompare(ctx context.Context, _ *mcp.CallToolRequest, in mcpCompareInput) (*mcp.CallToolResult, any, error) {
	const tool, sub = "compare_claims", "compare"
	start := time.Now()
	a, err := mcpClaimArg("claim_a", in.ClaimA)
	if err != nil {
		return nil, nil, err
	}
	b, err := mcpClaimArg("claim_b", in.ClaimB)
	if err != nil {
		return nil, nil, err
	}
	limit := mcpLimit(in.Limit, 40, 40)
	out, err := mcpRun(ctx, tool, sub, limit, []string{a, b})
	if err != nil {
		return nil, nil, err
	}
	text, status, err := mcpCompareText(out)
	return mcpFinish(tool, limit, start, status, text, err)
}

func mcpCompareText(out []byte) (text, status string, err error) {
	var doc struct {
		ClaimA   cliConsensusDoc `json:"claim_a"`
		ClaimB   cliConsensusDoc `json:"claim_b"`
		Stronger string          `json:"stronger_support"`
		Note     string          `json:"note"`
	}
	if err := mcpDecode(out, &doc); err != nil {
		return "", "", err
	}
	env := mcpCompareEnvelope{
		ClaimA:          mcpClaimDataOf(doc.ClaimA),
		ClaimB:          mcpClaimDataOf(doc.ClaimB),
		StrongerSupport: doc.Stronger,
		CLINote:         doc.Note,
	}
	retracted := env.ClaimA.RetractedExcluded + env.ClaimB.RetractedExcluded
	notices := env.ClaimA.NoticesExcluded + env.ClaimB.NoticesExcluded
	env.Status = mcpStatus(len(env.ClaimA.Studies) == 0 && len(env.ClaimB.Studies) == 0)
	env.Notice = mcpNotice(env.Status, retracted, notices)
	text, err = mcpFit(&env, func() bool {
		if !mcpTrimPair(&env.ClaimA.Studies, &env.ClaimB.Studies) {
			return false
		}
		env.Status = "cut"
		env.Notice = mcpNotice(env.Status, retracted, notices)
		return true
	})
	return text, env.Status, err
}

// ------ check_controversy ------

// mcpControversyEnvelope is what check_controversy returns, in this key order.
type mcpControversyEnvelope struct {
	Notice           string     `json:"notice"`
	Status           string     `json:"status"`
	Query            string     `json:"query"`
	StudyCount       int        `json:"study_count"`
	Supporting       int        `json:"supporting"`
	Refuting         int        `json:"refuting"`
	Mixed            int        `json:"mixed"`
	Inconclusive     int        `json:"inconclusive"`
	ControversyScore float64    `json:"controversy_score"`
	Contested        bool       `json:"contested"`
	RelevanceGate    string     `json:"relevance_gate"`
	SupportingSide   []mcpStudy `json:"supporting_side"`
	RefutingSide     []mcpStudy `json:"refuting_side"`
	CLINote          string     `json:"cli_note"`
}

func mcpControversy(ctx context.Context, _ *mcp.CallToolRequest, in mcpClaimInput) (*mcp.CallToolResult, any, error) {
	const tool, sub = "check_controversy", "controversies"
	start := time.Now()
	claim, err := mcpClaimArg("claim", in.Claim)
	if err != nil {
		return nil, nil, err
	}
	limit := mcpLimit(in.Limit, 50, 60)
	out, err := mcpRun(ctx, tool, sub, limit, []string{claim})
	if err != nil {
		return nil, nil, err
	}
	text, status, err := mcpControversyText(out)
	return mcpFinish(tool, limit, start, status, text, err)
}

func mcpControversyText(out []byte) (text, status string, err error) {
	var doc struct {
		Query            string     `json:"query"`
		StudyCount       int        `json:"study_count"`
		Supporting       int        `json:"supporting"`
		Refuting         int        `json:"refuting"`
		Mixed            int        `json:"mixed"`
		Inconclusive     int        `json:"inconclusive"`
		ControversyScore float64    `json:"controversy_score"`
		Contested        bool       `json:"contested"`
		RelevanceGate    string     `json:"relevance_gate"`
		SupportingSide   []cliStudy `json:"supporting_side"`
		RefutingSide     []cliStudy `json:"refuting_side"`
		Note             string     `json:"note"`
	}
	if err := mcpDecode(out, &doc); err != nil {
		return "", "", err
	}
	env := mcpControversyEnvelope{
		Query:            doc.Query,
		StudyCount:       doc.StudyCount,
		Supporting:       doc.Supporting,
		Refuting:         doc.Refuting,
		Mixed:            doc.Mixed,
		Inconclusive:     doc.Inconclusive,
		ControversyScore: doc.ControversyScore,
		Contested:        doc.Contested,
		RelevanceGate:    doc.RelevanceGate,
		SupportingSide:   mcpStudies(doc.SupportingSide),
		RefutingSide:     mcpStudies(doc.RefutingSide),
		CLINote:          doc.Note,
	}
	env.Status = mcpStatus(env.StudyCount == 0 && len(env.SupportingSide) == 0 && len(env.RefutingSide) == 0)
	env.Notice = mcpNotice(env.Status, 0, 0)
	text, err = mcpFit(&env, func() bool {
		if !mcpTrimPair(&env.SupportingSide, &env.RefutingSide) {
			return false
		}
		env.Status = "cut"
		env.Notice = mcpNotice(env.Status, 0, 0)
		return true
	})
	return text, env.Status, err
}

// ------ evidence_pyramid ------

// mcpLevel is one level of the pyramid, in this key order.
type mcpLevel struct {
	Design      string  `json:"design"`
	Count       int     `json:"count"`
	Pct         float64 `json:"pct"`
	Example     string  `json:"example"`
	ExampleDOI  string  `json:"example_doi"`
	ExampleYear int     `json:"example_year"`
}

// mcpPyramidEnvelope is what evidence_pyramid returns, in this key order.
type mcpPyramidEnvelope struct {
	Notice              string     `json:"notice"`
	Status              string     `json:"status"`
	Query               string     `json:"query"`
	StudyCount          int        `json:"study_count"`
	ApexDesign          string     `json:"apex_design"`
	ClassifiedByPubtype int        `json:"classified_by_pubtype"`
	Pyramid             []mcpLevel `json:"pyramid"`
	CLINote             string     `json:"cli_note"`
}

func mcpPyramid(ctx context.Context, _ *mcp.CallToolRequest, in mcpClaimInput) (*mcp.CallToolResult, any, error) {
	const tool, sub = "evidence_pyramid", "evidence"
	start := time.Now()
	claim, err := mcpClaimArg("claim", in.Claim)
	if err != nil {
		return nil, nil, err
	}
	limit := mcpLimit(in.Limit, 50, 100)
	out, err := mcpRun(ctx, tool, sub, limit, []string{claim})
	if err != nil {
		return nil, nil, err
	}
	text, status, err := mcpPyramidText(out)
	return mcpFinish(tool, limit, start, status, text, err)
}

func mcpPyramidText(out []byte) (text, status string, err error) {
	var doc struct {
		Query           string     `json:"query"`
		StudyCount      int        `json:"study_count"`
		ApexDesign      string     `json:"apex_design"`
		ClassifiedByPub int        `json:"classified_by_pubtype"`
		Pyramid         []mcpLevel `json:"pyramid"`
		Note            string     `json:"note"`
	}
	if err := mcpDecode(out, &doc); err != nil {
		return "", "", err
	}
	env := mcpPyramidEnvelope{
		Query:               doc.Query,
		StudyCount:          doc.StudyCount,
		ApexDesign:          doc.ApexDesign,
		ClassifiedByPubtype: doc.ClassifiedByPub,
		Pyramid:             doc.Pyramid,
		CLINote:             doc.Note,
	}
	if env.Pyramid == nil {
		env.Pyramid = []mcpLevel{}
	}
	env.Status = mcpStatus(env.StudyCount == 0)
	env.Notice = mcpCountsNotice(env.Status)
	// Measured at 2211 bytes: there are no studies to cut, so a result over
	// the budget is an error rather than a partial pyramid.
	text, err = mcpFit(&env, func() bool { return false })
	return text, env.Status, err
}

// ------ evidence_gaps ------

// mcpFinding is one gap finding, in this key order.
type mcpFinding struct {
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
}

// mcpGapsEnvelope is what evidence_gaps returns, in this key order.
type mcpGapsEnvelope struct {
	Notice           string       `json:"notice"`
	Status           string       `json:"status"`
	Query            string       `json:"query"`
	TotalMatches     int          `json:"total_matches"`
	Analyzed         int          `json:"analyzed"`
	LatestYear       int          `json:"latest_year"`
	HasRCTOrStronger bool         `json:"has_rct_or_stronger"`
	Findings         []mcpFinding `json:"findings"`
	CLINote          string       `json:"cli_note"`
}

func mcpGaps(ctx context.Context, _ *mcp.CallToolRequest, in mcpClaimInput) (*mcp.CallToolResult, any, error) {
	const tool, sub = "evidence_gaps", "gaps"
	start := time.Now()
	claim, err := mcpClaimArg("claim", in.Claim)
	if err != nil {
		return nil, nil, err
	}
	limit := mcpLimit(in.Limit, 60, 100)
	out, err := mcpRun(ctx, tool, sub, limit, []string{claim})
	if err != nil {
		return nil, nil, err
	}
	text, status, err := mcpGapsText(out)
	return mcpFinish(tool, limit, start, status, text, err)
}

func mcpGapsText(out []byte) (text, status string, err error) {
	var doc struct {
		Query        string       `json:"query"`
		TotalMatches int          `json:"total_matches"`
		Analyzed     int          `json:"analyzed"`
		LatestYear   int          `json:"latest_year"`
		HasRCT       bool         `json:"has_rct_or_stronger"`
		Findings     []mcpFinding `json:"findings"`
		Note         string       `json:"note"`
	}
	if err := mcpDecode(out, &doc); err != nil {
		return "", "", err
	}
	env := mcpGapsEnvelope{
		Query:            doc.Query,
		TotalMatches:     doc.TotalMatches,
		Analyzed:         doc.Analyzed,
		LatestYear:       doc.LatestYear,
		HasRCTOrStronger: doc.HasRCT,
		Findings:         doc.Findings,
		CLINote:          doc.Note,
	}
	if env.Findings == nil {
		env.Findings = []mcpFinding{}
	}
	env.Status = mcpStatus(env.Analyzed == 0)
	env.Notice = mcpCountsNotice(env.Status)
	// Measured at 560 bytes: nothing to cut, see evidence_pyramid.
	text, err = mcpFit(&env, func() bool { return false })
	return text, env.Status, err
}

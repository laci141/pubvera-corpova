// providers.go — the in-process BYOK LLM layer.
//
// The vendored CLI is purely heuristic/keyless: it never reads a provider key
// and never calls an LLM. All LLM work therefore happens HERE, in the web
// layer, as a post-processing step: the CLI's JSON output plus the user's
// claim(s) are sent in ONE chat-completions call to the caller-selected
// provider, which returns a structured synthesis (stance, confidence,
// reasoning, key evidence points, and now an explicit list of studies it
// judged off-topic or methodologically too weak to count). The CLI result is
// always returned verbatim; an LLM failure degrades to the heuristic result
// plus a redacted llm_error.
//
// SECURITY MODEL (same rules as main.go, do not weaken):
//   - The key lives in memory for one request and goes into exactly one
//     outbound Authorization/x-api-key header over HTTPS. Never logged,
//     never persisted, never placed in any environment.
//   - Every error string that could contain a provider response body passes
//     through redact() (exact-key removal) plus control-byte stripping and
//     truncation before it reaches a client or a log line.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// llmTimeout bounds the single synthesis call; it must fit inside the 120s
// request budget in runCLIJSON with room for the CLI run that precedes it.
const llmTimeout = 60 * time.Second

// authStyle selects how the key is presented and which wire format is used.
type authStyle int

const (
	styleOpenAI    authStyle = iota // POST {base}/chat/completions, Authorization: Bearer
	styleAnthropic                  // POST {base}/messages, x-api-key + anthropic-version
)

// providerSpec describes one BYOK provider. BaseURL is the API root WITHOUT
// the /chat/completions (or /messages) suffix; DefaultModel is used when the
// caller sends no model override.
type providerSpec struct {
	BaseURL      string
	DefaultModel string
	Style        authStyle
	// JSONFormat requests JSON-object output via the OpenAI-wire
	// response_format parameter. Only meaningful for styleOpenAI providers;
	// enabled only where the endpoint is known to accept it (openrouter).
	JSONFormat bool
}

// providers is the full BYOK registry. Everything except anthropic speaks the
// OpenAI chat-completions format; gemini via Google's OpenAI-compatibility
// endpoint, qwen via DashScope's international compatible-mode endpoint.
// openrouter is a meta-provider: its model string selects any hosted model
// (including :free ones), so the UI treats model as effectively required there.
var providers = map[string]providerSpec{
	"anthropic":  {"https://api.anthropic.com/v1", "claude-sonnet-5-6", styleAnthropic, false},
	"openai":     {"https://api.openai.com/v1", "gpt-6.2-sol", styleOpenAI, false},
	"gemini":     {"https://generativelanguage.googleapis.com/v1beta/openai", "gemini-4-hydrogen", styleOpenAI, false},
	"groq":       {"https://api.groq.com/openai/v1", "llama-3.3-70b-versatile", styleOpenAI, false},
	"mistral":    {"https://api.mistral.ai/v1", "mistral-small-latest", styleOpenAI, false},
	"deepseek":   {"https://api.deepseek.com", "deepseek-flash", styleOpenAI, false},
	"zai":        {"https://api.z.ai/api/paas/v4", "glm-5", styleOpenAI, false},
	"moonshot":   {"https://api.moonshot.ai/v1", "kimi-k2.6", styleOpenAI, false},
	"qwen":       {"https://dashscope-intl.aliyuncs.com/compatible-mode/v1", "qwen3-max", styleOpenAI, false},
	"minimax":    {"https://api.minimax.io/v1", "MiniMax-M2.7", styleOpenAI, false},
	"xai":        {"https://api.x.ai/v1", "grok-4.7", styleOpenAI, false},
	"openrouter": {"https://openrouter.ai/api/v1", "deepseek/deepseek-chat", styleOpenAI, true},
}

// deterministicProviders are the providers known to accept temperature 0.
//
// The parameter is not sent to anything else, and that is the whole point of
// keeping this list rather than a field on providerSpec: OpenAI's reasoning
// models reject any temperature other than the default, so a value sent
// blindly would turn a working provider into a hard error. A provider absent
// here gets exactly the request bytes it got before this list existed.
//
// Temperature 0 reduces run-to-run variation; it does not remove it. Providers
// batch requests and sum floating point in whatever order the batch happens to
// take, so the same question can still come back with a different verdict.
// Measured on 2026-08-25: three identical deepseek-chat runs over the same 98
// studies returned "mixed" once and "refutes" twice, while the heuristic score
// was identical every time.
var deterministicProviders = map[string]bool{
	"anthropic": true,
	"deepseek":  true,
}

// llmFailureAdvice names what the user should do about a provider failure.
// The raw provider text follows it and is what makes a bug report useful,
// but on its own it never says whether to retry, switch model, or check a
// key. Measured against the live Gemini API: 503 is transient and common,
// and the correct advice there is simply to try again.
//
// An unrecognised status returns the empty string, leaving the message
// exactly as it was before this function existed.
func llmFailureAdvice(status int) string {
	switch status {
	case 401, 403:
		return "Check your API key. "
	case 404:
		return "That model is not available — pick another from the list. "
	case 429:
		return "Rate limit reached — wait a moment and try again. "
	case 503:
		return "Provider overloaded — try again in a few minutes. "
	}
	return ""
}

// supportedProviders is the sorted name list used in error messages.
var supportedProviders = func() string {
	names := make([]string, 0, len(providers))
	for n := range providers {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}()

// excludedStudy is one study the LLM judged should not count toward the
// verdict, with a short human-readable reason (off-topic, wrong subject,
// animal/in-vitro only, etc.). Title mirrors the CLI study title so the UI can
// match it against the displayed cards.
//
// DOI is the model's copy of the study's DOI from the tool output, empty when
// the tool output carries none or the model simply did not fill it in. It
// exists so an excluded study can be matched against key_evidence mechanically
// instead of by title text, but nothing may depend on it being present: the
// same model that ignores the instruction not to cite an excluded study will
// also leave this field out.
type excludedStudy struct {
	Title  string `json:"title"`
	Reason string `json:"reason"`
	DOI    string `json:"doi,omitempty"`
}

// studyStance is the model's per-study verdict for one study it KEPT, judged
// from that study's own abstract against the claim. It sits next to the CLI's
// heuristic stance and never replaces it: the heuristic stays the reproducible
// score, this is a second opinion the user can compare row by row. Measured
// reason for it (Laci's 2026-10-16 SciFact run): heuristic 14/37 correct with
// 0/12 refuting right, LLM 32/37. Claim is "A" or "B" on a comparison (which
// claim's list the study was judged under) and empty otherwise.
type studyStance struct {
	Title  string `json:"title"`
	DOI    string `json:"doi,omitempty"`
	Claim  string `json:"claim,omitempty"`
	Stance string `json:"stance"` // supports | refutes | mixed | unclear
	Reason string `json:"reason,omitempty"`
}

// maxStudyStances caps the list like the other model-filled lists: the prompt
// sends at most maxStudiesForLLM studies per claim, two claims on a compare.
const maxStudyStances = 60

// keyEvidencePoint is one key_evidence entry: the short point the model wrote,
// plus the DOI of the study that point cites when it cites a single study. DOI
// is empty for a point that draws on several studies or none, and for every
// response that ignores the object schema and returns bare strings.
type keyEvidencePoint struct {
	Point string `json:"point"`
	DOI   string `json:"doi,omitempty"`
}

// keyEvidenceList accepts BOTH shapes of key_evidence: the array of bare
// strings the prompt asked for before it started asking for DOIs, and the
// array of {"point","doi"} objects it asks for now.
//
// A model that ignores the new schema is the expected case, not an exception —
// this whole feature exists because the model ignores the instruction that
// forbids citing a study it excluded. If the parser rejected the old shape, a
// disobedient response would become a hard error and take the stance, the
// reasoning and the contradiction warning down with it, which is strictly
// worse than the warning it was supposed to produce.
type keyEvidenceList []keyEvidencePoint

// UnmarshalJSON is deliberately total: it never returns an error. key_evidence
// is a display field, so an unrecognisable value costs a few bullets, while
// failing here costs the entire verdict. Entries are kept as the model wrote
// them (empty points included) — nothing in this file removes what the model
// said, it only reports on it.
func (l *keyEvidenceList) UnmarshalJSON(data []byte) error {
	var items []json.RawMessage
	if err := json.Unmarshal(data, &items); err != nil {
		// Not an array. A single bare string is a plausible enough slip to
		// carry through as one point; anything else leaves the list empty.
		var one string
		if json.Unmarshal(data, &one) == nil {
			*l = keyEvidenceList{{Point: strings.TrimSpace(one)}}
		} else {
			*l = nil
		}
		return nil
	}
	if items == nil { // JSON null
		*l = nil
		return nil
	}
	out := make(keyEvidenceList, 0, len(items))
	for _, item := range items {
		var s string
		if json.Unmarshal(item, &s) == nil { // old shape: "point text"
			out = append(out, keyEvidencePoint{Point: strings.TrimSpace(s)})
			continue
		}
		var p keyEvidencePoint
		if json.Unmarshal(item, &p) == nil { // new shape: {"point","doi"}
			out = append(out, keyEvidencePoint{
				Point: strings.TrimSpace(p.Point),
				DOI:   strings.TrimSpace(p.DOI),
			})
			continue
		}
		// A number, an array, an object whose "point" is not a string: skip
		// the one entry rather than the whole response.
	}
	*l = out
	return nil
}

// Points returns the plain point text of every entry, for call sites that want
// the []string view key_evidence had before it carried DOIs.
func (l keyEvidenceList) Points() []string {
	out := make([]string, 0, len(l))
	for _, p := range l {
		out = append(out, p.Point)
	}
	return out
}

// llmSynthesis is the structured post-processing verdict returned to clients
// under "llm_synthesis". KeyEvidence holds 3-5 points referencing the CLI data.
// ExcludedStudies lists the studies the model set aside as irrelevant or too
// methodologically weak, so the filtering is transparent rather than silent.
type llmSynthesis struct {
	Stance          string          `json:"stance"` // supports | refutes | mixed | insufficient
	Confidence      float64         `json:"confidence"`
	Reasoning       string          `json:"reasoning"`
	KeyEvidence     keyEvidenceList `json:"key_evidence"`
	ExcludedStudies []excludedStudy `json:"excluded_studies"`
	// StudyStances is one entry per kept study; see studyStance. Omitted when
	// the model returned none, so older clients see the same payload as before.
	StudyStances []studyStance `json:"study_stances,omitempty"`
	// Contradictions names the studies the model filed under excluded_studies
	// and then cited in key_evidence anyway. It is a report, never a repair:
	// both lists still reach the client exactly as the model returned them and
	// the UI warns, because silently resolving the conflict either way would
	// put a difference between what the model said and what the user sees with
	// nothing on the screen to say so.
	Contradictions []string `json:"contradictions,omitempty"`
	Model          string   `json:"model"`
	// InputTokens and OutputTokens are the provider's own counts for this
	// call, carried out so the caller can price the request against the
	// user's budget. Zero when the provider omitted a usage block.
	InputTokens  int `json:"input_tokens,omitempty"`
	OutputTokens int `json:"output_tokens,omitempty"`
}

// maxCLIJSONForPrompt caps how much CLI output is embedded in the prompt so
// large study lists cannot blow the model's context window. Raised from 24KB
// to 56KB so the model sees more of the study list and can judge relevance on
// more titles; still well inside typical context limits.
const maxCLIJSONForPrompt = 56 * 1024

// maxStudiesForLLM caps how many all_studies entries the LLM sees — bump this
// one line to widen the LLM's view. pickStudiesForLLM chooses which entries
// they are; with ≤1500-char abstracts, 25 entries stay
// comfortably inside maxCLIJSONForPrompt. Without the trim, the naive byte cap
// cut the all_studies array mid-JSON (it is the LAST field of the CLI output),
// silently dropping exactly the data the LLM needs most while keeping the
// duplicated top_supporting/top_refuting abstracts.
const maxStudiesForLLM = 25

// maxStudiesForCompare is the per-claim cap for compare output: compare packs
// 2 claims into one prompt, so use a smaller per-claim cap to stay under the
// byte cap (2 × ~12 studies with ≤1500-char abstracts ≈ ~45KB, inside the 56KB
// maxCLIJSONForPrompt; 2 × 25 would exceed it and get cut mid-JSON).
const maxStudiesForCompare = 12

// compactForLLM shrinks the CLI JSON before it is embedded in the prompt.
// Wherever an object carries an "all_studies" array (consensus output, and the
// claim_a/claim_b sub-objects of compare output), the array is trimmed and the
// top_supporting/top_refuting lists are dropped — all_studies supersedes them,
// and keeping both would send each top study's abstract twice. The trim cap
// depends on the shape: compare output (a top-level claim_a/claim_b key) uses
// the smaller maxStudiesForCompare per claim so both study lists fit under
// maxCLIJSONForPrompt together; everything else uses maxStudiesForLLM. Output
// without all_studies (evidence, gaps, controversies, or an older CLI binary)
// is returned unchanged, as is anything that fails to parse. Only the LLM's
// copy is compacted; the client always receives the CLI JSON verbatim.
func compactForLLM(raw []byte) []byte {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return raw
	}
	maxStudies := maxStudiesForLLM
	if _, isCompare := obj["claim_a"]; isCompare {
		maxStudies = maxStudiesForCompare
	} else if _, isCompare := obj["claim_b"]; isCompare {
		maxStudies = maxStudiesForCompare
	}
	if !compactStudyObject(obj, maxStudies) {
		return raw
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return out
}

// pickStudiesForLLM chooses the max entries of a longer study list that the LLM
// reads. Taking the first max wasted places: on "vitamin D reduces fractures"
// (live 2026-12-25, 60 studies) 15 of the first 25 had no abstract or only a
// source citation, while the WHI trial and three Cochrane reviews ranked 40 to
// 59 were never read. The places go, in search-relevance order, to
//  1. studies with a readable abstract,
//  2. studies without one,
//  3. repeats of a title already taken (the same work in a second journal, or
//     an older version of the same review).
//
// The picked entries keep their original order, so the list the LLM gets is
// still ordered by relevance. Nothing is dropped from what the client receives.
func pickStudiesForLLM(list []json.RawMessage, max int) []json.RawMessage {
	if len(list) <= max {
		return list
	}
	readable, bare, repeats := []int{}, []int{}, []int{}
	titles := make([]string, len(list))
	hasAbstract := make([]bool, len(list))
	for i, raw := range list {
		var s struct {
			Title    string `json:"title"`
			Abstract string `json:"abstract"`
		}
		_ = json.Unmarshal(raw, &s) // an odd entry counts as one without abstract
		// Spaces go too: "Metaanalysis" and "Meta-analysis" are one title.
		titles[i] = strings.ReplaceAll(normStanceTitle(s.Title), " ", "")
		hasAbstract[i] = readableAbstract(s.Title, s.Abstract)
	}
	seen := map[string]bool{}
	// Readable entries first, so the copy that carries the abstract is the one
	// that keeps the title's place.
	for _, want := range []bool{true, false} {
		for i := range list {
			if hasAbstract[i] != want {
				continue
			}
			switch {
			case titles[i] != "" && seen[titles[i]]:
				repeats = append(repeats, i)
				continue
			case want:
				readable = append(readable, i)
			default:
				bare = append(bare, i)
			}
			seen[titles[i]] = true
		}
	}
	idx := append(append(readable, bare...), repeats...)[:max]
	sort.Ints(idx)
	out := make([]json.RawMessage, 0, max)
	for _, i := range idx {
		out = append(out, list[i])
	}
	return out
}

// referenceTail matches a text that ends in a journal reference ("2013;
// 158(9):691–696.") or a DOI: the whole abstract is then a citation.
var referenceTail = regexp.MustCompile(`(?i)(\b(19|20)\d\d\b[^.;]{0,12};\s*\d+[^.;]{0,30}\.?|\bdoi:\s*10\.\S+)\s*$`)

// shortAbstract is the length below which the reference and affiliation checks
// apply. A longer text says something besides them.
const shortAbstract = 500

// readableAbstract reports whether an abstract says anything about a study.
// Each rule is a form the AI set aside as "no results" on the live run of
// 2026-12-25, where 7 of the 25 places went to such records. A record that
// fails is not dropped: it only waits behind the readable ones.
func readableAbstract(title, abstract string) bool {
	a := strings.ToLower(strings.TrimSpace(abstract))
	t := strings.ToLower(strings.TrimSpace(title))
	switch {
	case a == "", normStanceTitle(a) == normStanceTitle(t): // PubMed repeats the title
		return false
	case strings.HasPrefix(a, "source citation"): // ACP Journal Club
		return false
	case strings.Contains(a, "search for more papers by this author"): // publisher page text
		return false
	case strings.HasPrefix(a, "[this retracts"),
		strings.HasSuffix(t, "[retraction]"),
		strings.HasSuffix(t, "[expression of concern]"): // a notice, not a study
		return false
	case utf8.RuneCountInString(a) >= shortAbstract:
		return true
	}
	return !referenceTail.MatchString(a) && !strings.Contains(a, "the corresponding author is")
}

// scoredStudies returns the entries that took part in the score. The CLI also
// lists the works it kept out (retracted papers, and notices or replies about
// another paper) so the reader can see them, but they are not evidence and must
// not take one of the LLM's places. An entry that does not parse is kept.
func scoredStudies(list []json.RawMessage) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(list))
	for _, raw := range list {
		var s struct {
			Retraction string `json:"retraction"`
			Notice     string `json:"notice"`
		}
		_ = json.Unmarshal(raw, &s)
		if s.Retraction == "" && s.Notice == "" {
			out = append(out, raw)
		}
	}
	return out
}

// compactStudyObject drops unscored works and applies the all_studies trim (to maxStudies entries) +
// top-list removal to one object and recurses into compare's claim_a/claim_b
// sub-objects with the same cap. Returns true when anything changed.
func compactStudyObject(obj map[string]json.RawMessage, maxStudies int) bool {
	changed := false
	if rawList, ok := obj["all_studies"]; ok {
		var list []json.RawMessage
		if err := json.Unmarshal(rawList, &list); err == nil {
			scored := scoredStudies(list)
			if len(scored) < len(list) || len(scored) > maxStudies {
				if trimmed, err := json.Marshal(pickStudiesForLLM(scored, maxStudies)); err == nil {
					obj["all_studies"] = trimmed
				}
			}
			delete(obj, "top_supporting")
			delete(obj, "top_refuting")
			changed = true
		}
	}
	for _, k := range []string{"claim_a", "claim_b"} {
		sub, ok := obj[k]
		if !ok {
			continue
		}
		var subObj map[string]json.RawMessage
		if err := json.Unmarshal(sub, &subObj); err != nil {
			continue
		}
		if compactStudyObject(subObj, maxStudies) {
			if enc, err := json.Marshal(subObj); err == nil {
				obj[k] = enc
				changed = true
			}
		}
	}
	return changed
}

// llmScope tells the client how much of the study list the LLM was given, so
// the UI can say "assessed N of M" from the real numbers instead of a mirrored
// constant. It is computed from the CLI JSON BEFORE compactForLLM trims it, with
// the same caps. Mode is "single" (Available/Reviewed at the top level) or
// "compare" (ClaimA/ClaimB, each capped at MaxPerClaim).
type llmScope struct {
	Mode        string         `json:"mode"`
	MaxPerClaim int            `json:"max_per_claim"`
	Available   int            `json:"available,omitempty"`
	Reviewed    int            `json:"reviewed,omitempty"`
	ClaimA      *llmScopeClaim `json:"claim_a,omitempty"`
	ClaimB      *llmScopeClaim `json:"claim_b,omitempty"`
}

type llmScopeClaim struct {
	Available int `json:"available"`
	Reviewed  int `json:"reviewed"`
}

// llmScopeFor reports what compactForLLM will keep of raw. Compare output is
// detected exactly as compactForLLM does (a top-level claim_a or claim_b key).
// A missing sub-object or missing all_studies counts as 0/0. Returns nil when
// raw is not a JSON object.
func llmScopeFor(raw []byte) *llmScope {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil
	}
	// scopeOf counts one object's scored all_studies against the cap.
	scopeOf := func(o map[string]json.RawMessage, cap int) llmScopeClaim {
		var list []json.RawMessage
		if rawList, ok := o["all_studies"]; ok {
			_ = json.Unmarshal(rawList, &list)
			list = scoredStudies(list)
		}
		return llmScopeClaim{Available: len(list), Reviewed: min(len(list), cap)}
	}
	_, hasA := obj["claim_a"]
	_, hasB := obj["claim_b"]
	if !hasA && !hasB {
		c := scopeOf(obj, maxStudiesForLLM)
		return &llmScope{Mode: "single", MaxPerClaim: maxStudiesForLLM, Available: c.Available, Reviewed: c.Reviewed}
	}
	sc := &llmScope{Mode: "compare", MaxPerClaim: maxStudiesForCompare}
	claim := func(k string) *llmScopeClaim {
		var sub map[string]json.RawMessage
		if rawSub, ok := obj[k]; ok {
			_ = json.Unmarshal(rawSub, &sub)
		}
		c := scopeOf(sub, maxStudiesForCompare)
		return &c
	}
	sc.ClaimA, sc.ClaimB = claim("claim_a"), claim("claim_b")
	return sc
}

// llmStudyCount reports how many all_studies entries survive compaction, for
// the pre-call log line only: it recounts on compactForLLM's output rather
// than threading a count out of synthesisPrompt, so no signatures change.
// Returns -1 when the output carries no all_studies array at all (evidence,
// gaps, controversies, or an older CLI binary).
func llmStudyCount(raw []byte) int {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(compactForLLM(raw), &obj); err != nil {
		return -1
	}
	total, found := 0, false
	count := func(o map[string]json.RawMessage) {
		var list []json.RawMessage
		if rawList, ok := o["all_studies"]; ok && json.Unmarshal(rawList, &list) == nil {
			total += len(list)
			found = true
		}
	}
	count(obj)
	for _, k := range []string{"claim_a", "claim_b"} {
		var sub map[string]json.RawMessage
		if rawSub, ok := obj[k]; ok && json.Unmarshal(rawSub, &sub) == nil {
			count(sub)
		}
	}
	if !found {
		return -1
	}
	return total
}

// synthesisPrompt builds the single user message sent to the LLM. It now asks
// the model to act as a strict relevance/quality filter: examine each study by
// abstract content (title as fallback), set aside off-topic or methodologically
// weak entries, base the verdict only on what genuinely bears on the claim, and
// report what it excluded. The CLI JSON is compacted first (compactForLLM) so
// the LLM works from the relevance-ordered all_studies list when present.
func synthesisPrompt(endpoint string, claims []string, cliJSON []byte) string {
	cliJSON = compactForLLM(cliJSON)
	truncated := false
	if len(cliJSON) > maxCLIJSONForPrompt {
		cliJSON = cliJSON[:maxCLIJSONForPrompt]
		truncated = true
	}
	var b strings.Builder
	b.WriteString("You are a rigorous evidence-synthesis assistant. Below is the JSON output of a scientific-literature analysis tool (command: " + endpoint + ") for the claim(s):\n")
	for i, c := range claims {
		fmt.Fprintf(&b, "CLAIM %d: %s\n", i+1, c)
	}
	b.WriteString("\nTOOL OUTPUT (may be truncated):\n")
	b.Write(cliJSON)
	if truncated {
		b.WriteString("\n[NOTE: tool output was truncated; some studies may not be shown.]")
	}
	b.WriteString("\n\nIMPORTANT — the tool matched studies by keyword and did NOT verify that each study is actually about the claim. When an \"all_studies\" array is present, it is the complete analyzed study list: ordered by search relevance (NOT by citation count), capped to the most relevant entries (those with an abstract first), each with an \"abstract\" field when the source provides one. Before forming a verdict, act as a strict filter:\n" +
		"1. Examine each study by its abstract when present — judge relevance and study design from the abstract's content, not from the title alone (title only when the abstract is empty).\n" +
		"2. EXCLUDE a study when it is clearly off-topic (not about the claim's specific subject and outcome), when it studies a different substance, or when its design cannot support the claim about humans (e.g. animal-only or in-vitro/cell-culture studies used to assert a human body-weight or clinical effect).\n" +
		"3. The \"design\" field is a MACHINE-ASSIGNED label and is NOT authoritative. When the study's own title or abstract names a different design (e.g. the title contains \"case control\", \"cohort\", \"cross-sectional\", \"survey\", \"case series\", or \"observational\"), the title and abstract WIN over the \"design\" field. A study nested inside a randomized trial is not itself an RCT unless the abstract says the reported comparison was randomized. Never state or imply a study's design in reasoning or key_evidence unless the abstract or title supports that word.\n" +
		"4. Base your stance, confidence, and key_evidence ONLY on the studies that remain after exclusion. Prefer higher-tier human evidence (meta-analyses, systematic reviews, RCTs) over observational or mechanistic studies, and note reverse-causality limits for observational data where relevant.\n" +
		"5. If too few genuinely relevant studies remain, say so and use stance \"insufficient\".\n" +
		"6. When the tool output contains TWO claims (a comparison with claim_a and claim_b), apply steps 1-4 EQUALLY and INDEPENDENTLY to BOTH claims' study lists: examine every study under each claim with the same rigor, and put the studies you exclude from EITHER claim together into the single flat excluded_studies array. Do not neglect the second claim's studies.\n\n" +
		"Respond with ONLY a JSON object, no markdown fences, with exactly these fields:\n" +
		`{"stance":"supports|refutes|mixed|insufficient","confidence":0.0,"reasoning":"2-4 sentence synthesis based only on the studies you kept","key_evidence":[{"point":"short point referencing specific numbers or studies you kept","doi":"DOI of the study this point cites, copied from the tool output, or empty string if the point cites no single study"}],"excluded_studies":[{"title":"study title copied from the tool output","doi":"DOI of the study, copied from the tool output, empty string when the tool output has none","reason":"short reason, e.g. off-topic: about X not the claim / animal model only / in-vitro only / different substance"}],"study_stances":[{"title":"study title copied from the tool output","doi":"DOI copied from the tool output, or empty string","claim":"A or B for a comparison (the claim whose list the study is under), empty string otherwise","stance":"supports|refutes|mixed|unclear","reason":"at most 12 words: what this study's abstract reports about the claim's outcome"}]}` + "\n" +
		"study_stances: give ONE entry for EVERY study you kept (every study not in excluded_studies), judged ONLY from that study's own abstract against the claim — not from its title, not from the tool's \"stance\" field, and not from your overall verdict. Use \"refutes\" when the abstract's result contradicts the claim (for a claim that X improves, reduces or causes Y, a reported null or non-significant result on Y contradicts it), \"mixed\" when it reports results both ways, and \"unclear\" when the abstract is empty or does not report the claim's outcome. Never list an excluded study in study_stances.\n" +
		"Give 3-5 key_evidence entries. stance is your overall verdict on claim 1 (for comparisons, weigh both claims and explain in reasoning). confidence is 0-1. Leave excluded_studies as [] only if every study is genuinely relevant. " +
		"Never attribute an outcome to a study that its abstract does not report measuring. " +
		"excluded_studies must contain ONLY studies you actually discarded and did NOT use for your stance, confidence, or key_evidence; a study you cite as evidence must never appear there, and lower evidence tier is never by itself a reason to exclude. " +
		"If you want to note a study's limitations while still using it, put that in reasoning, not in excluded_studies.")
	return b.String()
}

// anthropicMaxTokens is the Anthropic output ceiling. 1024 once truncated the
// verbose models mid-object; 4096 held the verdict alone. study_stances adds
// one short entry per kept study (up to 25, or 2 x ~12 on a compare), so the
// ceiling is 8192. It is a ceiling, not a target: a short answer costs only
// what it uses.
const anthropicMaxTokens = 8192

// openAIRequest / anthropicRequest are the minimal wire shapes. Temperature is
// sent only to the providers in deterministicProviders — some others reject
// any non-default value — and is a pointer so it disappears from the request
// for everyone else.
type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// responseFormat is the OpenAI-wire response_format parameter. Sent only when
// providerSpec.JSONFormat is set; the nil pointer keeps the wire bytes of every
// other provider's request identical to before the field existed.
type responseFormat struct {
	Type string `json:"type"`
}

// thinkingParam is DeepSeek's OpenAI-format thinking toggle. Pointer-typed in
// openAIRequest so the field is absent for every other provider.
type thinkingParam struct {
	Type string `json:"type"`
}

type openAIRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
	// A pointer, so omitempty leaves the field out entirely for providers not
	// in deterministicProviders. A plain float64 would serialise as 0 for
	// everyone and send the very value some of them refuse.
	Temperature     *float64        `json:"temperature,omitempty"`
	ResponseFormat  *responseFormat `json:"response_format,omitempty"`
	Thinking        *thinkingParam  `json:"thinking,omitempty"`
	ReasoningEffort string          `json:"reasoning_effort,omitempty"`
}

type anthropicRequest struct {
	Model       string             `json:"model"`
	MaxTokens   int                `json:"max_tokens"`
	Temperature *float64           `json:"temperature,omitempty"`
	Thinking    *anthropicThinking `json:"thinking,omitempty"`
	Messages    []chatMessage      `json:"messages"`
}

// anthropicThinking is Anthropic's thinking toggle. Pointer-typed in
// anthropicRequest so the field is absent unless a model needs it off.
type anthropicThinking struct {
	Type string `json:"type"`
}

// anthropicDisableThinking reports whether thinking must be switched off for
// the model. Measured 2026-10-09: claude-haiku-5-5 spent the whole 4096
// max_tokens budget on thinking (stop_reason max_tokens, no text block).
// Sonnet 5.5 and Opus 5.5 answer fine with the default, so only Haiku 5.5 is
// listed. Never add a 5.6 model: Anthropic's 5.6 migration guide says thinking
// cannot be disabled there (HTTP 400).
func anthropicDisableThinking(model string) bool {
	return strings.HasPrefix(model, "claude-haiku-5-5")
}

// errAnthropicNoText marks a 200 response that held no text block (for example
// thinking only, cut off by max_tokens). The provider billed that call.
var errAnthropicNoText = errors.New("provider response contained no text content")

// anthropicSupportsTemperature reports whether the model still accepts the
// temperature parameter. The Claude 5.5 family answers HTTP 400 "`temperature`
// is deprecated for this model", and 5.6 rejects it even at the default value
// (Anthropic's Sonnet 5.6 migration guide), so the field must be absent from
// their request body; older models keep receiving it. The check is on the major
// version, so the next 5.x model does not break: "claude-haiku-4-5" has its 5
// in the minor place and is not matched.
func anthropicSupportsTemperature(model string) bool {
	for _, family := range []string{"sonnet", "opus", "haiku", "fable"} {
		if strings.HasPrefix(model, "claude-"+family+"-5") {
			return false
		}
	}
	return true
}

// llmSynthesize makes one chat call to the selected provider and parses the
// structured synthesis. Every returned error is already safe to expose: key
// redacted, control bytes stripped, body truncated.
func llmSynthesize(ctx context.Context, provider, key, model, endpoint string, claims []string, cliJSON []byte) (*llmSynthesis, error) {
	spec, ok := providers[provider]
	if !ok { // callers validate first; belt and braces
		return nil, errors.New("unknown provider")
	}
	if model == "" {
		model = spec.DefaultModel
	}
	prompt := synthesisPrompt(endpoint, claims, cliJSON)

	var url string
	var payload any

	// Nil for every provider outside deterministicProviders, so omitempty
	// leaves the field out and their request bytes stay exactly as before.
	// This sits ahead of the switch because Go allows only case clauses
	// directly inside one.
	var temp *float64
	if deterministicProviders[provider] {
		zero := 0.0
		temp = &zero
	}

	switch spec.Style {
	case styleAnthropic:
		url = spec.BaseURL + "/messages"
		// 1024 truncated the more verbose models mid-object: the response ended
		// with stop_reason "max_tokens", parseSynthesis found a stray closing
		// brace, and the whole synthesis was discarded as unparseable. This is a
		// ceiling, not a target — a short answer still costs only what it uses.
		anthropicTemp := temp
		if !anthropicSupportsTemperature(model) {
			anthropicTemp = nil
		}
		areq := anthropicRequest{Model: model, MaxTokens: anthropicMaxTokens, Temperature: anthropicTemp, Messages: []chatMessage{{Role: "user", Content: prompt}}}
		if anthropicDisableThinking(model) {
			areq.Thinking = &anthropicThinking{Type: "disabled"}
		}
		payload = areq
	default:
		url = spec.BaseURL + "/chat/completions"
		reqPayload := openAIRequest{Model: model, Temperature: temp, Messages: []chatMessage{{Role: "user", Content: prompt}}}
		if spec.JSONFormat {
			reqPayload.ResponseFormat = &responseFormat{Type: "json_object"}
		}
		// DeepSeek models default to thinking mode; measured 2026-10-08, live
		// deepseek-flash and deepseek-v4-pro calls hit llmTimeout ("context
		// deadline exceeded"). The DeepSeek docs toggle it off with this field.
		// Only provider "deepseek": openrouter (even deepseek/* slugs) and the
		// rest must not receive it.
		if provider == "deepseek" {
			reqPayload.Thinking = &thinkingParam{Type: "disabled"}
		}
		// Gemini 3.x cannot turn reasoning off on the OpenAI-compat endpoint
		// (Google docs), but reasoning_effort "low" is accepted. Gemini only,
		// and never combined with thinking_config.
		if provider == "gemini" {
			reqPayload.ReasoningEffort = "low"
		}
		payload = reqPayload
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %v", err)
	}

	ctx, cancel := context.WithTimeout(ctx, llmTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("build request: " + sanitizeLLMError(err.Error(), key))
	}
	req.Header.Set("Content-Type", "application/json")
	if spec.Style == styleAnthropic {
		req.Header.Set("x-api-key", key)
		req.Header.Set("anthropic-version", "2023-06-01")
	} else {
		req.Header.Set("Authorization", "Bearer "+key)
	}

	// Log lines carry only provider/model names, sizes, counts, and
	// key-redacted error strings — never the key, a header, the prompt, the
	// payload, or claim text.
	log.Printf("llm: call provider=%s model=%s payload_bytes=%d studies=%d",
		provider, model, len(body), llmStudyCount(cliJSON))
	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		// Transport errors can embed the URL but never the key (it travels in a
		// header); sanitize anyway.
		// A deadline is not an HTTP status: it arrives here as a transport
		// error. Detected with errors.Is, not by matching the error text.
		lead := ""
		if errors.Is(err, context.DeadlineExceeded) {
			lead = "The model did not answer in time — try again, or pick another model. "
		}
		msg := lead + "request failed: " + sanitizeLLMError(err.Error(), key)
		log.Printf("llm: fail provider=%s elapsed_ms=%d err=%s",
			provider, time.Since(start).Milliseconds(), truncate(msg, 300))
		return nil, errors.New(msg)
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		msg := "read response: " + sanitizeLLMError(err.Error(), key)
		log.Printf("llm: fail provider=%s elapsed_ms=%d err=%s",
			provider, time.Since(start).Milliseconds(), truncate(msg, 300))
		return nil, errors.New(msg)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := llmFailureAdvice(resp.StatusCode) +
			fmt.Sprintf("provider returned HTTP %d: %s", resp.StatusCode, sanitizeLLMError(string(respBody), key))
		log.Printf("llm: fail provider=%s elapsed_ms=%d err=%s",
			provider, time.Since(start).Milliseconds(), truncate(msg, 300))
		return nil, errors.New(msg)
	}

	text, err := extractChatText(spec.Style, respBody)
	if err != nil {
		msg := sanitizeLLMError(err.Error(), key)
		log.Printf("llm: badshape provider=%s elapsed_ms=%d resp_bytes=%d%s err=%s",
			provider, time.Since(start).Milliseconds(), len(respBody), anthropicLogFields(spec.Style, respBody), truncate(msg, 300))
		// A thinking-only HTTP 200 was billed: hand the counts to the caller.
		if errors.Is(err, errAnthropicNoText) {
			return nil, &llmBadShapeError{msg: msg, Model: model, Usage: extractUsage(spec.Style, respBody)}
		}
		return nil, errors.New(msg)
	}
	usage := extractUsage(spec.Style, respBody)
	syn, err := parseSynthesis(text)
	if err != nil {
		msg := "unparseable synthesis: " + sanitizeLLMError(err.Error(), key)
		log.Printf("llm: badshape provider=%s elapsed_ms=%d resp_bytes=%d in_tok=%d out_tok=%d%s err=%s",
			provider, time.Since(start).Milliseconds(), len(respBody), usage.InputTokens, usage.OutputTokens,
			anthropicLogFields(spec.Style, respBody), truncate(msg, 300))
		// HTTP 200 means the provider billed this call; hand the counts to the caller.
		return nil, &llmBadShapeError{msg: msg, Model: model, Usage: usage}
	}
	// The model must not judge a study whose abstract it never received.
	syn.StudyStances = unclearWhenNoAbstract(syn.StudyStances, cliJSON)
	syn.Model = model
	syn.InputTokens = usage.InputTokens
	syn.OutputTokens = usage.OutputTokens
	log.Printf("llm: ok provider=%s model=%s elapsed_ms=%d resp_bytes=%d in_tok=%d out_tok=%d%s",
		provider, model, time.Since(start).Milliseconds(), len(respBody),
		usage.InputTokens, usage.OutputTokens, anthropicLogFields(spec.Style, respBody))
	return syn, nil
}

// extractChatText pulls the assistant text out of the provider response.
func extractChatText(style authStyle, body []byte) (string, error) {
	if style == styleAnthropic {
		var r struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(body, &r); err != nil {
			return "", errors.New("invalid provider response JSON")
		}
		// Concatenate every text block in order; thinking, redacted_thinking and
		// tool_use blocks carry no answer text and are ignored.
		var sb strings.Builder
		for _, c := range r.Content {
			if c.Type == "text" {
				sb.WriteString(c.Text)
			}
		}
		if sb.Len() == 0 {
			return "", errAnthropicNoText
		}
		return sb.String(), nil
	}
	var r struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return "", errors.New("invalid provider response JSON")
	}
	if len(r.Choices) == 0 || r.Choices[0].Message.Content == "" {
		return "", errors.New("provider response contained no choices")
	}
	return r.Choices[0].Message.Content, nil
}

// tokenUsage carries the provider-reported token counts for one call. Both
// API styles report them, under different names; extractUsage normalises to
// one shape so the caller does not branch on style a second time.
type tokenUsage struct {
	InputTokens  int
	OutputTokens int
}

// extractUsage pulls the token counts out of a provider response. Failure is
// not an error: a missing or malformed usage block yields a zero-value
// tokenUsage, and a zero-cost log line is better than a dropped analysis.
func extractUsage(style authStyle, body []byte) tokenUsage {
	if style == styleAnthropic {
		var r struct {
			Usage struct {
				InputTokens  int `json:"input_tokens"`
				OutputTokens int `json:"output_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(body, &r); err != nil {
			return tokenUsage{}
		}
		return tokenUsage{InputTokens: r.Usage.InputTokens, OutputTokens: r.Usage.OutputTokens}
	}
	var r struct {
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return tokenUsage{}
	}
	return tokenUsage{InputTokens: r.Usage.PromptTokens, OutputTokens: r.Usage.CompletionTokens}
}

// parseSynthesis parses the model's JSON verdict, tolerating markdown fences
// and surrounding prose, then normalizes the fields.
func parseSynthesis(text string) (*llmSynthesis, error) {
	var syn llmSynthesis
	if t := strings.TrimSpace(text); json.Valid([]byte(t)) {
		if err := json.Unmarshal([]byte(t), &syn); err != nil {
			return nil, errors.New("model output is not valid JSON")
		}
	} else {
		obj, ok := firstBalancedObject(text)
		if !ok {
			return nil, errors.New("no JSON object in model output")
		}
		if err := json.Unmarshal([]byte(obj), &syn); err != nil {
			return nil, errors.New("model output is not valid JSON")
		}
	}
	switch syn.Stance {
	case "supports", "refutes", "mixed", "insufficient":
	default:
		syn.Stance = "insufficient"
	}
	if syn.Confidence < 0 {
		syn.Confidence = 0
	} else if syn.Confidence > 1 {
		syn.Confidence = 1
	}
	if len(syn.KeyEvidence) > 5 {
		syn.KeyEvidence = syn.KeyEvidence[:5]
	}
	// Normalize excluded studies: drop entries with an empty title, trim fields,
	// and cap the list so a runaway model response can't bloat the payload.
	cleaned := make([]excludedStudy, 0, len(syn.ExcludedStudies))
	for _, e := range syn.ExcludedStudies {
		t := strings.TrimSpace(e.Title)
		if t == "" {
			continue
		}
		r := strings.TrimSpace(e.Reason)
		// A reason that says the study was kept is not an exclusion. The prompt
		// already forbids this ("a study you cite as evidence must never appear
		// there"), and the model still does it: on a statins comparison it filed
		// the West of Scotland trial — which its own key_evidence quotes for a
		// 31% risk reduction — with the reason "This is a key RCT for statin
		// claim, kept." The UI takes excluded_studies at its word and pulls the
		// work out of the supporting column, so the strongest evidence for the
		// claim disappeared from the screen while remaining in the summary above
		// it.
		//
		// Dropping the entry restores the study rather than removing it: it stays
		// in the columns, which is what the reason itself asked for. An
		// instruction the model ignores needs an answer that does not depend on
		// the model following it.
		if selfContradictingExclusion(r) {
			continue
		}
		if len(t) > 300 {
			t = truncateUTF8(t, 300)
		}
		if len(r) > 200 {
			r = truncateUTF8(r, 200)
		}
		d := strings.TrimSpace(e.DOI)
		if len(d) > 200 {
			d = truncateUTF8(d, 200)
		}
		cleaned = append(cleaned, excludedStudy{Title: t, Reason: r, DOI: d})
		if len(cleaned) >= 20 {
			break
		}
	}
	syn.ExcludedStudies = cleaned
	syn.StudyStances = cleanStudyStances(syn.StudyStances)
	// Report, do not repair. This runs on the cleaned list — an entry the
	// keptAnyway filter already removed is no longer an exclusion, so it is no
	// longer a contradiction either — and it changes nothing else.
	syn.Contradictions = findContradictions(&syn)
	return &syn, nil
}

// cleanStudyStances normalizes the model's per-study list the same way the
// excluded list is normalized: trim, drop entries without a title, map any
// stance outside the four allowed words to "unclear" (never guess a side),
// keep claim only as "A"/"B", cut long fields, cap the count.
func cleanStudyStances(in []studyStance) []studyStance {
	if len(in) == 0 {
		return nil
	}
	out := make([]studyStance, 0, len(in))
	for _, s := range in {
		t := strings.TrimSpace(s.Title)
		if t == "" {
			continue
		}
		st := strings.ToLower(strings.TrimSpace(s.Stance))
		switch st {
		case "supports", "refutes", "mixed", "unclear":
		default:
			st = "unclear"
		}
		c := strings.ToUpper(strings.TrimSpace(s.Claim))
		if c != "A" && c != "B" {
			c = ""
		}
		r := strings.TrimSpace(s.Reason)
		d := strings.TrimSpace(s.DOI)
		if len(t) > 300 {
			t = truncateUTF8(t, 300)
		}
		if len(r) > 200 {
			r = truncateUTF8(r, 200)
		}
		if len(d) > 200 {
			d = truncateUTF8(d, 200)
		}
		out = append(out, studyStance{Title: t, DOI: d, Claim: c, Stance: st, Reason: r})
		if len(out) >= maxStudyStances {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// unclearWhenNoAbstract forces stance "unclear" on every study_stances entry
// whose study reached the model with an empty or missing abstract. Measured
// 2026-11-24 (gemini-3.5-flash-lite, IMT/COPD): Koppers 2006 has abstract ""
// and the model still returned "supports" with the reason "Abstract
// indicates…". The prompt already says to use "unclear" there; an instruction
// the model ignores needs an answer that does not depend on the model. Only
// the stance changes: the entry stays, and the reason says why.
//
// A study counts when any JSON object in the CLI output has a "title" and a
// "stance" (the CLI's study shape) and no non-blank "abstract". Matching is by
// DOI, else by normalized title. When the same study appears twice and one
// copy carries an abstract, the abstract wins (it is not forced).
func unclearWhenNoAbstract(in []studyStance, cliJSON []byte) []studyStance {
	if len(in) == 0 || len(cliJSON) == 0 {
		return in
	}
	var root any
	if err := json.Unmarshal(cliJSON, &root); err != nil {
		return in
	}
	emptyDOI, emptyTitle := map[string]bool{}, map[string]bool{}
	fullDOI, fullTitle := map[string]bool{}, map[string]bool{}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case []any:
			for _, e := range x {
				walk(e)
			}
		case map[string]any:
			title, okT := x["title"].(string)
			_, okS := x["stance"]
			if okT && okS && strings.TrimSpace(title) != "" {
				abs, _ := x["abstract"].(string)
				doi, _ := x["doi"].(string)
				d, t := normStanceDOI(doi), normStanceTitle(title)
				if strings.TrimSpace(abs) == "" {
					if d != "" {
						emptyDOI[d] = true
					}
					emptyTitle[t] = true
				} else {
					if d != "" {
						fullDOI[d] = true
					}
					fullTitle[t] = true
				}
			}
			for _, e := range x {
				walk(e)
			}
		}
	}
	walk(root)
	if len(emptyDOI) == 0 && len(emptyTitle) == 0 {
		return in
	}
	out := make([]studyStance, len(in))
	copy(out, in)
	for i, s := range out {
		d, t := normStanceDOI(s.DOI), normStanceTitle(s.Title)
		var noAbs bool
		if d != "" && (emptyDOI[d] || fullDOI[d]) {
			noAbs = emptyDOI[d] && !fullDOI[d]
		} else {
			noAbs = emptyTitle[t] && !fullTitle[t]
		}
		if noAbs && s.Stance != "unclear" {
			out[i].Stance = "unclear"
			out[i].Reason = "no abstract available to judge"
		}
	}
	return out
}

func normStanceDOI(d string) string {
	d = strings.ToLower(strings.TrimSpace(d))
	for _, p := range []string{"https://doi.org/", "http://doi.org/", "https://dx.doi.org/", "http://dx.doi.org/"} {
		d = strings.TrimPrefix(d, p)
	}
	return d
}

func normStanceTitle(t string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(t), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}), " ")
}

// maxContradictions caps the reported list in line with the existing caps on
// KeyEvidence (5) and ExcludedStudies (20): a runaway response must not be
// able to bloat the payload through the warning either.
const maxContradictions = 5

// minTitleMatchLen is the shortest normalized title the text fallback will
// look for inside a key_evidence point. Short strings turn up inside unrelated
// sentences by accident, and a false warning on a clean synthesis would spend
// the credibility the real warnings need.
const minTitleMatchLen = 20

// findContradictions returns the titles of the studies that appear in BOTH
// excluded_studies and key_evidence — the model declaring a study unusable and
// then using it. Live case (2026-09-09, deepseek-chat): "Using probiotics to
// improve swine gut health and nutrient utilization" was excluded as
// "Animal-only study (pigs), not directly applicable to human gut health
// claim." and then quoted in key_evidence as supporting the mechanism.
// The prompt already forbids exactly this; the model did it anyway, which is
// why the check has to exist outside the prompt.
//
// It REMOVES NOTHING: not the excluded entry, not the key_evidence point, not
// the stance, not the confidence. The client receives the model's answer whole
// plus the observation that it disagrees with itself.
//
// Matching is per point: when the point and the excluded study both carry a
// usable DOI, the DOIs decide; otherwise it falls back to looking for the
// excluded study's normalized title inside the point's normalized text. Two
// missing DOIs never count as a match — an absent identifier is unknown, not a
// value that can equal another absent one.
func findContradictions(syn *llmSynthesis) []string {
	if syn == nil {
		return nil
	}
	var out []string
	seen := make(map[string]bool)
	for _, e := range syn.ExcludedStudies {
		title := strings.TrimSpace(e.Title)
		key := normalizeForMatch(title)
		if key == "" || seen[key] {
			continue
		}
		if !citedInKeyEvidence(e, key, syn.KeyEvidence) {
			continue
		}
		seen[key] = true
		out = append(out, title)
		if len(out) >= maxContradictions {
			break
		}
	}
	return out
}

// citedInKeyEvidence reports whether any key_evidence point refers to the
// excluded study. normTitle is the study's title already normalized, passed in
// because the caller needs it anyway for de-duplication.
func citedInKeyEvidence(e excludedStudy, normTitle string, points keyEvidenceList) bool {
	excludedDOI := normalizeDOI(e.DOI)
	for _, p := range points {
		if pointDOI := normalizeDOI(p.DOI); pointDOI != "" && excludedDOI != "" {
			// Both sides named a study. Believe them: the model has said which
			// study this point is about, and a title that merely turns up in
			// the sentence does not outrank that.
			if pointDOI == excludedDOI {
				return true
			}
			continue
		}
		if len(normTitle) < minTitleMatchLen {
			continue
		}
		if strings.Contains(normalizeForMatch(p.Point), normTitle) {
			return true
		}
	}
	return false
}

// normalizeForMatch lowercases, drops everything that is not a letter or a
// digit, and collapses the rest to single spaces, so two spellings of one
// title that differ only in case, punctuation or spacing still match.
func normalizeForMatch(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	pendingSpace := false
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if pendingSpace && b.Len() > 0 {
				b.WriteByte(' ')
			}
			pendingSpace = false
			b.WriteRune(r)
			continue
		}
		pendingSpace = true
	}
	return b.String()
}

// normalizeDOI reduces a DOI to a comparable form: lowercased, trimmed, and
// stripped of the resolver prefixes a model copies in along with the
// identifier. Anything that is not a DOI normalizes to "" — including the
// "n/a", "none" and "" a model writes when it has no DOI to give, which would
// otherwise all compare equal to each other and manufacture contradictions out
// of nothing. Callers must read "" as unknown, never as a comparable value.
func normalizeDOI(s string) string {
	d := strings.ToLower(strings.TrimSpace(s))
	for _, prefix := range []string{
		"https://doi.org/", "http://doi.org/",
		"https://dx.doi.org/", "http://dx.doi.org/",
		"doi.org/", "doi:", "doi ",
	} {
		if strings.HasPrefix(d, prefix) {
			d = strings.TrimSpace(strings.TrimPrefix(d, prefix))
			break
		}
	}
	d = strings.Trim(d, ".,;")
	// Every DOI starts with the "10." registrant prefix; nothing else does.
	if !strings.HasPrefix(d, "10.") || len(d) <= len("10.") {
		return ""
	}
	return d
}

// selfContradictingExclusion reports whether an exclusion reason states that the
// study was kept. Matching is on the reason text because that is where the model
// contradicts itself; the alternative — cross-checking every excluded title
// against reasoning and key_evidence — depends on the model spelling the title
// the same way twice, which it does not.
//
// The vocabulary is deliberately narrow. Measured against the eleven reasons
// from the statins/fasting comparison that produced this bug, it flags the five
// that say kept and none of the six genuine exclusions, which use excluded,
// off-topic, animal model, or different substance. A wider pattern would start
// catching "not used", which is what a real exclusion says.
var keptAnyway = regexp.MustCompile(`(?i)\b(kept|keeping|retained|still used)\b`)

func selfContradictingExclusion(reason string) bool {
	return keptAnyway.MatchString(reason)
}

// truncateUTF8 cuts s to at most maxBytes bytes without splitting a multi-byte
// UTF-8 character: a plain s[:n] can end inside one and leave invalid UTF-8,
// which JSON encodes as U+FFFD.
func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// sanitizeLLMError makes an upstream diagnostic safe for clients and logs:
// exact key redaction, control bytes stripped, hard length cap.
func sanitizeLLMError(s, key string) string {
	s = redact(s, key)
	s = strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\n' {
			return ' '
		}
		return r
	}, s)
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > 240 {
		s = truncateUTF8(s, 240) + "…"
	}
	return strings.TrimSpace(s)
}

// validateModel enforces the opaque-token rules for the caller-supplied model
// override: trimmed, ≤128 chars, no whitespace or control characters. Returns
// the normalized model and "" on success, or an error message (which never
// echoes the value — the model field is treated as sensitive-adjacent input).
func validateModel(model string) (string, string) {
	model = strings.TrimSpace(model)
	if model == "" {
		return "", ""
	}
	if len(model) > 128 {
		return "", "model must be at most 128 characters"
	}
	for _, r := range model {
		if r <= 0x20 || r == 0x7f {
			return "", "model must not contain whitespace or control characters"
		}
	}
	return model, ""
}

// llmBadShapeError is returned when the provider answered HTTP 200 but the
// output could not be parsed. The call was still paid for, so it carries the
// model and token counts for the usage ledger.
type llmBadShapeError struct {
	msg   string
	Model string
	Usage tokenUsage
}

func (e *llmBadShapeError) Error() string { return e.msg }

// firstBalancedObject returns the first top-level {...} object in text that is
// valid JSON, skipping braces inside JSON strings. Prose and ``` fences around
// the object are ignored; an unterminated (truncated) object yields false.
func firstBalancedObject(text string) (string, bool) {
	for from := 0; from < len(text); {
		i := strings.IndexByte(text[from:], '{')
		if i < 0 {
			return "", false
		}
		start := from + i
		depth, inStr, esc := 0, false, false
		for j := start; j < len(text); j++ {
			c := text[j]
			switch {
			case inStr:
				if esc {
					esc = false
				} else if c == '\\' {
					esc = true
				} else if c == '"' {
					inStr = false
				}
			case c == '"':
				inStr = true
			case c == '{':
				depth++
			case c == '}':
				depth--
				if depth == 0 {
					if cand := text[start : j+1]; json.Valid([]byte(cand)) {
						return cand, true
					}
					from = start + 1
					goto next
				}
			}
		}
		return "", false // unterminated from this start
	next:
	}
	return "", false
}

// anthropicLogFields returns " stop_reason=<v> blocks=<types>" for an Anthropic
// response, "" for other styles. Types and the stop reason only; no content.
func anthropicLogFields(style authStyle, body []byte) string {
	if style != styleAnthropic {
		return ""
	}
	var r struct {
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type string `json:"type"`
		} `json:"content"`
	}
	if json.Unmarshal(body, &r) != nil {
		return ""
	}
	types := make([]string, 0, len(r.Content))
	for _, c := range r.Content {
		types = append(types, truncate(c.Type, 30))
	}
	return " stop_reason=" + truncate(r.StopReason, 30) + " blocks=" + strings.Join(types, ",")
}

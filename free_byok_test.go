package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// Corpova is free and BYOK-only: the caller's own key is the only key this
// server spends, whatever X-Pubvera-Tier says. serverEnvSecret stands for a
// DEEPSEEK_API_KEY that is still set on the host.
const serverEnvSecret = "sk-server-side-secret"

// everyTier is each tier header value the auth service may send; "" = absent.
var everyTier = []string{"trial", "free", "pro", "max", "owner", ""}

func tierLabel(tier string) string {
	if tier == "" {
		return "absent"
	}
	return tier
}

// providerCall is what a stubbed provider saw in one request.
type providerCall struct {
	auth  string
	model string
}

// countingProvider points an OpenAI-style provider at a local server that
// answers with a valid synthesis, and returns a reader of the calls it got.
func countingProvider(t *testing.T, name string) func() []providerCall {
	t.Helper()
	var mu sync.Mutex
	var calls []providerCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		calls = append(calls, providerCall{auth: r.Header.Get("Authorization"), model: body.Model})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"{\"stance\":\"supports\",\"confidence\":0.8,\"reasoning\":\"stub\",\"key_evidence\":[\"stub point\"]}"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
	}))
	t.Cleanup(srv.Close)
	prev := providers[name]
	spec := prev
	spec.BaseURL = srv.URL
	providers[name] = spec
	t.Cleanup(func() { providers[name] = prev })
	return func() []providerCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]providerCall(nil), calls...)
	}
}

// postAsTier sends body through the real route table.
func postAsTier(t *testing.T, body string, headers map[string]string) (string, consensusResponse) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/consensus", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	newMux().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
	}
	var resp consensusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("response is not valid JSON: %v\n%s", err, rec.Body.String())
	}
	return rec.Body.String(), resp
}

// TestNoKeyIsHeuristicOnEveryTier: without a caller key no tier reaches a
// provider, even with DEEPSEEK_API_KEY set in the server's environment.
func TestNoKeyIsHeuristicOnEveryTier(t *testing.T) {
	recordingHarness(t)
	calls := countingProvider(t, "deepseek")
	t.Setenv("DEEPSEEK_API_KEY", serverEnvSecret)

	for _, tier := range everyTier {
		t.Run(tierLabel(tier), func(t *testing.T) {
			headers := map[string]string{}
			if tier != "" {
				headers["X-Pubvera-Tier"] = tier
			}

			r := httptest.NewRequest(http.MethodPost, "/api/consensus", nil)
			for k, v := range headers {
				r.Header.Set(k, v)
			}
			w := httptest.NewRecorder()
			b, ok := extractBYOK(w, r, "", "")
			if !ok {
				t.Fatalf("extractBYOK returned false: %q", w.Body.String())
			}
			if b.key != "" {
				t.Error("extractBYOK returned a key although the caller sent none")
			}

			before := len(calls())
			raw, resp := postAsTier(t, `{"claim":"vitamin D reduces respiratory infections","limit":10}`, headers)
			if resp.StanceSource != "heuristic" || resp.LLMSynthesis != nil {
				t.Errorf("stance_source = %q, synthesis present = %v, want heuristic without synthesis",
					resp.StanceSource, resp.LLMSynthesis != nil)
			}
			if n := len(calls()) - before; n != 0 {
				t.Errorf("provider received %d calls, want 0", n)
			}
			if strings.Contains(raw, "server_key") {
				t.Errorf("response contains server_key: %s", raw)
			}
		})
	}
}

// TestOwnKeyIsUsedOnEveryTier: the caller's key, provider and model reach the
// provider unchanged on every tier. DeepSeek is included: it stays a normal
// BYOK provider, and the server's own env key must not replace the caller's.
func TestOwnKeyIsUsedOnEveryTier(t *testing.T) {
	recordingHarness(t)
	t.Setenv("DEEPSEEK_API_KEY", serverEnvSecret)

	for _, pm := range []struct{ provider, model, wantModel string }{
		{"openai", "some-openai-model", "some-openai-model"},
		{"deepseek", "deepseek-v4-pro", "deepseek-v4-pro"},
		// An empty model is what the UI sends by default: the provider's own
		// default model has to be the one that runs.
		{"gemini", "", providers["gemini"].DefaultModel},
	} {
		calls := countingProvider(t, pm.provider)
		for _, tier := range everyTier {
			t.Run(pm.provider+"/"+tierLabel(tier), func(t *testing.T) {
				headers := map[string]string{"X-LLM-Key": "sk-callers-own"}
				if tier != "" {
					headers["X-Pubvera-Tier"] = tier
				}
				before := len(calls())
				raw, resp := postAsTier(t,
					`{"claim":"vitamin D reduces respiratory infections","limit":10,"provider":"`+pm.provider+`","model":"`+pm.model+`"}`, headers)
				got := calls()[before:]
				if len(got) != 1 {
					t.Fatalf("provider received %d calls, want 1 (llm_error %q)", len(got), resp.LLMError)
				}
				if got[0].auth != "Bearer sk-callers-own" {
					t.Error("the provider did not receive the caller's own key")
				}
				if got[0].model != pm.wantModel {
					t.Errorf("model = %q, want %q", got[0].model, pm.wantModel)
				}
				if resp.StanceSource != "llm:"+pm.provider {
					t.Errorf("stance_source = %q, want %q", resp.StanceSource, "llm:"+pm.provider)
				}
				if strings.Contains(raw, "server_key") {
					t.Errorf("response contains server_key: %s", raw)
				}
			})
		}
	}
}

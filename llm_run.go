package main

// llmWillRun reports whether this request will actually reach the provider.
// It is the single definition of that condition: runCLIJSON calls it to decide
// whether to synthesize.
//
// gaps and evidence emit summary statistics only (no study list, no abstracts),
// so an LLM synthesis over them has nothing to judge — it yielded
// 0.00-confidence or unparseable verdicts. An empty key means the caller never
// supplied credentials, so there is nothing to call the provider with.
func llmWillRun(b byok, endpoint string) bool {
	return b.key != "" && endpoint != "gaps" && endpoint != "evidence"
}

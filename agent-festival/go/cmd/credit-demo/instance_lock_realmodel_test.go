package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Real-model evidence for the instance lock. It calls a real model, so it runs
// only on the operator's word: CREDIT_REAL_LLM=1 plus an OpenAI-compatible
// endpoint, a model id and a key in CREDIT_LLM_BASE_URL, CREDIT_LLM_MODEL and
// CREDIT_LLM_API_KEY. Otherwise it skips.
//
// The test drives a run the way an executor does: propose, approve, lease, put
// the upstream steps, send the judge prompt to the real model, submit the
// model's answer, finish. Only the judge is a real model. The upstream step
// outputs are written here from the service's own case data. A second service
// on the same data directory must be refused before and after the run, and the
// finished run must still be there after a restart.
func TestRealModelRunUnderInstanceLock(t *testing.T) {
	if os.Getenv("CREDIT_REAL_LLM") != "1" {
		t.Skip("calls a real model; set CREDIT_REAL_LLM=1 to run")
	}
	ep := realModelEndpoint{
		base:  os.Getenv("CREDIT_LLM_BASE_URL"),
		model: os.Getenv("CREDIT_LLM_MODEL"),
		key:   os.Getenv("CREDIT_LLM_API_KEY"),
	}
	if ep.base == "" || ep.model == "" || ep.key == "" {
		t.Fatal("CREDIT_REAL_LLM=1 needs CREDIT_LLM_BASE_URL, CREDIT_LLM_MODEL and CREDIT_LLM_API_KEY")
	}
	run := startRealModelRun(t, ep.model)
	judgeWithRealModel(t, run, ep)
	assertRealModelRunSurvivesRestart(t, run)
}

// realModelEndpoint is an OpenAI-compatible chat endpoint with its model and key.
type realModelEndpoint struct{ base, model, key string }

// realModelRun is an adopted run on an open service, with a worker holding the
// run's token.
type realModelRun struct {
	cfg Config
	s   *Service
	job *Job
}

// startRealModelRun opens the service, proposes and approves a plan for case
// C006, takes the lease, and checks that a second service on the same data
// directory is refused while the first one is open.
func startRealModelRun(t *testing.T, model string) realModelRun {
	t.Helper()
	run := realModelRun{cfg: realModelConfig(t, model)}
	s, err := OpenService(run.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	p, err := s.Propose(ProposeInput{CaseID: "C006", Goal: "credit due diligence", Agents: ar04Agents()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Approve(p.ID, p.Version, p.Hash, "approver", nil); err != nil {
		t.Fatal(err)
	}
	run.s, run.job = s, mustLease(t, s)
	refuseSecondService(t, run.cfg)
	return run
}

// judgeWithRealModel does the executor's work on the run: it puts the upstream
// steps, asks the real model the judge's question with the service's own
// judge prompt, submits the model's answer as the judgment, and finishes.
func judgeWithRealModel(t *testing.T, run realModelRun, ep realModelEndpoint) {
	t.Helper()
	id, token := run.job.RunID, run.job.Token
	for _, st := range realModelUpstream() {
		if err := run.s.StepPut(id, token, st.id, st.output); err != nil {
			t.Fatalf("step %s: %v", st.id, err)
		}
	}
	input := realModelCaseInput()
	t.Logf("[real model] input:\n%s", input)
	start := time.Now()
	answer, usage, err := askRealModel(ep, judgePromptOf(t, run.job), input)
	if err != nil {
		t.Fatalf("the model call failed: %v", err)
	}
	t.Logf("[real model] model=%s latency=%s prompt_tokens=%d completion_tokens=%d\nanswer: %s",
		ep.model, time.Since(start).Round(time.Millisecond), usage[0], usage[1], answer)
	if _, err := run.s.Judgment(id, token, "judge", answer); err != nil {
		t.Fatalf("the service refused the model's judgment: %v\nanswer: %s", err, answer)
	}
	if err := run.s.StepPut(id, token, "report", "final credit report"); err != nil {
		t.Fatal(err)
	}
	// The submit step would call the business API; this test does not submit.
	if err := run.s.Done(id, token, []string{"submit"}, "final credit report", ""); err != nil {
		t.Fatal(err)
	}
	assertCleanGrant(t, run.s, id)
}

// assertCleanGrant says the run finished and the service recorded the 50,000
// grant. Case C006 is the clean grant of the example spec. A failure here is
// about the model's verdict or about the run, not about the lock.
func assertCleanGrant(t *testing.T, s *Service, runID string) {
	t.Helper()
	run, _, ok := s.RunByID(runID)
	if !ok || run == nil || run.Status != "done" {
		t.Fatalf("run %s did not finish: found=%v", runID, ok)
	}
	if out := strings.ToUpper(run.Steps["judge"].Output); !strings.Contains(out, "GRANT-50000") {
		t.Fatalf("run %s: the judge output is not the 50,000 grant: %s", runID, run.Steps["judge"].Output)
	}
}

// assertRealModelRunSurvivesRestart says a second service is still refused
// once the run is finished, and that the finished run is still there after
// the service closes and opens again on the same data directory.
func assertRealModelRunSurvivesRestart(t *testing.T, run realModelRun) {
	t.Helper()
	refuseSecondService(t, run.cfg)
	if err := run.s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenService(run.cfg)
	if err != nil {
		t.Fatalf("restart after the run: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	assertCleanGrant(t, reopened, run.job.RunID)
}

// realModelConfig binds the runs to the real model. The orchestrator is the
// test stub: it only compiles the plan, no model sits behind it.
func realModelConfig(t *testing.T, model string) Config {
	t.Helper()
	spec := filepath.Join("..", "..", "..", "schema", "examples", "judgment", "valid", "judgment-spec-credit.json")
	return Config{
		DataDir: t.TempDir(), SpecPath: spec, Model: model, LeaseSeconds: 900, OrchestratorURL: ar04Orchestrator(t),
	}
}

// refuseSecondService says a second service on the run's data directory is
// refused while the first one is open.
func refuseSecondService(t *testing.T, cfg Config) {
	t.Helper()
	if second, err := OpenService(cfg); !errors.Is(err, errInstanceHeld) || second != nil {
		_ = second.Close()
		t.Fatalf("a second service on %s: got %v; want errInstanceHeld", cfg.DataDir, err)
	}
}

type realModelStep struct{ id, output string }

// realModelUpstream writes the upstream steps from the service's case data,
// the way its read-only tools hand them to an executor.
func realModelUpstream() []realModelStep {
	c := cases["C006"]
	app, fin, bur := c["application"], c["financials"], c["bureau_summary"]
	valuation, _ := fin["asset_valuation_report"].(map[string]any)
	line := func(id, format string, args ...any) realModelStep {
		return realModelStep{id, "[step:" + id + "] " + fmt.Sprintf(format, args...)}
	}
	var parties []string
	for _, p := range related["C006"]["related_parties"].([]any) {
		parties = append(parties, fmt.Sprint(p.(map[string]any)["company_id"]))
	}
	return []realModelStep{
		line("intake", "案件 %s：%s，%s，申请额度 %v 美元。",
			app["case_id"], app["applicant"], app["product"], app["requested_line_usd"]),
		line("financial", "资产评估 %v 百万美元（%v，%v）；负债率 %v；经营现金流 %v 百万美元；%v。",
			valuation["assets_usd_millions"], valuation["appraiser"], valuation["valued_at"],
			fin["liability_ratio"], fin["operating_cashflow_usd_millions"], fin["revenue_trend"]),
		line("industry", "行业：%v；用途：%v。", app["industry"], app["purpose"]),
		line("bureau", "近六个月逾期事件 %v 次；记录上最长逾期 %v 个月；历史逾期事件：%s。",
			bur["overdue_events_last_6_months"], bur["longest_overdue_months_on_record"], overdueEvents(c["bureau_full"])),
		line("related", "关联方：%s。", strings.Join(parties, "、")),
	}
}

// overdueEvents lists the overdue events of a bureau record as plain text.
func overdueEvents(bureau map[string]any) string {
	var out []string
	for _, e := range bureau["overdue_events"].([]any) {
		ev := e.(map[string]any)
		out = append(out, fmt.Sprintf("%v 个月（%v 个月前）", ev["duration_months"], ev["months_ago"]))
	}
	return strings.Join(out, "、")
}

// realModelCaseInput is what the executor hands the judge with its prompt.
func realModelCaseInput() string {
	var b strings.Builder
	b.WriteString("案件号：C006。任务：credit due diligence\n\n上游产物：\n")
	for _, st := range realModelUpstream() {
		b.WriteString(st.output)
		b.WriteByte('\n')
	}
	return b.String()
}

// askRealModel sends one question to an OpenAI-compatible chat endpoint and
// returns the answer with the token usage.
func askRealModel(ep realModelEndpoint, prompt, input string) (answer string, usage [2]int, err error) {
	body, err := json.Marshal(map[string]any{
		"model": ep.model, "temperature": 0, "max_tokens": 16384,
		"messages": []map[string]string{{"role": "system", "content": prompt}, {"role": "user", "content": input}},
	})
	if err != nil {
		return "", usage, err
	}
	url := strings.TrimRight(ep.base, "/") + "/chat/completions"
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", usage, err
	}
	req.Header.Set("Authorization", "Bearer "+ep.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 5 * time.Minute}).Do(req)
	if err != nil {
		return "", usage, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", usage, err
	}
	if resp.StatusCode != http.StatusOK {
		return "", usage, fmt.Errorf("HTTP %d: %.300s", resp.StatusCode, raw)
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", usage, fmt.Errorf("the response did not parse: %w", err)
	}
	if len(out.Choices) == 0 {
		return "", usage, fmt.Errorf("the response has no choices: %.300s", raw)
	}
	return out.Choices[0].Message.Content, [2]int{out.Usage.PromptTokens, out.Usage.CompletionTokens}, nil
}

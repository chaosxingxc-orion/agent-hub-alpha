package main

import (
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
)

// judgmentCall is one call of a run's judge node: the run, the executor's
// token and the answer the call submits.
type judgmentCall struct {
	runID, token, answer string
}

// recordCrashRoundTrip submits the call's answer to the judge node and then
// stands in for a crash between the record and the ledger write: the ledger and
// the snapshot go back to what they held, the record stays. It restarts through
// reopen and checks that the judgment comes back from the record, whole, and
// that the same answer delivered again is served.
func recordCrashRoundTrip(t *testing.T, s *Service, call judgmentCall, reopen func() (*Service, error)) {
	t.Helper()
	runID, token, answer := call.runID, call.token, call.answer
	r := s.st.Runs[runID]
	op := nodeExecutionOf(r, s.st.Plans[r.PlanID][r.PlanVersion-1], "judge").operationID()
	before := captureDisk(t, &ar04Env{t: t, dir: s.cfg.DataDir}, runID)
	first, err := s.Judgment(runID, token, "judge", answer)
	if err != nil {
		t.Fatalf("the service refused the judgment: %v\nanswer: %s", err, answer)
	}
	record, at := stampOf(t, s.formalPath(runID, op, kindJudgment))
	before.restore(t, &ar04Env{t: t, dir: s.cfg.DataDir}, runID, true, true)
	restarted, err := reopen()
	if err != nil {
		t.Fatal(err)
	}
	got := requireOpen(t, restarted, runID)
	want := submittedDecision(t, answer, got.CaseID)
	if !reflect.DeepEqual(got.Decision, want) || got.DecisionOp != op {
		t.Fatalf("the decision did not come back from the record.\nwant: %#v\ngot:  %#v", want, got.Decision)
	}
	if st := got.Steps["judge"]; st.Status != "done" || st.Output != "[step:judge]\n"+judgmentOutput(want) {
		t.Fatalf("the node result did not come back from the record: %+v", st)
	}
	if events := ledgerEvents(t, restarted, runID); len(events) != 1 || events[0].Outcome.Status != "adopted" {
		t.Fatalf("the ledger must hold exactly the re-issued adoption, got %+v", events)
	}
	if after, again := stampOf(t, restarted.formalPath(runID, op, kindJudgment)); !sameStamp(record, after, at, again) {
		t.Fatal("the restart changed the record")
	}
	served, err := restarted.Judgment(runID, token, "judge", answer)
	if err != nil || served != first {
		t.Fatalf("the same answer delivered again must be served: %q %v", served, err)
	}
}

// submittedDecision is the decision the service builds from an answer.
func submittedDecision(t *testing.T, answer, caseID string) map[string]any {
	t.Helper()
	j, err := extractJSON(answer)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{"level": fmt.Sprint(j["level"]), "rationale": j["rationale"],
		"evidence_steps": j["evidence_steps"], "case": caseID}
}

// J5. The record holds whatever the model said, and the decision that comes
// back from it after a crash hashes to what was adopted. The content a model
// may produce is wider than a test usually writes: non-Latin scripts, quotes,
// backslashes, line breaks, a missing rationale, a number, unknown fields,
// and a long text.
func TestJudgmentRecordKeepsDifficultContent(t *testing.T) {
	long := strings.Repeat("申请人近六个月无逾期记录；", longRationaleRepeats)
	answers := []string{
		`{"level":"deny","evidence_steps":["related"],"rationale":"引号\" 反斜杠\\ 换行\n 表情😀 <tag> & %d %s {x}"}`,
		`{"level":"deny","evidence_steps":["related"],"rationale":null}`,
		`{"level":"deny","evidence_steps":["related"],"rationale":42}`,
		`{"level":"deny","evidence_steps":["[related]","step:related"],"rationale":"bracketed evidence ids"}`,
		`{"level":"deny","evidence_steps":["related"],"rationale":"extra fields",` +
			`"confidence":0.93,"notes":["a",1,true,null]}`,
		`{"level":"grant-50000","evidence_steps":["related"],"rationale":"` + long + `"}`,
	}
	for _, answer := range answers {
		f := readyRun(t, ar04Agents())
		recordCrashRoundTrip(t, f.svc, judgmentCall{runID: f.run.ID, token: f.job.Token, answer: answer}, f.env.reopen)
		if !completedFromRecord(t, f.env) {
			t.Fatal("the completion left no disposition")
		}
	}
}

// Real-model evidence for the formal record. It calls a real model once, so
// it runs only on the operator's word: CREDIT_REAL_LLM=1 plus an
// OpenAI-compatible endpoint, a model id and a key in CREDIT_LLM_BASE_URL,
// CREDIT_LLM_MODEL and CREDIT_LLM_API_KEY. Otherwise it skips.
//
// The model's answer is judged once. Then the probe stands in for a crash
// between the record and the ledger write and restarts the service: the
// judgment must come back whole from the record, the ledger must hold the
// re-issued adoption, and the same answer delivered again must be served
// without another model call. The crash round trip is the one the
// deterministic probe above runs on written answers.
func TestRealModelJudgmentRecordSurvivesCrash(t *testing.T) {
	if os.Getenv("CREDIT_REAL_LLM") != "1" {
		t.Skip("calls a real model; set CREDIT_REAL_LLM=1 to run")
	}
	ep := realModelEndpoint{base: os.Getenv("CREDIT_LLM_BASE_URL"), model: os.Getenv("CREDIT_LLM_MODEL"),
		key: os.Getenv("CREDIT_LLM_API_KEY")}
	if ep.base == "" || ep.model == "" || ep.key == "" {
		t.Fatal("CREDIT_REAL_LLM=1 needs CREDIT_LLM_BASE_URL, CREDIT_LLM_MODEL and CREDIT_LLM_API_KEY")
	}
	cfg := realModelConfig(t, ep.model)
	s := openRealModelService(t, cfg)
	plan, err := s.Propose(ProposeInput{CaseID: "C006", Goal: "credit due diligence", Agents: ar04Agents()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Approve(plan.ID, plan.Version, plan.Hash, "approver", nil); err != nil {
		t.Fatal(err)
	}
	job := mustLease(t, s)
	for _, st := range realModelUpstream() {
		if err := s.StepPut(job.RunID, job.Token, st.id, st.output); err != nil {
			t.Fatalf("step %s: %v", st.id, err)
		}
	}
	answer, usage, err := askRealModel(ep, judgePromptOf(t, job), realModelCaseInput())
	if err != nil {
		t.Fatalf("the model call failed: %v", err)
	}
	t.Logf("[real model] model=%s endpoint=%s prompt_tokens=%d completion_tokens=%d\nanswer: %s",
		ep.model, ep.base, usage[0], usage[1], answer)
	reopen := func() (*Service, error) {
		if err := s.Close(); err != nil {
			return nil, err
		}
		again, err := OpenService(cfg)
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = again.Close() })
		return again, nil
	}
	recordCrashRoundTrip(t, s, judgmentCall{runID: job.RunID, token: job.Token, answer: answer}, reopen)
}

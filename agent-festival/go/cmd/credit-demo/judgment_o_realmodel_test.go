package main

import (
	"os"
	"strings"
	"testing"
)

// Real-model evidence for the per-node adoption identity. It calls a real
// model twice, so it runs only on the operator's word: CREDIT_REAL_LLM=1 plus
// an OpenAI-compatible endpoint, a model id and a key in CREDIT_LLM_BASE_URL,
// CREDIT_LLM_MODEL and CREDIT_LLM_API_KEY. Otherwise it skips.
//
// Two judge nodes answer the same question about the same case. Each answer
// is adopted on its own node execution instance o: two adopted events, each
// node keeping its own recorded result. The same answer resubmitted to its
// node returns the recorded fact without a second adoption; an answer with
// other content under the same o conflicts. The finished run survives a
// restart and the ledger still carries both adopted events.
func TestRealModelTwoJudgeNodesAdoptOnTheirOwnO(t *testing.T) {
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
	cfg := realModelConfig(t, ep.model)
	s := openRealModelService(t, cfg)
	job := leaseTwoJudgeRun(t, s, ep)
	answers := realModelTwoNodeJudgments(t, s, job, ep)
	assertSameOFaceWithRealAnswers(t, s, job, answers)
	assertTwoNodeLedger(t, s, job.RunID)
	assertTwoNodeRestart(t, cfg, s, job.RunID)
}

// openRealModelService opens the service for a real-model run.
func openRealModelService(t *testing.T, cfg Config) *Service {
	t.Helper()
	s, err := OpenService(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// leaseTwoJudgeRun proposes and approves a two-judge plan for case C006 and
// takes the lease.
func leaseTwoJudgeRun(t *testing.T, s *Service, ep realModelEndpoint) *Job {
	t.Helper()
	plan, err := s.Propose(ProposeInput{CaseID: "C006", Goal: "credit due diligence", Agents: twoJudgeAgents()})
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
	t.Logf("[real model] model=%s endpoint=%s", ep.model, ep.base)
	return job
}

// realModelTwoNodeJudgments asks the real model once per judge node and
// submits each answer to that node's own o.
func realModelTwoNodeJudgments(t *testing.T, s *Service, job *Job, ep realModelEndpoint) map[string]string {
	t.Helper()
	prompt, input := judgePromptOf(t, job), realModelCaseInput()
	answers := map[string]string{}
	for _, node := range []string{"judge", "judge2"} {
		answer, usage, err := askRealModel(ep, prompt, input)
		if err != nil {
			t.Fatalf("the model call for %s failed: %v", node, err)
		}
		t.Logf("[real model] node=%s prompt_tokens=%d completion_tokens=%d\nanswer: %s",
			node, usage[0], usage[1], answer)
		if _, err := s.Judgment(job.RunID, job.Token, node, answer); err != nil {
			t.Fatalf("the service refused %s's judgment: %v\nanswer: %s", node, err, answer)
		}
		answers[node] = answer
	}
	return answers
}

// assertSameOFaceWithRealAnswers checks case A on the record: the same
// material resubmitted to its own o returns the recorded fact; other content
// under the same o conflicts. Two deterministic answers can come back
// identical, in which case resubmission must reuse, not conflict.
func assertSameOFaceWithRealAnswers(t *testing.T, s *Service, job *Job, answers map[string]string) {
	t.Helper()
	if _, err := s.Judgment(job.RunID, job.Token, "judge", answers["judge"]); err != nil {
		t.Fatalf("same-o resubmission must return the recorded fact: %v", err)
	}
	_, crossErr := s.Judgment(job.RunID, job.Token, "judge", answers["judge2"])
	if answers["judge2"] == answers["judge"] {
		if crossErr != nil {
			t.Fatalf("identical material must reuse, got: %v", crossErr)
		}
		return
	}
	if crossErr == nil || !strings.Contains(crossErr.Error(), "changed payload under the same key") {
		t.Fatalf("other content under the same o must conflict, got: %v", crossErr)
	}
}

// assertTwoNodeLedger says the run carries exactly two adopted events under
// two distinct node operations.
func assertTwoNodeLedger(t *testing.T, s *Service, runID string) {
	t.Helper()
	m, err := s.machine(runID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := m.Events()
	if err != nil {
		t.Fatal(err)
	}
	assertAdoptedCarryStructuredO(t, runID, events)
	adopted, ops := 0, map[string]bool{}
	for _, ev := range events {
		if ev.EventType == "adoption" && ev.Outcome.Status == "adopted" {
			adopted++
			ops[ev.Identity.OperationID] = true
		}
	}
	if adopted != 2 || len(ops) != 2 {
		t.Fatalf("two nodes, two formal results: adopted=%d distinct ops=%d", adopted, len(ops))
	}
}

// assertTwoNodeRestart closes the service, opens it again on the same data
// directory, and checks the run, both node results and both adopted events.
func assertTwoNodeRestart(t *testing.T, cfg Config, s *Service, runID string) {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenService(cfg)
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	run, _, ok := reopened.RunByID(runID)
	if !ok || run.Decision == nil {
		t.Fatalf("the run did not survive the restart: found=%v status=%s", ok, run.Status)
	}
	if run.Blocked != nil {
		t.Fatalf("the restart must not block a fully published two-node run: %+v", run.Blocked)
	}
	if run.Steps["judge"].Status != "done" || run.Steps["judge2"].Status != "done" {
		t.Fatalf("both judge nodes must keep their published results: %s %s",
			run.Steps["judge"].Status, run.Steps["judge2"].Status)
	}
	m, err := reopened.machine(runID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := m.Events()
	if err != nil {
		t.Fatal(err)
	}
	stillAdopted := 0
	for _, ev := range events {
		if ev.EventType == "adoption" && ev.Outcome.Status == "adopted" {
			stillAdopted++
		}
	}
	if stillAdopted != 2 {
		t.Fatalf("after the restart the ledger must still carry both adopted events: %d", stillAdopted)
	}
}

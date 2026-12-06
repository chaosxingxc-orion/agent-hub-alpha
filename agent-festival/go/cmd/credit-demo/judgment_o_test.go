package main

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/openjiuwen/agent-festival/go/internal/ledger"
)

// The judgment adoption identity must be the node execution instance o (four
// components per case A: task id, graph version, node path, iteration path),
// not the run. One formal result per o; the same o with different command
// material is a conflict. Two judge nodes in one run are two o values, so
// neither borrows the other's result. The demo-field mapping lives on
// nodeExecutionOf; these probes pin the observable behaviors of its key.
func twoJudgeAgents() []PlanAgent {
	agents := ar04Agents()
	for i := range agents {
		if agents[i].ID == "judge" {
			agents[i].DependsOn = []string{"financial", "industry", "bureau", "related"}
		}
	}
	second := PlanAgent{ID: "judge2", Expert: "risk-judge", Role: "judge2", Task: "process case C006",
		DependsOn: []string{"financial", "industry", "bureau", "related"}}
	return append(agents, second)
}

func proposeAndApproveAgents(e *ar04Env, s *Service, agents []PlanAgent) (*Plan, *Run) {
	e.t.Helper()
	p, err := s.Propose(ProposeInput{CaseID: "C006", Goal: "credit due diligence", Agents: agents})
	if err != nil {
		e.t.Fatal(err)
	}
	r, err := s.Approve(p.ID, p.Version, p.Hash, "approver", nil)
	if err != nil {
		e.t.Fatal(err)
	}
	return p, r
}

func leaseForRun(t *testing.T, s *Service, r *Run) *Job {
	t.Helper()
	job, err := s.Lease("worker-a")
	if err != nil || job == nil {
		t.Fatalf("lease: %v", err)
	}
	if job.RunID != r.ID {
		t.Fatalf("leased run %s, want %s", job.RunID, r.ID)
	}
	return job
}

func publishEvidence(t *testing.T, s *Service, job *Job) {
	t.Helper()
	if err := s.StepPut(job.RunID, job.Token, "related", "verified evidence"); err != nil {
		t.Fatal(err)
	}
}

func judgeRaw(level, rationale string) string {
	return `{"level":"` + level + `","evidence_steps":["related"],"rationale":"` + rationale + `"}`
}

// RED before the fix: the adoption op and the business request id are built
// from the run, so the second judge node lands on the first node's key and
// the run reports a cross-node conflict.
func TestJudgmentIdentityIsPerNode(t *testing.T) {
	e := newAR04(t, false)
	s := e.open()
	_, r := proposeAndApproveAgents(e, s, twoJudgeAgents())
	job := leaseForRun(t, s, r)
	publishEvidence(t, s, job)
	if _, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("grant-50000", "first node")); err != nil {
		t.Fatalf("first judge node: %v", err)
	}
	if _, err := s.Judgment(r.ID, job.Token, "judge2", judgeRaw("deny", "second node")); err != nil {
		t.Fatalf("the second judge node must adopt on its own o, got: %v", err)
	}
	if r.Steps["judge"].Output == r.Steps["judge2"].Output {
		t.Fatal("the two judge nodes must not share one result")
	}
}

// The same o with the same material returns the same fact without a second
// adoption: the ledger carries exactly one adopted event for the node.
func TestJudgmentSameNodeSameMaterialIsReused(t *testing.T) {
	e := newAR04(t, false)
	s := e.open()
	_, r := proposeAndApproveAgents(e, s, twoJudgeAgents())
	job := leaseForRun(t, s, r)
	publishEvidence(t, s, job)
	first, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("grant-50000", "same material"))
	if err != nil {
		t.Fatalf("first judgment: %v", err)
	}
	second, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("grant-50000", "same material"))
	if err != nil {
		t.Fatalf("same-o resubmission must return the recorded fact: %v", err)
	}
	if first != second {
		t.Fatal("the same o with the same material must return the same output")
	}
	events, err := s.machines[r.ID].Events()
	if err != nil {
		t.Fatal(err)
	}
	adopted := 0
	for _, ev := range events {
		if ev.EventType == "adoption" && ev.Outcome.Status == "adopted" {
			adopted++
		}
	}
	if adopted != 1 {
		t.Fatalf("one node, one formal result: the ledger has %d adopted events", adopted)
	}
}

// The same o with different command material is a conflict (case A); the
// recorded fact and the adopted event stay untouched.
func TestJudgmentSameNodeOtherMaterialConflicts(t *testing.T) {
	e := newAR04(t, false)
	s := e.open()
	_, r := proposeAndApproveAgents(e, s, twoJudgeAgents())
	job := leaseForRun(t, s, r)
	publishEvidence(t, s, job)
	before, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("grant-50000", "original"))
	if err != nil {
		t.Fatalf("first judgment: %v", err)
	}
	_, err = s.Judgment(r.ID, job.Token, "judge", judgeRaw("deny", "changed material"))
	if err == nil {
		t.Fatal("the same o with different material must conflict")
	}
	if !strings.Contains(err.Error(), "changed payload under the same key") {
		t.Fatalf("the conflict must name the reuse guard, got: %v", err)
	}
	if r.Steps["judge"].Output != "[step:judge]\n"+before {
		t.Fatal("a conflicting submission must not touch the recorded result")
	}
}

// A ledger written under per-node keys reopens and reconciles: the adopted
// decision, its op and the business request survive the restart.
func TestReconciliationWithPerNodeOps(t *testing.T) {
	e := newAR04(t, false)
	s := e.open()
	_, r := proposeAndApproveAgents(e, s, twoJudgeAgents())
	job := leaseForRun(t, s, r)
	publishEvidence(t, s, job)
	if _, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("grant-50000", "restart")); err != nil {
		t.Fatalf("judgment: %v", err)
	}
	if _, err := s.Judgment(r.ID, job.Token, "judge2", judgeRaw("grant-50000", "second opinion")); err != nil {
		t.Fatalf("second judge: %v", err)
	}
	s2 := e.open() // a real restart: the ledger reloads and reconciles at startup
	got, _, ok := s2.RunByID(r.ID)
	if !ok {
		t.Fatal("run lost after restart")
	}
	if got.Decision == nil || got.DecisionOp == "" || got.BusinessReq == "" {
		t.Fatalf("reconciliation lost the adopted decision: %+v", got)
	}
	if got.Blocked != nil {
		t.Fatalf("a fully published two-node run must not block: %+v", got.Blocked)
	}
}

// The second node's judgment is committed as a formal record before the
// ledger and the snapshot. When the snapshot write then fails, the call
// surfaces a storage error, and a restart completes the snapshot from the
// record: the run goes on and both nodes' results are there. The record
// replaces the older rule that a failed snapshot write blocks the run.
func TestSnapshotFailureAfterJudgmentIsCompletedFromRecord(t *testing.T) {
	e := newAR04(t, false)
	s := e.open()
	_, r := proposeAndApproveAgents(e, s, twoJudgeAgents())
	job := leaseForRun(t, s, r)
	publishEvidence(t, s, job)
	if _, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("grant-50000", "published")); err != nil {
		t.Fatalf("first judgment: %v", err)
	}
	s.writeState = func(string, any) error { return errors.New("injected persistence failure") }
	_, err := s.Judgment(r.ID, job.Token, "judge2", judgeRaw("grant-50000", "unpublished"))
	if !errors.Is(err, errStorage) {
		t.Fatalf("the failed snapshot must surface as a storage error, got: %v", err)
	}
	s2 := e.open()
	got, _, ok := s2.RunByID(r.ID)
	if !ok {
		t.Fatal("run lost after restart")
	}
	if got.Status == "blocked" || got.Blocked != nil {
		t.Fatalf("a snapshot behind a committed record must be completed, not blocked: %s %+v",
			got.Status, got.Blocked)
	}
	for _, node := range []string{"judge", "judge2"} {
		st, want := got.Steps[node], "[step:"+node+"]\nDECISION=GRANT-50000"
		if st.Status != "done" || !strings.HasPrefix(st.Output, want) {
			t.Fatalf("node %s lost its result: %+v", node, st)
		}
	}
}

// The winner event's content check: a decision whose digest differs from its
// adopted event must block even when the formatted output still matches (the
// case field rides the digest, not the operator-facing output).
func TestReconciliationBindsDecisionContentToTheAdoptedEvent(t *testing.T) {
	e := newAR04(t, false)
	s := e.open()
	_, r := proposeAndApproveAgents(e, s, twoJudgeAgents())
	job := leaseForRun(t, s, r)
	publishEvidence(t, s, job)
	if _, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("grant-50000", "bound")); err != nil {
		t.Fatalf("judgment: %v", err)
	}
	s.st.Runs[r.ID].Decision["case"] = "C999"
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	s2 := e.open()
	got, _, _ := s2.RunByID(r.ID)
	if got.Status != "blocked" || got.Blocked == nil || got.Blocked.Code != "RECONCILIATION_REQUIRED" {
		t.Fatalf("a decision diverging from its adopted event must block: %s %+v", got.Status, got.Blocked)
	}
}

// The two shapes of the adopted-event criterion that the service API cannot
// reach through one run: events without a single adopted event, and adopted
// events that belong to another node's o while the decision points nowhere.
func TestAdoptedEventCriterionShapes(t *testing.T) {
	e := newAR04(t, false)
	s := e.open()
	_, r := proposeAndApproveAgents(e, s, twoJudgeAgents())
	conflict := ledger.Event{EventType: "adoption", Identity: ledger.Identity{OperationID: "o-x"},
		Outcome: ledger.Outcome{Status: "conflict"}}
	if issue := s.checkAdoptedEvents(r, []ledger.Event{conflict}); issue == nil || issue.cause != "ADOPTION_MISSING" {
		t.Fatalf("no adopted event must be ADOPTION_MISSING, got %+v", issue)
	}
	adopted := ledger.Event{EventType: "adoption", Identity: ledger.Identity{OperationID: "o-y"},
		Idempotency: &ledger.Idempotency{OperationID: "o-y", PayloadDigest: "sha256:x"},
		Outcome:     ledger.Outcome{Status: "adopted"}}
	if issue := s.checkAdoptedEvents(r, []ledger.Event{adopted}); issue == nil || issue.cause != "DECISION_MISMATCH" {
		t.Fatalf("an adopted event away from the decision op must be DECISION_MISMATCH, got %+v", issue)
	}
}

func TestRetryEarlierJudgmentKeepsLatestDecisionAcrossRestart(t *testing.T) {
	e := newAR04(t, false)
	s := e.open()
	_, r := proposeAndApproveAgents(e, s, twoJudgeAgents())
	job := leaseForRun(t, s, r)
	publishEvidence(t, s, job)
	a := judgeRaw("deny", "first node")
	first, err := s.Judgment(r.ID, job.Token, "judge", a)
	if err != nil {
		t.Fatal(err)
	}
	stamp := r.Steps["judge"].FinishedAt
	second, err := s.Judgment(r.ID, job.Token, "judge2", judgeRaw("grant-50000", "second node"))
	if err != nil {
		t.Fatal(err)
	}
	op, business, hash := r.DecisionOp, r.BusinessReq, r.PlanHash
	again, err := s.Judgment(r.ID, job.Token, "judge", a)
	if err != nil || first != again {
		t.Fatalf("retry A = %q, %v; want %q", again, err, first)
	}
	check := func(s *Service) {
		t.Helper()
		got, _, ok := s.RunByID(r.ID)
		if !ok || got.Blocked != nil || got.DecisionOp != op || got.Decision["level"] != "grant-50000" ||
			got.PlanHash != hash || got.BusinessReq != business || got.Receipt != "" ||
			got.Steps["judge"].FinishedAt != stamp || got.Steps["judge"].Output != "[step:judge]\n"+first ||
			got.Steps["judge2"].Output != "[step:judge2]\n"+second {
			t.Fatalf("unexpected run or receipts: %+v", got)
		}
		m, err := s.machine(r.ID)
		if err != nil {
			t.Fatal(err)
		}
		events, err := m.Events()
		if err != nil {
			t.Fatal(err)
		}
		if len(events) != 3 || events[0].Outcome.Status != "adopted" || events[1].Outcome.Status != "adopted" ||
			events[2].Outcome.Status != "reused" || events[2].Identity.OperationID != events[0].Identity.OperationID ||
			events[1].Identity.OperationID != op {
			t.Fatalf("unexpected ledger: %+v", events)
		}
	}
	check(s)
	check(e.open())
	if err := e.svc.Close(); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestJudgmentReceiptFreshProcess$")
	cmd.Env = append(os.Environ(), "JUDGMENT_TEST_DIR="+e.dir, "JUDGMENT_TEST_SPEC="+e.spec,
		"JUDGMENT_TEST_ORCH="+e.orch, "JUDGMENT_TEST_RUN="+r.ID, "JUDGMENT_TEST_OP="+op,
		"JUDGMENT_TEST_A="+first, "JUDGMENT_TEST_B="+second)
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fresh process: %v: %s", err, data)
	}
}

func TestJudgmentReceiptFreshProcess(t *testing.T) {
	dir := os.Getenv("JUDGMENT_TEST_DIR")
	if dir == "" {
		t.Skip("invoked by the retry and restart test")
	}
	s, err := OpenService(Config{DataDir: dir, SpecPath: os.Getenv("JUDGMENT_TEST_SPEC"),
		Model: "model-a", LeaseSeconds: 30, OrchestratorURL: os.Getenv("JUDGMENT_TEST_ORCH")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r, _, ok := s.RunByID(os.Getenv("JUDGMENT_TEST_RUN"))
	if !ok || r.Blocked != nil || r.DecisionOp != os.Getenv("JUDGMENT_TEST_OP") ||
		r.Decision["level"] != "grant-50000" || r.Steps["judge"].Output != "[step:judge]\n"+os.Getenv("JUDGMENT_TEST_A") ||
		r.Steps["judge2"].Output != "[step:judge2]\n"+os.Getenv("JUDGMENT_TEST_B") {
		t.Fatalf("fresh process: %+v", r)
	}
	m, err := s.machine(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := m.Events()
	if err != nil || len(events) != 3 || events[2].Outcome.Status != "reused" {
		t.Fatalf("fresh ledger: %+v, %v", events, err)
	}
}

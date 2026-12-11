package main

import (
	"errors"
	"testing"
	"time"
)

func TestReplyAfterSecondJudgmentReplaysOriginalOperation(t *testing.T) {
	e := newAR04(t, false)
	s := e.open()
	_, r := proposeAndApproveAgents(e, s, twoJudgeAgents())
	job := leaseForRun(t, s, r)
	publishEvidence(t, s, job)
	if _, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("grant-50000", "first")); err != nil {
		t.Fatal(err)
	}
	original := r.DecisionOp
	// Hold the provider reply until the second judgment has actually been adopted.
	s.bank.TerminalDelay = time.Hour
	s.st.Runs[r.ID].Scenario = "lost_receipt"
	done := make(chan error, 1)
	go func() { _, err := s.Effect(r.ID, job.Token, "submit"); done <- err }()
	until := time.Now().Add(5 * time.Second)
	for s.bank.Query(r.BusinessReq) != "pending" {
		if time.Now().After(until) {
			t.Fatal("bank did not accept the original request")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := s.Judgment(r.ID, job.Token, "judge2", judgeRaw("deny", "second")); err != nil {
		t.Fatal(err)
	}
	if r.DecisionOp == original {
		t.Fatal("second judgment did not advance")
	}
	if ok, _ := s.bank.Cancel(r.BusinessReq); !ok {
		t.Fatal("could not settle the original request")
	}
	select {
	case err := <-done:
		if !errors.Is(err, errCallConflict) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("effect did not settle")
	}
	for _, run := range []*Run{r, e.open().st.Runs[r.ID]} {
		if run.Blocked != nil {
			t.Fatalf("run blocked: %+v", run.Blocked)
		}
		seen := map[string]bool{}
		for _, entry := range run.ReplaySteps {
			name, _ := entry["op"].(string)
			switch name {
			case "dispatch", "mark_unresolved", "mark_failed":
				if entry["op_id"] != original {
					t.Fatalf("%s names %v, want %s", name, entry["op_id"], original)
				}
				seen[name] = true
			}
		}
		if len(seen) != 3 {
			t.Fatalf("missing original effect steps: %v", seen)
		}
	}
}

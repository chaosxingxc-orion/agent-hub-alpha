package main

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// The same bank survives both service restarts. Its second query is held
// until a new judgment is adopted, so timing cannot choose the outcome.
type delayedQueryBank struct {
	pendingCreditBank
	entered chan struct{}
	release chan struct{}
}

func (b *delayedQueryBank) Query(id string) string {
	if len(b.queries) == 1 {
		close(b.entered)
		<-b.release
	}
	return b.pendingCreditBank.Query(id)
}

func TestJointCreditUnknownLateReceiptAcrossRestart(t *testing.T) {
	e := newAR04(t, false)
	s := e.open()
	_, r := proposeAndApproveAgents(e, s, twoJudgeAgents())
	job := leaseForRun(t, s, r)
	publishEvidence(t, s, job)
	if _, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("grant-50000", "first")); err != nil {
		t.Fatal(err)
	}
	op, br := r.DecisionOp, r.BusinessReq
	bank := &delayedQueryBank{entered: make(chan struct{}), release: make(chan struct{})}
	bank.status = "pending"
	out, err := s.effectWithBank(r.ID, job.Token, "submit", bank, 0)
	if !errors.Is(err, errBankOutcomeUnknown) || out != "" || len(bank.submits) != 1 {
		t.Fatalf("first effect: %q %v submits=%v", out, err, bank.submits)
	}
	s = e.open()
	r = requireOpen(t, s, r.ID)
	if r.Status != "waiting" || r.ReceiptOf != "unknown" {
		t.Fatalf("reopened waiting run: %s %s", r.Status, r.ReceiptOf)
	}
	if err := s.ResumeRun(r.ID); err != nil {
		t.Fatal(err)
	}
	job = leaseForRun(t, s, r)
	bank.status = "approved"
	done := make(chan error, 1)
	go func() { _, err := s.effectWithBank(r.ID, job.Token, "submit", bank, 0); done <- err }()
	select {
	case <-bank.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no reconciliation query")
	}
	_, err = s.Judgment(r.ID, job.Token, "judge2", judgeRaw("deny", "second"))
	close(bank.release)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("reconciliation did not finish")
	}
	if !errors.Is(err, errCallConflict) {
		t.Fatalf("obsolete caller could advance: %v", err)
	}
	nextOp := r.DecisionOp
	if nextOp == op {
		t.Fatal("second judgment did not advance")
	}
	var first *formalRecord
	for _, host := range []*Service{s, e.open()} {
		run := requireOpen(t, host, r.ID)
		original, err := host.readFormal(r.ID, op, kindEffect)
		if err != nil || original == nil || original.Status != "approved" || !strings.Contains(original.Receipt, br) {
			t.Fatalf("wrong original record: %+v %v", original, err)
		}
		if first != nil && (original.Receipt != first.Receipt || original.Digest != first.Digest || original.At != first.At) {
			t.Fatal("restart changed committed receipt")
		}
		first = original
		other, err := host.readFormal(r.ID, nextOp, kindEffect)
		if err != nil || other != nil || run.DecisionOp != nextOp || run.ReceiptOf == "approved" {
			t.Fatalf("late receipt leaked into second judgment: %+v %v", other, err)
		}
		count := 0
		for _, event := range ledgerEvents(t, host, r.ID) {
			if event.Outcome.Status == "completed" {
				count++
				if event.Identity.OperationID != op {
					t.Fatal("completion bound to wrong operation")
				}
			}
		}
		if count != 1 {
			t.Fatalf("completed events=%d", count)
		}
	}
	if len(bank.submits) != 1 || bank.submits[0] != br || len(bank.queries) != 2 || bank.queries[0] != br || bank.queries[1] != br {
		t.Fatalf("submits=%v queries=%v", bank.submits, bank.queries)
	}
	t.Logf("business request=%s total submits=1 queries=2 additional submits after UNKNOWN=0 original completions=1", br)
}

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

func confirmRequest(t *testing.T, s *Service, b CreditConfirmation, code int, receiptID ...string) CreditConfirmationReceipt {
	t.Helper()
	mux := http.NewServeMux()
	s.routes(mux)
	request := map[string]any{"user": "alice", "password": "test-confirm", "binding": b}
	if len(receiptID) > 0 {
		request["receipt_id"] = receiptID[0]
	}
	payload, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/reconfirm", bytes.NewReader(payload)))
	if w.Code != code {
		t.Fatalf("confirm %s: HTTP %d want %d: %s", b.Run, w.Code, code, w.Body.String())
	}
	var out CreditConfirmationReceipt
	if code == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestReconfirmCreditBindingAndReceipt(t *testing.T) {
	t.Setenv("CREDIT_DEMO_PASSWORD", "test-confirm")
	e := newAR04(t, false)
	s := e.open()
	p, r := e.proposeAndApprove(s)
	job := leaseForRun(t, s, r)
	publishEvidence(t, s, job)
	if _, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("grant-50000", "ready")); err != nil {
		t.Fatal(err)
	}
	pkg := p.scenario()
	grants := pkg.CallerHolds
	t.Cleanup(func() { pkg.CallerHolds = grants })
	bank := new(lostReceiptBank)
	block := func() CreditConfirmation {
		t.Helper()
		pkg.CallerHolds = nil
		if _, err := s.effectWithBank(r.ID, job.Token, "submit", bank, time.Second); err == nil {
			t.Fatal("expected revocation")
		}
		g, err := s.graph(p, false)
		if err != nil || g.Run.Blocked == nil || g.Run.Blocked.Confirmation == nil {
			t.Fatalf("missing confirm binding: %v %+v", err, g)
		}
		return *g.Run.Blocked.Confirmation
	}
	binding := block()
	if binding.Run != r.ID || binding.Node != "submit" || binding.Action != "credit.apply" || binding.RuleVersion != r.Binding.SpecVersion || binding.RuleDigest != r.Binding.JudgmentSpec || binding.GraphHash != r.PlanHash || binding.BusinessRequest != r.BusinessReq || binding.Operation != r.DecisionOp {
		t.Fatalf("wrong projection: %+v", binding)
	}
	confirmRequest(t, s, binding, 409)
	pkg.CallerHolds = grants
	for _, change := range []func(*CreditConfirmation){
		func(b *CreditConfirmation) { b.Run += "x" }, func(b *CreditConfirmation) { b.Action += "x" },
		func(b *CreditConfirmation) { b.RuleVersion += "x" }, func(b *CreditConfirmation) { b.Node += "x" },
		func(b *CreditConfirmation) { b.RuleDigest += "x" }, func(b *CreditConfirmation) { b.GraphHash += "x" },
		func(b *CreditConfirmation) { b.Operation += "x" }, func(b *CreditConfirmation) { b.BusinessRequest += "x" },
		func(b *CreditConfirmation) { b.RefusalSeq++ },
	} {
		other := binding
		change(&other)
		confirmRequest(t, s, other, 409)
	}
	if r.Status != "blocked" || len(r.Confirmations) != 0 || len(bank.submits) != 0 {
		t.Fatal("rejected attempts mutated state")
	}
	// A pre-confirmation snapshot has the durable refusal and blocked node,
	// but no embedded binding. Restart must reconstruct exactly the same offer.
	r.Blocked.Confirmation = nil
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	s = e.open()
	r = s.st.Runs[r.ID]
	p = s.h03RunPlan(r)
	projected, err := s.graph(p, false)
	if err != nil || projected.Run.Blocked == nil || projected.Run.Blocked.Confirmation == nil || *projected.Run.Blocked.Confirmation != binding {
		t.Fatalf("legacy refusal: %v", err)
	}
	s.writeState = func(string, any) error { return errors.New("simulated persistence failure") }
	confirmRequest(t, s, binding, 503)
	s = e.open()
	r = s.st.Runs[r.ID]
	p = s.h03RunPlan(r)
	if len(r.Confirmations) != 0 || r.Status != "blocked" {
		t.Fatal("acknowledged a failed snapshot")
	}
	// Use the normal approval login, including on an idempotent retry.
	t.Setenv("CREDIT_DEMO_PASSWORD", "changed-fixture-password")
	confirmRequest(t, s, binding, 401)
	t.Setenv("CREDIT_DEMO_PASSWORD", "test-confirm")
	// A second real blocked task uses the same action and rule. Its own
	// operation and refusal must never be released by changing only run.
	p2, other := e.proposeAndApprove(s)
	otherJob := leaseForRun(t, s, other)
	publishEvidence(t, s, otherJob)
	if _, err := s.Judgment(other.ID, otherJob.Token, "judge", judgeRaw("grant-50000", "ready")); err != nil {
		t.Fatal(err)
	}
	pkg2 := p2.scenario()
	pkg2.CallerHolds = nil
	if _, err := s.effectWithBank(other.ID, otherJob.Token, "submit", bank, 0); err == nil {
		t.Fatal("second task was not blocked")
	}
	pkg2.CallerHolds = grants
	swapped := binding
	swapped.Run = other.ID
	confirmRequest(t, s, swapped, 409)
	if other.Status != "blocked" || len(other.Confirmations) != 0 {
		t.Fatal("cross-task confirmation changed its target")
	}
	receipt := confirmRequest(t, s, binding, 200)
	if receipt.ID == "" || receipt.Actor != "alice" || receipt.Binding != binding || r.Status != "queued" || len(bank.submits) != 0 {
		t.Fatalf("incorrect confirmation: %+v", receipt)
	}
	s = e.open()
	r = s.st.Runs[r.ID]
	p = s.h03RunPlan(r)
	if got := confirmRequest(t, s, binding, 200, receipt.ID); got != receipt || len(r.Confirmations) != 1 {
		t.Fatal("restart lost original receipt")
	}
	job = leaseForRun(t, s, r)
	if _, err := s.effectWithBank(r.ID, job.Token, "judge", bank, 0); err == nil {
		t.Fatal("wrong action node received dispatch")
	}
	newer := block()
	if newer.RefusalSeq == binding.RefusalSeq {
		t.Fatal("second refusal reused generation")
	}
	if got := confirmRequest(t, s, binding, 200, receipt.ID); got != receipt || r.Status != "blocked" {
		t.Fatal("old receipt released new refusal")
	}
	pkg.CallerHolds = grants
	confirmRequest(t, s, newer, 409, receipt.ID)
	if r.Status != "blocked" {
		t.Fatal("old receipt id released a new refusal")
	}
	next := confirmRequest(t, s, newer, 200)
	if next.ID == receipt.ID {
		t.Fatal("two refusals share a receipt")
	}
	job = leaseForRun(t, s, r)
	if _, err := s.effectWithBank(r.ID, job.Token, "submit", bank, time.Second); err != nil {
		t.Fatal(err)
	}
	if got := confirmRequest(t, s, newer, 200, next.ID); got != next {
		t.Fatal("retry after dispatch changed the receipt")
	}
	if _, err := s.effectWithBank(r.ID, job.Token, "submit", bank, time.Second); err != nil {
		t.Fatal(err)
	}
	s = e.open()
	if got := confirmRequest(t, s, newer, 200, next.ID); got != next {
		t.Fatal("replayed receipt changed")
	}
	if !reflect.DeepEqual(bank.submits, []string{r.BusinessReq}) || len(s.st.Runs[r.ID].Confirmations) != 2 {
		t.Fatalf("unexpected calls/history: %+v", bank)
	}
}

package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// effectRun is readyRun with a bank that answers at once and an adopted
// judgment that allows the credit application.
func effectRun(t *testing.T) runFixture {
	t.Helper()
	f := readyRun(t, ar04Agents())
	fastBank(f.svc)
	if _, err := f.svc.Judgment(f.run.ID, f.job.Token, "judge", committedRaw); err != nil {
		t.Fatal(err)
	}
	return f
}

// E1. The receipt record is the effect's one commit. With the record on disk,
// the ledger still at dispatched and the snapshot still at the dispatch step,
// a restart writes the completion to both from the record. The effect is
// then served again from the record although the restarted process has no
// record of the application at the bank.
func TestEffectRecordAloneCompletesOnRestart(t *testing.T) {
	f := effectRun(t)
	e, s, r, job, op := f.env, f.svc, f.run, f.job, f.op
	out, err := s.Effect(r.ID, job.Token, "submit")
	if err != nil {
		t.Fatal(err)
	}
	record := readDisk(t, s.formalPath(r.ID, op, kindEffect))
	trimLedger(t, e, r.ID, 1)
	trimSnapshot(t, e, r.ID, 1)
	restarted := e.open()
	restarted.effectWait = 200 * time.Millisecond // a query of the empty bank must not hold the probe
	got := requireOpen(t, restarted, r.ID)
	if !strings.Contains(got.Receipt, "银行回执：approved") || got.ReceiptOf != "approved" {
		t.Fatalf("the receipt was not completed from the record: %q", got.Receipt)
	}
	events := ledgerEvents(t, restarted, r.ID)
	if len(events) != eventsAfterEffectCompletion || countEvents(events, "completed") != 1 {
		t.Fatalf("the ledger must hold exactly one re-issued completion, got %+v", events)
	}
	if !bytes.Equal(record, readDisk(t, restarted.formalPath(r.ID, op, kindEffect))) {
		t.Fatal("the restart changed the record")
	}
	if !completedFromRecord(t, e) {
		t.Fatal("the completion left no disposition")
	}
	start := time.Now()
	again, err := restarted.Effect(r.ID, job.Token, "submit")
	if err != nil || again != out || time.Since(start) > servedAgainWithin {
		t.Fatalf("the effect must be served again from the record: %q %v, in %s", again, err, time.Since(start))
	}
}

// E2. With the record and the ledger's completion on disk and the snapshot
// still at the dispatch step, a restart restores the receipt from the record.
// The ledger is not written.
func TestEffectRecordAndLedgerCompleteOnRestart(t *testing.T) {
	f := effectRun(t)
	e, s, r, job, op := f.env, f.svc, f.run, f.job, f.op
	if _, err := s.Effect(r.ID, job.Token, "submit"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.readFormal(r.ID, op, kindEffect); err != nil || got == nil || got.Status != "approved" {
		t.Fatalf("premise: a terminal answer commits a receipt record: %+v %v", got, err)
	}
	ledger := readDisk(t, e.ledgerPath(r.ID))
	trimSnapshot(t, e, r.ID, 1)
	got := requireOpen(t, e.open(), r.ID)
	if !strings.Contains(got.Receipt, "银行回执：approved") || got.ReceiptOf != "approved" {
		t.Fatalf("the receipt was not restored from the record: %q", got.Receipt)
	}
	if !bytes.Equal(ledger, readDisk(t, e.ledgerPath(r.ID))) {
		t.Fatal("the restart wrote the ledger although it held the completion")
	}
}

// E3. Only the bank's terminal answers are committed: an approval and a
// refusal both are. An answer that has not come is not.
func TestEffectRecordsOnlyTerminalAnswers(t *testing.T) {
	t.Run("declined", func(t *testing.T) {
		f := effectRun(t)
		e, s, r, job, op := f.env, f.svc, f.run, f.job, f.op
		s.mu.Lock()
		s.st.Runs[r.ID].Scenario = "decline"
		s.mu.Unlock()
		out, err := s.Effect(r.ID, job.Token, "submit")
		if err != nil || !strings.HasPrefix(out, "RECEIPT=DECLINED") {
			t.Fatalf("the bank's refusal must be the receipt: %q %v", out, err)
		}
		got, err := s.readFormal(r.ID, op, kindEffect)
		if err != nil || got == nil || got.Status != "declined" || got.Receipt != r.Receipt {
			t.Fatalf("a refusal must be committed as the receipt record: %+v %v", got, err)
		}
		if events := ledgerEvents(t, s, r.ID); countEvents(events, "failed") != 1 {
			t.Fatalf("the refusal must fail the operation once, got %+v", events)
		}
		requireOpen(t, e.open(), r.ID)
	})
	t.Run("no answer yet", func(t *testing.T) {
		f := effectRun(t)
		e, s, r, job, op := f.env, f.svc, f.run, f.job, f.op
		s.bank.TerminalDelay = time.Hour
		s.effectWait = shortEffectWait
		out, err := s.Effect(r.ID, job.Token, "submit")
		if !errors.Is(err, errBankOutcomeUnknown) || out != "" {
			t.Fatalf("without a terminal answer the receipt must say so: %q %v", out, err)
		}
		if got, err := s.readFormal(r.ID, op, kindEffect); err != nil || got != nil {
			t.Fatalf("an answer that has not come must not be committed: %+v %v", got, err)
		}
		if events := ledgerEvents(t, s, r.ID); countEvents(events, "completed")+countEvents(events, "failed") != 0 {
			t.Fatalf("the operation must stay in flight, got %+v", events)
		}
		requireOpen(t, e.open(), r.ID)
	})
}

// E4. After a restart the bank is empty. The effect is still served again
// from the record, at once and unchanged.
func TestEffectRedeliveryServesTheRecord(t *testing.T) {
	f := effectRun(t)
	e, s, r, job, _ := f.env, f.svc, f.run, f.job, f.op
	out, err := s.Effect(r.ID, job.Token, "submit")
	if err != nil {
		t.Fatal(err)
	}
	restarted := e.open()
	restarted.effectWait = 200 * time.Millisecond // a query of the empty bank must not hold the probe
	start := time.Now()
	again, err := restarted.Effect(r.ID, job.Token, "submit")
	if err != nil || again != out || time.Since(start) > servedAgainWithin {
		t.Fatalf("the effect must be served from the record after a restart: %q %v, in %s", again, err, time.Since(start))
	}
}

type effectReply struct {
	out string
	err error
}

// callEffect calls the effect of one node in its own goroutine. Its reply
// comes through the returned channel.
func callEffect(s *Service, runID, token, node string) <-chan effectReply {
	done := make(chan effectReply, 1)
	go func() {
		out, err := s.Effect(runID, token, node)
		done <- effectReply{out: out, err: err}
	}()
	return done
}

// effectReturns waits for an effect call and fails when it does not return in
// time: a call that hangs must fail the probe, not the suite.
func effectReturns(t *testing.T, s *Service, runID, token string) string {
	t.Helper()
	select {
	case r := <-callEffect(s, runID, token, "submit"):
		if r.err != nil {
			t.Fatalf("the effect called again failed: %v", r.err)
		}
		return r.out
	case <-time.After(probeTimeout):
		t.Fatal("the effect called again did not return: it is blocked on the service's mutex")
	}
	return ""
}

// awaitDispatchedLedger waits until the run's ledger on disk holds the
// operation's dispatch, and returns the ledger as it is then. The effect that
// is dispatching holds the service's lock until then, and lets go of it while
// it waits for the bank.
func awaitDispatchedLedger(t *testing.T, e *ar04Env, runID string) []byte {
	t.Helper()
	deadline := time.Now().Add(probeTimeout)
	for time.Now().Before(deadline) {
		if raw, ok := readDiskMaybe(e.ledgerPath(runID)); ok && bytes.Contains(raw, []byte(`"status":"dispatched"`)) {
			return raw
		}
		time.Sleep(pollEvery)
	}
	t.Fatal("the dispatch did not reach the ledger in time")
	return nil
}

// E6. An effect called again while its operation is still in flight, with no
// terminal answer and so no record, must return. The operation is only
// queried again.
func TestEffectReentryInFlightReturns(t *testing.T) {
	f := effectRun(t)
	e, s, r, job, op := f.env, f.svc, f.run, f.job, f.op
	s.bank.TerminalDelay = time.Hour
	s.effectWait = shortEffectWait
	if _, err := s.Effect(r.ID, job.Token, "submit"); !errors.Is(err, errBankOutcomeUnknown) {
		t.Fatal(err)
	}
	if got, err := s.readFormal(r.ID, op, kindEffect); err != nil || got != nil {
		t.Fatalf("premise: without a terminal answer there is no record: %+v %v", got, err)
	}
	if err := s.ResumeRun(r.ID); err != nil {
		t.Fatal(err)
	}
	job = leaseForRun(t, s, r)
	if out, err := s.Effect(r.ID, job.Token, "submit"); !errors.Is(err, errBankOutcomeUnknown) || out != "" {
		t.Fatalf("expected unresolved: %q %v", out, err)
	}
	requireOpen(t, e.open(), r.ID)
}

// E7. A run from before records existed can hold a completed effect and no
// record. An effect called again on it must return, as it did before.
func TestEffectReentryWithoutARecordReturns(t *testing.T) {
	f := effectRun(t)
	e, s, r, job, op := f.env, f.svc, f.run, f.job, f.op
	if _, err := s.Effect(r.ID, job.Token, "submit"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.formalPath(r.ID, op, kindEffect)); err != nil {
		t.Fatal(err)
	}
	restarted := e.open()
	restarted.effectWait = shortEffectWait
	effectReturns(t, restarted, r.ID, job.Token)
}

// breakLedgerDuringDispatch waits until the operation's dispatch is in the
// ledger and the service's lock is free. The ledger is then replaced by a
// directory: the machine can neither read it nor write to it. The ledger as
// it was is returned.
func breakLedgerDuringDispatch(t *testing.T, e *ar04Env, s *Service, runID string) []byte {
	t.Helper()
	ledger := awaitDispatchedLedger(t, e, runID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(e.ledgerPath(runID)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(e.ledgerPath(runID), testDirMode); err != nil {
		t.Fatal(err)
	}
	return ledger
}

// requireStoppedBeforeSnapshot checks that an effect call stopped with a
// storage error, and that the snapshot holds nothing of its completion.
func requireStoppedBeforeSnapshot(t *testing.T, s *Service, r *Run, op string, got effectReply) {
	t.Helper()
	if !errors.Is(got.err, errStorage) {
		t.Fatalf("a ledger that cannot be written must stop the effect, got: %q %v", got.out, got.err)
	}
	if rec, err := s.readFormal(r.ID, op, kindEffect); err != nil || rec == nil || rec.Status != "approved" {
		t.Fatalf("premise: the record is committed before the ledger: %+v %v", rec, err)
	}
	if r.Receipt != "" || r.ReceiptOf != "" {
		t.Fatalf("no receipt is published over a ledger that does not hold it: %q", r.Receipt)
	}
	for _, step := range r.ReplaySteps {
		if op := stepString(step, "op"); strings.HasPrefix(op, "mark_") {
			t.Fatalf("no replay step is published over a ledger that does not hold it: %s", op)
		}
	}
}

// E8. The ledger write behind a receipt record fails. The call stops with a
// storage error. The snapshot then holds neither the replay step nor the
// receipt. After a restart the ledger and the snapshot are completed from the
// record, and the effect is served again.
func TestEffectLedgerFailureBehindTheRecordStopsBeforeTheSnapshot(t *testing.T) {
	f := effectRun(t)
	e, s, r, job, op := f.env, f.svc, f.run, f.job, f.op
	s.bank.TerminalDelay = delayedBankAnswer
	replies := callEffect(s, r.ID, job.Token, "submit")
	ledger := breakLedgerDuringDispatch(t, e, s, r.ID)
	var got effectReply
	select {
	case got = <-replies:
	case <-time.After(probeTimeout):
		t.Fatal("the effect did not return")
	}
	requireStoppedBeforeSnapshot(t, s, r, op, got)
	// The ledger is repaired as it was. The restart completes it from the record.
	if err := os.Remove(e.ledgerPath(r.ID)); err != nil {
		t.Fatal(err)
	}
	writeDisk(t, e.ledgerPath(r.ID), ledger)
	restarted := e.open()
	if open := requireOpen(t, restarted, r.ID); !strings.Contains(open.Receipt, "银行回执：approved") {
		t.Fatalf("the receipt was not completed from the record: %q", open.Receipt)
	}
	if events := ledgerEvents(t, restarted, r.ID); len(events) != eventsAfterEffectCompletion ||
		countEvents(events, "completed") != 1 {
		t.Fatalf("the ledger must hold exactly one re-issued completion, got %+v", events)
	}
	if !completedFromRecord(t, e) {
		t.Fatal("the completion left no disposition")
	}
	effectReturns(t, restarted, r.ID, job.Token)
}

// E9. When the receipt record cannot be written, the effect stops with a
// storage error. The ledger holds the dispatch and nothing after it, and the
// snapshot holds no receipt. The run stays consistent: once the record
// directory is back, a restart does not block it.
func TestEffectStopsWhenTheRecordCannotBeWritten(t *testing.T) {
	f := effectRun(t)
	e, s, r, job, op := f.env, f.svc, f.run, f.job, f.op
	dir := s.formalDir(r.ID)
	if err := os.Rename(dir, dir+"-aside"); err != nil {
		t.Fatal(err)
	}
	blockFormalDir(t, e, r.ID)
	if _, err := s.Effect(r.ID, job.Token, "submit"); !errors.Is(err, errStorage) {
		t.Fatalf("a record that cannot be written must stop the effect, got: %v", err)
	}
	if events := ledgerEvents(t, s, r.ID); countEvents(events, "dispatched") != 1 ||
		countEvents(events, "completed")+countEvents(events, "failed") != 0 {
		t.Fatalf("nothing may reach the ledger behind the record, got %+v", events)
	}
	if r.Receipt != "" || r.ReceiptOf != "" {
		t.Fatalf("no receipt without its record: %q", r.Receipt)
	}
	if rec, err := s.readFormal(r.ID, op, kindEffect); err != nil || rec != nil {
		t.Fatalf("premise: no record was written: %+v %v", rec, err)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir+"-aside", dir); err != nil {
		t.Fatal(err)
	}
	requireOpen(t, e.open(), r.ID)
}

// E10. A receipt record carries the digest of the decision the ledger adopted
// under its own operation. A second judge node adopts another decision while
// the effect of the first one waits for the bank. The run's decision is then
// the second one. The record still carries the first one: the bank's answer
// belongs to it, and the ledger's completion event carries it.
func TestEffectRecordCarriesTheDigestOfItsOwnAdoption(t *testing.T) {
	e := newAR04(t, false)
	s := e.open()
	_, r := proposeAndApproveAgents(e, s, twoJudgeAgents())
	job := leaseForRun(t, s, r)
	publishEvidence(t, s, job)
	if _, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("grant-50000", "first judge")); err != nil {
		t.Fatal(err)
	}
	op := nodeExecutionOf(r, s.st.Plans[r.PlanID][r.PlanVersion-1], "judge").operationID()
	s.bank.TerminalDelay = lateBankAnswer
	replies := callEffect(s, r.ID, job.Token, "submit")
	awaitDispatchedLedger(t, e, r.ID)
	if _, err := s.Judgment(r.ID, job.Token, "judge2", judgeRaw("deny", "second judge")); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(r.Decision["level"]) != "deny" {
		t.Fatalf("premise: the run's decision is the second judge's, got %v", r.Decision["level"])
	}
	var got effectReply
	select {
	case got = <-replies:
	case <-time.After(probeTimeout):
		t.Fatal("the effect did not return")
	}
	if !errors.Is(got.err, errCallConflict) {
		t.Fatal(got.err)
	}
	rec, err := s.readFormal(r.ID, op, kindEffect)
	if err != nil || rec == nil {
		t.Fatalf("premise: the terminal answer commits a receipt record: %+v %v", rec, err)
	}
	wasAdopted, completed := adoptionDigests(t, s, r.ID, op)
	if wasAdopted == "" || completed == "" {
		t.Fatal("premise: the ledger holds the adoption and the completion of the operation")
	}
	if rec.Digest != wasAdopted || rec.Digest != completed {
		t.Fatalf("the record must carry the digest of its own adoption.\nrecord:   %s\nadopted:  %s\ncompleted: %s",
			rec.Digest, wasAdopted, completed)
	}
}

// adoptionDigests is the payload digest of the ledger's adoption event and
// of its completion event under op. Either is empty when the ledger has no
// such event.
func adoptionDigests(t *testing.T, s *Service, runID, op string) (adopted, completed string) {
	t.Helper()
	for _, ev := range ledgerEvents(t, s, runID) {
		if ev.Idempotency == nil || ev.Idempotency.OperationID != op {
			continue
		}
		switch ev.Outcome.Status {
		case "adopted":
			adopted = ev.Idempotency.PayloadDigest
		case "completed":
			completed = ev.Idempotency.PayloadDigest
		default:
			// An outcome of another kind does not carry the decision's digest.
		}
	}
	return adopted, completed
}

// adopted is the payload digest of the ledger's adoption event under op.
func adopted(t *testing.T, s *Service, runID, op string) string {
	t.Helper()
	digest, _ := adoptionDigests(t, s, runID, op)
	return digest
}

// effectReplyOf waits for an effect call started by callEffect and fails when
// it does not return in time.
func effectReplyOf(t *testing.T, replies <-chan effectReply) effectReply {
	t.Helper()
	select {
	case r := <-replies:
		return r
	case <-time.After(probeTimeout):
		t.Fatal("the effect did not return")
		return effectReply{}
	}
}

// effectStepsName requires that the run's replay holds each named step, and
// that the step names op. A step that is missing fails the test: a check over
// absent steps would check nothing.
func effectStepsName(t *testing.T, r *Run, op string, steps ...string) {
	t.Helper()
	seen := map[string]bool{}
	for _, st := range r.ReplaySteps {
		for _, name := range steps {
			if st["op"] == name {
				seen[name] = true
			}
			if st["op"] == name && st["op_id"] != op {
				t.Fatalf("the replay step %q must name the effect's operation %s, not %v.\nsteps: %v",
					name, op, st["op_id"], r.ReplaySteps)
			}
		}
	}
	for _, name := range steps {
		if !seen[name] {
			t.Fatalf("premise: the run's replay holds the step %q, steps: %v", name, r.ReplaySteps)
		}
	}
}

// E12. The replay steps of an effect name the effect's own operation, not the
// run's current decision. The sequence is that of E10. The ledger files the
// dispatch and the completion under the first judge's operation. A restart
// compares the snapshot's steps with the ledger event by event. A step that
// named the second judge's operation would contradict the ledger, and the
// restart would block a run nothing is wrong with.
func TestEffectReplayStepsNameTheirOwnOperation(t *testing.T) {
	e := newAR04(t, false)
	s := e.open()
	_, r := proposeAndApproveAgents(e, s, twoJudgeAgents())
	job := leaseForRun(t, s, r)
	publishEvidence(t, s, job)
	if _, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("grant-50000", "first judge")); err != nil {
		t.Fatal(err)
	}
	op := nodeExecutionOf(r, s.st.Plans[r.PlanID][r.PlanVersion-1], "judge").operationID()
	s.bank.TerminalDelay = lateBankAnswer
	replies := callEffect(s, r.ID, job.Token, "submit")
	awaitDispatchedLedger(t, e, r.ID)
	if _, err := s.Judgment(r.ID, job.Token, "judge2", judgeRaw("deny", "second judge")); err != nil {
		t.Fatal(err)
	}
	if got := effectReplyOf(t, replies); !errors.Is(got.err, errCallConflict) {
		t.Fatal(got.err)
	}
	before, _, ok := s.RunByID(r.ID)
	if !ok {
		t.Fatal("run lost")
	}
	if before.DecisionOp == op {
		t.Fatal("premise: the run's decision has moved to the second judge")
	}
	effectStepsName(t, before, op, "dispatch", "mark_completed")
	effectStepsName(t, requireOpen(t, e.open(), r.ID), op, "dispatch", "mark_completed")
}

// E13. The same for the unresolved outcome. The bank's submit call times out,
// and the second judge is adopted while that call is pending. The ledger files
// the unresolved outcome and the later completion under the first judge's
// operation. The snapshot's steps name the same operation, and a restart
// leaves the run open.
func TestEffectUnresolvedStepsNameTheirOwnOperation(t *testing.T) {
	e := newAR04(t, false)
	s := e.open()
	_, r := proposeAndApproveAgents(e, s, twoJudgeAgents())
	job := leaseForRun(t, s, r)
	publishEvidence(t, s, job)
	if _, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("grant-50000", "first judge")); err != nil {
		t.Fatal(err)
	}
	op := nodeExecutionOf(r, s.st.Plans[r.PlanID][r.PlanVersion-1], "judge").operationID()
	s.st.Runs[r.ID].Scenario = "timeout"
	s.bank.CallTimeout = submitTimeout
	s.bank.TerminalDelay = delayedBankAnswer
	replies := callEffect(s, r.ID, job.Token, "submit")
	awaitDispatchedLedger(t, e, r.ID)
	if _, err := s.Judgment(r.ID, job.Token, "judge2", judgeRaw("deny", "second judge")); err != nil {
		t.Fatal(err)
	}
	if got := effectReplyOf(t, replies); !errors.Is(got.err, errCallConflict) {
		t.Fatal(got.err)
	}
	before, _, ok := s.RunByID(r.ID)
	if !ok {
		t.Fatal("run lost")
	}
	if before.DecisionOp == op {
		t.Fatal("premise: the run's decision has moved to the second judge")
	}
	lastAdopt, unresolved := -1, -1
	for i, st := range before.ReplaySteps {
		if st["op"] == "adopt" {
			lastAdopt = i
		}
		if st["op"] == "mark_unresolved" {
			unresolved = i
		}
	}
	if lastAdopt < 0 || unresolved < lastAdopt {
		t.Fatalf("premise: the second judge is adopted before the unresolved outcome is recorded, steps: %v",
			before.ReplaySteps)
	}
	effectStepsName(t, before, op, "mark_unresolved", "mark_completed")
	requireOpen(t, e.open(), r.ID)
}

// X3. A receipt record for an operation that was never dispatched contradicts
// the ledger. A restart blocks the run and writes nothing into the ledger:
// the completion never forces the machine past its own rules.
func TestEffectRecordOnAnUndispatchedOperationBlocks(t *testing.T) {
	f := effectRun(t)
	e, s, r, _, op := f.env, f.svc, f.run, f.job, f.op
	s.mu.Lock()
	err := s.commitEffect(r, op, adopted(t, s, r.ID, op),
		effectAnswer{status: "approved", br: r.BusinessReq, level: fmt.Sprint(r.Decision["level"])})
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	ledger := readDisk(t, e.ledgerPath(r.ID))
	requireBlocked(t, e.open(), r.ID, causeFormalMismatch)
	if !bytes.Equal(ledger, readDisk(t, e.ledgerPath(r.ID))) {
		t.Fatal("startup wrote into the ledger of a run it blocked")
	}
}

// X4. A pending record is completed only in the two shapes a crash leaves.
// With a dispatch in the ledger that no snapshot step explains and a receipt
// record on disk, or with the snapshot missing a step in the middle, a
// restart blocks the run and writes nothing into the ledger. The ledger
// and the snapshot do not agree there, so the cause is the adoption
// check's own.
func TestPendingRecordWithAForeignGapBlocks(t *testing.T) {
	t.Run("unexplained dispatch", func(t *testing.T) {
		f := effectRun(t)
		e, s, r, _, op := f.env, f.svc, f.run, f.job, f.op
		s.mu.Lock()
		m, err := s.machine(r.ID)
		if err != nil {
			s.mu.Unlock()
			t.Fatal(err)
		}
		if out := m.Dispatch(op, s.liveGrants(r)); out.Status != "dispatched" {
			s.mu.Unlock()
			t.Fatalf("premise: the dispatch must be accepted, got %+v", out)
		}
		err = s.commitEffect(r, op, adopted(t, s, r.ID, op),
			effectAnswer{status: "approved", br: r.BusinessReq, level: fmt.Sprint(r.Decision["level"])})
		s.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		ledger := readDisk(t, e.ledgerPath(r.ID))
		requireBlocked(t, e.open(), r.ID, "LEDGER_SNAPSHOT_MISMATCH")
		if !bytes.Equal(ledger, readDisk(t, e.ledgerPath(r.ID))) {
			t.Fatal("startup wrote into the ledger of a run it blocked")
		}
	})
	t.Run("snapshot missing a step in the middle", func(t *testing.T) {
		f := effectRun(t)
		e, s, r, job, _ := f.env, f.svc, f.run, f.job, f.op
		if _, err := s.Effect(r.ID, job.Token, "submit"); err != nil {
			t.Fatal(err)
		}
		ledger := readDisk(t, e.ledgerPath(r.ID))
		trimSnapshot(t, e, r.ID, effectSteps)
		requireBlocked(t, e.open(), r.ID, "LEDGER_SNAPSHOT_MISMATCH")
		if !bytes.Equal(ledger, readDisk(t, e.ledgerPath(r.ID))) {
			t.Fatal("startup wrote into the ledger of a run it blocked")
		}
	})
}

// E11. An effect called under the legacy key, op-<run>, the key of a run from
// before the structured identity, goes through as before records existed:
// the ledger holds the dispatch and the completion under that key, no record
// is written, and a restart is clean. No record can describe itself under
// that key: the key is not the digest of an execution.
func TestEffectUnderTheLegacyKeyNeedsNoRecord(t *testing.T) {
	f := readyRun(t, ar04Agents())
	e, s, r, job, op := f.env, f.svc, f.run, f.job, f.op
	if _, err := s.Judgment(r.ID, job.Token, "judge", committedRaw); err != nil {
		t.Fatal(err)
	}
	s = fileUnderLegacyKey(t, e, s, r, op)
	fastBank(s)
	out, err := s.Effect(r.ID, job.Token, "submit")
	t.Logf("E11 effect under the legacy key: out=%q err=%v", strings.SplitN(out, "\n", 2)[0], err)
	if err != nil || !strings.HasPrefix(out, "RECEIPT=APPROVED") {
		t.Fatalf("the effect must go through under the legacy key: %q, %v", out, err)
	}
	if last := lastEvent(t, s, r.ID); last.Outcome.Status != "completed" || last.Identity.OperationID != "op-"+r.ID {
		t.Fatalf("premise: the completion is filed under the legacy key, got %+v", last)
	}
	if got, err := s.readFormal(r.ID, "op-"+r.ID, kindEffect); err != nil || got != nil {
		t.Fatalf("an effect under the legacy key must write no record: %+v %v", got, err)
	}
	requireOpen(t, e.open(), r.ID)
}

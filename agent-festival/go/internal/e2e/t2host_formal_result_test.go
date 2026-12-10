package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openjiuwen/agent-festival/go/internal/adopt"
	"github.com/openjiuwen/agent-festival/go/internal/ledger"
)

// The formal result of one logical execution o, as the T2 reference host
// decides it. The rule: the formal result of an o is the row written by an
// attempt of that o that completed. A failed attempt fixes neither the o's
// material nor its result: a row that only failed attempts wrote is set
// aside, and a new attempt runs. While any attempt of the o is unfinished,
// the o waits for reconciliation.
//
// No code of the reference host marks an attempt as failed. Every failure in
// these tests is written by the test itself, through the adoption machine.

const (
	boundaryAssetMillions = 35    // the applicant's assets in millions of US dollars, above the rule's threshold
	ledgerFileMode        = 0o600 // the permission bits of the ledger file
)

// keyOfO returns the authority key of a logical execution.
func keyOfO(t *testing.T, o *ledger.LogicalExecution) string {
	t.Helper()
	key, ok := adopt.OKey(o)
	if !ok {
		t.Fatalf("incomplete logical execution %+v", *o)
	}
	return key
}

// boundaryRun offers one more attempt of o through the entry, on the model
// path. It returns the entry's answer and the model, whose call count the
// tests read.
func boundaryRun(h *t2Host, attempt, digest string, o *ledger.LogicalExecution) (NodeOutcome, *countingModel, error) {
	h.t.Helper()
	ev := creditEvidence{assetMillions: boundaryAssetMillions, assetReportOK: true}
	cm := newCountingModel(map[string]creditEvidence{attempt: ev})
	req := requestForT2O(attempt, "er-1", "ev-1", digest, "br-boundary", o)
	out, err := h.nodeEntryExec(attempt, chainGrants(), "history-verification", nil,
		&firstExecInput{req: req, evidence: ev}, Ports{Model: cm})
	return out, cm, err
}

// admittedWithoutRow adopts and dispatches one attempt of o. The attempt is
// left unfinished and has not written a result row.
func admittedWithoutRow(h *t2Host, attempt, digest string, o *ledger.LogicalExecution) {
	h.t.Helper()
	if out := h.machine.Adopt(requestForT2O(attempt, "er-1", "ev-1", digest, "br-boundary", o)); out.Status != "adopted" {
		h.t.Fatalf("adopt %s: %+v", attempt, out)
	}
	if out := h.machine.Dispatch(attempt, chainGrants()); out.Status != "dispatched" {
		h.t.Fatalf("dispatch %s: %+v", attempt, out)
	}
}

// admittedWithRow admits one attempt of o outside the entry, so that it
// writes a row of its own under the authority key. The attempt is left
// unfinished.
func admittedWithRow(h *t2Host, attempt, digest, receipt string, o *ledger.LogicalExecution) {
	h.t.Helper()
	if out := h.adoptAndDispatchO(attempt, "er-1", "ev-1", digest, "br-boundary", receipt,
		[]string{"f=1"}, o); out.Status != "dispatched" {
		h.t.Fatalf("admit %s: %+v", attempt, out)
	}
}

// ghostRow is a result row whose writing attempt has no record in the ledger.
func ghostRow(digest string) storedResult {
	return storedResult{
		Receipt:       "receipt-ghost",
		BusinessReqID: "br-boundary",
		EvaluationRev: "er-1",
		CmdDigest:     digest,
		AttemptID:     "ghost",
	}
}

// markFailed marks an attempt of the host as failed.
func markFailed(h *t2Host, attempt string) {
	h.t.Helper()
	if st := h.machine.MarkFailed(attempt); st.Status != "failed" {
		h.t.Fatalf("fail %s: %+v", attempt, st)
	}
}

// markCompleted marks an attempt of the host as completed.
func markCompleted(h *t2Host, attempt string) {
	h.t.Helper()
	if st := h.machine.MarkCompleted(attempt); st.Status != "completed" {
		h.t.Fatalf("complete %s: %+v", attempt, st)
	}
}

// failedWithoutRow gives o an attempt that failed before it wrote a result row.
func failedWithoutRow(h *t2Host, attempt, digest string, o *ledger.LogicalExecution) {
	h.t.Helper()
	admittedWithoutRow(h, attempt, digest, o)
	markFailed(h, attempt)
}

// failedWithRow gives o an attempt that wrote a result row and then failed.
func failedWithRow(h *t2Host, attempt, digest, receipt string, o *ledger.LogicalExecution) {
	h.t.Helper()
	admittedWithRow(h, attempt, digest, receipt, o)
	markFailed(h, attempt)
}

// wantRan fails the test unless the attempt executed: the model was called
// once, and the row served is the attempt's own.
func wantRan(h *t2Host, tag, attempt string, out NodeOutcome, cm *countingModel) {
	h.t.Helper()
	if out.Branch != "C-model" || cm.calls != 1 || out.Result.AttemptID != attempt {
		h.t.Fatalf("%s: branch=%q attempt=%q model calls=%d; want C-model with a row of attempt %q and one call",
			tag, out.Branch, out.Result.AttemptID, cm.calls, attempt)
	}
}

// wantServed fails the test unless the entry served the formal result and
// made no model call.
func wantServed(h *t2Host, tag, receipt string, out NodeOutcome, cm *countingModel) {
	h.t.Helper()
	if out.Branch != "A-retry" || out.Result.Receipt != receipt || cm.calls != 0 {
		h.t.Fatalf("%s: branch=%q receipt=%q model calls=%d; want A-retry with receipt %q and no call",
			tag, out.Branch, out.Result.Receipt, cm.calls, receipt)
	}
}

// wantWaiting fails the test unless the entry refused the call for
// reconciliation and made no model call.
func wantWaiting(h *t2Host, tag string, out NodeOutcome, err error, cm *countingModel) {
	h.t.Helper()
	if err == nil || !strings.Contains(err.Error(), "pending reconciliation") || cm.calls != 0 {
		h.t.Fatalf("%s: branch=%q err=%v model calls=%d; want a wait for reconciliation and no call",
			tag, out.Branch, err, cm.calls)
	}
}

// A first attempt failed and wrote no row. Nothing formal exists, so a new
// attempt of the same o runs, and its row is the formal result from then on.
func TestFormalResult_FailedAttemptWithoutRowLetsANewAttemptRun(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	o := w5O("fr1")
	failedWithoutRow(h, "try-1", digestHex('a'), o)
	out, cm, err := boundaryRun(h, "try-2", digestHex('a'), o)
	if err != nil {
		t.Fatalf("try-2 after a failed attempt: %v", err)
	}
	wantRan(h, "try-2 after a failed attempt", "try-2", out, cm)
	markCompleted(h, "try-2")
	again, cm2, err := boundaryRun(h, "try-3", digestHex('a'), o)
	if err != nil {
		t.Fatalf("try-3: %v", err)
	}
	wantServed(h, "try-3", out.Result.Receipt, again, cm2)
}

// The same first failure, with a restart before the new attempt is offered
// and another one after it completed. The formal result is read back by the
// completed attempt's handle; the failed attempt's handle is refused.
func TestFormalResult_FailedAttemptWithoutRowThenRestart(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	o := w5O("fr2")
	failedWithoutRow(h, "try-1", digestHex('a'), o)
	h2 := h.reopen()
	out, cm, err := boundaryRun(h2, "try-2", digestHex('a'), o)
	if err != nil {
		t.Fatalf("try-2 after a restart: %v", err)
	}
	wantRan(h2, "try-2 after a restart", "try-2", out, cm)
	markCompleted(h2, "try-2")
	h3 := h2.reopen()
	if r, err := h3.nodeEntry("try-2", chainGrants()); err != nil || r.Receipt != out.Result.Receipt {
		t.Fatalf("read try-2 after a second restart: receipt=%q err=%v; want %q",
			r.Receipt, err, out.Result.Receipt)
	}
	if r, err := h3.nodeEntry("try-1", chainGrants()); err == nil {
		t.Fatalf("read try-1 after a second restart: receipt=%q; want a refusal", r.Receipt)
	}
	again, cm2, err := boundaryRun(h3, "try-3", digestHex('a'), o)
	if err != nil {
		t.Fatalf("try-3 after a second restart: %v", err)
	}
	wantServed(h3, "try-3 after a second restart", out.Result.Receipt, again, cm2)
}

// A first attempt wrote a row and then failed. That row is not a formal
// result: the entry sets it aside, a new attempt runs, and the new attempt's
// own row becomes the formal result. The failed attempt's output stays
// readable under its handle, and no later attempt is sealed to it.
func TestFormalResult_RowOfAFailedAttemptIsSetAside(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	o := w5O("fr3")
	failedWithRow(h, "try-1", digestHex('a'), "receipt-fail", o)
	key := keyOfO(t, o)
	out, cm, err := boundaryRun(h, "try-2", digestHex('a'), o)
	if err != nil {
		t.Fatalf("try-2 after a failed attempt that left a row: %v", err)
	}
	wantRan(h, "try-2 after a failed attempt that left a row", "try-2", out, cm)
	row, ok := h.store.get(key)
	if !ok || row.Receipt != out.Result.Receipt || row.hasAttempt("try-1") {
		t.Fatalf("the row under the logical key: found=%v receipt=%q attempts=%v; "+
			"want the row of try-2 with try-1 not sealed to it", ok, row.Receipt, row.attemptIDs())
	}
	kept, ok := h.store.get("try-1")
	if !ok || kept.Receipt != "receipt-fail" || kept.Logical != asideRowPrefix+"try-1" {
		t.Fatalf("the failed attempt's own output: found=%v receipt=%q key=%q; "+
			"want receipt-fail under the key kept for try-1", ok, kept.Receipt, kept.Logical)
	}
	markCompleted(h, "try-2")
	again, cm2, err := boundaryRun(h, "try-3", digestHex('a'), o)
	if err != nil {
		t.Fatalf("try-3: %v", err)
	}
	wantServed(h, "try-3", out.Result.Receipt, again, cm2)
	if sealed, ok := h.store.get("try-3"); !ok || sealed.Receipt != out.Result.Receipt {
		t.Fatalf("the attempt that was served is not sealed to the formal row: found=%v receipt=%q",
			ok, sealed.Receipt)
	}
}

// The decision itself writes nothing: called on its own, it leaves the
// failed attempt's row under the logical key. The entry sets the row aside
// when the new attempt is admitted. Both facts are read again after restarts.
func TestFormalResult_SetAsideHappensInTheEntryAndSurvivesRestart(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	o := w5O("fr4")
	failedWithRow(h, "try-1", digestHex('a'), "receipt-fail", o)
	key := keyOfO(t, o)
	req := requestForT2O("try-2", "er-1", "ev-1", digestHex('a'), "br-boundary", o)
	if served, found, err := h.priorLogicalResult(key, "try-2", req); found || err != nil {
		t.Fatalf("the decision for a new attempt: found=%v receipt=%q err=%v; want neither",
			found, served.Receipt, err)
	}
	if row, ok := h.store.get(key); !ok || row.Receipt != "receipt-fail" {
		t.Fatalf("after the decision alone: found=%v receipt=%q; "+
			"want the failed attempt's row still under the key", ok, row.Receipt)
	}
	h2 := h.reopen()
	out, cm, err := boundaryRun(h2, "try-2", digestHex('a'), o)
	if err != nil {
		t.Fatalf("try-2 after a restart: %v", err)
	}
	wantRan(h2, "try-2 after a restart", "try-2", out, cm)
	markCompleted(h2, "try-2")
	h3 := h2.reopen()
	if kept, ok := h3.store.get("try-1"); !ok || kept.Receipt != "receipt-fail" {
		t.Fatalf("the failed attempt's output after a second restart: found=%v receipt=%q; want receipt-fail",
			ok, kept.Receipt)
	}
	if r, err := h3.nodeEntry("try-1", chainGrants()); err == nil {
		t.Fatalf("read try-1 after a second restart: receipt=%q; want a refusal", r.Receipt)
	}
	again, cm2, err := boundaryRun(h3, "try-3", digestHex('a'), o)
	if err != nil {
		t.Fatalf("try-3 after a second restart: %v", err)
	}
	wantServed(h3, "try-3 after a second restart", out.Result.Receipt, again, cm2)
}

// A completed attempt that the store sealed onto a row a failed attempt
// wrote. The row carries the failed attempt's payload, and the completed
// attempt has no row of its own: the association is not clear. The logical
// execution waits for reconciliation, before and after a restart.
func TestFormalResult_CompletedAttemptSealedOntoAFailedAttemptsRowWaits(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	o := w5O("fr5")
	failedWithRow(h, "try-1", digestHex('a'), "receipt-fail", o)
	admittedWithRow(h, "try-2", digestHex('a'), "receipt-2", o)
	markCompleted(h, "try-2")
	if row, ok := h.store.get(keyOfO(t, o)); !ok || row.AttemptID != "try-1" || !row.hasAttempt("try-2") {
		t.Fatalf("precondition: the store must seal try-2 onto the row of try-1: found=%v attempts=%v",
			ok, row.attemptIDs())
	}
	out, cm, err := boundaryRun(h, "try-3", digestHex('a'), o)
	wantWaiting(h, "try-3 beside a completed attempt sealed onto a failed attempt's row", out, err, cm)
	h2 := h.reopen()
	out2, cm2, err := boundaryRun(h2, "try-4", digestHex('a'), o)
	wantWaiting(h2, "try-4 after a restart", out2, err, cm2)
}

// An attempt with material a failed; an attempt with material b completed.
// The completed attempt's material is the one that counts: a retry with b is
// served, and a retry with a is a command conflict. Both are read after a
// restart.
func TestFormalResult_FailedAttemptWithOtherMaterialDoesNotBind(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	o := w5O("fr6")
	failedWithoutRow(h, "try-1", digestHex('a'), o)
	admittedWithRow(h, "try-2", digestHex('b'), "receipt-kb", o)
	markCompleted(h, "try-2")
	h2 := h.reopen()
	if r, err := h2.nodeEntry("try-2", chainGrants()); err != nil || r.Receipt != "receipt-kb" {
		t.Fatalf("read try-2 after a restart: receipt=%q err=%v; want receipt-kb", r.Receipt, err)
	}
	same, cm, err := boundaryRun(h2, "try-3", digestHex('b'), o)
	if err != nil {
		t.Fatalf("retry with the completed material: %v", err)
	}
	wantServed(h2, "retry with the completed material", "receipt-kb", same, cm)
	other, cm2, err := boundaryRun(h2, "try-4", digestHex('a'), o)
	if err == nil || !strings.Contains(err.Error(), "command conflict") || cm2.calls != 0 {
		t.Fatalf("retry with the failed material: branch=%q err=%v model calls=%d; "+
			"want a command conflict and no call", other.Branch, err, cm2.calls)
	}
}

// An attempt of the o that has not finished leaves the logical execution
// waiting. Once the attempt is known to have failed, a new attempt runs.
func TestFormalResult_UnfinishedAttemptMakesTheExecutionWait(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	o := w5O("fr7")
	admittedWithRow(h, "try-1", digestHex('a'), "receipt-1", o)
	out, cm, err := boundaryRun(h, "try-2", digestHex('a'), o)
	wantWaiting(h, "try-2 beside an unfinished attempt that left a row", out, err, cm)
	markFailed(h, "try-1")
	out2, cm2, err := boundaryRun(h, "try-3", digestHex('a'), o)
	if err != nil {
		t.Fatalf("try-3 after try-1 is known to have failed: %v", err)
	}
	wantRan(h, "try-3 after try-1 is known to have failed", "try-3", out2, cm2)
}

// The same wait for an attempt that has not finished and wrote no row: it
// stopped between its dispatch and the write of its result.
func TestFormalResult_UnfinishedAttemptWithoutRowMakesTheExecutionWait(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	o := w5O("fr8")
	admittedWithoutRow(h, "try-1", digestHex('a'), o)
	out, cm, err := boundaryRun(h, "try-2", digestHex('a'), o)
	wantWaiting(h, "try-2 beside an unfinished attempt without a row", out, err, cm)
}

// An attempt wrote its row and then stopped before its completion was
// recorded: its caller is gone. After a restart the logical execution still
// waits. Marking the attempt unresolved does not release it; marking the
// attempt failed does.
func TestFormalResult_UnfinishedAttemptStillWaitsAfterRestart(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	o := w5O("fr9")
	admittedWithRow(h, "try-1", digestHex('a'), "receipt-1", o)
	h2 := h.reopen()
	out, cm, err := boundaryRun(h2, "try-2", digestHex('a'), o)
	wantWaiting(h2, "try-2 after a restart beside an unfinished attempt", out, err, cm)
	if st := h2.machine.MarkUnresolved("try-1"); st.Status != "unresolved" {
		t.Fatalf("mark try-1 unresolved: %+v", st)
	}
	out2, cm2, err := boundaryRun(h2, "try-3", digestHex('a'), o)
	wantWaiting(h2, "try-3 after try-1 was marked unresolved", out2, err, cm2)
	markFailed(h2, "try-1")
	out3, cm3, err := boundaryRun(h2, "try-4", digestHex('a'), o)
	if err != nil {
		t.Fatalf("try-4 after try-1 is known to have failed: %v", err)
	}
	wantRan(h2, "try-4 after try-1 is known to have failed", "try-4", out3, cm3)
}

// A call refused before the set-aside leaves the result file as it found it.
// Two refused calls are read: the failed attempt's own handle again, and a
// caller that has read authority only. The second shows that a new attempt
// after a failure still needs dispatch-level authority.
func TestFormalResult_RefusedCallsLeaveTheResultFileAlone(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	o := w5O("fr10")
	failedWithRow(h, "try-1", digestHex('a'), "receipt-fail", o)
	path := filepath.Join(h.dir, "t2-results.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	unchanged := func(tag string) {
		t.Helper()
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(before) != string(after) {
			t.Fatalf("%s: a refused call rewrote the result file", tag)
		}
		before = after
	}
	out, cm, err := boundaryRun(h, "try-1", digestHex('a'), o)
	if err == nil || cm.calls != 0 {
		t.Fatalf("the failed attempt's own handle again: branch=%q err=%v model calls=%d; "+
			"want a refusal and no call", out.Branch, err, cm.calls)
	}
	unchanged("the failed attempt's own handle again")
	read := newCountingModel(nil)
	req := requestForT2O("try-2", "er-1", "ev-1", digestHex('a'), "br-boundary", o)
	offered, err := h.nodeEntryExec("try-2", fullGrantsN3(), "history-verification", nil,
		&firstExecInput{req: req, evidence: creditEvidence{}}, Ports{Model: read})
	if err == nil || !strings.Contains(err.Error(), "dispatch-level authority") || read.calls != 0 {
		t.Fatalf("a caller with read authority only: branch=%q err=%v model calls=%d; "+
			"want the dispatch-level refusal and no call", offered.Branch, err, read.calls)
	}
	unchanged("a caller with read authority only")
	if row, ok := h.store.get(keyOfO(t, o)); !ok || row.Receipt != "receipt-fail" {
		t.Fatalf("after the refused calls: found=%v receipt=%q; "+
			"want the failed attempt's row still under the key", ok, row.Receipt)
	}
}

// A call refused at the adoption, after the set-aside. The failed attempt's
// row is already set aside, the refused attempt has no state, and the next
// good attempt runs.
func TestFormalResult_RefusedAdoptionLeavesTheRowSetAside(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	o := w5O("fr19")
	failedWithRow(h, "try-1", digestHex('a'), "receipt-fail", o)
	ev := creditEvidence{assetMillions: boundaryAssetMillions, assetReportOK: true}
	cm := newCountingModel(map[string]creditEvidence{"try-2": ev})
	bad := requestForT2O("try-2", "er-1", "ev-1", "", "br-boundary", o)
	out, err := h.nodeEntryExec("try-2", chainGrants(), "history-verification", nil,
		&firstExecInput{req: bad, evidence: ev}, Ports{Model: cm})
	if err == nil || cm.calls != 0 {
		t.Fatalf("an attempt whose request the machine rejects: branch=%q err=%v model calls=%d; "+
			"want a refusal and no call", out.Branch, err, cm.calls)
	}
	if st := h.machine.State("try-2"); st != "" {
		t.Fatalf("state of the refused attempt: %q; want no state", st)
	}
	if row, ok := h.store.get(keyOfO(t, o)); ok {
		t.Fatalf("the failed attempt's row is still under the key: receipt=%q", row.Receipt)
	}
	if kept, ok := h.store.get("try-1"); !ok || kept.Receipt != "receipt-fail" {
		t.Fatalf("the failed attempt's own output: found=%v receipt=%q; want receipt-fail", ok, kept.Receipt)
	}
	out2, cm2, err2 := boundaryRun(h, "try-3", digestHex('a'), o)
	if err2 != nil {
		t.Fatalf("try-3 after the refused adoption: %v", err2)
	}
	wantRan(h, "try-3 after the refused adoption", "try-3", out2, cm2)
}

// The failed attempt's own handle is offered again after its row was set
// aside. That attempt failed, so it is refused again with no model call,
// whether the new attempt is unfinished, completed or failed too.
func TestFormalResult_AFailedAttemptsHandleIsRefusedAgain(t *testing.T) {
	cases := []struct {
		name  string
		later func(h *t2Host)
	}{
		{"the new attempt is unfinished", func(h *t2Host) {}},
		{"the new attempt completed", func(h *t2Host) { markCompleted(h, "try-2") }},
		{"the new attempt failed too", func(h *t2Host) { markFailed(h, "try-2") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newT2Host(t, t.TempDir())
			o := w5O("fr20")
			failedWithRow(h, "try-1", digestHex('a'), "receipt-fail", o)
			if out, cm, err := boundaryRun(h, "try-2", digestHex('a'), o); err != nil || cm.calls != 1 {
				t.Fatalf("try-2: branch=%q err=%v model calls=%d; want one call and no error",
					out.Branch, err, cm.calls)
			}
			tc.later(h)
			out, cm, err := boundaryRun(h, "try-1", digestHex('a'), o)
			if err == nil || cm.calls != 0 {
				t.Fatalf("the failed attempt's handle again: branch=%q err=%v model calls=%d; "+
					"want a refusal and no call", out.Branch, err, cm.calls)
			}
		})
	}
}

// The lookup by business request answers with the current valid result of
// the request. A row kept for a failed attempt is not one: while that row is
// the only one on record, the lookup finds nothing.
func TestFormalResult_BusinessRequestLookupSkipsARowKeptForAFailedAttempt(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	o := w5O("fr11")
	failedWithRow(h, "try-1", digestHex('a'), "receipt-fail", o)
	if err := h.store.setAside(keyOfO(t, o)); err != nil {
		t.Fatalf("set the failed attempt's row aside: %v", err)
	}
	if r, key, found := h.lookupByBusinessRequest("br-boundary"); found {
		t.Fatalf("the lookup answered with the row kept for the failed attempt: receipt=%q key=%q",
			r.Receipt, key)
	}
}

// A torn last line of the ledger means the tail of the ledger is not known to
// be complete. The logical execution waits for reconciliation, and a row on
// record stays under its key.
func TestFormalResult_TornLedgerTailMakesTheExecutionWait(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	o := w5O("fr12")
	failedWithRow(h, "try-1", digestHex('a'), "receipt-fail", o)
	path := filepath.Join(h.dir, "adopt.jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, ledgerFileMode)
	if err != nil {
		t.Fatal(err)
	}
	if written, err := f.WriteString(`{"event_type":"eff`); err != nil || written == 0 {
		t.Fatalf("append a partial line to the ledger: written=%d err=%v", written, err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	h2 := h.reopen()
	if !h2.machine.TornTail() {
		t.Fatal("precondition: the ledger must report a torn tail")
	}
	out, cm, err := boundaryRun(h2, "try-2", digestHex('a'), o)
	wantWaiting(h2, "try-2 with a torn ledger tail", out, err, cm)
	if row, ok := h2.store.get(keyOfO(t, o)); !ok || row.Receipt != "receipt-fail" {
		t.Fatalf("after the refused call: found=%v receipt=%q; "+
			"want the failed attempt's row still under the key", ok, row.Receipt)
	}
}

// The method path takes the same steps after a failed attempt: the failed
// attempt's row is set aside, the new attempt runs, and its own result is the
// formal result.
func TestFormalResult_MethodPathRunsANewAttemptAfterAFailedOne(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	h.registry.mustPublish(t, knowledgeMethod{
		ID: "method-boundary", Version: "1.0.0", ServesNode: "history-verification",
		InputFields: []string{"overdue_months", "business_request_id"}, Valid: true,
	})
	o := w5O("fr13")
	failedWithRow(h, "try-1", digestHex('a'), "receipt-fail", o)
	inputs := map[string]string{"overdue_months": "0", "business_request_id": "br-boundary"}
	req := requestForT2O("try-2", "er-1", "ev-1", digestHex('a'), "br-boundary", o)
	out, err := h.nodeEntryExec("try-2", chainGrants(), "history-verification", inputs,
		&firstExecInput{req: req, evidence: creditEvidence{}}, Ports{})
	if err != nil {
		t.Fatalf("try-2 on the method path: %v", err)
	}
	if out.Branch != "B-method" || out.Result.AttemptID != "try-2" || out.Result.Receipt == "receipt-fail" {
		t.Fatalf("try-2 on the method path: branch=%q attempt=%q receipt=%q; "+
			"want B-method with a result of try-2", out.Branch, out.Result.AttemptID, out.Result.Receipt)
	}
	if st := h.machine.State("try-2"); st != adopt.StateCompleted {
		t.Fatalf("state of try-2: %q; want completed", st)
	}
	if kept, ok := h.store.get("try-1"); !ok || kept.Receipt != "receipt-fail" {
		t.Fatalf("the failed attempt's own output: found=%v receipt=%q; want receipt-fail", ok, kept.Receipt)
	}
}

// Two logical executions in one host, with the same command material and the
// same business request. A completed attempt of the first is not a result of
// the second: its first attempt runs.
func TestFormalResult_ACompletedAttemptOfAnotherLogicalExecutionDoesNotAnswer(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	first, second := w5O("fr17"), w5O("fr18")
	done, cm, err := boundaryRun(h, "one-try", digestHex('a'), first)
	if err != nil {
		t.Fatalf("the first attempt of the first logical execution: %v", err)
	}
	wantRan(h, "the first attempt of the first logical execution", "one-try", done, cm)
	markCompleted(h, "one-try")
	out, cm2, err := boundaryRun(h, "two-try", digestHex('a'), second)
	if err != nil {
		t.Fatalf("the first attempt of the second logical execution: %v", err)
	}
	wantRan(h, "the first attempt of the second logical execution", "two-try", out, cm2)
	if out.Result.Receipt == done.Result.Receipt {
		t.Fatalf("the second logical execution was answered with the row of the first: receipt=%q", out.Result.Receipt)
	}
}

// setAside is durable on its own: a store opened again from the same directory
// finds the row under its kept key and no longer under the authority key.
func TestResultSetAside_IsDurable(t *testing.T) {
	dir := t.TempDir()
	rs, err := newResultStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := rs.put("row-w2", storedResult{Receipt: "r", AttemptID: "w2"}); err != nil {
		t.Fatal(err)
	}
	if err := rs.setAside("row-w2"); err != nil {
		t.Fatal(err)
	}
	again, err := newResultStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if row, ok := again.get("row-w2"); ok {
		t.Fatalf("after a reopen the row is still under its authority key: receipt=%q", row.Receipt)
	}
	if kept, ok := again.get("w2"); !ok || kept.Receipt != "r" {
		t.Fatalf("after a reopen the writing attempt cannot read its row: found=%v receipt=%q", ok, kept.Receipt)
	}
}

// setAside keeps a row for the attempt that wrote it. A row without a
// writing attempt has nobody to be kept for.
func TestResultSetAside_RefusesARowWithoutAWritingAttempt(t *testing.T) {
	rs, err := newResultStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := rs.put("bare-key", storedResult{Receipt: "r"}); err != nil {
		t.Fatal(err)
	}
	err = rs.setAside("bare-key")
	if err == nil || !strings.Contains(err.Error(), "ErrAsideWithoutWriter") {
		t.Fatalf("setAside of a row without a writing attempt: err=%v; want ErrAsideWithoutWriter", err)
	}
}

// Two rows cannot be kept under one key: a row of attempt w1 under its own
// key, and another row already under the key that the set-aside would use.
func TestResultSetAside_RefusesAKeyThatAlreadyExists(t *testing.T) {
	dir := t.TempDir()
	kept := asideRowPrefix + "w1"
	raw := fmt.Sprintf(`{"row-w1":{"receipt":"r","logical":"row-w1","attempt_id":"w1"},`+
		`%q:{"receipt":"old","logical":%q}}`, kept, kept)
	if err := os.WriteFile(filepath.Join(dir, "t2-results.json"), []byte(raw), ledgerFileMode); err != nil {
		t.Fatal(err)
	}
	rs, err := newResultStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	err = rs.setAside("row-w1")
	if err == nil || !strings.Contains(err.Error(), "ErrAsideCollision") {
		t.Fatalf("setAside onto an existing key: err=%v; want ErrAsideCollision", err)
	}
}

// A row under the logical key that no adoption of the o accounts for: the
// store and the ledger disagree. It is neither served nor set aside.
func TestFormalResult_RowWithoutAnAdoptionIsNotServed(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	o := w5O("fr14")
	key := keyOfO(t, o)
	if err := h.store.put(key, ghostRow(digestHex('a'))); err != nil {
		t.Fatal(err)
	}
	out, cm, err := boundaryRun(h, "try-1", digestHex('a'), o)
	if err == nil || !strings.Contains(err.Error(), "formal result missing its original adoption") || cm.calls != 0 {
		t.Fatalf("try-1 beside a row without an adoption: branch=%q err=%v model calls=%d; "+
			"want the refusal of a row without its adoption and no call", out.Branch, err, cm.calls)
	}
	if row, ok := h.store.get(key); !ok || row.Receipt != "receipt-ghost" {
		t.Fatalf("after the refusal: found=%v receipt=%q; want the row still under the key", ok, row.Receipt)
	}
}

// A row under the logical key whose writing attempt has no record in the
// ledger. That attempt is not known to have failed, so the row stays where it
// is and the o waits for reconciliation.
func TestFormalResult_RowOfAnAttemptThatDidNotFailIsNotSetAside(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	o := w5O("fr15")
	key := keyOfO(t, o)
	failedWithoutRow(h, "try-0", digestHex('a'), o)
	if err := h.store.put(key, ghostRow(digestHex('a'))); err != nil {
		t.Fatal(err)
	}
	out, cm, err := boundaryRun(h, "try-1", digestHex('a'), o)
	wantWaiting(h, "try-1 beside a row whose writing attempt did not fail", out, err, cm)
	if row, ok := h.store.get(key); !ok || row.Receipt != "receipt-ghost" {
		t.Fatalf("after the refusal: found=%v receipt=%q; want the row still under the key", ok, row.Receipt)
	}
}

// Two attempts failed, and the store sealed the second onto the row of the
// first. The writing attempt keeps its row; the attempt that was only sealed
// to the row does not.
func TestFormalResult_LaterAttemptsSealedToAFailedRowDoNotKeepIt(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	o := w5O("fr16")
	failedWithRow(h, "try-1", digestHex('a'), "receipt-fail", o)
	admittedWithRow(h, "try-2", digestHex('a'), "receipt-2", o)
	markFailed(h, "try-2")
	out, cm, err := boundaryRun(h, "try-3", digestHex('a'), o)
	if err != nil {
		t.Fatalf("try-3 after two failed attempts: %v", err)
	}
	wantRan(h, "try-3 after two failed attempts", "try-3", out, cm)
	if kept, ok := h.store.get("try-1"); !ok || kept.Receipt != "receipt-fail" {
		t.Fatalf("the writing attempt's own output: found=%v receipt=%q; want receipt-fail", ok, kept.Receipt)
	}
	if sealed, ok := h.store.get("try-2"); ok {
		t.Fatalf("the attempt that was only sealed to the failed attempt's row still reads it: receipt=%q",
			sealed.Receipt)
	}
}
func TestBusinessRequestOmitsFailedWriterBeforeNextAttempt(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	if out := h.adoptAndDispatchO("one", "er-1", "ev", digestHex('a'), "br", "failed-receipt", nil, w5O("0")); out.Status != "dispatched" {
		t.Fatal(out)
	}
	if out := h.machine.MarkFailed("one"); out.Status != "failed" {
		t.Fatal(out)
	}
	for _, host := range []*t2Host{h, h.reopen()} {
		if row, _, found := host.lookupByBusinessRequest("br"); found {
			t.Fatalf("published failed receipt %q", row.Receipt)
		}
	}
}

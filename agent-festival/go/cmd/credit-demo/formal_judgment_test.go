package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openjiuwen/agent-festival/go/internal/adopt"
	"github.com/openjiuwen/agent-festival/go/internal/ledger"
)

// J1. The record is the judgment's one commit. With the record on disk and
// the ledger and the snapshot both still at what they held before the
// judgment, the state a crash leaves between the record and the ledger
// write, a restart completes both from the record instead of blocking.
func TestJudgmentRecordAloneCompletesOnRestart(t *testing.T) {
	f := readyRun(t, ar04Agents())
	e, s, r, job, op := f.env, f.svc, f.run, f.job, f.op
	before := captureDisk(t, e, r.ID)
	if _, err := s.Judgment(r.ID, job.Token, "judge", committedRaw); err != nil {
		t.Fatal(err)
	}
	record := readDisk(t, s.formalPath(r.ID, op, kindJudgment))
	before.restore(t, e, r.ID, true, true)
	restarted := e.open()
	got := requireOpen(t, restarted, r.ID)
	if got.Decision["rationale"] != "committed" || got.DecisionOp != op || got.BusinessReq != "br-c006-r1" {
		t.Fatalf("the decision was not completed from the record: %+v", got.Decision)
	}
	if st := got.Steps["judge"]; st.Status != "done" || st.Output != "[step:judge]\n"+judgmentOutput(got.Decision) {
		t.Fatalf("the node result was not completed from the record: %+v", st)
	}
	events := ledgerEvents(t, restarted, r.ID)
	if len(events) != 1 || events[0].Outcome.Status != "adopted" {
		t.Fatalf("the ledger must hold exactly the re-issued adoption, got %d events", len(events))
	}
	if after := readDisk(t, restarted.formalPath(r.ID, op, kindJudgment)); !bytes.Equal(record, after) {
		t.Fatal("the restart changed the record")
	}
	if !completedFromRecord(t, e) {
		t.Fatal("the completion left no disposition")
	}
	rev, ledger := restarted.st.Rev, readDisk(t, e.ledgerPath(r.ID))
	again := e.open()
	if again.st.Rev != rev || !bytes.Equal(ledger, readDisk(t, e.ledgerPath(r.ID))) {
		t.Fatal("a second restart changed the completed run")
	}
}

// J2. With the record and the ledger's adoption on disk and the snapshot
// still at what it held before the judgment, a restart completes the
// snapshot from the record. The ledger is not written.
func TestJudgmentRecordAndLedgerCompleteOnRestart(t *testing.T) {
	f := readyRun(t, ar04Agents())
	e, s, r, job, op := f.env, f.svc, f.run, f.job, f.op
	before := captureDisk(t, e, r.ID)
	if _, err := s.Judgment(r.ID, job.Token, "judge", committedRaw); err != nil {
		t.Fatal(err)
	}
	ledger := readDisk(t, e.ledgerPath(r.ID))
	before.restore(t, e, r.ID, false, true)
	restarted := e.open()
	got := requireOpen(t, restarted, r.ID)
	if got.Decision["rationale"] != "committed" || got.DecisionOp != op || got.Steps["judge"].Status != "done" {
		t.Fatalf("the snapshot was not completed from the record: %+v", got)
	}
	if !bytes.Equal(ledger, readDisk(t, e.ledgerPath(r.ID))) {
		t.Fatal("the restart wrote the ledger although it held the adoption")
	}
	if !completedFromRecord(t, e) {
		t.Fatal("the completion left no disposition")
	}
}

// J4. The record is committed before the ledger is written. When the
// adoption's ledger write fails, the record is already on disk, and a
// restart completes the judgment from it.
func TestJudgmentRecordPrecedesTheLedgerWrite(t *testing.T) {
	f := readyRun(t, ar04Agents())
	e, s, r, job, op := f.env, f.svc, f.run, f.job, f.op
	// A ledger the machine cannot write: its directory does not exist. This
	// stops root too, so the probe also holds where tests run as root, as in
	// the image build.
	m, err := adopt.Open(filepath.Join(t.TempDir(), "no-such-directory", "adopt.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	s.machines[r.ID] = m
	_, err = s.Judgment(r.ID, job.Token, "judge", committedRaw)
	if !errors.Is(err, errStorage) {
		t.Fatalf("the ledger write must fail with a storage error, got: %v", err)
	}
	if got, err := s.readFormal(r.ID, op, kindJudgment); err != nil || got == nil {
		t.Fatalf("the record must be committed before the ledger is written: %v", err)
	}
	got := requireOpen(t, e.open(), r.ID)
	if got.Decision["rationale"] != "committed" || got.DecisionOp != op {
		t.Fatalf("the restart did not complete the judgment from the record: %+v", got.Decision)
	}
}

// R1. The same material delivered again returns the same output. The record
// is not written again. The ledger keeps recording the delivery as history.
func TestJudgmentRedeliveryKeepsTheRecord(t *testing.T) {
	f := readyRun(t, ar04Agents())
	e, s, r, job, op := f.env, f.svc, f.run, f.job, f.op
	first, err := s.Judgment(r.ID, job.Token, "judge", committedRaw)
	if err != nil {
		t.Fatal(err)
	}
	path := s.formalPath(r.ID, op, kindJudgment)
	before, at := stampOf(t, path)
	second, err := s.Judgment(r.ID, job.Token, "judge", committedRaw)
	if err != nil || second != first {
		t.Fatalf("the same material must return the same output: %q %v", second, err)
	}
	if after, again := stampOf(t, path); !sameStamp(before, after, at, again) {
		t.Fatal("a redelivery rewrote the record")
	}
	events := ledgerEvents(t, s, r.ID)
	if countEvents(events, "adopted") != 1 || countEvents(events, "reused") != 1 {
		t.Fatalf("the ledger must hold one adoption and one reuse, got %+v", events)
	}
	requireOpen(t, e.open(), r.ID)
}

// R2. Other material for the same o conflicts, as before the record existed.
// Neither the record nor the node's result changes.
func TestJudgmentOtherMaterialKeepsTheRecord(t *testing.T) {
	f := readyRun(t, ar04Agents())
	e, s, r, job, op := f.env, f.svc, f.run, f.job, f.op
	first, err := s.Judgment(r.ID, job.Token, "judge", committedRaw)
	if err != nil {
		t.Fatal(err)
	}
	path := s.formalPath(r.ID, op, kindJudgment)
	before, at := stampOf(t, path)
	_, err = s.Judgment(r.ID, job.Token, "judge", judgeRaw("deny", "changed material"))
	if err == nil || !strings.Contains(err.Error(), "changed payload under the same key") {
		t.Fatalf("other material for the same o must conflict, got: %v", err)
	}
	if after, again := stampOf(t, path); !sameStamp(before, after, at, again) {
		t.Fatal("the conflicting delivery rewrote the record")
	}
	if st := r.Steps["judge"]; st.Output != "[step:judge]\n"+first {
		t.Fatalf("the conflicting delivery touched the node's result: %q", st.Output)
	}
	requireOpen(t, e.open(), r.ID)
}

// R3. A record that cannot be read is not taken for an absent one: the
// judgment is refused, nothing is adopted, and a restart blocks the run.
func TestJudgmentCorruptRecordIsRefused(t *testing.T) {
	f := readyRun(t, ar04Agents())
	e, s, r, job, op := f.env, f.svc, f.run, f.job, f.op
	if _, err := s.Judgment(r.ID, job.Token, "judge", committedRaw); err != nil {
		t.Fatal(err)
	}
	writeDisk(t, s.formalPath(r.ID, op, kindJudgment), []byte("{"))
	_, err := s.Judgment(r.ID, job.Token, "judge", committedRaw)
	if !errors.Is(err, errStorage) {
		t.Fatalf("a corrupt record must refuse the judgment, got: %v", err)
	}
	if events := ledgerEvents(t, s, r.ID); len(events) != 1 {
		t.Fatalf("nothing may be adopted over a corrupt record, got %+v", events)
	}
	requireBlocked(t, e.open(), r.ID, causeFormalUnreadable)
}

// R4. A ledger from before records existed can hold another decision for the
// o and no record. Other material then conflicts, and no record is left
// behind for a request the machine refused.
func TestJudgmentLegacyConflictLeavesNoRecord(t *testing.T) {
	f := readyRun(t, ar04Agents())
	_, s, r, job, op := f.env, f.svc, f.run, f.job, f.op
	if _, err := s.Judgment(r.ID, job.Token, "judge", committedRaw); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.formalPath(r.ID, op, kindJudgment)); err != nil {
		t.Fatal(err)
	}
	_, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("deny", "changed material"))
	if err == nil || !strings.Contains(err.Error(), "changed payload under the same key") {
		t.Fatalf("other material for the same o must conflict, got: %v", err)
	}
	if got, err := s.readFormal(r.ID, op, kindJudgment); err != nil || got != nil {
		t.Fatalf("a refused request must leave no record: %+v %v", got, err)
	}
	if _, err := os.Stat(s.formalPath(r.ID, op, kindJudgment)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the refused request left a file: %v", err)
	}
}

// X1. Fail-closed as before: an adoption in the ledger that no record and no
// snapshot step explains blocks the run at startup, and startup writes
// nothing into the ledger.
func TestUnbackedLedgerEventStillBlocks(t *testing.T) {
	f := readyRun(t, ar04Agents())
	e, s, r, job, op := f.env, f.svc, f.run, f.job, f.op
	before := captureDisk(t, e, r.ID)
	if _, err := s.Judgment(r.ID, job.Token, "judge", committedRaw); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.formalPath(r.ID, op, kindJudgment)); err != nil {
		t.Fatal(err)
	}
	before.restore(t, e, r.ID, false, true)
	ledger := readDisk(t, e.ledgerPath(r.ID))
	requireBlocked(t, e.open(), r.ID, "LEDGER_SNAPSHOT_MISMATCH")
	if !bytes.Equal(ledger, readDisk(t, e.ledgerPath(r.ID))) {
		t.Fatal("startup wrote into the ledger of a run it blocked")
	}
}

// X2. A record that describes itself but states another decision than the
// ledger adopted contradicts the ledger. A restart blocks the run and writes
// nothing into the ledger.
func TestRecordContradictingTheLedgerBlocks(t *testing.T) {
	f := readyRun(t, ar04Agents())
	e, s, r, job, op := f.env, f.svc, f.run, f.job, f.op
	if _, err := s.Judgment(r.ID, job.Token, "judge", committedRaw); err != nil {
		t.Fatal(err)
	}
	path := s.formalPath(r.ID, op, kindJudgment)
	var rec formalRecord
	if err := json.Unmarshal(readDisk(t, path), &rec); err != nil {
		t.Fatal(err)
	}
	forged := map[string]any{"level": "deny", "rationale": "forged", "evidence_steps": []any{"related"}, "case": r.CaseID}
	digest, err := adopt.Digest(forged)
	if err != nil {
		t.Fatal(err)
	}
	rec.Decision, rec.Digest = forged, digest
	rec.Request["payload_digest"] = digest
	raw, err := json.Marshal(&rec)
	if err != nil {
		t.Fatal(err)
	}
	writeDisk(t, path, raw)
	if got, err := s.readFormal(r.ID, op, kindJudgment); err != nil || got.Digest != digest {
		t.Fatalf("premise: the forged record must be a valid record, got %v", err)
	}
	ledger := readDisk(t, e.ledgerPath(r.ID))
	requireBlocked(t, e.open(), r.ID, causeFormalMismatch)
	if !bytes.Equal(ledger, readDisk(t, e.ledgerPath(r.ID))) {
		t.Fatal("startup wrote into the ledger of a run it blocked")
	}
}

// X5. The completion fills in what a crash left out. It never replaces a
// decision the snapshot already holds under the same operation: such a
// snapshot contradicts the record, and the run is blocked. The ledger is
// not written: the record is not adopted over the other decision.
func TestRecordNeverReplacesAnotherDecisionOfTheOperation(t *testing.T) {
	f := readyRun(t, ar04Agents())
	e, s, r, job, op := f.env, f.svc, f.run, f.job, f.op
	before := captureDisk(t, e, r.ID)
	if _, err := s.Judgment(r.ID, job.Token, "judge", committedRaw); err != nil {
		t.Fatal(err)
	}
	before.restore(t, e, r.ID, true, true)
	putDecision(t, e, r.ID, op)
	requireBlocked(t, e.open(), r.ID, "LEDGER_SNAPSHOT_MISMATCH")
	if _, had := readDiskMaybe(e.ledgerPath(r.ID)); had {
		t.Fatal("startup wrote into the ledger of a run it blocked")
	}
}

// X6. A ledger deleted after a judgment is reported as it was before records
// existed: by the adoption check's own cause. The record is not touched, and
// startup does not rebuild the deleted ledger from it.
func TestDeletedLedgerKeepsItsOwnCause(t *testing.T) {
	f := readyRun(t, ar04Agents())
	e, s, r, job, op := f.env, f.svc, f.run, f.job, f.op
	if _, err := s.Judgment(r.ID, job.Token, "judge", committedRaw); err != nil {
		t.Fatal(err)
	}
	record, at := stampOf(t, s.formalPath(r.ID, op, kindJudgment))
	if err := os.Remove(e.ledgerPath(r.ID)); err != nil {
		t.Fatal(err)
	}
	requireBlocked(t, e.open(), r.ID, "LEDGER_SNAPSHOT_MISMATCH")
	if _, had := readDiskMaybe(e.ledgerPath(r.ID)); had {
		t.Fatal("startup rebuilt a deleted ledger from the record")
	}
	if after, again := stampOf(t, s.formalPath(r.ID, op, kindJudgment)); !sameStamp(record, after, at, again) {
		t.Fatal("the restart changed the record")
	}
}

// fileUnderLegacyKey turns an adopted judgment into a run from before the
// structured identity: the ledger and the snapshot name the key op-<run>, and
// there is no formal record. The service is restarted afterwards, so the
// machine reads the rewritten ledger. It returns the restarted service.
func fileUnderLegacyKey(t *testing.T, e *ar04Env, s *Service, r *Run, op string) *Service {
	t.Helper()
	legacy := "op-" + r.ID
	if err := os.Remove(s.formalPath(r.ID, op, kindJudgment)); err != nil {
		t.Fatal(err)
	}
	var event map[string]any
	if err := json.Unmarshal(readDisk(t, e.ledgerPath(r.ID)), &event); err != nil {
		t.Fatal(err)
	}
	identity := objectOf(t, event, "identity")
	idempotency := objectOf(t, event, "idempotency")
	identity["operation_id"], idempotency["operation_id"] = legacy, legacy
	delete(identity, "logical_execution")
	raw, err := json.Marshal(&event)
	if err != nil {
		t.Fatal(err)
	}
	writeDisk(t, e.ledgerPath(r.ID), append(raw, '\n'))
	path := filepath.Join(e.dir, "state.json")
	var state map[string]any
	if err := json.Unmarshal(readDisk(t, path), &state); err != nil {
		t.Fatal(err)
	}
	run := objectOf(t, objectOf(t, state, "runs"), r.ID)
	run["decision_op"] = legacy
	steps := listUnder(t, run, "replay_steps")
	if len(steps) == 0 {
		t.Fatalf("the snapshot holds no replay step to file under the legacy key: %+v", run)
	}
	first, ok := steps[0].(map[string]any)
	if !ok {
		t.Fatalf("the first replay step is not an object: %T", steps[0])
	}
	stored := objectOf(t, objectOf(t, first, "request"), "identity")
	stored["operation_id"] = legacy
	delete(stored, "logical_execution")
	if raw, err = json.Marshal(&state); err != nil {
		t.Fatal(err)
	}
	writeDisk(t, path, raw)
	requireOpen(t, e.open(), r.ID)
	return e.svc
}

// lastEvent is the last event of the run's ledger.
func lastEvent(t *testing.T, s *Service, runID string) ledger.Event {
	t.Helper()
	m, err := s.machine(runID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := m.Events()
	if err != nil || len(events) == 0 {
		t.Fatalf("the ledger holds no readable event: %v", err)
	}
	return events[len(events)-1]
}

// R5. A judgment published before the structured identity is retried under
// its legacy key. The retry answers with the stored result, and the ledger
// records one reuse under that key. It writes no record: the adoption is
// filed under another key, and no record can carry that key.
func TestRetryUnderTheLegacyKeyWritesNoRecord(t *testing.T) {
	f := readyRun(t, ar04Agents())
	e, s, r, job, op := f.env, f.svc, f.run, f.job, f.op
	out, err := s.Judgment(r.ID, job.Token, "judge", committedRaw)
	if err != nil {
		t.Fatal(err)
	}
	s = fileUnderLegacyKey(t, e, s, r, op)
	again, err := s.Judgment(r.ID, job.Token, "judge", committedRaw)
	if err != nil || again != out {
		t.Fatalf("the retry must answer with the stored result: %q, %v", again, err)
	}
	if last := lastEvent(t, s, r.ID); last.Outcome.Status != "reused" || last.Identity.OperationID != "op-"+r.ID {
		t.Fatalf("premise: the retry runs under the legacy key, got %+v", last)
	}
	got, err := s.readFormal(r.ID, op, kindJudgment)
	restarted := e.open()
	_, _, open := restarted.RunByID(r.ID)
	t.Logf("R5 record after the retry: %+v (err %v); record file present: %v; run open after a restart: %v",
		got, err, s.formalPath(r.ID, op, kindJudgment) != "" && fileExists(s.formalPath(r.ID, op, kindJudgment)), open)
	if got != nil || fileExists(s.formalPath(r.ID, op, kindJudgment)) {
		t.Fatal("a retry under the legacy key must write no record")
	}
	if !open {
		t.Fatal("a restart after a retry under the legacy key must leave the run open")
	}
}

// R6. The same retry with other material conflicts under the legacy key. It
// leaves no record, and a restart is clean.
func TestRetryUnderTheLegacyKeyWithOtherMaterialLeavesNoRecord(t *testing.T) {
	f := readyRun(t, ar04Agents())
	e, s, r, job, op := f.env, f.svc, f.run, f.job, f.op
	if _, err := s.Judgment(r.ID, job.Token, "judge", committedRaw); err != nil {
		t.Fatal(err)
	}
	s = fileUnderLegacyKey(t, e, s, r, op)
	_, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("deny", "changed material"))
	if err == nil || !strings.Contains(err.Error(), "changed payload under the same key") {
		t.Fatalf("other material under the legacy key must conflict, got: %v", err)
	}
	got, err := s.readFormal(r.ID, op, kindJudgment)
	restarted := e.open()
	_, _, open := restarted.RunByID(r.ID)
	t.Logf("R6 record after the refused retry: %+v (err %v); record file present: %v; run open after a restart: %v",
		got, err, fileExists(s.formalPath(r.ID, op, kindJudgment)), open)
	if got != nil || fileExists(s.formalPath(r.ID, op, kindJudgment)) {
		t.Fatal("a refused retry under the legacy key must leave no record")
	}
	if !open {
		t.Fatal("a restart after a refused retry under the legacy key must leave the run open")
	}
}

// R7. A run whose first judgment was published under the legacy key adopts
// its second judgment under this version. That judgment gets a record, and
// so does the effect called under it. A retry of the first node writes no
// record and leaves the second node the task's decision.
func TestLegacyRunGetsRecordsForWhatItAdoptsNow(t *testing.T) {
	f := readyRun(t, twoJudgeAgents())
	e, s, r, job, first := f.env, f.svc, f.run, f.job, f.op
	if _, err := s.Judgment(r.ID, job.Token, "judge", committedRaw); err != nil {
		t.Fatal(err)
	}
	s = fileUnderLegacyKey(t, e, s, r, first)
	if _, err := s.Judgment(r.ID, job.Token, "judge2", committedRaw); err != nil {
		t.Fatal(err)
	}
	second := adoptedSecondNode(t, s, r, first)
	if rec, err := s.readFormal(r.ID, second, kindJudgment); err != nil || rec == nil || rec.Node != "judge2" {
		t.Fatalf("the second judgment must get its own record: %+v, %v", rec, err)
	}
	if _, err := s.Judgment(r.ID, job.Token, "judge", committedRaw); err != nil {
		t.Fatal(err)
	}
	if run, _, _ := s.RunByID(r.ID); run.DecisionOp != second {
		t.Fatalf("the retry of the first node moved the decision: %q", run.DecisionOp)
	}
	fastBank(s)
	if out, err := s.Effect(r.ID, job.Token, "submit"); err != nil || !strings.HasPrefix(out, "RECEIPT=APPROVED") {
		t.Fatalf("the effect under the second judgment must go through: %q, %v", out, err)
	}
	recs, err := s.formalRecords(r.ID)
	t.Logf("R7 records of the run: %d, %v", len(recs), err)
	if err != nil || len(recs) != recordsAfterSecondJudgment {
		t.Fatalf("the run must hold the second judgment's record and the effect's, got %d, %v", len(recs), err)
	}
	got := requireOpen(t, e.open(), r.ID)
	if got.DecisionOp != second || got.Receipt == "" {
		t.Fatalf("unexpected run after a restart: %+v", got)
	}
}

// adoptedSecondNode returns the operation of the run's second judge node,
// which must be the task's decision by now.
func adoptedSecondNode(t *testing.T, s *Service, r *Run, first string) string {
	t.Helper()
	run, _, ok := s.RunByID(r.ID)
	if !ok || run.DecisionOp == "" || run.DecisionOp == first || run.DecisionOp == "op-"+r.ID {
		t.Fatalf("premise: the second node must be the task's decision, got %q", run.DecisionOp)
	}
	return run.DecisionOp
}

// R8. The same run, the process dying between the second judgment's record
// and its ledger event. The restart completes the ledger and the snapshot
// from the record. The first node's legacy event stays as it was.
func TestLegacyRunCompletesFromItsNewRecordOnRestart(t *testing.T) {
	f := readyRun(t, twoJudgeAgents())
	e, s, r, job, first := f.env, f.svc, f.run, f.job, f.op
	if _, err := s.Judgment(r.ID, job.Token, "judge", committedRaw); err != nil {
		t.Fatal(err)
	}
	s = fileUnderLegacyKey(t, e, s, r, first)
	before := captureDisk(t, e, r.ID)
	if _, err := s.Judgment(r.ID, job.Token, "judge2", committedRaw); err != nil {
		t.Fatal(err)
	}
	second := adoptedSecondNode(t, s, r, first)
	record := readDisk(t, s.formalPath(r.ID, second, kindJudgment))
	before.restore(t, e, r.ID, true, true)
	restarted := e.open()
	got := requireOpen(t, restarted, r.ID)
	if got.DecisionOp != second || got.Steps["judge2"].Status != "done" {
		t.Fatalf("the second judgment was not completed from its record: %+v", got)
	}
	events := ledgerEvents(t, restarted, r.ID)
	if len(events) != eventsAfterReissue ||
		events[0].Outcome.Status != "adopted" || events[0].Identity.OperationID != "op-"+r.ID ||
		events[1].Outcome.Status != "adopted" || events[1].Identity.OperationID != second {
		t.Fatalf("the ledger must hold the legacy adoption and the re-issued one: %+v", events)
	}
	if !completedFromRecord(t, e) {
		t.Fatal("the completion left no disposition")
	}
	if after := readDisk(t, restarted.formalPath(r.ID, second, kindJudgment)); !bytes.Equal(record, after) {
		t.Fatal("the restart changed the record")
	}
}

// fileExists reports whether a path names a file.
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

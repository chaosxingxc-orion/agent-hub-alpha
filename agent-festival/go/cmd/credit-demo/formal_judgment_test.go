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
)

// J1. The record is the judgment's one commit. With the record on disk and
// the ledger and the snapshot both still at what they held before the
// judgment, the state a crash leaves between the record and the ledger
// write, a restart completes both from the record instead of blocking.
func TestJudgmentRecordAloneCompletesOnRestart(t *testing.T) {
	e, s, r, job, op := readyRun(t, ar04Agents())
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
	e, s, r, job, op := readyRun(t, ar04Agents())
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
	e, s, r, job, op := readyRun(t, ar04Agents())
	// A ledger the machine cannot write to: its directory is read-only.
	locked := t.TempDir()
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	m, err := adopt.Open(filepath.Join(locked, "adopt.jsonl"))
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
	_, s, r, job, op := readyRun(t, ar04Agents())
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
}

// R2. Other material for the same o conflicts, as before the record existed.
// Neither the record nor the node's result changes.
func TestJudgmentOtherMaterialKeepsTheRecord(t *testing.T) {
	_, s, r, job, op := readyRun(t, ar04Agents())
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
}

// R3. A record that cannot be read is not taken for an absent one: the
// judgment is refused, nothing is adopted, and a restart blocks the run.
func TestJudgmentCorruptRecordIsRefused(t *testing.T) {
	e, s, r, job, op := readyRun(t, ar04Agents())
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
	_, s, r, job, op := readyRun(t, ar04Agents())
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
	e, s, r, job, op := readyRun(t, ar04Agents())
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
	e, s, r, job, op := readyRun(t, ar04Agents())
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
	raw, _ := json.Marshal(&rec)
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
	e, s, r, job, op := readyRun(t, ar04Agents())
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
	e, s, r, job, op := readyRun(t, ar04Agents())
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

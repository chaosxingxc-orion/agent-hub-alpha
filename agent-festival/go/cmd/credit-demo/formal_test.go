package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openjiuwen/agent-festival/go/internal/adopt"
	"github.com/openjiuwen/agent-festival/go/internal/ledger"
)

const formalHelperEnv = "CREDIT_FORMAL_HELPER"

// Waits, bounds and counts the probes on formal records use. The service's
// default wait for the bank is 40 seconds. The probes shorten it, so that a
// wrong path fails fast instead of holding the suite. Each constant says on
// its own line what it stands for.
const (
	testFileMode                = 0o600                   // only the service's user reads or writes these files
	testDirMode                 = 0o755                   // the permission of the directories the probes make
	fastBankEffectWait          = 3 * time.Second         // how long an effect waits for the bank after fastBank
	shortEffectWait             = 20 * time.Millisecond   // lets a probe stop waiting for a bank that does not answer
	probeTimeout                = 5 * time.Second         // bounds every wait for an effect call to return
	servedAgainWithin           = 2 * time.Second         // serving an effect again from the record skips the bank
	pollEvery                   = 5 * time.Millisecond    // the pause between two looks at the disk
	awaitRecordsFor             = 10 * time.Second        // bounds the wait for the writer process to commit records
	awaitRecordsEvery           = 10 * time.Millisecond   // the pause between two looks at the records
	minKillDelayMs              = 50                      // the earliest kill of the writer process, in milliseconds
	killDelaySpreadMs           = 400                     // the span after it in which the kill is placed, in milliseconds
	delayedBankAnswer           = 300 * time.Millisecond  // the bank answers after a while, so that a probe acts before it
	lateBankAnswer              = 1500 * time.Millisecond // the bank answers after a second judge node can be adopted
	submitTimeout               = 1500 * time.Millisecond // makes the bank's submit call time out
	eventsAfterEffectCompletion = 3                       // the adoption, the dispatch and the completion
	effectSteps                 = 2                       // the effect's dispatch and the step that records its outcome
	recordsAfterSecondJudgment  = 2                       // the second judgment's record and the effect's
	eventsAfterReissue          = 2                       // the legacy adoption and the re-issued one
	longRationaleRepeats        = 900                     // a rationale far longer than a usual model answer
	maxWriterRecords            = 1 << 16                 // a writer that nobody stops ends here, before the disk is full
)

// judgmentFixture is a valid judgment record of node i in run R1. Its
// rationale is 256 KiB, so that writing the record takes measurable time.
func judgmentFixture(i int) *formalRecord {
	o := nodeExecution{taskID: "R1", graphVersion: "P1-v1",
		nodePath: fmt.Sprintf("judge-%d", i), iterationPath: "iteration:0"}
	decision := map[string]any{"level": "deny", "rationale": strings.Repeat("r", 1<<18),
		"evidence_steps": []any{"related"}, "case": "C006"}
	digest, _ := adopt.Digest(decision)
	return &formalRecord{Kind: kindJudgment, O: *o.logicalExecution(), Op: o.operationID(), Digest: digest,
		Request:  map[string]any{"payload_digest": digest, "identity": map[string]any{"operation_id": o.operationID()}},
		Decision: decision, Node: o.nodePath, At: "2026-12-06T00:00:00Z"}
}

func effectFixture(o nodeExecution, status string) *formalRecord {
	return &formalRecord{Kind: kindEffect, O: *o.logicalExecution(), Op: o.operationID(), Digest: "sha256:decision",
		Status: status, Receipt: "银行回执：" + status, At: "2026-12-06T00:00:00Z"}
}

func readDisk(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func readDiskMaybe(path string) ([]byte, bool) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false
	}
	return raw, true
}

func writeDisk(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.WriteFile(path, content, testFileMode); err != nil {
		t.Fatal(err)
	}
}

// stampOf is a file's content and modification time. Two stamps are the same
// only when the file was neither rewritten nor replaced.
func stampOf(t *testing.T, path string) ([]byte, time.Time) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return readDisk(t, path), info.ModTime()
}

func sameStamp(a, b []byte, at, again time.Time) bool {
	return bytes.Equal(a, b) && at.Equal(again)
}

// putDecision writes another decision under an operation into the snapshot:
// a snapshot that contradicts the record of the same operation.
func putDecision(t *testing.T, e *ar04Env, runID, op string) {
	t.Helper()
	path := filepath.Join(e.dir, "state.json")
	var state map[string]any
	if err := json.Unmarshal(readDisk(t, path), &state); err != nil {
		t.Fatal(err)
	}
	run := objectOf(t, objectOf(t, state, "runs"), runID)
	run["decision"] = map[string]any{"level": "deny", "rationale": "another decision",
		"evidence_steps": []any{"related"}, "case": "C006"}
	run["decision_op"] = op
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	writeDisk(t, path, raw)
}

// objectOf is the object a decoded document holds under key. A document that
// holds nothing under key, or something that is not an object, fails the
// probe: a probe cannot edit what is not there.
func objectOf(t *testing.T, doc map[string]any, key string) map[string]any {
	t.Helper()
	value, ok := doc[key]
	if !ok {
		t.Fatalf("the document holds nothing under %q", key)
	}
	obj, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("the document holds a %T under %q, not an object", value, key)
	}
	return obj
}

// listUnder is the list a decoded document holds under key. A document that
// holds nothing under key, or something that is not a list, fails the probe.
func listUnder(t *testing.T, doc map[string]any, key string) []any {
	t.Helper()
	value, ok := doc[key]
	if !ok {
		t.Fatalf("the document holds nothing under %q", key)
	}
	list, ok := value.([]any)
	if !ok {
		t.Fatalf("the document holds a %T under %q, not a list", value, key)
	}
	return list
}

// diskState is what a run's ledger and the snapshot held at one moment.
type diskState struct {
	ledger, snapshot []byte
	hadLedger        bool
}

func (e *ar04Env) ledgerPath(runID string) string {
	return filepath.Join(e.dir, "runs", runID, "adopt.jsonl")
}

func captureDisk(t *testing.T, e *ar04Env, runID string) diskState {
	t.Helper()
	d := diskState{snapshot: readDisk(t, filepath.Join(e.dir, "state.json"))}
	d.ledger, d.hadLedger = readDiskMaybe(e.ledgerPath(runID))
	return d
}

// restore puts the ledger and the snapshot back to what they held. It stands
// in for a crash between two writes: each file is rewritten whole, so the
// bytes of a moment are exactly what a crash would have left.
func (d diskState) restore(t *testing.T, e *ar04Env, runID string, ledger, snapshot bool) {
	t.Helper()
	if ledger {
		if d.hadLedger {
			writeDisk(t, e.ledgerPath(runID), d.ledger)
		} else if err := os.Remove(e.ledgerPath(runID)); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	if snapshot {
		writeDisk(t, filepath.Join(e.dir, "state.json"), d.snapshot)
	}
}

// trimLedger removes the last n events of a run's ledger. The ledger is
// rewritten whole on every append, so what remains is what it held before.
func trimLedger(t *testing.T, e *ar04Env, runID string, n int) {
	t.Helper()
	lines := bytes.Split(bytes.TrimRight(readDisk(t, e.ledgerPath(runID)), "\n"), []byte("\n"))
	if len(lines) <= n {
		t.Fatalf("the ledger has %d events, cannot drop %d", len(lines), n)
	}
	writeDisk(t, e.ledgerPath(runID), append(bytes.Join(lines[:len(lines)-n], []byte("\n")), '\n'))
}

// trimSnapshot rewrites the snapshot without the last n replay steps of a run
// and without its receipt.
func trimSnapshot(t *testing.T, e *ar04Env, runID string, n int) {
	t.Helper()
	path := filepath.Join(e.dir, "state.json")
	var state map[string]any
	if err := json.Unmarshal(readDisk(t, path), &state); err != nil {
		t.Fatal(err)
	}
	run := objectOf(t, objectOf(t, state, "runs"), runID)
	steps := listUnder(t, run, "replay_steps")
	if len(steps) <= n {
		t.Fatalf("the snapshot has %d steps, cannot drop %d", len(steps), n)
	}
	run["replay_steps"] = steps[:len(steps)-n]
	delete(run, "receipt")
	delete(run, "receipt_status")
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	writeDisk(t, path, raw)
}

func countEvents(events []ledger.Event, status string) int {
	n := 0
	for _, ev := range events {
		if ev.Outcome.Status == status {
			n++
		}
	}
	return n
}

// runFixture is what the probes get for a run that is ready for a judgment:
// the environment, the service, the run, the executor's job and the operation
// id of the judge node "judge".
type runFixture struct {
	env *ar04Env
	svc *Service
	run *Run
	job *Job
	op  string
}

// readyRun is a leased run whose evidence step is done, ready for a judgment.
func readyRun(t *testing.T, agents []PlanAgent) runFixture {
	t.Helper()
	f := runFixture{env: newAR04(t, false)}
	f.svc = f.env.open()
	_, f.run = proposeAndApproveAgents(f.env, f.svc, agents)
	f.job = leaseForRun(t, f.svc, f.run)
	publishEvidence(t, f.svc, f.job)
	p := f.svc.st.Plans[f.run.PlanID][f.run.PlanVersion-1]
	f.op = nodeExecutionOf(f.run, p, "judge").operationID()
	return f
}

const committedRaw = `{"level":"grant-50000","evidence_steps":["related"],"rationale":"committed"}`

// fastBank makes the bank answer at once and shortens how long an effect
// waits for the answer.
func fastBank(s *Service) {
	s.bank.TerminalDelay = time.Millisecond
	s.bank.AcceptDelay = time.Millisecond
	s.effectWait = fastBankEffectWait
}

func requireOpen(t *testing.T, s *Service, runID string) *Run {
	t.Helper()
	got, _, ok := s.RunByID(runID)
	if !ok {
		t.Fatal("run lost")
	}
	if got.Status == "blocked" || got.Blocked != nil {
		t.Fatalf("the run was blocked: %s %+v", got.Status, got.Blocked)
	}
	return got
}

func requireBlocked(t *testing.T, s *Service, runID, cause string) *Run {
	t.Helper()
	got, _, ok := s.RunByID(runID)
	if !ok || got.Status != "blocked" || got.Blocked == nil || got.Blocked.Cause != cause {
		t.Fatalf("the run must be blocked with %s, got: %+v", cause, got)
	}
	return got
}

// completedFromRecord reports whether a disposition says a restart completed
// the ledger and the snapshot from a formal record.
func completedFromRecord(t *testing.T, e *ar04Env) bool {
	t.Helper()
	for _, rec := range dispositions(t, e) {
		if rec.Disposition == "COMPLETED_FROM_RECORD" {
			return true
		}
	}
	return false
}

// F1. A record is written once. A second commit of the same key is refused
// and leaves the file as it was.
func TestFormalRecordIsWrittenOnce(t *testing.T) {
	s := &Service{cfg: Config{DataDir: t.TempDir()}}
	rec := judgmentFixture(0)
	if err := s.commitFormal("R1", rec); err != nil {
		t.Fatal(err)
	}
	path := s.formalPath("R1", rec.Op, kindJudgment)
	before := readDisk(t, path)
	if got, err := s.readFormal("R1", rec.Op, kindJudgment); err != nil || got == nil || got.Digest != rec.Digest {
		t.Fatalf("the committed record must read back: %v %+v", err, got)
	}
	if err := s.commitFormal("R1", rec); err == nil {
		t.Fatal("a second commit of the same record must be refused")
	}
	if after := readDisk(t, path); !bytes.Equal(before, after) {
		t.Fatal("the refused commit changed the record")
	}
	entries, err := os.ReadDir(s.formalDir("R1"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("the record's directory must hold the record alone: %d %v", len(entries), err)
	}
}

// F2. A record that cannot be read is an error. It is never taken for an
// absent record, on either read path.
func TestFormalCorruptRecordIsNotAbsent(t *testing.T) {
	s := &Service{cfg: Config{DataDir: t.TempDir()}}
	rec := judgmentFixture(0)
	if err := s.commitFormal("R1", rec); err != nil {
		t.Fatal(err)
	}
	path := s.formalPath("R1", rec.Op, kindJudgment)
	raw := readDisk(t, path)
	shapes := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"truncated", raw[:len(raw)/2]},
		{"garbage", []byte("not a record")},
		{"null", []byte("null")},
		{"empty object", []byte("{}")},
	}
	for _, shape := range shapes {
		writeDisk(t, path, shape.data)
		got, err := s.readFormal("R1", rec.Op, kindJudgment)
		if err == nil || got != nil {
			t.Fatalf("%s: a corrupt record must be an error, got %+v, %v", shape.name, got, err)
		}
		if list, err := s.formalRecords("R1"); err == nil {
			t.Fatalf("%s: the listing must fail on a corrupt record, got %d", shape.name, len(list))
		}
	}
	// Premise of the loop above: untouched, the same file reads back.
	writeDisk(t, path, raw)
	if got, err := s.readFormal("R1", rec.Op, kindJudgment); err != nil || got == nil {
		t.Fatalf("the valid record must read back: %v", err)
	}
}

// recordEdit is one way to make a record not describe itself.
type recordEdit struct {
	name  string
	kind  string
	apply func(map[string]any)
}

func fieldOf(r map[string]any, key string) map[string]any {
	m, _ := r[key].(map[string]any)
	return m
}

func setField(r map[string]any, key, field, value string) {
	fieldOf(r, key)[field] = value
}

// recordEdits lists the edits TestFormalRecordMustMatchItsKey applies to a
// valid record, one at a time.
func recordEdits() []recordEdit {
	return []recordEdit{
		{"node path", kindJudgment, func(r map[string]any) { setField(r, "o", "node_path", "another-node") }},
		{"decision", kindJudgment, func(r map[string]any) { setField(r, "decision", "rationale", "changed") }},
		{"operation id", kindJudgment, func(r map[string]any) { r["operation_id"] = "sha256:other" }},
		{"payload digest", kindJudgment, func(r map[string]any) { r["payload_digest"] = "sha256:other" }},
		{"request digest", kindJudgment, func(r map[string]any) { setField(r, "request", "payload_digest", "sha256:other") }},
		{"unknown kind", kindJudgment, func(r map[string]any) { r["kind"] = "verdict" }},
		{"no node", kindJudgment, func(r map[string]any) { delete(r, "node") }},
		{"status not terminal", kindEffect, func(r map[string]any) { r["status"] = "pending" }},
		{"no receipt", kindEffect, func(r map[string]any) { r["receipt"] = "" }},
	}
}

// F3. A record must describe itself: the operation id is the digest of the
// four components, and a judgment's decision and request hash to its digest.
func TestFormalRecordMustMatchItsKey(t *testing.T) {
	s := &Service{cfg: Config{DataDir: t.TempDir()}}
	judgment := judgmentFixture(0)
	o := nodeExecution{taskID: judgment.O.TaskID, graphVersion: judgment.O.GraphVersion,
		nodePath: judgment.O.NodePath, iterationPath: judgment.O.IterationPath}
	if err := s.commitFormal("R1", judgment); err != nil {
		t.Fatal(err)
	}
	if err := s.commitFormal("R1", effectFixture(o, "approved")); err != nil {
		t.Fatal(err)
	}
	valid := map[string][]byte{
		kindJudgment: readDisk(t, s.formalPath("R1", judgment.Op, kindJudgment)),
		kindEffect:   readDisk(t, s.formalPath("R1", judgment.Op, kindEffect)),
	}
	for _, edit := range recordEdits() {
		var doc map[string]any
		if err := json.Unmarshal(valid[edit.kind], &doc); err != nil {
			t.Fatal(err)
		}
		edit.apply(doc)
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		path := s.formalPath("R1", judgment.Op, edit.kind)
		writeDisk(t, path, raw)
		if got, err := s.readFormal("R1", judgment.Op, edit.kind); err == nil || got != nil {
			t.Fatalf("%s: the edited record must be refused, got %+v, %v", edit.name, got, err)
		}
		writeDisk(t, path, valid[edit.kind])
	}
	// Premise of the loop above: untouched, both records read back.
	for _, kind := range []string{kindJudgment, kindEffect} {
		if got, err := s.readFormal("R1", judgment.Op, kind); err != nil || got == nil {
			t.Fatalf("the valid %s record must read back: %v", kind, err)
		}
	}
}

// F5. A temporary file a crash left behind is not a record.
func TestFormalTempFilesAreIgnored(t *testing.T) {
	s := &Service{cfg: Config{DataDir: t.TempDir()}}
	rec := judgmentFixture(0)
	if err := s.commitFormal("R1", rec); err != nil {
		t.Fatal(err)
	}
	writeDisk(t, filepath.Join(s.formalDir("R1"), ".formal-123456"), []byte("{\"kind\":\"judg"))
	writeDisk(t, filepath.Join(s.formalDir("R1"), "notes.txt"), []byte("not a record"))
	list, err := s.formalRecords("R1")
	if err != nil || len(list) != 1 || list[0].Op != rec.Op {
		t.Fatalf("only the record itself is a record: %d %v", len(list), err)
	}
}

// TestFormalWriterHelperProcess is the child half of
// TestFormalPublishLeavesNoPartialRecordUnderKill: it commits one record
// after another until it is killed. It does nothing when run on its own.
// The loop is counted, so that a writer nobody stops ends by itself. The
// count is far above the number of records a probe lets a writer commit
// before it stops it: a probe stops a writer within a second of its first
// record. A writer that reaches the count makes its probe fail (see
// startFormalWriter).
func TestFormalWriterHelperProcess(t *testing.T) {
	dir := os.Getenv(formalHelperEnv)
	if dir == "" {
		t.Skip("runs only as the helper of TestFormalPublishLeavesNoPartialRecordUnderKill")
	}
	s := &Service{cfg: Config{DataDir: dir}}
	for i := 0; i < maxWriterRecords; i++ {
		if err := s.commitFormal("R1", judgmentFixture(i)); err != nil {
			t.Fatal(err)
		}
	}
}

// startFormalWriter starts a child process that commits records on dir until
// it is stopped. The returned function kills it and waits for it. It fails
// the test when the writer had stopped by itself, which means the writer's
// count is too small for this machine.
func startFormalWriter(t *testing.T, dir string) func() {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run", "^TestFormalWriterHelperProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(), formalHelperEnv+"="+dir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// The probe calls stop itself, and the cleanup calls it again. The second
	// call does nothing.
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		// The writer is expected to be running, so that the kill lands in the
		// middle of its work. A writer that was not killed ended its loop: it
		// reached maxWriterRecords, which is then too small for this machine.
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("stopping the writer: %v", err)
		}
		if err := cmd.Wait(); err == nil {
			t.Errorf("the writer had stopped by itself before it was stopped: %d records are too few for this machine",
				maxWriterRecords)
		}
	}
	t.Cleanup(stop)
	return stop
}

// awaitRecords waits until at least n records of run R1 are on dir.
func awaitRecords(t *testing.T, dir string, n int) {
	t.Helper()
	s := &Service{cfg: Config{DataDir: dir}}
	for deadline := time.Now().Add(awaitRecordsFor); time.Now().Before(deadline); time.Sleep(awaitRecordsEvery) {
		list, err := s.formalRecords("R1")
		if err != nil {
			t.Fatalf("a record of the running writer cannot be read: %v", err)
		}
		if len(list) >= n {
			return
		}
	}
	t.Fatalf("the writer did not commit %d records in time", n)
}

// F4. The final name of a record comes into being complete or not at all. A
// process killed while it commits one record after another leaves only
// complete records, whatever moment the kill lands on.
func TestFormalPublishLeavesNoPartialRecordUnderKill(t *testing.T) {
	if os.Getenv(formalHelperEnv) != "" {
		t.Skip("the writer process runs its own test")
	}
	seed := time.Now().UnixNano()
	rng := rand.New(rand.NewSource(seed))
	total := 0
	for i := 0; i < 6; i++ {
		dir := t.TempDir()
		stop := startFormalWriter(t, dir)
		awaitRecords(t, dir, 1) // the writer is committing
		time.Sleep(time.Duration(minKillDelayMs+rng.Intn(killDelaySpreadMs)) * time.Millisecond)
		stop()
		list, err := (&Service{cfg: Config{DataDir: dir}}).formalRecords("R1")
		if err != nil {
			t.Fatalf("kill %d left a record that cannot be read: %v", i, err)
		}
		total += len(list)
	}
	if total == 0 {
		t.Fatal("no kill landed after a record was committed")
	}
	t.Logf("seed %d: %d records on disk after 6 kills, all complete", seed, total)
}

// blockFormalDir puts a symbolic link without a target where the run's record
// directory should be. A record is then read as absent, and the directory
// cannot be made: only a write fails. Root is stopped too, so the probes that
// use it also hold where tests run as root, as in the image build.
func blockFormalDir(t *testing.T, e *ar04Env, runID string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(e.dir, "runs", runID), testDirMode); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "no-such-directory")
	if err := os.Symlink(target, filepath.Join(e.dir, "runs", runID, "formal")); err != nil {
		t.Fatal(err)
	}
}

// F6. When the record cannot be written, the judgment stops with a storage
// error, and nothing reaches the ledger. Reading the record still works in
// this setup: there is none.
func TestJudgmentStopsWhenTheRecordCannotBeWritten(t *testing.T) {
	f := readyRun(t, ar04Agents())
	e, s, r, job, _ := f.env, f.svc, f.run, f.job, f.op
	blockFormalDir(t, e, r.ID)
	_, err := s.Judgment(r.ID, job.Token, "judge", committedRaw)
	if !errors.Is(err, errStorage) {
		t.Fatalf("a record that cannot be written must stop the judgment, got: %v", err)
	}
	if events := ledgerEvents(t, s, r.ID); len(events) != 0 {
		t.Fatalf("nothing may reach the ledger before the record, got %+v", events)
	}
}

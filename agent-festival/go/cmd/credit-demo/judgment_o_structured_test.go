package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openjiuwen/agent-festival/go/internal/ledger"
)

// The ledger identity carries the node execution instance o in its structured
// form (identity.logical_execution: task, graph version, node path, iteration
// path) as well as in the operation id. These probes pin what the demo host
// writes: the adopted event and the events around it carry o, two judge nodes
// carry their own node path, a ledger with such events reopens and reconciles,
// and a tampered o blocks the startup.

// expectedO is the structured o of one node as this host maps it: the task is
// the run, the graph version the plan key, the node path the step and the
// iteration path the loop iteration. It is spelled out here, not taken from
// the production constructor, so a wrong constructor cannot match itself.
func expectedO(s *Service, r *Run, node string) *ledger.LogicalExecution {
	p := s.st.Plans[r.PlanID][r.PlanVersion-1]
	return &ledger.LogicalExecution{TaskID: r.ID, GraphVersion: p.Key(), NodePath: node, IterationPath: "iteration:0"}
}

// ledgerEvents returns the run's ledger events as they are on disk.
func ledgerEvents(t *testing.T, s *Service, runID string) []ledger.Event {
	t.Helper()
	m, err := s.machine(runID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := m.Events()
	if err != nil {
		t.Fatal(err)
	}
	return events
}

// adoptionEventsWith returns the adoption events whose outcome has the status.
func adoptionEventsWith(events []ledger.Event, status string) []ledger.Event {
	var out []ledger.Event
	for _, ev := range events {
		if ev.EventType == "adoption" && ev.Outcome.Status == status {
			out = append(out, ev)
		}
	}
	return out
}

// structuredOOf fails when an event carries no structured o, and returns it.
func structuredOOf(t *testing.T, ev ledger.Event) ledger.LogicalExecution {
	t.Helper()
	if ev.Identity.LogicalExecution == nil {
		t.Fatalf("%s event %s carries no structured o", ev.Outcome.Status, ev.Identity.OperationID)
	}
	return *ev.Identity.LogicalExecution
}

// RED before the change: the adopted event carries o in its structured form,
// the operation id stays the digest of those four components, and the
// generation e is not minted here.
func TestJudgmentAdoptionCarriesStructuredO(t *testing.T) {
	e := newAR04(t, false)
	s := e.open()
	_, r := proposeAndApproveAgents(e, s, twoJudgeAgents())
	job := leaseForRun(t, s, r)
	publishEvidence(t, s, job)
	if _, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("grant-50000", "structured")); err != nil {
		t.Fatal(err)
	}
	adopted := adoptionEventsWith(ledgerEvents(t, s, r.ID), "adopted")
	if len(adopted) != 1 {
		t.Fatalf("adopted events: %d, want 1", len(adopted))
	}
	got := structuredOOf(t, adopted[0])
	if want := expectedO(s, r, "judge"); got != *want {
		t.Fatalf("structured o = %+v, want %+v", got, *want)
	}
	if adopted[0].Identity.ExecutionGeneration != nil {
		t.Fatalf("the generation e is not this step's to mint: %d", *adopted[0].Identity.ExecutionGeneration)
	}
	if key := sha(got.TaskID, got.GraphVersion, got.NodePath, got.IterationPath); adopted[0].Identity.OperationID != key {
		t.Fatalf("operation id %s is not the digest of the structured o", adopted[0].Identity.OperationID)
	}
}

// RED before the change: two judge nodes are two o values that differ in the
// node path only, each adopted event carrying its own.
func TestJudgeNodesCarryTheirOwnNodePath(t *testing.T) {
	e := newAR04(t, false)
	s := e.open()
	_, r := proposeAndApproveAgents(e, s, twoJudgeAgents())
	job := leaseForRun(t, s, r)
	publishEvidence(t, s, job)
	if _, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("grant-50000", "first")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Judgment(r.ID, job.Token, "judge2", judgeRaw("deny", "second")); err != nil {
		t.Fatal(err)
	}
	adopted := adoptionEventsWith(ledgerEvents(t, s, r.ID), "adopted")
	if len(adopted) != 2 {
		t.Fatalf("adopted events: %d, want 2", len(adopted))
	}
	plan := s.st.Plans[r.PlanID][r.PlanVersion-1]
	paths := map[string]bool{}
	for _, ev := range adopted {
		o := structuredOOf(t, ev)
		if o.TaskID != r.ID || o.GraphVersion != plan.Key() || o.IterationPath != "iteration:0" {
			t.Fatalf("node %s carries %+v, which is not this run's o", o.NodePath, o)
		}
		if want := expectedO(s, r, o.NodePath); o != *want {
			t.Fatalf("structured o = %+v, want %+v", o, *want)
		}
		paths[o.NodePath] = true
	}
	if len(paths) != 2 || !paths["judge"] || !paths["judge2"] {
		t.Fatalf("node paths of the adopted events: %v, want judge and judge2", paths)
	}
}

// RED before the change: a conflict under the same o is recorded with the same
// structured o, and the adopted event stays the only one.
func TestConflictEventCarriesStructuredO(t *testing.T) {
	e := newAR04(t, false)
	s := e.open()
	_, r := proposeAndApproveAgents(e, s, twoJudgeAgents())
	job := leaseForRun(t, s, r)
	publishEvidence(t, s, job)
	if _, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("grant-50000", "original")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("deny", "changed material")); err == nil {
		t.Fatal("the same o with different material must conflict")
	}
	events := ledgerEvents(t, s, r.ID)
	conflicts := adoptionEventsWith(events, "conflict")
	if len(conflicts) != 1 {
		t.Fatalf("conflict events: %d, want 1", len(conflicts))
	}
	if got, want := structuredOOf(t, conflicts[0]), expectedO(s, r, "judge"); got != *want {
		t.Fatalf("conflict event's structured o = %+v, want %+v", got, *want)
	}
	if adopted := adoptionEventsWith(events, "adopted"); len(adopted) != 1 {
		t.Fatalf("adopted events after a conflict: %d, want 1", len(adopted))
	}
}

// RED before the change: the adoption, the dispatch and the completion under
// one o all carry the same structured o, and the ledger reopens and reconciles
// after a real restart. This is the event chain whose cross-event identity
// check used to compare pointers (ledger.go, fixed by adb7d0f).
func TestStructuredOSurvivesEffectAndRestart(t *testing.T) {
	e := newAR04(t, false)
	s := e.open()
	_, r := proposeAndApproveAgents(e, s, twoJudgeAgents())
	job := leaseForRun(t, s, r)
	publishEvidence(t, s, job)
	if _, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("grant-50000", "dispatched")); err != nil {
		t.Fatal(err)
	}
	s.bank.TerminalDelay = 0 // the provider answers at once; the waits are not under test
	if _, err := s.Effect(r.ID, job.Token, "submit"); err != nil {
		t.Fatal(err)
	}
	events := ledgerEvents(t, s, r.ID)
	statuses := map[string]bool{}
	for _, ev := range events {
		statuses[ev.Outcome.Status] = true
		if got, want := structuredOOf(t, ev), expectedO(s, r, "judge"); got != *want {
			t.Fatalf("%s event carries %+v, want %+v", ev.Outcome.Status, got, *want)
		}
	}
	for _, status := range []string{"adopted", "dispatched", "completed"} {
		if !statuses[status] {
			t.Fatalf("no %s event in the chain: %v", status, statuses)
		}
	}
	restarted := e.open()
	got, _, ok := restarted.RunByID(r.ID)
	if !ok || got.Blocked != nil || got.Decision == nil {
		t.Fatalf("a ledger whose events carry the structured o must reopen and reconcile: found=%v %+v", ok, got)
	}
}

// RED before the change (nothing to tamper with): the structured o is bound
// by the replay. A ledger whose task id was edited after the adoption blocks
// the startup.
func TestTamperedStructuredOBlocksAtStartup(t *testing.T) {
	e := newAR04(t, false)
	s := e.open()
	_, r := proposeAndApproveAgents(e, s, twoJudgeAgents())
	job := leaseForRun(t, s, r)
	publishEvidence(t, s, job)
	if _, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("grant-50000", "bound")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(e.dir, "runs", r.ID, "adopt.jsonl")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	// One field is edited in place; the rest of the line keeps its bytes.
	field := `"task_id":"` + r.ID + `"`
	if !strings.Contains(lines[0], field) {
		t.Fatal("the adopted event carries no structured o: nothing to tamper with")
	}
	lines[0] = strings.Replace(lines[0], field, `"task_id":"another-task"`, 1)
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	restarted := e.open()
	got, _, ok := restarted.RunByID(r.ID)
	if !ok || got.Status != "blocked" || !strings.Contains(got.Final, "RECONCILIATION_REQUIRED") {
		t.Fatalf("an edited structured o must block the startup: found=%v status=%s final=%s", ok, got.Status, got.Final)
	}
	if got.Blocked.Cause != "LEDGER_SNAPSHOT_MISMATCH" {
		t.Fatalf("an edited structured o must block on the ledger-snapshot mismatch, got cause %q: %s",
			got.Blocked.Cause, got.Blocked.Note)
	}
}

// editedOShapes are the shapes of an edited structured o on a ledger that
// holds an adoption event and two effect events: the lines edited, the value
// written, and the cause the run must block with.
var editedOShapes = []struct {
	which string
	lines []int
	to    string
	want  string
}{
	{"adopted alone", []int{0}, "edited", "LEDGER_UNREADABLE"},
	{"one effect alone", []int{1}, "edited", "LEDGER_UNREADABLE"},
	{"all to an invalid value", []int{0, 1, 2}, "", "LEDGER_UNREADABLE"},
	{"all to another valid value", []int{0, 1, 2}, "edited", "LEDGER_SNAPSHOT_MISMATCH"},
}

// The guards the deploy README names for an edited structured o, on a ledger
// that holds an adoption event and two effect events. The ledger checker
// compares each operation's effect events with its adopted event. An edit of
// the adopted event alone, or of one effect event alone, leaves them at
// odds, and the checker refuses the file when it is opened. An invalid value
// is refused there too. An edit of every event to another valid value keeps
// them equal: the checker passes the file, and the replay of the adoption
// snapshot stops the run.
func TestEditedStructuredOGuardDependsOnConsistency(t *testing.T) {
	field := `"node_path":"judge"`
	for _, tc := range editedOShapes {
		e := newAR04(t, false)
		s := e.open()
		_, r := proposeAndApproveAgents(e, s, twoJudgeAgents())
		job := leaseForRun(t, s, r)
		publishEvidence(t, s, job)
		if _, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("grant-50000", "dispatched")); err != nil {
			t.Fatal(err)
		}
		s.bank.TerminalDelay = 0
		if _, err := s.Effect(r.ID, job.Token, "submit"); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(e.dir, "runs", r.ID, "adopt.jsonl")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) != 3 {
			t.Fatalf("%s: want an adoption event and two effect events, got %d", tc.which, len(lines))
		}
		for _, i := range tc.lines {
			if !strings.Contains(lines[i], field) {
				t.Fatalf("%s: line %d carries no structured o: nothing to edit", tc.which, i)
			}
			lines[i] = strings.Replace(lines[i], field, `"node_path":"`+tc.to+`"`, 1)
		}
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		got, _, ok := e.open().RunByID(r.ID)
		if !ok {
			t.Fatalf("%s: the run disappeared after the edit", tc.which)
		}
		if got.Blocked == nil || got.Blocked.Cause != tc.want {
			t.Fatalf("%s: want the startup blocked with %s: status=%s", tc.which, tc.want, got.Status)
		}
		t.Logf("edited %s: blocked with %s", tc.which, got.Blocked.Cause)
	}
}

// assertAdoptedCarryStructuredO checks that every adopted event of the run
// carries a structured o whose task is the run and whose node is a judge.
func assertAdoptedCarryStructuredO(t *testing.T, runID string, events []ledger.Event) {
	t.Helper()
	for _, ev := range events {
		if ev.EventType != "adoption" || ev.Outcome.Status != "adopted" {
			continue
		}
		o := structuredOOf(t, ev)
		if o.TaskID != runID || o.IterationPath != "iteration:0" || (o.NodePath != "judge" && o.NodePath != "judge2") {
			t.Fatalf("adopted event carries %+v, not a judge node of run %s", o, runID)
		}
	}
}

// The structured o handed to the ledger is a new value per call: the adoption
// machine keeps the identity it is given, so two requests must never share
// one. The operation id of one o is stable across calls.
func TestNodeExecutionValueIsFreshPerCall(t *testing.T) {
	e := newAR04(t, false)
	s := e.open()
	p, r := proposeAndApproveAgents(e, s, twoJudgeAgents())
	o := nodeExecutionOf(r, p, "judge")
	if o.logicalExecution() == o.logicalExecution() {
		t.Fatal("two calls share one structured o")
	}
	if got, want := o.logicalExecution(), expectedO(s, r, "judge"); *got != *want {
		t.Fatalf("structured o = %+v, want %+v", *got, *want)
	}
	if o.operationID() != nodeExecutionOf(r, p, "judge").operationID() {
		t.Fatal("the operation id of one o is not stable")
	}
}

package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/openjiuwen/agent-festival/go/internal/adopt"
	"github.com/openjiuwen/agent-festival/go/internal/ledger"
	"github.com/openjiuwen/agent-festival/go/internal/replay"
)

// Cause codes of a failed check on the formal records.
const (
	causeFormalUnreadable = "FORMAL_RECORD_UNREADABLE"
	causeFormalMismatch   = "FORMAL_RECORD_MISMATCH"
)

const (
	noteFormalUnreadable = "正式记录不可读取或与它的键不符"
	noteFormalMismatch   = "正式记录与采纳账本不一致，或放不进账本与快照的现有形状"
)

// checkAtStartup is one run's startup check. Formal records lead the ledger
// and the snapshot: both are first brought up to date with them, then the
// run is judged. The adoption check speaks first, so a ledger or a snapshot
// that fails it keeps the cause it had before records existed. The records
// are judged when the two agree. A failed ledger write during the completion
// is an error, and startup stops.
func (s *Service) checkAtStartup(r *Run, record func(*BlockReason)) (*reconcileIssue, error) {
	completed, formal, err := s.completeFromRecords(r)
	if err != nil {
		return nil, err
	}
	for _, rec := range completed {
		record(&BlockReason{Note: "正式记录补齐了账本与快照", At: now(), Disposition: "COMPLETED_FROM_RECORD",
			Source: "runs/" + r.ID + "/formal/" + formalName(rec.Op, rec.Kind)})
	}
	if adoption := s.checkAdoptionSnapshot(r); adoption != nil {
		return adoption, nil
	}
	return formal, nil
}

// completeFromRecords brings one run's adoption ledger and snapshot up to date
// with its formal records, then checks every record against the ledger. A
// record is completed only in the two shapes a crash can leave. Either the
// record is written and the ledger and the snapshot both stop before its fact;
// the fact is then written to both. Or the ledger ends with the fact and only
// the snapshot stops before it; the fact is then written to the snapshot. Any
// other shape is not touched, so the adoption check that follows blocks the
// run as before. The returned records are the ones completed.
func (s *Service) completeFromRecords(r *Run) ([]*formalRecord, *reconcileIssue, error) {
	recs, err := s.formalRecords(r.ID)
	if err != nil {
		return nil, issue(causeFormalUnreadable, noteFormalUnreadable), nil
	}
	if len(recs) == 0 {
		return nil, nil, nil
	}
	m, err := s.machine(r.ID)
	if err != nil || m.TornTail() {
		return nil, nil, nil // the adoption check reports the ledger
	}
	events, err := m.Events()
	if err != nil {
		return nil, nil, nil // the adoption check reports the ledger
	}
	var done []*formalRecord
	for _, rec := range recs {
		if stepRecorded(r, rec) {
			continue
		}
		if !placeable(r, events, rec) {
			return done, issue(causeFormalMismatch, noteFormalMismatch), nil
		}
		if recordEvent(events, rec) == nil {
			ok, err := s.reissueFormal(m, rec)
			if err != nil {
				return done, nil, err
			}
			if !ok {
				return done, issue(causeFormalMismatch, noteFormalMismatch), nil
			}
			if events, err = m.Events(); err != nil {
				return done, nil, err
			}
		}
		projectFormal(r, rec)
		done = append(done, rec)
	}
	if unreflected(m, r, recs) {
		return done, issue(causeFormalMismatch, noteFormalMismatch), nil
	}
	return done, nil, nil
}

// placeable reports whether the run is in a shape completeFromRecords may
// write into: the snapshot carries no other decision under the operation, and
// the ledger holds exactly what the snapshot's steps replay to, either with
// nothing more or ending with the record's fact.
func placeable(r *Run, events []ledger.Event, rec *formalRecord) bool {
	if rec.Kind == kindJudgment {
		digest, _ := adopt.Digest(r.Decision)
		if r.Steps[rec.Node] == nil || (r.DecisionOp == rec.Op && digest != rec.Digest) {
			return false
		}
	}
	if recordEvent(events, rec) == nil {
		return replayIs(r.ID, r.ReplaySteps, events)
	}
	n := len(events)
	return recordEvent(events[n-1:], rec) != nil && replayIs(r.ID, r.ReplaySteps, events[:n-1])
}

// recordEvent is the ledger event that states the record's fact: the adopted
// event of a judgment, the finishing event of an effect. It is nil when the
// ledger has none.
func recordEvent(events []ledger.Event, rec *formalRecord) *ledger.Event {
	status := string(adopt.StateAdopted)
	if rec.Kind == kindEffect {
		status = effectMachineState(rec.Status)
	}
	for i := range events {
		if events[i].Outcome.Status == status && events[i].Idempotency != nil &&
			events[i].Idempotency.OperationID == rec.Op {
			return &events[i]
		}
	}
	return nil
}

// unreflected reports whether a record is not shown by the ledger as the
// record says it, or its step is missing from the snapshot.
func unreflected(m *adopt.Machine, r *Run, recs []*formalRecord) bool {
	events, err := m.Events()
	if err != nil {
		return true
	}
	for _, rec := range recs {
		ev := recordEvent(events, rec)
		if ev == nil || ev.Idempotency.PayloadDigest != rec.Digest || !stepRecorded(r, rec) {
			return true
		}
	}
	return false
}

// stepRecorded reports whether the snapshot carries the replay step of the
// record's fact.
func stepRecorded(r *Run, rec *formalRecord) bool {
	op := "adopt"
	if rec.Kind == kindEffect {
		op = "mark_" + effectMachineState(rec.Status)
	}
	for _, step := range r.ReplaySteps {
		if stepString(step, "op") == op && stepOperation(step) == rec.Op {
			return true
		}
	}
	return false
}

// stepOperation is the operation a replay step names: op_id, or the operation
// of an adoption request.
func stepOperation(step map[string]any) string {
	if id := stepString(step, "op_id"); id != "" {
		return id
	}
	request, _ := step["request"].(map[string]any)
	identity, _ := request["identity"].(map[string]any)
	op, _ := identity["operation_id"].(string)
	return op
}

func stepString(step map[string]any, key string) string {
	value, _ := step[key].(string)
	return value
}

// replayIs reports whether the snapshot's steps replay to exactly the given
// events. It builds the case document the adoption check builds.
func replayIs(runID string, steps []map[string]any, events []ledger.Event) bool {
	if len(steps) == 0 || len(events) == 0 {
		return len(steps) == len(events)
	}
	raw, err := json.Marshal(map[string]any{"case_version": "0.2.0", "case_id": strings.ToLower(runID),
		"steps": steps, "recorded_events": events,
		"expected": map[string]any{"fidelity": "match", "conformance": "pass"}})
	if err != nil {
		return false
	}
	var doc map[string]any
	if err := numberDecode(raw, &doc); err != nil {
		return false
	}
	c, err := replay.LoadCase(doc)
	if err != nil {
		return false
	}
	result, err := replay.Replay(c)
	return err == nil && result.Fidelity == replay.Match && result.Conformance == replay.Pass
}

// reissueFormal writes the record's fact to the ledger by the same call the
// live path makes. It reports false when the machine does not produce that
// fact; nothing is forced. A failed ledger write is an error: startup stops.
func (s *Service) reissueFormal(m *adopt.Machine, rec *formalRecord) (bool, error) {
	var out adopt.Outcome
	switch rec.Kind {
	case kindJudgment:
		raw, err := json.Marshal(rec.Request)
		if err != nil {
			return false, err
		}
		var req adopt.Request
		if err := json.Unmarshal(raw, &req); err != nil {
			return false, err
		}
		out = m.Adopt(&req)
	case kindEffect:
		if st := m.State(rec.Op); st != adopt.StateDispatched && st != adopt.StateUnresolved {
			return false, nil
		}
		if effectMachineState(rec.Status) == string(adopt.StateCompleted) {
			out = m.MarkCompleted(rec.Op)
		} else {
			out = m.MarkFailed(rec.Op)
		}
	default:
		// validateFormal refuses a record of another kind when it is read.
		// Should one reach this point, nothing is re-issued for it.
		return false, nil
	}
	if ledgerWriteFailed(out) {
		return false, fmt.Errorf("adoption ledger: %s", out.Detail)
	}
	want := string(adopt.StateAdopted)
	if rec.Kind == kindEffect {
		want = effectMachineState(rec.Status)
	}
	return out.Status == want, nil
}

// projectFormal writes the record's fact into the snapshot: the replay step
// the live path records, and the run's fields the live path publishes.
func projectFormal(r *Run, rec *formalRecord) {
	if rec.Kind == kindEffect {
		r.ReplaySteps = append(r.ReplaySteps, map[string]any{"op": "mark_" + effectMachineState(rec.Status), "op_id": rec.Op})
		if r.DecisionOp == rec.Op {
			r.Receipt, r.ReceiptOf = rec.Receipt, rec.Status
		}
		return
	}
	r.ReplaySteps = append(r.ReplaySteps, map[string]any{"op": "adopt", "request": rec.Request})
	r.Decision, r.DecisionOp, r.BusinessReq = rec.Decision, rec.Op, businessRequestOf(rec)
	st := r.Steps[rec.Node]
	st.Activity = "判断已采纳：" + fmt.Sprint(rec.Decision["level"])
	st.Status, st.Output, st.FinishedAt = "done", "[step:"+rec.Node+"]\n"+judgmentOutput(rec.Decision), rec.At
}

// businessRequestOf is the business request id of the stored adoption request.
func businessRequestOf(rec *formalRecord) string {
	identity, _ := rec.Request["identity"].(map[string]any)
	br, _ := identity["business_request_id"].(string)
	return br
}

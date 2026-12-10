package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/openjiuwen/agent-festival/go/internal/adopt"
	"github.com/openjiuwen/agent-festival/go/internal/ledger"
)

// A formal record is the one commit that establishes the formal result of one
// node execution instance o. Two kinds exist: a judgment record holds the
// adopted decision, an effect record the bank's terminal answer. The host
// writes the record first; the adoption ledger and the snapshot follow it. A
// crash can therefore leave the ledger or the snapshot behind the record,
// never the other way round, and startup brings both up to date from the
// record (completeFromRecords).
const (
	kindJudgment = "judgment"
	kindEffect   = "effect"
	// formalDirMode is the permission of a run's record directory.
	formalDirMode = 0o755 // the same as that of the runs directory under the data directory
)

var (
	errFormalCorrupt = errors.New("formal record unreadable or inconsistent with its key")
	errFormalUnknown = errors.New("formal record is not a node of this run")
)

// formalRecord is one formal record as it is stored.
type formalRecord struct {
	Kind     string                  `json:"kind"`
	O        ledger.LogicalExecution `json:"o"`
	Op       string                  `json:"operation_id"`
	Digest   string                  `json:"payload_digest"`
	Request  map[string]any          `json:"request,omitempty"`
	Decision map[string]any          `json:"decision,omitempty"`
	Node     string                  `json:"node,omitempty"`
	Status   string                  `json:"status,omitempty"`
	Receipt  string                  `json:"receipt,omitempty"`
	At       string                  `json:"at"`
}

// effectMachineState is the ledger state that records the bank's answer:
// approved completes the operation, declined and cancelled fail it.
func effectMachineState(status string) string {
	if status == "approved" {
		return string(adopt.StateCompleted)
	}
	return string(adopt.StateFailed)
}

// requestCarries reports whether the stored adoption request is the one of
// this record: the same operation and the same payload digest.
func requestCarries(rec *formalRecord) bool {
	digest, _ := rec.Request["payload_digest"].(string)
	identity, _ := rec.Request["identity"].(map[string]any)
	op, _ := identity["operation_id"].(string)
	return digest == rec.Digest && op == rec.Op
}

// validateFormal rejects a record that does not describe itself: the operation
// id must be the digest of the four components, and a judgment must carry a
// decision and a request that both hash to the recorded digest. Such a record
// is reported as an error. It is never taken for an absent one.
func validateFormal(rec *formalRecord) error {
	o := nodeExecution{taskID: rec.O.TaskID, graphVersion: rec.O.GraphVersion,
		nodePath: rec.O.NodePath, iterationPath: rec.O.IterationPath}
	if rec.Digest == "" || o.operationID() != rec.Op {
		return errFormalCorrupt
	}
	switch rec.Kind {
	case kindJudgment:
		digest, err := adopt.Digest(rec.Decision)
		if err != nil || rec.Decision == nil || rec.Node == "" || digest != rec.Digest || !requestCarries(rec) {
			return errFormalCorrupt
		}
	case kindEffect:
		if !contains([]string{"approved", "declined", "cancelled"}, rec.Status) || rec.Receipt == "" {
			return errFormalCorrupt
		}
	default:
		return errFormalCorrupt
	}
	return nil
}

// parseFormal reads one record and checks that it describes itself.
func parseFormal(raw []byte) (*formalRecord, error) {
	var rec formalRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, errFormalCorrupt
	}
	if err := validateFormal(&rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func (s *Service) formalDir(runID string) string {
	return filepath.Join(s.cfg.DataDir, "runs", runID, "formal")
}

// formalName is the record's file name. The digest prefix is dropped: a
// colon is not portable in file names.
func formalName(op, kind string) string {
	return strings.TrimPrefix(op, "sha256:") + "." + kind + ".json"
}

func (s *Service) formalPath(runID, op, kind string) string {
	return filepath.Join(s.formalDir(runID), formalName(op, kind))
}

// readFormal returns the record of one operation and kind, or nil when none
// was committed. A record that cannot be read is an error: it is never taken
// for an absent one.
func (s *Service) readFormal(runID, op, kind string) (*formalRecord, error) {
	raw, err := os.ReadFile(s.formalPath(runID, op, kind))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rec, err := parseFormal(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, formalName(op, kind))
	}
	if rec.Op != op || rec.Kind != kind {
		return nil, fmt.Errorf("%w: %s", errFormalCorrupt, formalName(op, kind))
	}
	return rec, nil
}

// formalRecords lists every record of a run, by name. A temporary file left
// by a crash is not a record. One record that cannot be read fails the listing.
func (s *Service) formalRecords(runID string) ([]*formalRecord, error) {
	entries, err := os.ReadDir(s.formalDir(runID))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []*formalRecord
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(s.formalDir(runID), entry.Name()))
		if err != nil {
			return nil, err
		}
		rec, err := parseFormal(raw)
		if err != nil || formalName(rec.Op, rec.Kind) != entry.Name() {
			return nil, fmt.Errorf("%w: %s", errFormalCorrupt, entry.Name())
		}
		out = append(out, rec)
	}
	return out, nil
}

// commitFormal writes a record once. The complete content goes to a temporary
// file first and is then linked to the final name: a name that exists is
// refused, and the final name comes into being complete or not at all. A
// crash leaves no partial record.
func (s *Service) commitFormal(runID string, rec *formalRecord) error {
	if err := validateFormal(rec); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	dir := s.formalDir(runID)
	if err := os.MkdirAll(dir, formalDirMode); err != nil {
		return err
	}
	tmp, err := writeTemporary(dir, raw)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	if err := os.Link(tmp, s.formalPath(runID, rec.Op, rec.Kind)); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// discardFormal removes a record this call has just written and not relied
// on: the adoption machine refused the request, so it is no formal result.
func (s *Service) discardFormal(runID, op, kind string) error {
	if err := os.Remove(s.formalPath(runID, op, kind)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	d, err := os.Open(s.formalDir(runID))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// writeTemporary writes content to a new temporary file in dir, synced and
// closed, and returns its name.
func writeTemporary(dir string, content []byte) (string, error) {
	tmp, err := os.CreateTemp(dir, ".formal-*")
	if err != nil {
		return "", err
	}
	name := tmp.Name()
	if _, err = tmp.Write(content); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	if err != nil {
		// The temporary file is removed on a best effort. A file that stays
		// keeps its temporary name, which formalRecords does not take for a
		// record. A removal that fails is reported together with the first
		// error.
		if removeErr := os.Remove(name); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return "", errors.Join(err, removeErr)
		}
		return "", err
	}
	return name, nil
}

// ledgerWriteFailed reports whether a machine call could not write its event.
// The machine then holds nothing from the call, so nothing that depends on
// the event may be written after it. The machine reports a failed append by
// the storage kind, and a failed completion by the detail text only.
func ledgerWriteFailed(out adopt.Outcome) bool {
	return out.Failure == adopt.FailureStorage || strings.Contains(out.Detail, "ledger append failed")
}

// freeze records a failed durable write as the service's storage failure and
// returns it: mutations stay refused until a restart has reconciled the disk.
// It must be called with s.mu held.
func (s *Service) freeze(where string, err error) error {
	s.storageErr = fmt.Errorf("%w: %s: %v", errStorage, where, err)
	return s.storageErr
}

// judgmentContent is what a judge node concluded: its decision, the node that
// reached it, and the credit level the decision names.
type judgmentContent struct {
	decision map[string]any
	node     string
	level    string
}

// commitJudgment writes the judgment's formal record before the adoption
// ledger and the snapshot. It returns the record when this call wrote it, and
// nil when the operation already has one or the request is filed under
// another key.
func (s *Service) commitJudgment(r *Run, o nodeExecution, req *adopt.Request,
	decision map[string]any, node string) (*formalRecord, error) {
	// A request filed under another key than its execution gets no record. It
	// is the retry of a judgment published before the structured identity: its
	// adoption is filed under that other key, and a record must carry the key
	// of its request. That key is not the key of an execution, so no record
	// can stand for this adoption.
	if req.Identity.OperationID != o.operationID() {
		return nil, nil
	}
	existing, err := s.readFormal(r.ID, o.operationID(), kindJudgment)
	if err != nil {
		return nil, s.freeze("formal record", err)
	}
	if existing != nil {
		return nil, nil
	}
	rec := &formalRecord{Kind: kindJudgment, O: *o.logicalExecution(), Op: o.operationID(), Digest: req.PayloadDigest,
		Request: jsonDoc(req), Decision: decision, Node: node, At: now()}
	if err := s.commitFormal(r.ID, rec); err != nil {
		return nil, s.freeze("formal record", err)
	}
	return rec, nil
}

// operationNode is o of the run's judge node that owns an operation id.
func (s *Service) operationNode(r *Run, op string) (nodeExecution, bool) {
	versions := s.st.Plans[r.PlanID]
	if r.PlanVersion < 1 || r.PlanVersion > len(versions) {
		return nodeExecution{}, false
	}
	plan := versions[r.PlanVersion-1]
	for id, st := range r.Steps {
		if e := expertByID(st.Expert); e != nil && e.Kind == "judge" {
			if o := nodeExecutionOf(r, plan, id); o.operationID() == op {
				return o, true
			}
		}
	}
	return nodeExecution{}, false
}

// effectAnswer is what the bank has answered to an effect so far, and what
// the effect was called under: the status, which is empty while the bank has
// not answered, the business request and the credit level.
type effectAnswer struct {
	status, br, level string
}

// commitEffect writes the bank's terminal answer as the effect's formal
// record, before the ledger event and the snapshot. The record carries the
// digest of the decision the effect was called under. The caller takes that
// digest when the effect is called: another judge node may be adopted while
// the bank answers, and the run's decision is then no longer this one's.
// An effect under the legacy key, op-<run>, writes no record: that key is not
// the digest of an execution, so no record could describe itself. The ledger
// event and the snapshot then stand alone, as they did before records.
func (s *Service) commitEffect(r *Run, op, digest string, ans effectAnswer) error {
	if op == "op-"+r.ID {
		return nil
	}
	o, ok := s.operationNode(r, op)
	if !ok {
		return s.freeze("formal record", fmt.Errorf("%w: %s", errFormalUnknown, op))
	}
	rec := &formalRecord{Kind: kindEffect, O: *o.logicalExecution(), Op: op, Digest: digest, Status: ans.status,
		Receipt: effectReceipt(ans.status, ans.br, ans.level), At: now()}
	if err := s.commitFormal(r.ID, rec); err != nil {
		return s.freeze("formal record", err)
	}
	return nil
}

// effectReceipt and effectOutput are what the operator and the executor see
// of the bank's answer.
func effectReceipt(status, br, level string) string {
	line := strings.TrimPrefix(level, "grant-")
	return fmt.Sprintf("银行回执：%s（业务请求 %s，额度 %s USD）", status, br, line)
}

func effectOutput(status, br, level string) string {
	line := strings.TrimPrefix(level, "grant-")
	return fmt.Sprintf("RECEIPT=%s\n业务请求：%s\n额度：%s USD", strings.ToUpper(status), br, line)
}

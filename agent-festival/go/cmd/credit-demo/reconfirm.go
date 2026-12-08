package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/openjiuwen/agent-festival/go/internal/adopt"
)

// CreditConfirmation identifies the refused command shown to the approver.
// RefusalSeq distinguishes two revocations of the same command on one run.
type CreditConfirmation struct {
	Run             string `json:"run"`
	Node            string `json:"node"`
	Action          string `json:"action"`
	Operation       string `json:"decision_op"`
	BusinessRequest string `json:"business_request"`
	GraphHash       string `json:"graph_hash"`
	RuleVersion     string `json:"rule_version"`
	RuleDigest      string `json:"rule_digest"`
	RefusalSeq      int64  `json:"refusal_seq"`
}

type CreditConfirmationReceipt struct {
	ID      string             `json:"id"`
	Actor   string             `json:"actor"`
	At      string             `json:"at"`
	Binding CreditConfirmation `json:"binding"`
}

func creditConfirmation(r *Run, node string, seq int64) CreditConfirmation {
	return CreditConfirmation{Run: r.ID, Node: node, Action: effectGrants[0].Selector,
		Operation: r.DecisionOp, BusinessRequest: r.BusinessReq, GraphHash: r.PlanHash,
		RuleVersion: r.Binding.SpecVersion, RuleDigest: r.Binding.JudgmentSpec, RefusalSeq: seq}
}

// Only a local node in the approved graph with the credit tool contract can
// reach the simulated bank. Remote nodes have their own bound-call protocol.
func (s *Service) creditEffectNode(r *Run, node string) bool {
	p := s.h03RunPlan(r)
	if p == nil || p.scenario() == nil || p.ExecutionBinding != nil || s.cfg.H03Profile != nil {
		return false
	}
	if _, remote := p.BusBindings[node]; remote {
		return false
	}
	a, st := p.agent(node), r.Steps[node]
	if a == nil || st == nil || a.Expert != st.Expert || st.Call != nil {
		return false
	}
	e := expertByID(a.Expert)
	if e == nil || e.Kind != "effect" {
		return false
	}
	for _, g := range e.requires {
		if g.kind == "tool" && g.selector == effectGrants[0].Selector && contains(g.actions, "execute") {
			return true
		}
	}
	return false
}

// Reads the durable refusal without granting permission. Older snapshots did
// not have a confirmation field: use their uniquely blocked local effect node.
func (s *Service) pendingCreditConfirmation(r *Run) (CreditConfirmation, error) {
	var empty CreditConfirmation
	if r.Status != "blocked" || r.Blocked == nil || r.Blocked.Code != "POLICY_REJECTED" || r.Blocked.Cause != "GRANT_REVOKED" || r.Reconciliation != nil || r.Binding == nil {
		return empty, errAdoptionRejected
	}
	p := s.h03RunPlan(r)
	if p == nil || p.RunID != r.ID || p.Binding == nil || *p.Binding != *r.Binding || p.Hash != r.PlanHash || p.scenario() == nil {
		return empty, errAdoptionRejected
	}
	var node string
	for id, st := range r.Steps {
		if st.Status == "blocked" && s.creditEffectNode(r, id) {
			if node != "" {
				return empty, errAdoptionRejected
			}
			node = id
		}
	}
	if node == "" {
		return empty, errAdoptionRejected
	}
	m, err := s.machine(r.ID)
	if err != nil {
		return empty, fmt.Errorf("%w: %v", errStorage, err)
	}
	events, err := m.Events()
	if err != nil {
		return empty, fmt.Errorf("%w: %v", errStorage, err)
	}
	if len(events) == 0 || m.TornTail() || m.State(r.DecisionOp) != adopt.StateAdopted {
		return empty, errAdoptionRejected
	}
	last := events[len(events)-1]
	if last.EventType != "control" || last.Outcome.Status != "rejected" || last.Identity.OperationID != r.DecisionOp || last.Identity.BusinessRequestID != r.BusinessReq ||
		last.Versions.Rule != r.Binding.SpecVersion || last.Versions.Policy != r.PlanHash {
		return empty, errAdoptionRejected
	}
	binding := creditConfirmation(r, node, last.ArbitrationSeq)
	if old := r.Blocked.Confirmation; old != nil && *old != binding {
		return empty, errCallConflict
	}
	return binding, nil
}

func (s *Service) reconfirmCredit(b CreditConfirmation, actor, receiptID string) (CreditConfirmationReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var empty CreditConfirmationReceipt
	if s.storageErr != nil {
		return empty, s.storageErr
	}
	r := s.st.Runs[b.Run]
	if r == nil {
		return empty, errAdoptionRejected
	}
	for _, receipt := range r.Confirmations {
		if receipt.Binding == b {
			if receiptID != "" && receipt.ID != receiptID {
				return empty, errCallConflict
			}
			return receipt, nil
		}
	}
	if receiptID != "" {
		return empty, errCallConflict
	}
	expected, err := s.pendingCreditConfirmation(r)
	if err != nil {
		return empty, err
	}
	if b != expected {
		return empty, errCallConflict
	}
	spec, err := s.runSpec(r)
	if err != nil || specVersion(spec.spec) != b.RuleVersion || planHash(s.h03RunPlan(r), s.cat.Hashes) != b.GraphHash || !adopt.GrantsCover(s.liveGrants(r), effectGrants) {
		return empty, errAdoptionRejected
	}
	receipt := CreditConfirmationReceipt{ID: sha("credit-reconfirm", b.Run, b.Operation, b.GraphHash, strconv.FormatInt(b.RefusalSeq, 10)), Actor: actor, At: now(), Binding: b}
	r.Confirmations = append(r.Confirmations, receipt)
	r.Blocked, r.Status, r.Final, r.Token = nil, "queued", "", ""
	st := r.Steps[b.Node]
	st.Status, st.Activity = "pending", "控制面已重新确认，等待派发检查"
	if err := s.save(); err != nil {
		return empty, err
	}
	return receipt, nil
}

func (s *Service) serveReconfirm(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "只接受 POST"})
		return
	}
	var in struct {
		User, Password string
		ReceiptID      string `json:"receipt_id,omitempty"`
		Binding        CreditConfirmation
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil || dec.Decode(new(any)) != io.EOF {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "重新确认请求格式不对"})
		return
	}
	if !validLogin(in.User, in.Password) {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "请使用批准账号登录"})
		return
	}
	receipt, err := s.reconfirmCredit(in.Binding, in.User, in.ReceiptID)
	if err != nil {
		status, code := errorCode(err)
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": code})
		return
	}
	_ = json.NewEncoder(w).Encode(receipt)
}

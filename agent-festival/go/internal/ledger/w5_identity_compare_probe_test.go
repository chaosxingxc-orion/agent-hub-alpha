package ledger

// W5 (G1) red probe for the attribution-compare pointer defect.
//
// Errors() round-trips the doc through JSON before the cross-event checks,
// and Identity holds two pointer fields (*LogicalExecution, *int). Go struct
// != compares pointer identity, so after re-decoding every event carries a
// distinct address: an event chain stamping the SAME logical execution and
// generation on every event — the exact shape the machine writes at the
// first o1: durable commit — trips [LEDGER.ATTRIBUTION_DIVERGENCE] for each
// non-adoption event. The machine would refuse to open its own ledger.
//
// RED on the unfixed tree; must go green with the field-wise value-compare
// fix. Mutation pin V6: reverting the fix returns this test to red.

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

const w5OChain = `{
  "ledger_version": "0.2.0",
  "events": [
    {
      "event_type": "adoption", "arbitration_seq": 0,
      "identity": {
        "business_request_id": "br-w5", "operation_id": "op-w5",
        "evaluation_revision": "er-1",
        "logical_execution": {"task_id": "T1", "graph_version": "g1",
          "node_path": "n1", "iteration_path": "0"},
        "execution_generation": 0
      },
      "versions": {"evidence": "ev-1", "rule": "rule-credit-v3",
        "model": "kev-1", "readout": "readout-v2", "policy": "policy-adopt-v1"},
      "accountability": {"session": "sess-1", "skill": "skill-credit",
        "role": "employee"},
      "outcome": {"status": "adopted", "detail": "probe"},
      "idempotency": {"operation_id": "op-w5", "payload_digest":
        "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
      "grants_at_decision": [{"kind": "data", "selector": "ledger://credit/a1",
        "actions": ["read"], "effect": "none"}]
    },
    {
      "event_type": "effect", "arbitration_seq": 1,
      "identity": {
        "business_request_id": "br-w5", "operation_id": "op-w5",
        "evaluation_revision": "er-1",
        "logical_execution": {"task_id": "T1", "graph_version": "g1",
          "node_path": "n1", "iteration_path": "0"},
        "execution_generation": 0
      },
      "versions": {"evidence": "ev-1", "rule": "rule-credit-v3",
        "model": "kev-1", "readout": "readout-v2", "policy": "policy-adopt-v1"},
      "accountability": {"session": "sess-1", "skill": "skill-credit",
        "role": "employee"},
      "outcome": {"status": "dispatched", "detail": "probe"},
      "idempotency": {"operation_id": "op-w5", "payload_digest":
        "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
    },
    {
      "event_type": "effect", "arbitration_seq": 2,
      "identity": {
        "business_request_id": "br-w5", "operation_id": "op-w5",
        "evaluation_revision": "er-1",
        "logical_execution": {"task_id": "T1", "graph_version": "g1",
          "node_path": "n1", "iteration_path": "0"},
        "execution_generation": 0
      },
      "versions": {"evidence": "ev-1", "rule": "rule-credit-v3",
        "model": "kev-1", "readout": "readout-v2", "policy": "policy-adopt-v1"},
      "accountability": {"session": "sess-1", "skill": "skill-credit",
        "role": "employee"},
      "outcome": {"status": "completed", "detail": "probe"},
      "idempotency": {"operation_id": "op-w5", "payload_digest":
        "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
    }
  ]
}`

func TestW5_LedgerCarryingLogicalExecutionValidates(t *testing.T) {
	dec := json.NewDecoder(strings.NewReader(w5OChain))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	errs := Errors(doc)
	for _, e := range errs {
		t.Logf("checker: %s", e)
	}
	if len(errs) != 0 {
		t.Fatalf("identical logical execution stamped on every event rejected: %d errors — "+
			"attribution compare uses pointer != across the JSON round-trip (ledger.go:377); "+
			"the machine refuses to open its own o1: durable commits", len(errs))
	}
	// sanity: the same chain WITHOUT the structured keys must also validate
	// (guards against the fix silently inverting this probe into always-green
	// by breaking unrelated rules — bytes.Buffer keeps decoder input uniform)
	plain := strings.ReplaceAll(w5OChain, `
        "logical_execution": {"task_id": "T1", "graph_version": "g1",
          "node_path": "n1", "iteration_path": "0"},
        "execution_generation": 0,`, "")
	dec2 := json.NewDecoder(bytes.NewReader([]byte(plain)))
	dec2.UseNumber()
	var doc2 map[string]any
	if err := dec2.Decode(&doc2); err != nil {
		t.Fatal(err)
	}
	if errs2 := Errors(doc2); len(errs2) != 0 {
		t.Fatalf("plain a-granular chain must still validate (regression): %v", errs2)
	}
}

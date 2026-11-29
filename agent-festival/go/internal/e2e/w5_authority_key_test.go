package e2e

// W5 (G1) permanent probes: o is the single authoritative key for formal
// results; operation_id is a read-only migration alias at attempt (a)
// granularity. Vendored from the reviewer counterexamples (PR #25 comment
// 6904499691, repros at pr-25.md:488-545), flipped from "defect present" to
// "contract holds" — RED on the unfixed main tree (recorded
// /tmp/g1-red-baseline.log), GREEN here. Case forms follow G1-design v2 §5
// (the v1 belief cases were retired per the pre-registration protocol after
// the design review falsified them — see G1-design.md §10).
//
// Mutation couplings (kill table in the delivery card):
//   revert put to the receipt comparison   -> material-change + reuse legs red
//   revert query to the receipt comparison -> Reconcile probe red
//   drop the OKey/alias namespace rule     -> alias + convergence probes red
//   drop the seal / one-row-per-attempt    -> seal probes red
//   drop the pin cross-check               -> self-report probe red

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openjiuwen/agent-festival/go/internal/ledger"
)

// G3 (absorbed slice of !35): persistence precedes publication. When the
// durable write fails, the read faces must not show the row. The full
// failure matrix (partial writes, torn tails, kill windows) is MR !35's
// charter — this pin only guards the ORDERING decision made here.
func TestW5_FailedWriteLeavesNoPhantom(t *testing.T) {
	dir := t.TempDir()
	rs, err := newResultStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	// deterministic failure: the rename target is a directory (non-empty),
	// so os.Rename can never succeed — confined to this test's temp dir
	if err := os.Mkdir(filepath.Join(dir, "t2-results.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := rs.put("o1:phantom", storedResult{Receipt: "r", CmdDigest: "k"}); err == nil {
		t.Fatal("durable write failure must surface as an error, not a silent success")
	}
	if len(rs.data) != 0 {
		t.Fatalf("failed write published %d phantom rows — write/sync/rename must "+
			"precede the in-memory flip (query/get would serve a committed-but-undurable row)", len(rs.data))
	}
	if c, _, _ := rs.queryForReconciliation("o1:phantom", "k"); c {
		t.Fatal("query must answer not-committed after a failed durable write")
	}
}

func w5O(iter string) *ledger.LogicalExecution {
	return &ledger.LogicalExecution{TaskID: "T1", GraphVersion: "g1",
		NodePath: "n1", IterationPath: iter}
}

// Acceptance 1 + 4 anchor (reviewer repro 2 flipped): two attempts sharing
// one logical execution converge to exactly ONE formal row via the host
// commit path; late completion after restart keeps it singular.
func TestW5_HostCommitConvergesAttemptsUnderOneOKey(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	o4 := w5O("0")
	h.adoptAndDispatchO("attempt-1", "er-1", "ev-1", digestHex('a'), "br-5o",
		"receipt-a1", []string{"f=1"}, o4)
	if out := h.machine.MarkCompleted("attempt-1"); out.Status != "completed" {
		t.Fatalf("complete attempt-1: %+v", out)
	}
	// restart (acceptance 4): the durable store + machine replay survive
	h2 := h.reopen()
	h2.adoptAndDispatchO("attempt-2", "er-1", "ev-1", digestHex('a'), "br-5o",
		"receipt-a2-LATE", []string{"f=999"}, o4)
	if len(h2.store.data) != 1 {
		t.Fatalf("same_logical_execution_formal_results=%d, want 1 (late attempt "+
			"after restart must not mint a second row)", len(h2.store.data))
	}
	for key, row := range h2.store.data {
		if !strings.HasPrefix(key, "o1:") {
			t.Fatalf("host commit landed outside the authority namespace: %q", key)
		}
		if row.Receipt != "receipt-a1" || row.Facts[0] != "f=1" {
			t.Fatalf("late attempt mutated the committed row (receipt immutability): %+v", row)
		}
	}
}

// Acceptance 3 at the host level: same o, DIFFERENT material on the second
// attempt → explicit conflict, original intact.
func TestW5_SameOChangedMaterialConflictsAtAuthority(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	o4 := w5O("0")
	h.adoptAndDispatchO("a-orig", "er-1", "ev-1", digestHex('a'), "br-5c",
		"receipt-orig", []string{"profit=100"}, o4)
	// second attempt, same o, changed κ — assembled at the store face so the
	// conflict is assertable (adoptAndDispatchO fatals on unexpected errors)
	req := requestForT2O("a-fork", "er-1", "ev-1", digestHex('b'), "br-5c", o4)
	if out := h.machine.Adopt(req); out.Status != "adopted" {
		t.Fatalf("adopt a-fork: %+v", out)
	}
	if out := h.machine.Dispatch("a-fork", chainGrants()); out.Status != "dispatched" {
		t.Fatalf("dispatch a-fork: %+v", out)
	}
	key, err := h.storeKeyFor("a-fork", req)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.put(key, storedResult{Receipt: "receipt-fork",
		BusinessReqID: "br-5c", EvaluationRev: "er-1", CmdDigest: digestHex('b'),
		AttemptID: "a-fork"}); err == nil || !strings.Contains(err.Error(), "ErrAlreadyCommitted") {
		t.Fatalf("same-o changed-material put = %v, want ErrAlreadyCommitted", err)
	}
	r, ok := h.store.get("a-orig")
	if !ok || r.Facts[0] != "profit=100" {
		t.Fatalf("conflict must leave the original committed: %+v ok=%v", r, ok)
	}
}

// Acceptance 2 (positive control): distinct o axes never merge.
func TestW5_DistinctLogicalKeysDoNotMerge(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	h.adoptAndDispatchO("op-loop0", "er-1", "ev-1", digestHex('a'), "br-multi",
		"receipt-0", []string{"i=0"}, w5O("0"))
	h.adoptAndDispatchO("op-loop1", "er-1", "ev-1", digestHex('a'), "br-multi",
		"receipt-1", []string{"i=1"}, w5O("iter:1"))
	if len(h.store.data) != 2 {
		t.Fatalf("distinct logical executions merged: formal=%d want 2 (误合并)",
			len(h.store.data))
	}
	for key := range h.store.data {
		if !strings.HasPrefix(key, "o1:") {
			t.Fatalf("authority rows must live in o1:, got %q", key)
		}
	}
}

// The alias ruling made concrete: a no-o flow maps into the a1: namespace
// (readable, writable) and is NEVER promoted into o1: dedup — mapping is not
// promotion (169 §二.1 "拒绝或被映射", taken as mapped; reviewer "拒绝或被映射"
// clause of #50/RV-05 acceptance).
func TestW5_AliasMapsIntoMigrationNamespaceNeverPromotes(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	h.adoptAndDispatch("op-legacy", "er-1", "ev-1", digestHex('a'), "br-5a",
		"receipt-legacy", []string{"legacy=1"})
	if s := h.machine.State("op-legacy"); s == "" {
		t.Fatalf("legacy flow lost its state surface (alias must stay readable): %v", s)
	}
	var legacyKeys int
	for key := range h.store.data {
		if strings.HasPrefix(key, "a1:") {
			legacyKeys++
			if row, ok := h.store.get("op-legacy"); !ok || row.Logical != key {
				t.Fatalf("alias row must attest its own key: key=%q row=%+v ok=%v", key, row, ok)
			}
		}
		if strings.HasPrefix(key, "o1:") {
			t.Fatalf("no-o flow must not write the authority namespace: %q", key)
		}
	}
	if legacyKeys != 1 {
		t.Fatalf("legacy mapping produced %d a1: rows, want 1", legacyKeys)
	}
	// an o1: row for the same opID is a SEPARATE authority: the alias never
	// dedupes it and vice versa (namespaces disjoint by prefix, not by join)
	h2 := newT2Host(t, t.TempDir())
	h2.adoptAndDispatchO("op-legacy", "er-1", "ev-1", digestHex('a'), "br-5a",
		"receipt-new", []string{"new=1"}, w5O("0"))
	// same opID handle now pins o1: — the earlier a1: row lived in h, not h2;
	// cross-namespace non-promotion is structural: storeKeyFor resolves from
	// THIS machine's pin, never from the legacy row's presence.
	for key := range h2.store.data {
		if !strings.HasPrefix(key, "o1:") {
			t.Fatalf("pinned flow must write o1:, got %q", key)
		}
	}
}

// Seal probe 1: a row claiming an authority other than the key it is written
// under is refused fail-loud (store self-proves key↔content binding).
func TestW5_SealRejectsKeyClaimMismatch(t *testing.T) {
	rs, err := newResultStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	err = rs.put("o1:aaa", storedResult{Receipt: "r", Logical: "o1:bbb"})
	if err == nil || !strings.Contains(err.Error(), "ErrKeySealMismatch") {
		t.Fatalf("bare-key/claim mismatch put = %v, want ErrKeySealMismatch", err)
	}
	if len(rs.data) != 0 {
		t.Fatal("a refused seal write must leave no row at all")
	}
}

// Seal probe 2: one attempt may hold a formal row under exactly ONE authority
// key — re-claiming it elsewhere is refused (no forked authority per attempt).
func TestW5_OneAttemptCannotClaimTwoAuthorities(t *testing.T) {
	rs, err := newResultStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := rs.put("a1:op-x", storedResult{Receipt: "r1", CmdDigest: "k",
		AttemptID: "op-x"}); err != nil {
		t.Fatal(err)
	}
	err = rs.put("o1:op-x", storedResult{Receipt: "r2", CmdDigest: "k",
		AttemptID: "op-x"})
	if err == nil || !strings.Contains(err.Error(), "ErrAttemptClaimConflict") {
		t.Fatalf("second-authority claim for one attempt = %v, want ErrAttemptClaimConflict", err)
	}
}

// Pin probe: authority resolves from the ADOPTED PIN. A request re-declaring
// a different logical execution at commit time fails loud — self-reported
// authority is exactly what B0-RV-02 rejected.
func TestW5_SelfReportMustMatchAdoptedPin(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	h.adoptAndDispatchO("op-pin", "er-1", "ev-1", digestHex('a'), "br-5p",
		"receipt-pin", []string{"p=1"}, w5O("0"))
	diverged := requestForT2O("op-pin", "er-1", "ev-1", digestHex('a'), "br-5p", w5O("9"))
	if _, err := h.storeKeyFor("op-pin", diverged); err == nil ||
		!strings.Contains(err.Error(), "SELFREPORT_MISMATCH") {
		t.Fatalf("diverged self-report = %v, want W5.SELFREPORT_MISMATCH fail-loud", err)
	}
	// the honest self-report (equal to the pin) resolves cleanly to o1:
	key, err := h.storeKeyFor("op-pin", requestForT2O("op-pin", "er-1", "ev-1",
		digestHex('a'), "br-5p", w5O("0")))
	if err != nil || !strings.HasPrefix(key, "o1:") {
		t.Fatalf("matching self-report must resolve to the pinned o1: key: %q %v", key, err)
	}
}

// Material-dedup at the store face (reviewer repro 1 flipped): same key,
// changed κ, SAME receipt → conflict, original survives reopening. This is
// the exact B0-RV-02 shape that the old receipt-comparison guard let through.
func TestW5_SameReceiptChangedMaterialCannotOverwrite(t *testing.T) {
	dir := t.TempDir()
	rs, err := newResultStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := rs.put("o1:sim", storedResult{Receipt: "receipt-1", CmdDigest: "input-1",
		Facts: []string{"profit=100"}}); err != nil {
		t.Fatal(err)
	}
	err = rs.put("o1:sim", storedResult{Receipt: "receipt-1", CmdDigest: "input-2",
		Facts: []string{"profit=999"}})
	if err == nil || !strings.Contains(err.Error(), "ErrAlreadyCommitted") {
		t.Fatalf("same-receipt changed-kappa put = %v, want ErrAlreadyCommitted — "+
			"receipt equality must never authorize an overwrite (B0-RV-02)", err)
	}
	reopened, err := newResultStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := reopened.get("o1:sim")
	if !ok || got.Facts[0] != "profit=100" || got.CmdDigest != "input-1" {
		t.Fatalf("committed row mutated despite conflict: %+v ok=%v", got, ok)
	}
}

// Query face (reviewer repro 3 flipped): serve answers from the stored κ —
// the self-reported receipt value must not serve.
func TestW5_ReconcileServesByMaterialNotReceipt(t *testing.T) {
	rs, err := newResultStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := rs.put("o1:q", storedResult{Receipt: "receipt-1", CmdDigest: "input-1"}); err != nil {
		t.Fatal(err)
	}
	committed, byInput, _ := rs.queryForReconciliation("op-handle-none", "input-1")
	if committed {
		t.Fatal("unknown handle must report not-committed")
	}
	committed, byInput, _ = rs.queryForReconciliation("o1:q", "input-1")
	_, byReceipt, _ := rs.queryForReconciliation("o1:q", "receipt-1")
	if !committed || !byInput || byReceipt {
		t.Fatalf("committed=%v serve_by_material=%v serve_by_receipt=%v, want true/true/false",
			committed, byInput, byReceipt)
	}
}

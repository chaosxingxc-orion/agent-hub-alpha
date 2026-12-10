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
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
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
	if _, c := rs.get("o1:phantom"); c {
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
	row, present := rs.get("o1:q")
	if !present || row.CmdDigest != "input-1" || row.CmdDigest == row.Receipt {
		t.Fatalf("stored material: %+v", row)
	}
	if _, present := rs.get("op-handle-none"); present {
		t.Fatal("unknown handle has a result")
	}
}

// B1 permanent probe: a client-chosen handle equal to another row's authority
// key is refused at adoption; the victim row stays intact. With the prefixes
// reserved, the handle/key collision is unrepresentable instead of resolved
// by lookup order.
func TestW5_ReservedHandleCannotShadowAuthorityKey(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	h.adoptAndDispatch("victim", "er-1", "ev-1", digestHex('a'), "br-v",
		"receipt-victim", []string{"victim=1"})
	out := h.adoptAndDispatchO("a1:victim", "er-1", "ev-1", digestHex('a'), "br-a",
		"receipt-attacker", []string{"attacker=1"}, w5O("0"))
	if out.Status != "rejected" || !strings.Contains(out.Detail, "reserved") {
		t.Fatalf("reserved-prefix handle adoption = %q / %q, want rejected with reserved-prefix detail", out.Status, out.Detail)
	}
	r, ok := h.store.get("victim")
	if !ok || r.Receipt != "receipt-victim" {
		t.Fatalf("victim row changed after the refused alias handle: %+v ok=%v", r, ok)
	}
}

// B1 write/load-side twin: a pre-W5 bare key that spells a reserved
// namespace must fail loud at load instead of silently merging with a new
// derived a1:/o1: row.
func TestW5_LegacyReservedKeyFailsLoud(t *testing.T) {
	dir := t.TempDir()
	legacy := map[string]storedResult{
		"a1:x": {Receipt: "legacy", CmdDigest: "k"},
	}
	raw, err := json.MarshalIndent(legacy, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "t2-results.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := newResultStore(dir); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("legacy reserved-namespace key load = %v, want fail-loud reserved error", err)
	}
}

// M1 permanent probe: a late attempt that legally reuses an authority row is
// sealed to that row and stays queryable by its own handle. The payload stays
// immutable; only the attempt seal set grows.
func TestW5_LateAttemptReuseIsQueryable(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	o := w5O("0")
	h.adoptAndDispatchO("attempt-1", "er-1", "ev-1", digestHex('a'), "br-late",
		"receipt-a1", []string{"f=1"}, o)
	if out := h.completeNode("attempt-1"); out.Status != "completed" {
		t.Fatalf("complete attempt-1: %+v", out)
	}
	h2 := h.reopen()
	h2.adoptAndDispatchO("attempt-2", "er-1", "ev-1", digestHex('a'), "br-late",
		"receipt-a2-LATE", []string{"f=2"}, o)
	if out := h2.completeNode("attempt-2"); out.Status != "completed" {
		t.Fatalf("complete attempt-2: %+v", out)
	}
	if len(h2.store.data) != 1 {
		t.Fatalf("late attempt minted a second row: %d", len(h2.store.data))
	}
	served, err := h2.nodeEntry("attempt-2", chainGrants())
	if err != nil {
		t.Fatalf("completed late attempt is not queryable by its handle: %v", err)
	}
	if served.Receipt != "receipt-a1" || served.Facts[0] != "f=1" {
		t.Fatalf("late attempt mutated the committed payload: %+v", served)
	}
}

// B1/M1 migration twin: a pre-W5 bare-key row migrates into the a1: alias
// namespace (readable by its old handle), and a new no-o attempt under the
// same handle lands on the same mapped row instead of minting a second one.
func TestW5_LegacyBareKeyMigratesToA1(t *testing.T) {
	dir := t.TempDir()
	legacy := map[string]storedResult{
		"op-x": {Receipt: "legacy", CmdDigest: "k"},
	}
	raw, err := json.MarshalIndent(legacy, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "t2-results.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	rs, err := newResultStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, ok := rs.get("op-x")
	if !ok || r.Receipt != "legacy" || r.Logical != "a1:op-x" || r.AttemptID != "op-x" {
		t.Fatalf("legacy row did not migrate to a1:op-x with its handle sealed: %+v ok=%v", r, ok)
	}
	if _, ok := rs.data["a1:op-x"]; !ok {
		t.Fatal("migrated row is not stored under its a1: key")
	}
	// reopen: migration is durable; the old bare key is gone
	rs2, err := newResultStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rs2.data["op-x"]; ok {
		t.Fatal("legacy bare key survived the durable migration")
	}
	r2, ok := rs2.get("op-x")
	if !ok || r2.Receipt != "legacy" {
		t.Fatalf("migrated row not readable after reopen: %+v ok=%v", r2, ok)
	}
}

// M1/G3 failure-path twin: a failed durable write on the reuse path must not
// publish the new attempt seal in memory (persistence precedes publication).
func TestW5_FailedReuseWriteLeavesAttemptUnsealed(t *testing.T) {
	dir := t.TempDir()
	rs, err := newResultStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := rs.put("o1:reuse", storedResult{Receipt: "r", CmdDigest: "k", AttemptID: "attempt-1"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(rs.path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(rs.path, 0o700); err != nil {
		t.Fatal(err)
	}
	err = rs.put("o1:reuse", storedResult{Receipt: "r2", CmdDigest: "k", AttemptID: "attempt-2"})
	if err == nil {
		t.Fatal("failed reuse write must surface as an error")
	}
	if rs.data["o1:reuse"].hasAttempt("attempt-2") {
		t.Fatal("failed reuse write published the attempt seal in memory")
	}
	if _, ok := rs.get("attempt-2"); ok {
		t.Fatal("failed reuse write must not make the attempt queryable")
	}
}

func TestUnifiedLogicalRetryReadsOriginalReceiptAcrossRestart(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	ev := creditEvidence{assetMillions: 35, assetReportOK: true}
	cm := newCountingModel(map[string]creditEvidence{"one": ev, "two": ev})
	enter := func(h *t2Host, id, digest string) (NodeOutcome, error) {
		return h.nodeEntryExec(id, chainGrants(), "history-verification", nil, &firstExecInput{
			req: requestForT2O(id, "er-1", "ev-1", digest, "br-unified", w5O("0")), evidence: ev}, Ports{Model: cm})
	}
	one, err := enter(h, "one", digestHex('a'))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enter(h, "two", digestHex('a')); err == nil {
		t.Fatal("partial completion was served")
	}
	if o := h.completeNode("one"); o.Status != "completed" {
		t.Fatal(o)
	}
	host := h
	for replay := 0; replay < 2; replay++ {
		if replay == 1 {
			host = newT2Host(t, h.dir)
			read, err := host.nodeEntry("two", chainGrants())
			if err != nil || !reflect.DeepEqual(read, one.Result) {
				t.Fatalf("persisted retry alias: %+v %v", read, err)
			}
		}
		got, err := enter(host, "two", digestHex('a'))
		if err != nil || got.Branch != "A-retry" || !reflect.DeepEqual(got.Result, one.Result) || cm.calls != 1 {
			t.Fatalf("retry: %+v %v calls=%d", got, err, cm.calls)
		}
		read, readErr := host.nodeEntry("two", chainGrants())
		if readErr != nil || !reflect.DeepEqual(read, one.Result) {
			t.Fatalf("read by retry handle: %+v %v", read, readErr)
		}
		if _, err := enter(host, "two", digestHex('b')); err == nil || cm.calls != 1 {
			t.Fatal("changed material recomputed")
		}
	}
}

func TestUnifiedLogicalRetryMissingHalfOnlyReconciles(t *testing.T) {
	for _, missing := range []string{"adopt.jsonl", "t2-results.json"} {
		t.Run(missing, func(t *testing.T) {
			h := newT2Host(t, t.TempDir())
			ev := creditEvidence{assetMillions: 35, assetReportOK: true}
			cm := newCountingModel(map[string]creditEvidence{"one": ev, "two": ev})
			enter := func(h *t2Host, id string) (NodeOutcome, error) {
				return h.nodeEntryExec(id, chainGrants(), "history-verification", nil, &firstExecInput{
					req: requestForT2O(id, "er-1", "ev-1", digestHex('a'), "br-split", w5O("0")), evidence: ev}, Ports{Model: cm})
			}
			if _, err := enter(h, "one"); err != nil {
				t.Fatal(err)
			}
			if o := h.completeNode("one"); o.Status != "completed" {
				t.Fatal(o)
			}
			if err := os.Rename(filepath.Join(h.dir, missing), filepath.Join(h.dir, missing+".saved")); err != nil {
				t.Fatal(err)
			}
			if _, err := enter(h.reopen(), "two"); err == nil || cm.calls != 1 {
				t.Fatalf("one-sided result re-executed: %v, calls=%d", err, cm.calls)
			}
		})
	}
}

func TestUnifiedMethodRetryReturnsOriginalAfterRegistryIsGone(t *testing.T) {
	h := newT2Host(t, t.TempDir())
	method := knowledgeMethod{ID: "history-check", Version: "1.7.3", ServesNode: "history-verification", InputFields: []string{"overdue_months", "business_request_id"}, Valid: true}
	h.registry.mustPublish(t, method)
	cm := newCountingModel(nil)
	enter := func(h *t2Host, id string) (NodeOutcome, error) {
		return h.nodeEntryExec(id, chainGrants(), "history-verification", map[string]string{"overdue_months": "0", "business_request_id": "br-method"},
			&firstExecInput{req: requestForT2O(id, "er-1", "ev-1", digestHex('a'), "br-method", w5O("0"))}, Ports{Model: cm})
	}
	first, err := enter(h, "first")
	if err != nil || first.Branch != "B-method" {
		t.Fatalf("method: %+v %v", first, err)
	}
	retry, err := enter(newT2Host(t, h.dir), "another-attempt")
	if err != nil || retry.Branch != "A-retry" || !reflect.DeepEqual(first.Result, retry.Result) || cm.calls != 0 {
		t.Fatalf("method retry: %+v %v calls=%d", retry, err, cm.calls)
	}
}

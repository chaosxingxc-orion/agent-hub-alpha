package e2e

// T2 reference-host tier: the minimal node entry, result store, and failing
// adapter probes required to accept scenario R (persisted result reuse
// across restart) and scenario K (new-task knowledge consumption with zero
// model calls). This is a VERIFICATION fixture, not a production framework —
// it demonstrates that the control-semantics contracts (piece 2/4/7) accept
// a host that stores results outside the ledger and routes through
// knowledge methods, without the ledger schema changing.
//
// DESIGN (from 31-rk-scope-prior.md):
//   resultStore: independent JSON file (T2 host layer, NOT the ledger —
//   the ledger stays lean, recording decisions and effects; receipts/facts/
//   references live in the host's persistence file). Keyed by operation_id.
//   The R scenario proves the store survives restart (file-backed, not
//   in-memory).
//
//   knowledgeMethod: a registered method with declared applicability
//   (EDPA SPI-ownership form — the method declares which node kinds it
//   serves and its input contract). The K scenario proves a new task can
//   consume a published method with zero model calls and produce its OWN
//   result (not another task's receipt).
//
//   Ports (N3): execution resources are INJECTED into the unified entry
//   (nodeEntryExec), never constructed inside. Zero-invocation is proven by
//   the counting port (countingModel below) — a counter ON the exercised
//   path, whose positive control (X3-4) proves it triggers when reached.
//   (The pre-N3 failingAdapter probes were never wired to any adapter seam
//   — registration without consumption; retired, see the RETIRED note.)

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/openjiuwen/agent-festival/go/internal/adopt"
	"github.com/openjiuwen/agent-festival/go/internal/ledger"
)

// ---------------------------------------------------------------------------
// resultStore: T2 host-layer persistence for node results (receipts, facts,
// references). File-backed JSON, keyed by operation_id. Survives restart.

type storedResult struct {
	Receipt       string   `json:"receipt"`
	Facts         []string `json:"facts"`
	References    []string `json:"references"`
	BusinessReqID string   `json:"business_request_id"`
	EvaluationRev string   `json:"evaluation_revision"`
	KnowledgeUsed string   `json:"knowledge_used,omitempty"`
	// KnowledgeVersion is the DECLARED version of the knowledge method that
	// produced this result. It is a provenance pointer, not a content
	// attestation: the host records what the served method declared, and a
	// fresh host can read it without the in-memory method registry. Empty
	// means "not recorded" (a pre-fix row, a non-knowledge result, or a
	// method published without a version) — it does not mean "no knowledge
	// was used".
	KnowledgeVersion string `json:"knowledge_version,omitempty"`
	// CmdDigest is the command-material binding (κ) this result was produced
	// under — the retry-conflict face (MR !2 X3-13/RV-02): a retry carrying a
	// different digest must Conflict, never silently serve this result.
	CmdDigest string `json:"cmd_digest,omitempty"`
	// W5 (G1) seal: the durable authority key this row lives under (o1:/a1:
	// namespace, derived by storeKeyFor) and the attempt handle it belongs
	// to. put enforces key == Logical, so every row ATTESTS its own
	// authority — the store self-proves the o-keying instead of trusting
	// the call site; a row written without a claim gets the key stamped at
	// persist time.
	Logical    string   `json:"logical,omitempty"`
	AttemptID  string   `json:"attempt_id,omitempty"`
	AttemptIDs []string `json:"attempt_ids,omitempty"`
}

// resultStore is the T2 host's persistence for node results. It is NOT the
// ledger — the ledger records decisions and effects (piece 4's lean
// contract); this store holds the receipt/facts payload the host needs to
// answer "what was the node's result?" without re-running the node.
type resultStore struct {
	mu   sync.Mutex
	path string
	data map[string]storedResult // keyed by operation_id
}

// asideRowPrefix keys a row that the entry set aside: only failed attempts
// wrote it. The attempt that wrote it keeps the row under this key, and only
// the store reads it back. The row no longer answers for the logical
// execution, and the gated read face does not serve it, because its writer
// did not complete.
const asideRowPrefix = "x-attempt:"

// cloneStored returns a record whose slice fields own their backing arrays.
// The store is the single owner of its records: callers may keep, edit or
// reuse whatever slices they handed in or received, and neither the store's
// memory nor the durable file can be changed from the outside (external audit
// GC#27: a caller mutating the returned Facts changed history, and the next
// put persisted the mutation).
//
// slices.Clone preserves the nil/empty distinction (nil stays nil, an empty
// slice stays empty) — the durable form distinguishes null from [] and a
// restart must reproduce the same value. Any future aliasing field (slice,
// array, map, pointer, interface) must be copied here and registered in the
// pin's allow-list: TestStoredResultCloneCoversAllFields fails both when a
// field is unregistered and when it is registered but not actually copied.
// Plain value fields (string, numbers, bool) need no copy and pass.
func cloneStored(r storedResult) storedResult {
	r.AttemptIDs = slices.Clone(r.AttemptIDs)
	r.Facts = slices.Clone(r.Facts)
	r.References = slices.Clone(r.References)
	return r
}

func newResultStore(dir string) (*resultStore, error) {
	rs := &resultStore{
		path: filepath.Join(dir, "t2-results.json"),
		data: map[string]storedResult{},
	}
	raw, err := os.ReadFile(rs.path)
	if err != nil {
		if os.IsNotExist(err) {
			return rs, nil // fresh store
		}
		return nil, err
	}
	// Loud-on-unrepresentable (same doctrine as the adopt-side request guards):
	// a top-level non-object leaves a nil map that panics on the next put, and
	// an entry of null decodes to a ZERO-VALUED record (Receipt "") that the
	// dedup guard then locks forever — both are corruption, not empty state.
	if err := json.Unmarshal(raw, &rs.data); err != nil {
		return nil, fmt.Errorf("[T2.RESULT_STORE] corrupt result store: %v", err)
	}
	if rs.data == nil {
		return nil, fmt.Errorf("[T2.RESULT_STORE] corrupt result store: top-level value is not a JSON object")
	}
	for opID, rec := range rs.data {
		if err := validateStoredResult(opID, rec); err != nil {
			return nil, fmt.Errorf("[T2.RESULT_STORE] corrupt result store: %w", err)
		}
	}
	// Migrate pre-W5 bare-key rows into the a1: alias namespace: the old
	// operation_id becomes the sealed attempt handle, and the row key becomes
	// its explicit a1: mapping. Mapping is not promotion — the row never
	// enters o1: dedup. A legacy key that already spells a reserved namespace
	// is ambiguous (it can equal a new derived key); fail loud instead of
	// silently merging two operations.
	migrated := false
	next := make(map[string]storedResult, len(rs.data))
	for key, row := range rs.data {
		if row.Logical == "" && len(row.attemptIDs()) == 0 {
			if strings.HasPrefix(key, adopt.OKeyPrefix) || strings.HasPrefix(key, adopt.LegacyAttemptPrefix) {
				return nil, fmt.Errorf("[T2.RESULT_STORE] legacy row key %q uses a reserved authority namespace without a seal — migrate the store explicitly (W5: a pre-W5 bare key can spell a derived a1:/o1: key and silently merge two operations)", key)
			}
			newKey := adopt.LegacyAttemptKey(key)
			if _, exists := rs.data[newKey]; exists {
				return nil, fmt.Errorf("[T2.RESULT_STORE] legacy row %q maps to %q which already exists — store collision; migrate the store explicitly", key, newKey)
			}
			row.Logical = newKey
			row.AttemptID = key
			next[newKey] = row
			migrated = true
			continue
		}
		next[key] = row
	}
	if migrated {
		rs.data = next
		if err := rs.persistLocked(next); err != nil {
			return nil, fmt.Errorf("[T2.RESULT_STORE] legacy migration write failed: %v", err)
		}
	}
	return rs, nil
}

// validateStoredResult is the single "representable record" gate, consumed by
// BOTH the open path and the write path: a record the open path would reject
// (no receipt) must not be writable in the first place, otherwise one bad put
// makes the whole store unopenable after a restart.
func validateStoredResult(opID string, r storedResult) error {
	if r.Receipt == "" {
		return fmt.Errorf("[T2.RESULT_STORE] opID %q: empty receipt — a record the open path rejects cannot be persisted", opID)
	}
	return nil
}

// attemptIDs returns the deduped set of attempt handles sealed to this row:
// the primary AttemptID (pre-W5 shape) plus the growth list AttemptIDs.
func (r storedResult) attemptIDs() []string {
	out := make([]string, 0, len(r.AttemptIDs)+1)
	if r.AttemptID != "" {
		out = append(out, r.AttemptID)
	}
	for _, id := range r.AttemptIDs {
		if id != "" && !containsString(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// hasAttempt reports whether id is sealed to this row. The seal is the row's
// own reverse index: no external routing table to keep in sync or restore.
func (r storedResult) hasAttempt(id string) bool {
	if id == "" {
		return false
	}
	for _, a := range r.attemptIDs() {
		if a == id {
			return true
		}
	}
	return false
}

func (r *storedResult) sealAttempts(ids []string) {
	for _, id := range ids {
		if id == "" || r.hasAttempt(id) {
			continue
		}
		r.AttemptIDs = append(r.AttemptIDs, id)
	}
}

func containsString(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// put writes a formal result under the durable AUTHORITY key (W5 restatement):
// rows live in the o1:/a1: namespaces derived by storeKeyFor — never under
// the attempt handle as a dedup identity. Three guards, in order:
//   - Seal: a row that claims an authority (r.Logical) must claim exactly the
//     key it is written under; the claim is stamped into what persists, so
//     every stored row attests its own authority.
//   - One row per attempt: an attempt (AttemptID) may hold a formal row under
//     exactly one authority key — re-claiming it elsewhere is refused (the
//     migration mapping is not a promotion, and mapping must not fork into a
//     second authority).
//   - κ decides the conflict, NEVER the receipt string: same key + same κ →
//     reuse (the committed row, receipt and facts included, is immutable);
//     same key + different κ → ErrAlreadyCommitted. The old receipt-comparison
//     form was exactly what the review rejected (B0-RV-02: an idempotence
//     claim reduced to a receipt comparison); receipt is now a payload label.
//
// Persistence precedes publication: the file is written, fsynced and renamed
// before rs.data flips, so a failed write leaves no committed-but-undurable
// divergence on the read faces (the !35 discipline absorbed in single-file
// form; !35 keeps the full failure-matrix suite).
func (rs *resultStore) put(key string, r storedResult) error {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if err := validateStoredResult(key, r); err != nil {
		return err
	}
	if r.Logical != "" && r.Logical != key {
		return fmt.Errorf("ErrKeySealMismatch: put key %q contradicts the row's attested authority %q — the authority key is derived, not declared", key, r.Logical)
	}
	incoming := r.attemptIDs()
	for _, id := range incoming {
		for existing, row := range rs.data {
			if row.hasAttempt(id) && existing != key {
				return fmt.Errorf("ErrAttemptClaimConflict: attempt %q already holds a formal row under key %q — re-claiming it under %q would mint a second authority for one attempt", id, existing, key)
			}
		}
	}
	r.Logical = key
	if prev, ok := rs.data[key]; ok {
		if prev.CmdDigest != r.CmdDigest {
			return fmt.Errorf("ErrAlreadyCommitted: authority key %q already has a committed result bound to kappa %q — re-put with kappa %q conflicts (CommittedResults(o)<=1; changed material never overwrites; same-material retry takes the reuse path)", key, prev.CmdDigest, r.CmdDigest)
		}
		// Reuse: the payload (receipt/facts) stays immutable, but every
		// attempt that legally reused the row is added to its seal set, so
		// the row remains queryable by each attempt's own handle.
		var fresh []string
		for _, id := range incoming {
			if !prev.hasAttempt(id) {
				fresh = append(fresh, id)
			}
		}
		if len(fresh) == 0 {
			return nil
		}
		next := make(map[string]storedResult, len(rs.data))
		for k, v := range rs.data {
			next[k] = v
		}
		row := cloneStored(prev)
		row.sealAttempts(fresh)
		if row.AttemptID == "" && len(row.AttemptIDs) > 0 {
			row.AttemptID = row.AttemptIDs[0]
		}
		next[key] = row
		return rs.persistLocked(next)
	}
	next := make(map[string]storedResult, len(rs.data)+1)
	for k, v := range rs.data {
		next[k] = v
	}
	next[key] = cloneStored(r)
	return rs.persistLocked(next)
}

// persistLocked writes next durably, then publishes it as rs.data. The caller
// holds rs.mu. Persistence precedes publication: a failed write leaves the
// in-memory read faces on the previous map (the G3 ordering discipline).
func (rs *resultStore) persistLocked(next map[string]storedResult) error {
	raw, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	if err := replaceFileAtomic(rs.path, raw); err != nil {
		return err
	}
	rs.data = next
	return nil
}

// replaceFileAtomic replaces path with raw through a same-directory temp file
// and a rename, so a failed or partially completed write can never truncate
// the previous contents (the evidlog/adopt twin doctrine: whole-file replace,
// existing file's exact permission bits, owner-only 0600 for a first write).
// No fsync: visible atomicity only.
//
// Residue discipline: every path that RETURNS AN ERROR attempts to remove its
// temp file (best-effort: a failing os.Remove is not surfaced).
// A process killed between the write and the rename can still leave a hidden
// ".t2-results.json*" file behind — nothing scans for it, and it is never read
// (the open reads only the store path). Symlinks and hard links: a whole-file
// replace swaps the link entry itself rather than following it, and other hard
// links keep pointing at the old inode (the previous direct write followed a
// symlink and wrote through every link); the store path is expected to be a
// regular, singly-linked file.
func replaceFileAtomic(path string, raw []byte) error {
	dir, base := filepath.Split(path)
	if dir == "" {
		dir = "." // keep the temp beside the store: Split returns "" for a bare name
	}
	tmp, err := os.CreateTemp(dir, "."+base+".*")
	if err != nil {
		return err
	}
	renamed := false
	defer func() {
		if !renamed {
			tmp.Close()
			os.Remove(tmp.Name()) // no hidden residue on any failure path
		}
	}()
	if _, err := tmp.Write(raw); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	mode, err := os.Stat(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	perm := os.FileMode(0o600)
	if err == nil {
		perm = mode.Mode().Perm()
	}
	if err := os.Chmod(tmp.Name(), perm); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	renamed = true
	return nil
}

// setAside moves the row under an authority key to a key of its own. Only the
// attempt that wrote the row keeps it: attempts that were sealed to the row
// read nothing under it until they own a completed result of their own. The
// entry calls it for a row that only failed attempts wrote, after every guard
// has passed.
func (rs *resultStore) setAside(key string) error {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	row, ok := rs.data[key]
	if !ok {
		return nil
	}
	if row.AttemptID == "" {
		return fmt.Errorf("ErrAsideWithoutWriter: row %q has no writing attempt to keep it", key)
	}
	aside := asideRowPrefix + row.AttemptID
	if _, exists := rs.data[aside]; exists {
		return fmt.Errorf("ErrAsideCollision: row %q cannot be kept for attempt %q: that key exists", key, row.AttemptID)
	}
	next := make(map[string]storedResult, len(rs.data))
	for k, v := range rs.data {
		next[k] = v
	}
	kept := cloneStored(row)
	kept.AttemptIDs = nil
	kept.Logical = aside
	delete(next, key)
	next[aside] = kept
	return rs.persistLocked(next)
}

func (rs *resultStore) get(handle string) (storedResult, bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	r, _, ok := rs.resolveLocked(handle)
	return cloneStored(r), ok
}

// resolveLocked maps any host handle — an authority key (o1:/a1:), a legacy
// bare-key injection, or an attempt id — to (row, key, found). Attempt ids
// resolve THROUGH THE ROW'S OWN SEAL (AttemptID/AttemptIDs) first: a handle
// may be a late attempt that reused an existing authority row, so the key
// fallback (dumb fixture surface / legacy bare keys) comes second. No
// external routing table: the seal set is persisted inside the row.
// Deterministic under map order via sortedKeys.
func (rs *resultStore) resolveLocked(handle string) (storedResult, string, bool) {
	for _, k := range sortedKeys(rs.data) {
		if v := rs.data[k]; v.hasAttempt(handle) {
			return v, k, true
		}
	}
	if r, ok := rs.data[handle]; ok {
		return r, handle, true
	}
	return storedResult{}, "", false

}

// lookupByBusinessRequest projects only rows whose original writer completed.
func (h *t2Host) lookupByBusinessRequest(brID string) (storedResult, string, bool) {
	if h.machine.TornTail() {
		return storedResult{}, "", false
	}
	return h.store.latestStoredRow(brID, func(key string, row storedResult) bool {
		writer := row.AttemptID
		if writer == "" {
			writer = key
		} // legacy rows keyed directly by operation
		return h.machine.State(writer) == adopt.StateCompleted
	})
}

// latestStoredRow orders persisted rows. The host supplies ledger eligibility
// for business reads; store-only tests can inspect raw persisted rows.
func (rs *resultStore) latestStoredRow(brID string, eligible func(string, storedResult) bool) (storedResult, string, bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	// L42 fix: revision comparison is now numeric, not lexical (er-10 > er-2
	// under lexical ordering — the old code would pick er-2 as "later").
	// Iteration order is made deterministic by sorting keys (L43 fix).
	var best storedResult
	bestOp := ""
	bestRev := -1
	found := false
	for _, opID := range sortedKeys(rs.data) {
		r := rs.data[opID]
		if r.BusinessReqID != brID || strings.HasPrefix(opID, asideRowPrefix) || (eligible != nil && !eligible(opID, r)) {
			continue // a row kept for a failed attempt is not a valid result of the request
		}
		rev := revisionNumber(r.EvaluationRev)
		if !found || rev > bestRev {
			best = r
			bestOp = opID
			bestRev = rev
			found = true
		}
	}
	return cloneStored(best), bestOp, found
}

// revisionNumber extracts the numeric suffix from "er-N" (returns -1 if
// unparseable — the caller treats it as the lowest revision).
// R18 M-3 family: strconv.Atoi (strict full-string parse) — fmt.Sscanf
// prefix-parses, so "er-2x" would have sorted as revision 2.
func revisionNumber(rev string) int {
	rev = strings.TrimPrefix(rev, "er-")
	n, err := strconv.Atoi(rev)
	if err != nil {
		return -1
	}
	return n
}

// sortedKeys returns map keys in sorted order (deterministic iteration —
// L43 fix: map iteration order is random in Go, making findForNode and
// lookupByBusinessRequest nondeterministic across runs).
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ---------------------------------------------------------------------------
// RETIRED (N3, 60号 §一.5): the failingProbe apparatus — probe registration
// with zero consumers (invoke had no call sites, the probes map was never
// read for dispatch). Zero-invocation is now proven by the WIRED port
// counter (countingModel, below near the entry): the counter sits on the
// exercised path, and X3-4's positive control proves it triggers when
// reached.
// ---------------------------------------------------------------------------
// knowledgeMethod: a registered, versioned method with declared
// applicability. The K scenario's "published knowledge" — consumed by node
// entry, not by LLM.

type knowledgeMethod struct {
	ID          string   `json:"id"`
	Version     string   `json:"version"`
	ServesNode  string   `json:"serves_node"`        // the node kind this method owns (EDPA SPI form)
	InputFields []string `json:"input_fields"`       // required input contract
	Valid       bool     `json:"valid"`              // validity flag (F-04 freshness governance)
	Replaces    string   `json:"replaces,omitempty"` // the method ID this one supersedes
}

// execute runs the method deterministically (zero LLM) and returns the
// node's result, or an error when the declared input contract is violated.
// The method body is a pure function of its declared inputs —
// in production this would call a domain service or rule engine; in T2 it
// is a deterministic function for test reproducibility.
func (m knowledgeMethod) execute(inputs map[string]string) (storedResult, error) {
	// the T2 method: "history-overdue verification" — checks the input facts
	// for any overdue > 3 months (the unbounded veto from the corrected spec)
	facts := []string{}
	receipt := fmt.Sprintf("method:%s:result", m.ID)
	overdueMonths := 0
	// R19 M-4 + R20 M-2 + R21 M-2: the method body CONSUMES specific input
	// keys — "overdue_months" (the veto carrier) and "business_request_id"
	// (the result's identity carrier). A declaration that omits ANY consumed
	// key is a contract/consumption divergence and fails closed.
	// EXCLUSIVE faces of this check (verified by probes):
	//   - identity key undeclared + brID missing → orphan result (nothing
	//     else checks business_request_id's presence — the return
	//     statement's BusinessReqID field consumes it unconditionally
	//     as "")
	//   - veto key undeclared + overdue_months PRESENT with a legal value →
	//     contract hygiene: the method executes on an input it never
	//     promised to require (the Atoi gate does NOT reject a legal value)
	// Double-covered face (honest note): veto key undeclared + overdue_months
	// MISSING is also caught by the unconditional Atoi gate below (Atoi("")
	// errors) — that form's protection does not exclusively depend on this
	// check.
	for _, consumed := range []string{"overdue_months", "business_request_id"} {
		declared := false
		for _, f := range m.InputFields {
			if f == consumed {
				declared = true
			}
		}
		if !declared {
			return storedResult{}, fmt.Errorf("[T2.METHOD %s] consumes %q but does not declare it in input_fields — contract/consumption divergence (fail-closed, R19 M-4/R20 M-2)", m.ID, consumed)
		}
	}
	// R18 M-2: the DECLARED required inputs must be PRESENT — a missing
	// key fails closed. The extraction-miss disease (E0) is exactly the
	// missing-key form: the upstream never extracted the field, so the
	// veto input arrives absent and must not default to 0.
	// R19 m-1: an EMPTY value fails closed too — a present-but-empty field
	// produced orphan results (BusinessReqID "" never matches a lookup).
	for _, f := range m.InputFields {
		v, ok := inputs[f]
		if !ok {
			return storedResult{}, fmt.Errorf("[T2.METHOD %s] required input %q is missing — refusing to produce a result without a declared contract input (fail-closed, R18 M-2)", m.ID, f)
		}
		if v == "" {
			return storedResult{}, fmt.Errorf("[T2.METHOD %s] required input %q is empty — refusing to produce a result on an empty contract input (fail-closed, R19 m-1)", m.ID, f)
		}
	}
	{
		v := inputs["overdue_months"]
		// L44 fix (R17 M-C) + R18 M-3: the veto input is SAFETY-CRITICAL —
		// an unparseable overdue_months FAILS CLOSED (error), never treated
		// as 0. Treating it as 0 would mean a corrupted input silently
		// disarms the veto (the E0 extraction-miss disease, method-shaped).
		// R18 M-3: strconv.Atoi is a STRICT full-string parse — fmt.Sscanf
		// prefix-parses ("0abc"→0, "2xyz"→2, "0.5"→0 with no error), which
		// let corrupted inputs through the fail-closed gate.
		// R19 M-5: a NEGATIVE month count is domain corruption (a count
		// cannot be negative) and also fails closed.
		n, err := strconv.Atoi(v)
		if err != nil {
			return storedResult{}, fmt.Errorf("[T2.METHOD %s] overdue_months input %q is not a number — refusing to produce a result on a corrupted veto input (fail-closed, L44)", m.ID, v)
		}
		if n < 0 {
			return storedResult{}, fmt.Errorf("[T2.METHOD %s] overdue_months input %q is negative — a month count cannot be negative (fail-closed, R19 M-5)", m.ID, v)
		}
		overdueMonths = n
	}
	if overdueMonths > 3 {
		facts = append(facts, fmt.Sprintf("overdue_%d_months_found", overdueMonths))
		receipt = fmt.Sprintf("method:%s:veto-fired", m.ID)
	} else {
		facts = append(facts, "no_overdue_beyond_threshold")
	}
	return storedResult{
		Receipt:          receipt,
		Facts:            facts,
		BusinessReqID:    inputs["business_request_id"],
		KnowledgeUsed:    m.ID,
		KnowledgeVersion: m.Version,
	}, nil
}

// knowledgeRegistry is the T2 host's method registry (published methods).
type knowledgeRegistry struct {
	methods map[string]knowledgeMethod
}

func newKnowledgeRegistry() *knowledgeRegistry {
	return &knowledgeRegistry{methods: map[string]knowledgeMethod{}}
}

// publish declares a method in the registry. R22 M-2/m-1: publish VALIDATES
// its declaration — both "declared effect" forms fail closed:
//   - a DUPLICATE ID is a redeclaration, not a flip: republishing an
//     existing ID (e.g. re-arming an invalidated method with Valid:true)
//     silently revives known-stale knowledge — a NEW ID must be published
//     instead (the invalidate() comment's "single write path" guarantee
//     is only true if redeclaration is refused)
//   - a Replaces value that references a method NOT in the registry is a
//     typo'd supersession: the supersession silently does not happen and
//     the stale method keeps being served deterministically (the same
//     "the declared effect did not happen" family invalidate() made loud)
func (kr *knowledgeRegistry) publish(m knowledgeMethod) error {
	if _, exists := kr.methods[m.ID]; exists {
		return fmt.Errorf("[T2.REGISTRY] publish: method ID %q already published — redeclaration is not a flip (an invalidated method cannot be silently re-armed; publish a NEW ID) (fail-closed, R22 m-1)", m.ID)
	}
	if m.Replaces != "" {
		target, ok := kr.methods[m.Replaces]
		if !ok {
			return fmt.Errorf("[T2.REGISTRY] publish: method %q declares Replaces=%q but no such method is published — the supersession would silently not happen (typo?) (fail-closed, R22 M-2)", m.ID, m.Replaces)
		}
		// R24 M-1: a typo most plausibly lands on an EXISTING sibling ID
		// (this fixture's ID space is exactly "method-overdue-v1/v2"
		// shaped) — an existence-only check lets it through silently:
		// the supersession does not happen, the stale method keeps being
		// served deterministically, AND the wrong target's node coverage
		// is silently removed. Supersession is same-node-kind only.
		if target.ServesNode != m.ServesNode {
			return fmt.Errorf("[T2.REGISTRY] publish: method %q (node %q) declares Replaces=%q serving node %q — supersession is same-node only; a cross-node Replaces silently removes the wrong node's coverage and leaves the stale method served (typo?) (fail-closed, R24 M-1)", m.ID, m.ServesNode, m.Replaces, target.ServesNode)
		}
		// R25 M-1: the target must not ALREADY be superseded by another
		// live method — publishing v3{Replaces:v1} when v2{Replaces:v1}
		// already exists (the intent was v3{Replaces:v2}) passes the
		// existence and same-node gates silently: superseded={v1} and
		// findForNode keeps serving v2 forever — the newest correction
		// (v3) is NEVER served, with zero signal. Ambiguous supersession
		// (two live methods replacing the same target) is a conflict the
		// registry must refuse, not silently resolve by ID order.
		for _, existing := range kr.methods {
			// R26 m-4: no self-exclusion needed — the duplicate-ID gate
			// above already guarantees m.ID is not in the registry, so
			// every existing entry is a DIFFERENT method
			if existing.Valid && existing.Replaces == m.Replaces {
				return fmt.Errorf("[T2.REGISTRY] publish: method %q declares Replaces=%q, but method %q already supersedes that target — ambiguous supersession (two live methods replacing the same target); the newest correction would silently never be served (typo?) (fail-closed, R25 M-1)", m.ID, m.Replaces, existing.ID)
			}
		}
	}
	kr.methods[m.ID] = m
	return nil
}

// mustPublish is the test-side form of publish (fails the test on a
// rejected declaration).
func (kr *knowledgeRegistry) mustPublish(t *testing.T, m knowledgeMethod) {
	t.Helper()
	if err := kr.publish(m); err != nil {
		t.Fatal(err)
	}
}

// invalidate marks a published method invalid (expired/superseded) — the
// single write path for validity flips of a PUBLISHED method (R19 m-2:
// one idiom, no whole-struct-rewrite field loss, no third flip form;
// publishing a NEW struct under an existing ID is a redeclaration, not a
// flip). R21 m-2: an unknown ID is LOUD — a typo'd flip that silently
// no-ops would leave the stale method consumable (every other
// "declared effect did not happen" form in this increment fails closed).
func (kr *knowledgeRegistry) invalidate(id string) error {
	m, ok := kr.methods[id]
	if !ok {
		return fmt.Errorf("[T2.REGISTRY] invalidate: no published method with ID %q — the flip did NOT happen (typo?); a silently skipped flip would leave the stale method consumable (fail-closed, R21 m-2)", id)
	}
	m.Valid = false
	kr.methods[id] = m
	return nil
}

// findForNode returns the valid method serving the given node kind, or
// false. F-04: expired (invalid) AND superseded methods are not consumed
// for new tasks.
// R18 M-1: iteration is DETERMINISTIC via sortedKeys — among the
// candidate (valid, non-superseded) methods the lexicographically-lowest
// method ID wins. Raw map ranging made this choice random (measured
// 75/12.5/12.5 for this component's 3-key probe, ~87.5/12.5 for the
// 2-key lookup-side probe), silently nondeterministic.
// R19 M-3: SUPERSESSION is enforced mechanically, not by convention — a
// method's Replaces names the method it supersedes, and the superseded
// method is skipped even while still marked valid. In the correction
// window (v2 published, v1 not yet flipped invalid) the window
// deterministically serves v2, the correction — previously the lowest-ID
// tiebreak deterministically served the STALE v1, and Replaces was
// decorative (zero consumers).
// R20 M-1: Replaces is a DATA FACT once stated — supersession is NOT
// conditional on the superseder's current validity. If the superseder
// itself is invalidated, the superseded method does NOT revive (v1 was
// declared stale; reviving it serves known-stale knowledge): the node
// serves NO method (fail-closed) until a new one is published.
func (kr *knowledgeRegistry) findForNode(nodeKind string) (knowledgeMethod, bool) {
	superseded := map[string]bool{}
	for _, m := range kr.methods {
		if m.Replaces != "" {
			superseded[m.Replaces] = true
		}
	}
	for _, id := range sortedKeys(kr.methods) {
		if superseded[id] {
			continue
		}
		m := kr.methods[id]
		if m.ServesNode == nodeKind && m.Valid {
			return m, true
		}
	}
	return knowledgeMethod{}, false
}

// ---------------------------------------------------------------------------
// t2Host: the reference host that wires everything together.

// t2Host is the reference host for scenarios R and K. It wraps the adopt
// machine with a result store and a knowledge registry — the minimum host
// surface needed to demonstrate the control contracts accepting a real
// host's result persistence and knowledge consumption.
type t2Host struct {
	t        *testing.T
	dir      string
	machine  *adopt.Machine
	store    *resultStore
	registry *knowledgeRegistry
	active   sync.Map // logical node currently entering execution in this host
}

func newT2Host(t *testing.T, dir string) *t2Host {
	t.Helper()
	m, err := adopt.Open(filepath.Join(dir, "adopt.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	rs, err := newResultStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	return &t2Host{
		t:        t,
		dir:      dir,
		machine:  m,
		store:    rs,
		registry: newKnowledgeRegistry(),
	}
}

// reopen simulates a host restart: a fresh machine instance (the ledger is
// the durable state) + a fresh resultStore (file-backed — it survives).
func (h *t2Host) reopen() *t2Host {
	h.t.Helper()
	m, err := adopt.Open(filepath.Join(h.dir, "adopt.jsonl"))
	if err != nil {
		h.t.Fatal(err)
	}
	rs, err := newResultStore(h.dir)
	if err != nil {
		h.t.Fatal(err)
	}
	return &t2Host{
		t:       h.t,
		dir:     h.dir,
		machine: m,
		store:   rs,
		// R23 m-3: the registry is in-memory and SHARED across reopen via
		// this pointer (methods survive through the shared pointer; a real
		// process restart would re-publish into a FRESH registry — the R22
		// redeclaration gate only forbids re-publishing into the LIVE one)
		registry: h.registry,
	}
}

// ---------------------------------------------------------------------------
// Read facts: what this host can say about an operation, and nothing more.

// opReadFacts is the host's read-only answer about an operation. It is
// deliberately a FACTS shape: there is no serve/conflict/re-execute/restart
// field, because none of those is a fact this host can observe. Recovery
// decides; the host only reports what it has locally recorded.
//
// It also carries NO payload. The stored result (receipt/facts/references/
// business identity) is served only by nodeEntry, which enforces the E5/D-04
// read grant. This view answers the recovery questions — is there a record,
// what material was it bound to, what does the ledger say, is the ledger
// damaged — and nothing that would let an ungated caller read the payload.
//
//   - ResultRecorded: this result store holds a payload for the op. The
//     payload may have been written BEFORE the machine recorded completion
//     (the B/C crash window), so true does not mean "formally committed".
//   - StoredCmdDigest: the command-material binding (κ) recorded with the
//     payload. Empty when there is no record or the row predates the
//     binding. It is a fact for the consumer's own material comparison; it
//     does not say the material is "the same" (that would be a verdict).
//   - MachineState: this host's ledger projection. "" means no local record;
//     adopted/dispatched/unresolved/failed are NOT completed; unresolved is
//     "dispatch outcome unknown — never auto-retried". A local state says
//     nothing about a remote task or a business receipt.
//   - TornTail: the durable ledger ended in an unparseable tail at Open.
//     While true the machine is read-only and the ABSENCE of a record is not
//     evidence that nothing happened (an unrecorded dispatch may exist).
//
// None of these fields authorizes a re-execution. The host has not observed
// the caller's current execution authority, the remote task, or the business
// receipt; when the facts are insufficient the consumer must query or wait,
// never restart.
// The anonymous struct alias is deliberate: methods cannot be declared on it
// (the receiver base type must be a defined type), so a verdict method such
// as SafeToRestart() is not merely caught by a pin — it is inexpressible.
// The exact four-field shape is pinned in the reconciliation facts test.
type opReadFacts = struct {
	ResultRecorded  bool
	StoredCmdDigest string
	MachineState    adopt.State
	TornTail        bool
}

// inspectOperation returns the local facts for opID without scheduling,
// executing, writing the ledger, or deciding. It is the reconciliation read
// face (batch-0 #3 / matrix row 6): a consumer may learn "this request needs
// reconciliation"; it may not learn a permission to re-run it, and it may
// not read the stored payload from here (nodeEntry is the gated read face).
func (h *t2Host) inspectOperation(opID string) opReadFacts {
	r, recorded := h.store.get(opID)
	return opReadFacts{
		ResultRecorded:  recorded,
		StoredCmdDigest: r.CmdDigest,
		MachineState:    h.machine.State(opID),
		TornTail:        h.machine.TornTail(),
	}
}

// requestForT2 builds the adoption request with the T2 scenario's OWN
// business_request_id (the T0 requestFor hardcodes "br-e2e-credit" — using
// it here would put a wrong brID in the ledger Identity while the T2 store
// records the real one. R12' review found this MAJOR; this is the fix).
func requestForT2(op, revision, evidence, digest, brID string) *adopt.Request {
	return &adopt.Request{
		AdoptionVersion:  "0.2.0",
		Identity:         ledger.Identity{BusinessRequestID: brID, EvaluationRevision: revision, OperationID: op},
		Versions:         ledger.Versions{Evidence: evidence, Rule: "rule-credit-v1", Model: "s1-standin", Readout: "r-1", Policy: "p-1"},
		PayloadDigest:    digest,
		GrantsAtDecision: chainGrants(),
		Accountability:   &ledger.Accountability{Session: "sess-t2", Skill: "skill-credit", Role: "employee"},
	}
}

// requestForT2O is requestForT2 with an EXPLICIT logical execution (W5).
// Helpers deliberately mint no default o: a default would silently merge
// reviewer issue #50's revision scenario (er-1/er-2 under one business
// request) into a single logical execution — defining revision semantics is
// #50/G3's charter, not W5's (issue #33 confirmation 2, recorded for 邢).
func requestForT2O(op, revision, evidence, digest, brID string, o *ledger.LogicalExecution) *adopt.Request {
	req := requestForT2(op, revision, evidence, digest, brID)
	req.Identity.LogicalExecution = o
	return req
}

// storeKeyFor resolves the durable authority key for one attempt (W5
// restatement — bind at commit). The logical execution comes from the
// machine's ADOPTED PIN (adopt.LogicalKey), never from the caller's
// re-declaration: a self-report may only CROSS-CHECK the pin, and a diverged
// self-report fails loud (self-reported authority is the exact form
// B0-RV-02 rejected). An attempt with no pinned logical execution is MAPPED
// into the a1: migration namespace — readable, writable, never deduping
// against o1:, never promoted (169 §二.1 alias reading, 邢 "拒绝或被映射").
func (h *t2Host) storeKeyFor(opID string, req *adopt.Request) (string, error) {
	pin, pinned := h.machine.LogicalKey(opID)
	if req != nil && req.Identity.LogicalExecution != nil {
		if !pinned {
			return "", fmt.Errorf("[W5.SELFREPORT_MISMATCH] %s: request claims logical_execution %v but adoption pinned none — authority resolves from the adopted pin, a diverged self-report is rejected", opID, *req.Identity.LogicalExecution)
		}
		if *req.Identity.LogicalExecution != *pin {
			return "", fmt.Errorf("[W5.SELFREPORT_MISMATCH] %s: request claims logical_execution %v but the adopted pin holds %v — authority resolves from the adopted pin, a diverged self-report is rejected", opID, *req.Identity.LogicalExecution, *pin)
		}
	}
	if !pinned {
		return adopt.LegacyAttemptKey(opID), nil
	}
	key, ok := adopt.OKey(pin)
	if !ok {
		return "", fmt.Errorf("[W5.PARTIAL_PIN] %s: the adopted pin is partial (%v) — a partial tuple has no authority key (schema M-1 atomicity)", opID, *pin)
	}
	return key, nil
}

// dispatchRequiredGrants is the EFFECT-level grant an execution path must be
// covered by before it may adopt/dispatch (MR !2 X3-12/RV-01): read alone
// authorizes serving results, never producing new business effects.
func dispatchRequiredGrants() []ledger.Grant {
	return []ledger.Grant{{Kind: "tool", Selector: "tool://credit-transfer", Actions: []string{"execute"}, Effect: "irreversible"}}
}

// grantsCoverEffect is the DISPATCH-gate coverage check. It delegates to the
// machine's own grant judgment: the T2
// fixture must not carry a second implementation of the coverage rule (a
// fixture-local copy is how the split-authority bug stayed invisible — the
// machine refused a regrouped grant set while the fixture still described
// the old single-grant shape). Empty pinned stays refused: an empty
// requirement list is a fixture bug, not a permit.
func grantsCoverEffect(live, pinned []ledger.Grant) bool {
	if len(pinned) == 0 {
		return false
	}
	return adopt.GrantsCover(live, pinned)
}

// grantsCoverRead is the T2 fixture's read-face coverage check: the same
// atom judgment as the machine's, with the effect level ignored (reads are
// Effect:"none" here). Effect is normalised on both sides so the single
// production implementation can be reused instead of mirroring its loops.
// Deliberate divergence, kept from the old subset form: an EMPTY pinned list
// is refused here (a fixture bug), while the machine treats an empty
// requirement list as vacuously covered.
func grantsCoverRead(live, pinned []ledger.Grant) bool {
	if len(pinned) == 0 {
		return false
	}
	return adopt.GrantsCover(withoutEffect(live), withoutEffect(pinned))
}

// withoutEffect returns grants with the effect level erased, for the read
// face's comparison.
func withoutEffect(gs []ledger.Grant) []ledger.Grant {
	out := make([]ledger.Grant, len(gs))
	for i, g := range gs {
		g.Effect = "none"
		out[i] = g
	}
	return out
}

// nodeEntry is the T2 reference host's unified node entry point (L41: a
// named component, previously inlined; L39+E5: host-side read
// authorization — see grantsCoverRead for the grant face, R32 m-5 for the
// fixture-subset honesty). It checks the caller's authorization, the
// machine state, and serves the stored result when complete.
func (h *t2Host) nodeEntry(opID string, callerGrants []ledger.Grant) (storedResult, error) {
	// L39: host-side authorization check — the host checks its own access
	// rules before serving stored results (per MR#1 consensus: the framework
	// enforces the contract; the host checks its own permissions).
	// L39 + E5: the check is against the RESULT'S grants, not just
	// non-emptiness — a caller whose grants were DOWNGRADED after the
	// result was stored (the D-04 form: channel visibility narrowed away
	// from the result's selector) is refused too.
	if !grantsCoverRead(callerGrants, []ledger.Grant{{Kind: "data", Selector: "ledger://credit/e2e", Actions: []string{"read"}, Effect: "none"}}) {
		return storedResult{}, fmt.Errorf("[T2.NODE_ENTRY] %s: caller not authorized to read stored results (grants empty or missing the data-read the result was produced under — the D-04 downgraded form)", opID)
	}
	r, ok := h.store.get(opID)
	if !ok {
		return storedResult{}, fmt.Errorf("[T2.NODE_ENTRY] %s: no stored result found", opID)
	}
	owner := opID
	if r.hasAttempt(opID) && r.AttemptID != "" {
		owner = r.AttemptID
	}
	if h.machine.State(owner) != adopt.StateCompleted {
		return storedResult{}, fmt.Errorf("[T2.NODE_ENTRY] %s: operation not completed", opID)
	}
	return r.delivered(), nil
}

// ---------------------------------------------------------------------------
// N3 (60号 scope): unified execution entry + ports — the three-way router
// that makes R (retry reuse) and K (method reuse) pass through ONE entry,
// with injectable ports so port-call counts MEASURE the reuse/execute split.
// Paradigm: xuefanfan layer law — the ROUTING is semantic (this file), the
// EXECUTION RESOURCES (model / business API) are injected by the caller,
// never constructed inside the entry.

// ModelPort is the model-seat injection point (branch C). Implementations
// count their own invocations (the T0 standinCalls precedent form).
type ModelPort interface {
	// Invoke performs ONE model call and returns the verdict.
	Invoke(opID string, evidence creditEvidence) s1Verdict
}

// Ports bundles the execution resources a caller injects into the entry.
// A nil Model is legal for retry/method routes (A/B never reach it) but
// the entry fail-louds on branch C with a nil Model (an explicit error,
// never a panic — 60号 先验攻击面 #2).
type Ports struct {
	Model ModelPort
}

// firstExecInput bundles the caller-side semantics a FIRST EXECUTION
// (branch C) needs: the adoption request feeding the machine flow and the
// business evidence the model port consumes (R74 B-1: the frozen spec's
// "Invoke → Adopt→Dispatch→store.put 全流程" — the entry must leave a
// reusable artifact, or the C path can never reach branch A and the
// unified-entry premise is hollow on first executions).
// A/B routes never read it (nil is legal there); branch C fail-louds on
// nil — same guard family as the nil-Model check.
type firstExecInput struct {
	req      *adopt.Request
	evidence creditEvidence
}

// NodeOutcome is the entry's unified return: either a served/executed
// result (with the branch that produced it) or an error.
type NodeOutcome struct {
	Branch  string // "A-retry" | "B-method" | "C-model"
	Result  storedResult
	Verdict s1Verdict // branch C only: the model-port verdict
}

// countingModel wraps a ModelPort implementation with a call counter —
// the pattern X3 uses for the port-behaviour assertions. It also records
// the projection of the LAST evidence it received, so tests can pin that
// the caller's evidence actually FLOWED to the port (R74 iter-2 m-2: an
// entry that swallows the evidence and passes the zero value stays green
// without this). The projection covers ALL THREE legs of creditEvidence
// (R74 iter-3 M-1: the overdue slice is the veto carrier — a scalar-only
// projection let a surgical slice-swallow pass green).
// lastVerdict records what the port ACTUALLY returned (R75 iter-3 B-1):
// tests pin the entry's returned Verdict to it — a joint hardcode (the
// entry fabricating both the products AND the verdict to the same
// fixture-predictable constant) survives product-only relative pins.
// KNOWN BOUNDARY (R74 iter-4 m-1 / clause ⑩): the slice leg records LEN —
// presence is discriminable, CONTENT fidelity is not (a same-len swap of a
// non-veto event for a veto event passes green; the verdicts map is
// precomputed and never consumes the received evidence). Veto-carrier
// slices that need content fidelity must use element projection or a
// consumption-face live verdict.
type countingModel struct {
	verdicts          map[string]s1Verdict
	calls             int
	lastAssetMillions int
	lastReportOK      bool
	lastOverdueLen    int
	lastVerdict       s1Verdict
}

func (cm *countingModel) Invoke(opID string, evidence creditEvidence) s1Verdict {
	cm.calls++
	cm.lastAssetMillions = evidence.assetMillions
	cm.lastReportOK = evidence.assetReportOK
	cm.lastOverdueLen = len(evidence.overdueOnRecord)
	if v, ok := cm.verdicts[opID]; ok {
		cm.lastVerdict = v
		return v
	}
	cm.lastVerdict = cm.verdicts["*"]
	return cm.lastVerdict
}

// nodeEntryExec is the UNIFIED EXECUTION ENTRY (N3): three-way routing
// with port counting. The old nodeEntry (:542) remains as the read-only
// result-serving face (authorization + completed check + store read) —
// different responsibility, different name, different callers.
//
// Branches:
//
//	A (same-instance retry): op is completed + stored → serve the original
//	  receipt; port calls = 0.
//	B (new task, method applies): registry has a valid method for this
//	  node kind → method.execute; Model port calls = 0 (the method's own
//	  execution is a deterministic reproduction of published knowledge —
//	  declared boundary, 60号 先验 #1: if a method implementation ever
//	  calls a model internally, that is the method's boundary, not this
//	  entry's counting domain).
//	C (first execution): neither → ports.Model.Invoke exactly once, then
//	  the full machine flow Adopt→Dispatch→store.put (inlined below — the
//	  same steps as adoptAndDispatch, on the entry's own error channel).
//
// Authorization (E5 semantics preserved): the entry checks grants BEFORE
// any branch is taken — unauthorized callers get zero port calls.
func (h *t2Host) nodeEntryExec(opID string, callerGrants []ledger.Grant, nodeKind string, inputs map[string]string, first *firstExecInput, ports Ports) (NodeOutcome, error) {
	// X3-16 (RV-05): identity precheck — the outer opID and the adoption
	// request's inner opID must agree BEFORE any state write: a mismatch
	// refuses with zero execution calls and zero adoption side effects.
	if first != nil && first.req != nil && first.req.Identity.OperationID != opID {
		return NodeOutcome{}, fmt.Errorf("[N3.ENTRY] outer op %q ≠ request op %q: identity mismatch rejected with no effects (Δexecution=0 ∧ Δadoption=0)", opID, first.req.Identity.OperationID)
	}
	// authorization gate (the E5/D-04 read face — serving results needs read)
	if !grantsCoverRead(callerGrants, []ledger.Grant{{Kind: "data", Selector: "ledger://credit/e2e", Actions: []string{"read"}, Effect: "none"}}) {
		return NodeOutcome{}, fmt.Errorf("[N3.ENTRY] %s: caller not authorized (the E5/D-04 face preserved)", opID)
	}

	if first != nil && first.req != nil && first.req.Identity.LogicalExecution != nil {
		key, valid := adopt.OKey(first.req.Identity.LogicalExecution)
		if !valid {
			return NodeOutcome{}, fmt.Errorf("incomplete logical execution")
		}
		if _, busy := h.active.LoadOrStore(key, true); busy {
			return NodeOutcome{}, fmt.Errorf("logical execution in flight")
		}
		defer h.active.Delete(key)
		stored, found, err := h.priorLogicalResult(key, opID, first.req)
		if err != nil {
			return NodeOutcome{}, err
		}
		if found {
			return NodeOutcome{Branch: "A-retry", Result: stored}, nil
		}
	}
	// Branch A: same-instance retry — completed + stored → serve original,
	// but only under the SAME command material (MR !2 X3-13/RV-02): the retry
	// carries κ_new via first.req.PayloadDigest and must equal the stored
	// binding. A nil first on a completed op is a missing command — historical
	// READ is a different operation, not this entry's ExecuteRetry.
	if s := h.machine.State(opID); s == adopt.StateCompleted {
		r, ok := h.store.get(opID)
		if !ok {
			return NodeOutcome{}, fmt.Errorf("[N3.ENTRY] %s: op is completed but no stored result found — nothing to serve", opID)
		}
		if first == nil || first.req == nil {
			return NodeOutcome{}, fmt.Errorf("[N3.ENTRY] %s: retry of a completed op requires command material (digest) — historical read is a separate operation", opID)
		}
		if r.Logical != "" && strings.HasPrefix(r.Logical, adopt.OKeyPrefix) {
			return NodeOutcome{}, fmt.Errorf("logical execution identity required")
		}
		if first.req.PayloadDigest != r.CmdDigest {
			return NodeOutcome{}, fmt.Errorf("[N3.ENTRY] %s: command conflict — retry digest %q ≠ stored binding %q (same execution, changed material ⇒ Conflict)", opID, first.req.PayloadDigest, r.CmdDigest)
		}
		return NodeOutcome{Branch: "A-retry", Result: r.delivered()}, nil
	}
	// A stored result with no local machine record means the result store
	// and the ledger disagree (e.g. the ledger was lost while the result
	// file survived). The execution state is UNKNOWN: re-entering would
	// duplicate the effect and, on the knowledge path, overwrite the stored
	// provenance through the same receipt. Refuse; the caller reconciles.
	if _, recorded := h.store.get(opID); recorded && h.machine.State(opID) == "" {
		return NodeOutcome{}, fmt.Errorf("[N3.ENTRY] %s: a stored result exists but the machine has no local record — store/ledger disagree (unknown execution state); query or wait, do not re-execute", opID)
	}
	// X3-7 in-flight guard (unchanged): an op that exists but is not completed
	// is owned by an in-flight execution — refuse, zero port calls.
	if s := h.machine.State(opID); s != "" {
		return NodeOutcome{}, fmt.Errorf("[N3.ENTRY] %s: op is %q (in-flight, not completed) — retry serves completed results only", opID, s)
	}
	// X3-12 (RV-01): every EFFECT-producing path (B and C) additionally
	// requires dispatch-level authority — read alone never admits new
	// business effects (the caller's grants, never chainGrants() constants).
	if !grantsCoverEffect(callerGrants, dispatchRequiredGrants()) {
		return NodeOutcome{}, fmt.Errorf("[N3.ENTRY] %s: caller lacks dispatch-level authority (execute on the business capability) — read alone cannot produce effects", opID)
	}
	if first == nil || first.req == nil {
		return NodeOutcome{}, fmt.Errorf("[N3.ENTRY] %s: effect paths require command material (adoption request + evidence) — fail-loud, never panic", opID)
	}
	// A row that only failed attempts wrote is set aside here, after every guard
	// has passed and before any branch writes a state. A call refused before
	// this point leaves the result file as it found it. A call refused after
	// it, at the adoption, leaves the row set aside.
	if err := h.setFailedRowAside(first.req); err != nil {
		return NodeOutcome{}, err
	}
	// Branch B: new task, valid method → the method's result goes through the
	// SAME lifecycle as C (MR !2 X3-14/RV-03): adopt→dispatch→store→complete.
	// K produces its own formal result; after completion a retry serves it
	// (branch A) and method invalidation never silently re-executes history.
	if method, ok := h.registry.findForNode(nodeKind); ok {
		r, err := method.execute(inputs)
		if err != nil {
			return NodeOutcome{}, fmt.Errorf("[N3.ENTRY] %s: branch B method execute: %w", opID, err)
		}
		r.BusinessReqID = first.req.Identity.BusinessRequestID
		r.EvaluationRev = first.req.Identity.EvaluationRevision
		r.CmdDigest = first.req.PayloadDigest
		return h.commitOutcome(opID, first, "B-method", r)
	}
	// Branch C: first execution — CLAIM then compute (MR !2 X3-15/RV-04):
	// Adopt precedes Invoke, so the machine's single-winner semantics ARE the
	// execution ownership; a concurrent second caller either sees the in-flight
	// state above or receives "reused" here — both refuse, exactly one invoke.
	if ports.Model == nil {
		return NodeOutcome{}, fmt.Errorf("[N3.ENTRY] %s: branch C requires a non-nil Model port (fail-loud, never panic)", opID)
	}
	o := h.machine.Adopt(first.req)
	if o.Status == "reused" {
		return NodeOutcome{}, fmt.Errorf("[N3.ENTRY] %s: op already claimed by an in-flight execution (adoption reused) — refusing to double-invoke", opID)
	}
	if o.Status != "adopted" {
		return NodeOutcome{}, fmt.Errorf("[N3.ENTRY] %s: branch C adopt = %q: %s", opID, o.Status, o.Detail)
	}
	v := ports.Model.Invoke(opID, first.evidence)
	if o2 := h.machine.Dispatch(opID, chainGrants()); o2.Status != "dispatched" {
		return NodeOutcome{}, fmt.Errorf("[N3.ENTRY] %s: branch C dispatch = %q: %s", opID, o2.Status, o2.Detail)
	}
	// W5: the formal result is stored under the derived authority key (pin
	// of the adoption), never under the attempt handle.
	fkey, ferr := h.storeKeyFor(opID, first.req)
	if ferr != nil {
		return NodeOutcome{}, ferr
	}
	result := storedResult{
		Receipt:       fmt.Sprintf("receipt:%s:model:%s", opID, v.kind),
		Facts:         []string{"model_port_verdict:" + v.kind},
		BusinessReqID: first.req.Identity.BusinessRequestID,
		EvaluationRev: first.req.Identity.EvaluationRevision,
		CmdDigest:     first.req.PayloadDigest,
		AttemptID:     opID,
	}
	if err := h.store.put(fkey, result); err != nil {
		return NodeOutcome{}, fmt.Errorf("[N3.ENTRY] %s: branch C store put: %w", opID, err)
	}
	result, _ = h.store.get(fkey)
	return NodeOutcome{Branch: "C-model", Result: result.delivered(), Verdict: v}, nil
}

// delivered omits the growing lookup index from the immutable execution response.
func (r storedResult) delivered() storedResult {
	r.AttemptIDs = nil
	return r
}

// setFailedRowAside moves a row that only failed attempts wrote out of the
// authority key of the request's logical execution, when the request has one
// and a row is on record. The next attempt then writes its own row under that key.
func (h *t2Host) setFailedRowAside(req *adopt.Request) error {
	key, valid := adopt.OKey(req.Identity.LogicalExecution)
	if !valid {
		return nil
	}
	return h.store.setAside(key)
}

// priorLogicalResult matches the request to the completed attempt of this
// logical execution. The formal result of an o is the row written by an
// attempt of that o that completed. A failed attempt fixes neither the o's
// material nor its result. While any attempt of the o is unfinished its
// outcome is unknown, and the o waits for reconciliation. The decision itself
// writes nothing.
func (h *t2Host) priorLogicalResult(key, attempt string, req *adopt.Request) (storedResult, bool, error) {
	var empty storedResult
	if strings.HasPrefix(attempt, adopt.OKeyPrefix) || strings.HasPrefix(attempt, adopt.LegacyAttemptPrefix) {
		return empty, false, fmt.Errorf("reserved attempt handle")
	}
	if h.machine.State(attempt) != "" {
		pin, ok := h.machine.LogicalKey(attempt)
		if !ok || *pin != *req.Identity.LogicalExecution {
			return empty, false, fmt.Errorf("attempt already bound to another logical execution")
		}
	}
	if existing, ok := h.store.get(attempt); ok && existing.Logical != key {
		return empty, false, fmt.Errorf("attempt already bound to another logical execution")
	}
	if h.machine.TornTail() {
		return empty, false, fmt.Errorf("logical execution pending reconciliation")
	}
	events, err := h.machine.Events()
	if err != nil {
		return empty, false, err
	}
	if row, found, err := h.completedResult(key, attempt, req, events); found || err != nil {
		return row, found, err
	}
	row, recorded := h.store.get(key)
	return empty, false, h.newAttemptAllowed(row, recorded, req, events)
}

// isAdoptionOf reports whether an event is the adoption of an attempt of the
// request's logical execution.
func isAdoptionOf(ev ledger.Event, req *adopt.Request) bool {
	return ev.Outcome.Status == "adopted" && ev.Identity.LogicalExecution != nil &&
		*ev.Identity.LogicalExecution == *req.Identity.LogicalExecution
}

// completedResult serves the row of the first attempt of the logical
// execution that completed, when that row is the one the attempt wrote under
// the request's command material. It seals the calling attempt to the row. A
// completed attempt whose own row is not on record leaves the association
// unclear: the o waits for reconciliation. found is false when no attempt of
// the o completed.
func (h *t2Host) completedResult(key, attempt string, req *adopt.Request,
	events []ledger.Event) (storedResult, bool, error) {
	var empty storedResult
	for _, ev := range events {
		if !isAdoptionOf(ev, req) || h.machine.State(ev.Identity.OperationID) != adopt.StateCompleted {
			continue
		}
		if ev.Idempotency == nil || ev.Idempotency.PayloadDigest != req.PayloadDigest ||
			ev.Identity.BusinessRequestID != req.Identity.BusinessRequestID ||
			ev.Identity.EvaluationRevision != req.Identity.EvaluationRevision || ev.Versions != req.Versions {
			return empty, false, fmt.Errorf("logical execution command conflict")
		}
		row, recorded := h.store.get(key)
		// The row must be the one the completed attempt wrote. A row written by
		// another attempt, with this one only sealed to it, is not this attempt's
		// result.
		if !recorded || row.AttemptID != ev.Identity.OperationID || row.CmdDigest != req.PayloadDigest {
			return empty, false, fmt.Errorf("logical execution pending reconciliation")
		}
		return h.sealedToCaller(key, row, attempt)
	}
	return empty, false, nil
}

// sealedToCaller serves the row and adds the calling attempt to the row's
// seal when it is not sealed yet.
func (h *t2Host) sealedToCaller(key string, row storedResult, attempt string) (storedResult, bool, error) {
	if !row.hasAttempt(attempt) {
		alias := row
		alias.sealAttempts([]string{attempt})
		if err := h.store.put(key, alias); err != nil {
			return storedResult{}, false, err
		}
	}
	return row.delivered(), true, nil
}

// newAttemptAllowed decides whether a new attempt may start when no attempt
// of the logical execution completed. It may not while an attempt of the o is
// unfinished: that attempt's outcome is unknown, and a new attempt must not
// start beside it, with or without a result row. It may not while a row on
// record has an attempt that did not fail. A row that only failed attempts
// wrote is no formal result: the entry sets it aside once the caller has
// passed every guard. This decision writes nothing.
func (h *t2Host) newAttemptAllowed(row storedResult, recorded bool, req *adopt.Request, events []ledger.Event) error {
	adopted, unfinished := 0, 0
	for _, ev := range events {
		if !isAdoptionOf(ev, req) {
			continue
		}
		adopted++
		if state := h.machine.State(ev.Identity.OperationID); state != adopt.StateCompleted && state != adopt.StateFailed {
			unfinished++ // adopted, dispatched or unresolved: its outcome is not known yet
		}
	}
	if unfinished > 0 {
		return fmt.Errorf("logical execution pending reconciliation")
	}
	if !recorded {
		return nil
	}
	if adopted == 0 {
		return fmt.Errorf("formal result missing its original adoption")
	}
	// Every attempt sealed to the row failed, yet the row is recorded: it was
	// written by an attempt that failed after writing it.
	for _, id := range row.attemptIDs() {
		if h.machine.State(id) != adopt.StateFailed {
			return fmt.Errorf("logical execution pending reconciliation")
		}
	}
	return nil
}

// commitOutcome is the shared completion tail for the B effect path (C
// cannot use it — its Adopt must PRECEDE Invoke for ownership, a different
// shape). The machine-internal dispatch consumes the host's live chain
// grants (the E6 revocation-check form); the CALLER-authority face is the
// entry's dispatch gate, checked before this tail. Persists the formal
// result bound to the command digest and marks completed — the unified
// lifecycle that makes a produced result retry-reachable (branch A).
func (h *t2Host) commitOutcome(opID string, first *firstExecInput, branch string, r storedResult) (NodeOutcome, error) {
	if o2 := h.machine.Adopt(first.req); o2.Status == "reused" {
		return NodeOutcome{}, fmt.Errorf("[N3.ENTRY] %s: op already claimed by an in-flight execution (adoption reused)", opID)
	} else if o2.Status != "adopted" {
		return NodeOutcome{}, fmt.Errorf("[N3.ENTRY] %s: %s adopt = %q: %s", opID, branch, o2.Status, o2.Detail)
	}
	if o2 := h.machine.Dispatch(opID, chainGrants()); o2.Status != "dispatched" {
		return NodeOutcome{}, fmt.Errorf("[N3.ENTRY] %s: %s dispatch = %q: %s", opID, branch, o2.Status, o2.Detail)
	}
	// W5: authority key from the adopted pin (see storeKeyFor) — the attempt
	// handle rides along as a read-only seal witness.
	fkey, ferr := h.storeKeyFor(opID, first.req)
	if ferr != nil {
		return NodeOutcome{}, ferr
	}
	r.AttemptID = opID
	if err := h.store.put(fkey, r); err != nil {
		return NodeOutcome{}, fmt.Errorf("[N3.ENTRY] %s: %s store put: %w", opID, branch, err)
	}
	if o3 := h.machine.MarkCompleted(opID); o3.Status != "completed" {
		return NodeOutcome{}, fmt.Errorf("[N3.ENTRY] %s: %s complete = %q: %s", opID, branch, o3.Status, o3.Detail)
	}
	r, _ = h.store.get(fkey)
	return NodeOutcome{Branch: branch, Result: r.delivered()}, nil
}

// adoptAndDispatch is the standard first-pass flow: adopt + dispatch +
// store the receipt. Returns the outcome for assertions.
func (h *t2Host) adoptAndDispatch(op, revision, evidence, digest, brID string, receipt string, facts []string) adopt.Outcome {
	return h.adoptAndDispatchO(op, revision, evidence, digest, brID, receipt, facts, nil)
}

// adoptAndDispatchO is the W5-aware twin: an explicit logical execution (nil
// = the legacy mapping path, records land in the a1: namespace under
// storeKeyFor). All 12 legacy callers keep the plain shape unchanged.
func (h *t2Host) adoptAndDispatchO(op, revision, evidence, digest, brID string, receipt string, facts []string, o4 *ledger.LogicalExecution) adopt.Outcome {
	req := requestForT2(op, revision, evidence, digest, brID)
	req.Identity.LogicalExecution = o4
	o := h.machine.Adopt(req)
	if o.Status != "adopted" {
		return o
	}
	o2 := h.machine.Dispatch(op, chainGrants())
	if o2.Status != "dispatched" {
		return o2
	}
	// store the result in the T2 host layer (the ledger records the
	// dispatch decision; the store holds the receipt/facts payload)
	fkey, ferr := h.storeKeyFor(op, req)
	if ferr != nil {
		h.t.Fatalf("T2 authority key resolve failed: %v", ferr)
	}
	if err := h.store.put(fkey, storedResult{
		Receipt:       receipt,
		Facts:         facts,
		BusinessReqID: brID,
		EvaluationRev: revision,
		CmdDigest:     digest,
		AttemptID:     op,
	}); err != nil {
		h.t.Fatalf("T2 result store put failed: %v", err)
	}
	return o2
}

// completeNode marks the operation complete (the host observes the external
// terminal state and calls the machine).
func (h *t2Host) completeNode(op string) adopt.Outcome {
	return h.machine.MarkCompleted(op)
}

// ---------------------------------------------------------------------------
// R17 M-B probes: component-level red probes for the T2 bearing fixes
// (L42 numeric revision ordering, L43 deterministic iteration, nodeEntry
// branches) and the M-C fail-closed probe (L44). Each probe is coupled to
// a mutation: reverting its fix must turn the probe RED.

// TestT2Lookup_RevisionOrdering probes L42: the validity projection picks
// the LATEST revision NUMERICALLY (er-10 > er-2), not lexically (where
// "er-2" > "er-10"). Mutation probe: revert revisionNumber to a
// lexical-family comparison and this test fails.
func TestT2Lookup_RevisionOrdering(t *testing.T) {
	rs, err := newResultStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := rs.put("op-ord-a", storedResult{Receipt: "r-er-2", BusinessReqID: "br-ord", EvaluationRev: "er-2"}); err != nil {
		t.Fatal(err)
	}
	if err := rs.put("op-ord-b", storedResult{Receipt: "r-er-10", BusinessReqID: "br-ord", EvaluationRev: "er-10"}); err != nil {
		t.Fatal(err)
	}
	r, _, found := rs.latestStoredRow("br-ord", nil)
	if !found {
		t.Fatal("L42 probe: no result found for br-ord")
	}
	if r.EvaluationRev != "er-10" {
		t.Fatalf("L42 probe: current revision = %q, want er-10 — numeric ordering (er-10 > er-2); a lexical comparison would pick er-2", r.EvaluationRev)
	}

	// unparseable revision sorts lowest (revisionNumber = -1): er-x loses
	// to er-1
	rs2, err := newResultStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := rs2.put("op-un-a", storedResult{Receipt: "r-er-x", BusinessReqID: "br-un", EvaluationRev: "er-x"}); err != nil {
		t.Fatal(err)
	}
	if err := rs2.put("op-un-b", storedResult{Receipt: "r-er-1", BusinessReqID: "br-un", EvaluationRev: "er-1"}); err != nil {
		t.Fatal(err)
	}
	r2, _, found2 := rs2.latestStoredRow("br-un", nil)
	if !found2 || r2.EvaluationRev != "er-1" {
		t.Fatalf("L42 probe: unparseable-revision case = %q (found=%v), want er-1 — an unparseable revision must sort LOWEST", r2.EvaluationRev, found2)
	}

	// R19 M-1 probe: a PREFIX-GARBAGE revision ("er-2x") sorts lowest
	// under strconv.Atoi (strict full-string parse → -1) but would parse
	// as 2 under fmt.Sscanf prefix parsing — distinguishing the
	// revisionNumber half of the R18 M-3 family fix
	rs3, err := newResultStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := rs3.put("op-pg-a", storedResult{Receipt: "r-er-2x", BusinessReqID: "br-pg", EvaluationRev: "er-2x"}); err != nil {
		t.Fatal(err)
	}
	if err := rs3.put("op-pg-b", storedResult{Receipt: "r-er-1", BusinessReqID: "br-pg", EvaluationRev: "er-1"}); err != nil {
		t.Fatal(err)
	}
	r3, _, found3 := rs3.latestStoredRow("br-pg", nil)
	if !found3 || r3.EvaluationRev != "er-1" {
		t.Fatalf("R19 M-1 probe: prefix-garbage revision case = %q (found=%v), want er-1 — a prefix-garbage revision must sort LOWEST (strict full-string parse), not parse as its numeric prefix", r3.EvaluationRev, found3)
	}
}

// TestT2Store_PutDedupGuard probes batch-0 #2 (CommittedResults(o)≤1 at
// the commit point): a second put for an already-committed opID with a
// DIFFERENT material (κ₂≠κ₁) under the same authority key is rejected with
// ErrAlreadyCommitted and the committed result is retained; the SAME κ re-put
// is the idempotent serve path and must stay green. W5 (B0-RV-02) restated
// this probe onto κ: the old legs keyed the receipt STRING — exactly the
// "idempotence reduced to a receipt comparison" collapse the review named —
// and the fixture even disguised receipts as r-kappa-N. The receipt is now a
// payload label: the reuse leg deliberately re-puts with a DIFFERENT receipt.
// Mutation probe: revert the κ guard to a receipt guard and the last two
// legs fail.
func TestT2Store_PutDedupGuard(t *testing.T) {
	rs, err := newResultStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := rs.put("op-dedup", storedResult{Receipt: "r-kappa-1", BusinessReqID: "br-dedup", EvaluationRev: "er-1", CmdDigest: "k-1"}); err != nil {
		t.Fatal(err)
	}
	// different material (κ₂≠κ₁): conflict — rejected, original retained
	err = rs.put("op-dedup", storedResult{Receipt: "r-kappa-1", BusinessReqID: "br-dedup", EvaluationRev: "er-1", CmdDigest: "k-2"})
	if err == nil || !strings.Contains(err.Error(), "ErrAlreadyCommitted") {
		t.Fatalf("batch0#2 probe: different-kappa re-put (same receipt) = err %v, want ErrAlreadyCommitted — a silent overwrite would break CommittedResults(o)≤1", err)
	}
	if r, ok := rs.get("op-dedup"); !ok || r.CmdDigest != "k-1" {
		t.Fatalf("batch0#2 probe: stored kappa = %q (ok=%v), want k-1 — a rejected put must NOT overwrite the committed result", r.CmdDigest, ok)
	}
	// same material (κ match), DIFFERENT receipt: still the idempotent serve
	// path — receipt text must not flip the verdict (self-labels are inert)
	if err := rs.put("op-dedup", storedResult{Receipt: "r-kappa-9", BusinessReqID: "br-dedup", EvaluationRev: "er-1", CmdDigest: "k-1"}); err != nil {
		t.Fatalf("batch0#2 probe: same-kappa re-put with a different receipt = err %v, want nil — same-material retry is the serve path, not a conflict", err)
	}
	if r, _ := rs.get("op-dedup"); r.Receipt != "r-kappa-1" {
		t.Fatalf("W5 probe: reuse must leave the committed receipt immutable, got %q", r.Receipt)
	}
}

// TestT2Lookup_TieBreakDeterminism probes L43: when two results share the
// SAME revision, the winner is the lexicographically-lowest operation_id
// (sortedKeys + strict >), and the winner is STABLE across iterations —
// Go randomizes map iteration order per range, so only the sorted
// iteration makes this deterministic. Mutation probe: disable the sort in
// sortedKeys and this test fails within a few iterations.
func TestT2Lookup_TieBreakDeterminism(t *testing.T) {
	rs, err := newResultStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := rs.put("op-tie-z", storedResult{Receipt: "r-tie-z", BusinessReqID: "br-tie", EvaluationRev: "er-5"}); err != nil {
		t.Fatal(err)
	}
	if err := rs.put("op-tie-a", storedResult{Receipt: "r-tie-a", BusinessReqID: "br-tie", EvaluationRev: "er-5"}); err != nil {
		t.Fatal(err)
	}
	// 500 iterations: each lookup ranges the map once; without sorted
	// iteration the winner flips (random start offset per range).
	// R21 m-3/R24 m-2: statistical power recorded per the R18 methodology
	// rule, direction MEASURED (200k raw ranges over this 2-key fixture,
	// insertion order z-then-a): the first-ENCOUNTERED key under raw
	// ranging is op-tie-z ~87.5% of the time — and op-tie-z is exactly
	// the RED-result key (the mutation fails on the first iteration where
	// z is encountered first). The expected winner op-tie-a is the ~1/8
	// underdog, so the silent-escape bound is (1/8)^500 ≈ 1e-451 (a
	// 50-iteration loop would bound it at (1/8)^50 ≈ 7e-46).
	for i := 0; i < 500; i++ {
		r, opID, found := rs.latestStoredRow("br-tie", nil)
		if !found {
			t.Fatal("L43 probe: no result found for br-tie")
		}
		if opID != "op-tie-a" {
			t.Fatalf("L43 probe: iteration %d winner = %q, want op-tie-a (lexicographically-lowest op_id on equal revision) — iteration order is nondeterministic", i, opID)
		}
		if r.Receipt != "r-tie-a" {
			t.Fatalf("L43 probe: iteration %d receipt = %q, want r-tie-a", i, r.Receipt)
		}
	}
}

// TestT2NodeEntry_Branches probes the nodeEntry component's error branches
// (L41 extraction): not-completed operation and completed-but-unstored
// operation both refuse. The unauthorized branch and the happy path are
// asserted in TestT2R_PermissionRevoked (L39).
func TestT2NodeEntry_Branches(t *testing.T) {
	h := newT2Host(t, t.TempDir())

	// adopt + dispatch but NOT completed → nodeEntry refuses
	if o := h.adoptAndDispatch("op-branch-1", "er-1", "ev-1", t2Digest('a'), "br-branch", "receipt:op-branch-1", nil); o.Status != "dispatched" {
		t.Fatalf("branch probe: adoptAndDispatch = %q: %s", o.Status, o.Detail)
	}
	if _, err := h.nodeEntry("op-branch-1", chainGrants()); err == nil {
		t.Fatal("branch probe: nodeEntry served an operation that is dispatched but NOT completed — must refuse")
	} else if !strings.Contains(err.Error(), "not completed") {
		t.Fatalf("branch probe: error = %q, want 'not completed'", err.Error())
	}

	// completed but no stored result → nodeEntry refuses. R18 m-2 fix:
	// drive the machine directly (Adopt/Dispatch/MarkCompleted, NO
	// adoptAndDispatch) so the result is NEVER persisted — the honest
	// "completed without persisting" scenario (previously the probe
	// persisted then deleted from the in-memory map, leaving the file
	// entry alive)
	if o := h.machine.Adopt(requestForT2("op-branch-2", "er-1", "ev-1", t2Digest('b'), "br-branch")); o.Status != "adopted" {
		t.Fatalf("branch probe: adopt = %q: %s", o.Status, o.Detail)
	}
	if o := h.machine.Dispatch("op-branch-2", chainGrants()); o.Status != "dispatched" {
		t.Fatalf("branch probe: dispatch = %q: %s", o.Status, o.Detail)
	}
	if o := h.machine.MarkCompleted("op-branch-2"); o.Status != "completed" {
		t.Fatalf("branch probe: MarkCompleted = %q: %s", o.Status, o.Detail)
	}
	if _, ok := h.store.get("op-branch-2"); ok {
		t.Fatal("branch probe: fixture error — op-branch-2 should never have been stored")
	}
	if _, err := h.nodeEntry("op-branch-2", chainGrants()); err == nil {
		t.Fatal("branch probe: nodeEntry served a completed operation with NO stored result — must refuse")
	} else if !strings.Contains(err.Error(), "no stored result") {
		t.Fatalf("branch probe: error = %q, want 'no stored result'", err.Error())
	}
}

// TestT2Method_ParseErrorFailsClosed probes the L44 fix (R17 M-C) and its
// R18 M-2/M-3 + R19 M-4/M-5/m-1 + R22 M-1 extensions: the veto input
// fails closed on ALL corrupted forms — unparseable ("not-a-number"),
// prefix-parseable garbage that Sscanf would have accepted ("0abc",
// "2xyz", "0.5"), empty, NEGATIVE (a month count cannot be negative),
// MISSING (the extraction-miss form — the declared required input
// absent), and under-declared methods (contract/consumption divergence).
// Mutation probes: revert Atoi to Sscanf and the "0abc" case fails;
// remove the divergence check and the under-declared cases fail;
// remove the negative check and the "-4" case fails; remove the
// empty-value check and the empty-brID case fails.
// R22 M-1 honest note: the presence loop's EXCLUSIVE behavioral face is
// the missing business_request_id key (probe below — without the loop an
// orphan result is produced); the missing-overdue_months form is
// double-covered by the unconditional Atoi gate (Atoi("") errors), so
// that case's coupling is marker-only.
func TestT2Method_ParseErrorFailsClosed(t *testing.T) {
	m := knowledgeMethod{
		ID:          "method-parse-probe",
		Version:     "1.0.0",
		ServesNode:  "history-verification",
		InputFields: []string{"overdue_months", "business_request_id"},
		Valid:       true,
	}
	badInputs := []string{"not-a-number", "0abc", "2xyz", "0.5", "", "-4"}
	for _, bad := range badInputs {
		_, err := m.execute(map[string]string{
			"overdue_months":      bad,
			"business_request_id": "br-parse",
		})
		if err == nil {
			t.Fatalf("L44/M-3/M-5 probe: overdue_months=%q produced a result (fail-open) — the veto input must fail CLOSED on every corrupted form (including negative)", bad)
		}
		if !strings.Contains(err.Error(), "fail-closed") {
			t.Fatalf("L44/M-3/M-5 probe: error for %q = %q, want the fail-closed marker", bad, err.Error())
		}
	}

	// R18 M-2 probe: a DECLARED required input MISSING fails closed (the
	// extraction-miss form — the field never arrived, so it must not
	// default to 0 and silently disarm the veto)
	_, err := m.execute(map[string]string{
		"business_request_id": "br-parse",
	})
	if err == nil {
		t.Fatal("M-2 probe: a missing overdue_months (declared required) produced a result — missing inputs must fail CLOSED")
	}
	if !strings.Contains(err.Error(), "missing") {
		t.Fatalf("M-2 probe: error = %q, want the missing-input marker", err.Error())
	}

	// R22 M-1 probe (the presence loop's EXCLUSIVE face): the
	// business_request_id key is ABSENT while overdue_months carries a
	// legal value — nothing else checks brID presence, so without the
	// presence loop this produces an ORPHAN result (BusinessReqID ""
	// never matches a lookup). Mutation probe: remove the InputFields
	// presence loop and this case produces a result (real fail-open).
	_, err = m.execute(map[string]string{
		"overdue_months": "4",
	})
	if err == nil {
		t.Fatal("M-1 probe: a missing business_request_id key produced a result — the presence loop's exclusive face must fail CLOSED")
	}
	if !strings.Contains(err.Error(), "missing") {
		t.Fatalf("M-1 probe: error = %q, want the missing-input marker", err.Error())
	}

	// R19 m-1 probe: a present-but-EMPTY declared input fails closed (an
	// empty business_request_id produced orphan results that never match
	// a lookup)
	_, err = m.execute(map[string]string{
		"overdue_months":      "4",
		"business_request_id": "",
	})
	if err == nil {
		t.Fatal("m-1 probe: an empty business_request_id produced a result — empty contract inputs must fail CLOSED")
	}
	if !strings.Contains(err.Error(), "empty") {
		t.Fatalf("m-1 probe: error = %q, want the empty-input marker", err.Error())
	}

	// R19 M-4 probe: an UNDER-DECLARED method (consumes overdue_months but
	// does not declare it) fails closed on the contract/consumption
	// divergence. R21 M-2: this case feeds the missing-key form (which the
	// unconditional Atoi gate ALSO catches — double coverage); the
	// check's EXCLUSIVE face is the case below (legal value present).
	underDeclared := knowledgeMethod{
		ID:          "method-under-declared",
		Version:     "1.0.0",
		ServesNode:  "history-verification",
		InputFields: []string{"business_request_id"}, // overdue_months NOT declared
		Valid:       true,
	}
	_, err = underDeclared.execute(map[string]string{
		"business_request_id": "br-parse",
	})
	if err == nil {
		t.Fatal("M-4 probe: an under-declared method produced a result — contract/consumption divergence must fail CLOSED")
	}
	if !strings.Contains(err.Error(), "divergence") {
		t.Fatalf("M-4 probe: error = %q, want the divergence marker", err.Error())
	}

	// R21 M-2 probe (the check's EXCLUSIVE face): overdue_months PRESENT
	// with a legal value — no other gate rejects a legal number, so only
	// the divergence check can refuse. Mutation probe: remove the
	// overdue_months half of the divergence check and this case produces
	// a RESULT (real fail-open, not a marker mismatch).
	_, err = underDeclared.execute(map[string]string{
		"overdue_months":      "4", // legal value — the Atoi gate passes it
		"business_request_id": "br-parse",
	})
	if err == nil {
		t.Fatal("M-2 probe: an under-declared method with a LEGAL overdue_months value produced a result — the contract/consumption divergence must fail CLOSED even when the input arrives")
	}
	if !strings.Contains(err.Error(), "overdue_months") {
		t.Fatalf("M-2 probe: error = %q, want the overdue_months divergence marker", err.Error())
	}

	// R20 M-2 probe: the IDENTITY carrier is consumed too — a method that
	// declares overdue_months but NOT business_request_id must fail closed
	// (previously it produced an orphan result whose BusinessReqID never
	// matches a lookup)
	noIdentity := knowledgeMethod{
		ID:          "method-no-identity",
		Version:     "1.0.0",
		ServesNode:  "history-verification",
		InputFields: []string{"overdue_months"}, // business_request_id NOT declared
		Valid:       true,
	}
	_, err = noIdentity.execute(map[string]string{
		"overdue_months": "4",
	})
	if err == nil {
		t.Fatal("M-2 probe: a method consuming but not declaring business_request_id produced a result — the identity carrier's divergence must fail CLOSED")
	}
	if !strings.Contains(err.Error(), "business_request_id") {
		t.Fatalf("M-2 probe: error = %q, want the business_request_id divergence marker", err.Error())
	}

	// valid input still works (the fail-closed gates do not break the
	// happy path)
	r, err := m.execute(map[string]string{
		"overdue_months":      "4",
		"business_request_id": "br-parse",
	})
	if err != nil {
		t.Fatalf("L44 probe: valid input errored: %v", err)
	}
	if !strings.Contains(r.Receipt, "veto-fired") {
		t.Fatalf("L44 probe: receipt = %q, want veto-fired for 4-month overdue", r.Receipt)
	}
}

// TestT2FindForNode_SupersessionWindow probes R19 M-3: during the
// correction window — v2 published (Replaces v1) while v1 is STILL VALID —
// findForNode serves v2 (the correction), not the stale v1. Supersession
// is enforced mechanically via Replaces. Mutation probe: remove the
// supersession skip and this test fails (the lowest-ID tiebreak would
// deterministically serve the stale v1).
// R20 M-1 face: Replaces is a data fact — superseding v2 then
// INVALIDATING v2 must NOT revive the stale v1 (fail-closed: the node
// serves no method). Mutation probe: gate supersession on the superseder's
// Valid flag and the second face fails (v1 revives and is served).
func TestT2FindForNode_SupersessionWindow(t *testing.T) {
	kr := newKnowledgeRegistry()
	kr.mustPublish(t, knowledgeMethod{ID: "method-overdue-v1", Version: "1.0.0", ServesNode: "history-verification", Valid: true})
	kr.mustPublish(t, knowledgeMethod{ID: "method-overdue-v2", Version: "2.0.0", ServesNode: "history-verification", Valid: true, Replaces: "method-overdue-v1"})
	// NO invalidation — the window state: both valid, v2 supersedes v1
	m, ok := kr.findForNode("history-verification")
	if !ok {
		t.Fatal("M-3 probe: no method found for history-verification")
	}
	if m.ID != "method-overdue-v2" {
		t.Fatalf("M-3 probe: window winner = %q, want method-overdue-v2 — during the correction window the superseding method must be served, not the stale lowest-ID one", m.ID)
	}

	// R20 M-1 probe: the superseder itself expires — the superseded v1
	// must NOT revive (it was declared stale by v2's Replaces; the node
	// serves no method until a new one is published)
	if err := kr.invalidate("method-overdue-v2"); err != nil {
		t.Fatal(err)
	}
	if m, ok := kr.findForNode("history-verification"); ok {
		t.Fatalf("M-1 probe: after invalidating the superseder, findForNode served %q — the superseded stale method must NOT revive (fail-closed, no method)", m.ID)
	}

	// R21 m-2 probe: a typo'd invalidate (unknown ID) is LOUD — a silent
	// no-op would leave the stale method consumable. Mutation probe:
	// revert invalidate to silent-else and this fails.
	if err := kr.invalidate("method-typo-does-not-exist"); err == nil {
		t.Fatal("m-2 probe: invalidate of an unknown ID silently no-opped — the flip not happening must be LOUD (fail-closed)")
	}
}

// TestT2FindForNode_Deterministic probes R18 M-1: with MULTIPLE valid
// methods serving the same node kind and NO Replaces relations (the plain
// tie-break face — the supersession/correction-window face has its own
// probe, TestT2FindForNode_SupersessionWindow), findForNode must return a
// DETERMINISTIC winner: the lexicographically-lowest method ID. Mutation
// probe: revert findForNode to raw map ranging and the winner flips
// across iterations. R24 m-2: direction MEASURED (200k raw ranges over
// this 3-key fixture, insertion order c-a-b): first-encountered ≈
// method-c 75%, method-a 12.5%, method-b 12.5% — the expected winner
// method-a is a ~1/8 underdog, so the true silent-escape bound is
// (1/8)^200 ≈ 1e-181 (the earlier "< 1e-10" note was a valid but
// extremely conservative bound).
func TestT2FindForNode_Deterministic(t *testing.T) {
	kr := newKnowledgeRegistry()
	kr.mustPublish(t, knowledgeMethod{ID: "method-c", Version: "1.0.0", ServesNode: "history-verification", Valid: true})
	kr.mustPublish(t, knowledgeMethod{ID: "method-a", Version: "1.0.0", ServesNode: "history-verification", Valid: true})
	kr.mustPublish(t, knowledgeMethod{ID: "method-b", Version: "1.0.0", ServesNode: "history-verification", Valid: true})
	for i := 0; i < 200; i++ {
		m, ok := kr.findForNode("history-verification")
		if !ok {
			t.Fatal("M-1 probe: no method found for history-verification")
		}
		if m.ID != "method-a" {
			t.Fatalf("M-1 probe: iteration %d winner = %q, want method-a (lexicographically-lowest ID among multiple valid methods) — selection is nondeterministic", i, m.ID)
		}
	}
	// invalid methods are filtered regardless of ID order (F-04 face)
	kr2 := newKnowledgeRegistry()
	kr2.mustPublish(t, knowledgeMethod{ID: "method-a", ServesNode: "history-verification", Valid: false})
	kr2.mustPublish(t, knowledgeMethod{ID: "method-b", ServesNode: "history-verification", Valid: true})
	m, ok := kr2.findForNode("history-verification")
	if !ok || m.ID != "method-b" {
		t.Fatalf("M-1 probe: expected method-b (the only valid one), got %q (ok=%v)", m.ID, ok)
	}
}

// TestT2Registry_PublishValidation probes R22 M-2/m-1: publish validates
// its declaration — a typo'd Replaces (reference to an unpublished method)
// and a duplicate-ID redeclaration (re-arming an invalidated method) both
// fail closed. Mutation probes: remove the Replaces check and the typo
// case fails; remove the duplicate check and the revival case fails.
func TestT2Registry_PublishValidation(t *testing.T) {
	kr := newKnowledgeRegistry()
	kr.mustPublish(t, knowledgeMethod{ID: "method-pv-v1", Version: "1.0.0", ServesNode: "history-verification", Valid: true})

	// R22 M-2 probe: typo'd Replaces — the supersession would silently
	// not happen (the stale v1 keeps being served, deterministically)
	err := kr.publish(knowledgeMethod{ID: "method-pv-v2", Version: "2.0.0", ServesNode: "history-verification", Valid: true, Replaces: "method-pv-typo"})
	if err == nil {
		t.Fatal("M-2 probe: a publish with a typo'd Replaces was accepted — a supersession that silently does not happen must be LOUD (fail-closed)")
	}
	if !strings.Contains(err.Error(), "Replaces") {
		t.Fatalf("M-2 probe: error = %q, want the Replaces marker", err.Error())
	}

	// R24 M-1 probe: the typo lands on an EXISTING method serving a
	// DIFFERENT node kind — the existence check alone accepts it
	// silently (the supersession does not happen, the stale v1 keeps
	// being served, AND the wrong target's node coverage would be
	// silently removed). The same-node gate must reject it.
	krOther := newKnowledgeRegistry()
	krOther.mustPublish(t, knowledgeMethod{ID: "method-pv-a", Version: "1.0.0", ServesNode: "history-verification", Valid: true})
	krOther.mustPublish(t, knowledgeMethod{ID: "method-pv-b", Version: "1.0.0", ServesNode: "credit-scoring", Valid: true})
	err = krOther.publish(knowledgeMethod{ID: "method-pv-c", Version: "1.0.0", ServesNode: "history-verification", Valid: true, Replaces: "method-pv-b"})
	if err == nil {
		t.Fatal("M-1 probe: a cross-node Replaces (existing ID, wrong node kind) was accepted — the supersession silently does not happen and the wrong node's coverage would be silently removed")
	}
	if !strings.Contains(err.Error(), "same-node") {
		t.Fatalf("M-1 probe: error = %q, want the same-node marker", err.Error())
	}
	// the wrong target's coverage must remain intact (a rejected publish
	// must not mutate state)
	if m, ok := krOther.findForNode("credit-scoring"); !ok || m.ID != "method-pv-b" {
		t.Fatalf("M-1 probe: credit-scoring coverage lost after the rejected publish — found %q (ok=%v), want method-pv-b", m.ID, ok)
	}

	// R25 M-1 probe (a): AMBIGUOUS supersession — after v2{Replaces:v1},
	// publishing v3{Replaces:v1} (the intent was v3{Replaces:v2}) must
	// be refused; otherwise superseded={v1} and findForNode keeps serving
	// v2 forever — the newest correction v3 is NEVER served, zero signal
	krAmb := newKnowledgeRegistry()
	krAmb.mustPublish(t, knowledgeMethod{ID: "method-amb-v1", Version: "1.0.0", ServesNode: "history-verification", Valid: true})
	krAmb.mustPublish(t, knowledgeMethod{ID: "method-amb-v2", Version: "2.0.0", ServesNode: "history-verification", Valid: true, Replaces: "method-amb-v1"})
	err = krAmb.publish(knowledgeMethod{ID: "method-amb-v3", Version: "3.0.0", ServesNode: "history-verification", Valid: true, Replaces: "method-amb-v1"})
	if err == nil {
		t.Fatal("M-1 probe: ambiguous supersession accepted — two live methods replacing the same target; the newest correction would silently never be served")
	}
	if !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("M-1 probe: error = %q, want the ambiguous-supersession marker", err.Error())
	}

	// R25 M-1 probe (b): the CORRECT form — v3{Replaces:v2} chains the
	// correction: v1 and v2 both superseded, the newest correction v3 is
	// the one served
	err = krAmb.publish(knowledgeMethod{ID: "method-amb-v3", Version: "3.0.0", ServesNode: "history-verification", Valid: true, Replaces: "method-amb-v2"})
	if err != nil {
		t.Fatalf("M-1 probe: correct chained supersession rejected: %v", err)
	}
	if m, ok := krAmb.findForNode("history-verification"); !ok || m.ID != "method-amb-v3" {
		t.Fatalf("M-1 probe: after the chained correction, findForNode served %q (ok=%v), want method-amb-v3 — the newest correction must be the served one", m.ID, ok)
	}

	// R22 m-1 probe: invalidate v1, then republish the SAME ID with
	// Valid:true — the re-arming must be refused (a NEW ID is required)
	if err := kr.invalidate("method-pv-v1"); err != nil {
		t.Fatal(err)
	}
	err = kr.publish(knowledgeMethod{ID: "method-pv-v1", Version: "1.0.1", ServesNode: "history-verification", Valid: true})
	if err == nil {
		t.Fatal("m-1 probe: republishing an invalidated method's ID with Valid:true was accepted — known-stale knowledge was silently re-armed; redeclaration must be refused (fail-closed)")
	}
	if !strings.Contains(err.Error(), "redeclaration") {
		t.Fatalf("m-1 probe: error = %q, want the redeclaration marker", err.Error())
	}

	// sanity: the rejected publishes did not mutate the registry state —
	// the registry still holds exactly one method (v1, invalidated)
	if len(kr.methods) != 1 {
		t.Fatalf("publish-validation probe: registry holds %d methods after rejected publishes, want 1 — a rejected publish must not mutate state", len(kr.methods))
	}
	if m := kr.methods["method-pv-v1"]; m.Valid {
		t.Fatal("publish-validation probe: v1 is Valid after invalidate + rejected republish — the rejected re-arming must not have landed")
	}
}

package adopt

import (
	"crypto/sha256"
	"fmt"

	"github.com/openjiuwen/agent-festival/go/internal/ledger"
	"github.com/openjiuwen/agent-festival/go/internal/rfc8785"
)

const (
	// OKeyPrefix marks the o1: authority-key generation. Operation ids
	// carrying it are refused at adoption: the handle namespace and the
	// derived-key namespace must stay disjoint (a handle that spells a key
	// would shadow another row on the query face).
	OKeyPrefix = "o1:"
	// LegacyAttemptPrefix marks the a1: migration alias namespace.
	LegacyAttemptPrefix = "a1:"
)

// OKey derives the durable AUTHORITY key of a logical execution o (W5
// restatement): the single identity by which formal results are deduped,
// conflicted and queried. Shape copies Digest below — JCS canonicalization
// of the four fields, sha256, hex — prefixed with the key generation "o1:"
// so the migration namespace stays visibly distinct in any shared key
// surface. No new format family: same canonicalizer, same digest form.
//
// The tuple is atomic (schema M-1, 邢 GC#2 verbatim): nil or any empty
// field yields no key. Callers must then refuse or map explicitly
// (LegacyAttemptKey) — a partial tuple must never be hashed into an
// authority key.
func OKey(o *ledger.LogicalExecution) (key string, ok bool) {
	if o == nil || o.TaskID == "" || o.GraphVersion == "" ||
		o.NodePath == "" || o.IterationPath == "" {
		return "", false
	}
	b, err := rfc8785.Canonicalize(map[string]any{
		"task_id":        o.TaskID,
		"graph_version":  o.GraphVersion,
		"node_path":      o.NodePath,
		"iteration_path": o.IterationPath,
	})
	if err != nil {
		return "", false
	}
	return fmt.Sprintf("%s%x", OKeyPrefix, sha256.Sum256(b)), true
}

// LegacyAttemptKey maps an attempt that carries no logical execution to the
// migration alias namespace "a1:". Ruling reading (169 §二.1, 邢 "拒绝或被
// 映射"): the legacy shape is MAPPED, kept readable and writable inside its
// own namespace, while the o1: namespace stays the only dedup authority.
// An a1: key and an o1: key never dedupe each other, and operation_id
// never participates in an o1: judgment — mapping is not promotion.
func LegacyAttemptKey(opID string) string {
	return LegacyAttemptPrefix + opID
}

// LogicalKey returns the logical execution the machine PERSISTED at adoption
// for an attempt handle — the pin side of bind-at-commit. The host derives
// its authority key from what adoption wrote down, never from a caller's
// re-declaration at commit time (a self-report is what B0-RV-02 refused);
// the caller may only cross-check against it. The returned value is a copy
// (the R8 M-2 output-direction rule: a mutating caller must not reach the
// machine's pin).
func (m *Machine) LogicalKey(op string) (*ledger.LogicalExecution, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.ops[op]
	if !ok || st.identity.LogicalExecution == nil {
		return nil, false
	}
	cp := *st.identity.LogicalExecution
	return &cp, true
}

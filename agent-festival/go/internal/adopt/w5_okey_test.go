package adopt

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/openjiuwen/agent-festival/go/internal/ledger"
)

// W5 permanent probes for the authority-key derivation (OKey) and the
// migration alias namespace (LegacyAttemptKey). The literal pin doubles as
// the anti-drift gate: changing the canonicalized field names, the hash or
// the prefix silently re-keys every committed record — it must go red here
// and travel through an explicit key-generation bump ("o2:") instead.

func TestW5OKeyDeterminismAndAxes(t *testing.T) {
	base := ledger.LogicalExecution{TaskID: "T1", GraphVersion: "g1",
		NodePath: "n1", IterationPath: "0"}
	k0, ok := OKey(&base)
	if !ok {
		t.Fatal("full tuple refused")
	}
	if k0 != "o1:03a08f8cb0f0d4a61d6fff088d761b4a2a3f580fd1e82e9327060d72aa6df6db" {
		t.Fatalf("OKey literal drift — derivation moved without a key-generation bump: %q", k0)
	}
	if again, _ := OKey(&base); again != k0 {
		t.Fatal("OKey is not deterministic")
	}
	muts := []struct {
		name string
		f    func(o *ledger.LogicalExecution)
	}{
		{"task", func(o *ledger.LogicalExecution) { o.TaskID = "T2" }},
		{"graph", func(o *ledger.LogicalExecution) { o.GraphVersion = "g2" }},
		{"node", func(o *ledger.LogicalExecution) { o.NodePath = "n2" }},
		{"iter", func(o *ledger.LogicalExecution) { o.IterationPath = "1" }},
	}
	for _, m := range muts {
		cp := base
		m.f(&cp)
		k, ok := OKey(&cp)
		if !ok || k == k0 {
			t.Fatalf("axis %s not discriminated (ok=%v key=%q)", m.name, ok, k)
		}
	}
}

func TestW5OKeyAtomicRefusal(t *testing.T) {
	if _, ok := OKey(nil); ok {
		t.Fatal("nil logical execution must yield no key")
	}
	full := ledger.LogicalExecution{TaskID: "T", GraphVersion: "g",
		NodePath: "n", IterationPath: "0"}
	blanks := []func(o *ledger.LogicalExecution){
		func(o *ledger.LogicalExecution) { o.TaskID = "" },
		func(o *ledger.LogicalExecution) { o.GraphVersion = "" },
		func(o *ledger.LogicalExecution) { o.NodePath = "" },
		func(o *ledger.LogicalExecution) { o.IterationPath = "" },
	}
	for i, blank := range blanks {
		o := full
		blank(&o)
		if _, ok := OKey(&o); ok {
			t.Fatalf("partial tuple %d hashed into an authority key — atomicity "+
				"(schema M-1 all-or-nothing) violated", i)
		}
	}
}

func TestW5NamespacesDisjoint(t *testing.T) {
	// Mapping is not promotion: the alias namespace is prefix-sealed, so an
	// a1: key can never collide with the o1: authority space, whatever the
	// opID text contains.
	alias := LegacyAttemptKey("op-x")
	if alias != "a1:op-x" {
		t.Fatalf("alias shape drifted: %q", alias)
	}
	for _, tricky := range []string{"", "0:x", "o1:03a08f8cb0f0d4a61d6fff088d761b4a2a3f580fd1e82e9327060d72aa6df6db"} {
		if got := LegacyAttemptKey(tricky); !strings.HasPrefix(got, "a1:") {
			t.Fatalf("alias escaped its namespace: %q", got)
		}
	}
	okey, ok := OKey(&ledger.LogicalExecution{TaskID: "T1", GraphVersion: "g1",
		NodePath: "n1", IterationPath: "0"})
	if !ok || strings.HasPrefix(okey, "a1:") {
		t.Fatal("authority key must not sit in the alias namespace")
	}
}

// W5 permanent probe: the adopted o tuple is a PIN, not caller memory.
// Mutating the request (input direction) after Adopt, or mutating the event
// Adopt/Dispatch returned (output direction), must not re-key the machine or
// fork later durable events. This is the R8 M-2 rule extended to the
// LogicalExecution/ExecutionGeneration pointers the W5 authority key reads.
func TestW5LogicalExecutionPinIsolation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "adopt.jsonl")
	m := mustOpen(t, path)
	o := &ledger.LogicalExecution{TaskID: "T1", GraphVersion: "g1",
		NodePath: "n1", IterationPath: "0"}
	gen := 0
	req := testRequest("op-w5-pin", digestA, pinGrants())
	req.Identity.LogicalExecution = o
	req.Identity.ExecutionGeneration = &gen
	out := m.Adopt(req)
	if out.Status != "adopted" {
		t.Fatalf("adopt = %q: %s", out.Status, out.Detail)
	}
	if out.Event == nil || out.Event.Identity.LogicalExecution == nil {
		t.Fatal("adoption event lost the logical execution")
	}
	// input direction: the caller mutates the struct it handed to Adopt
	o.IterationPath = "9"
	gen = 99
	// output direction: the caller mutates the event Adopt returned
	out.Event.Identity.LogicalExecution.IterationPath = "7"
	if out.Event.Identity.ExecutionGeneration != nil {
		*out.Event.Identity.ExecutionGeneration = 77
	}
	pin, ok := m.LogicalKey("op-w5-pin")
	if !ok || pin.IterationPath != "0" {
		t.Fatalf("adopted pin aliased caller/returned memory: %+v (want iteration 0)", pin)
	}
	d := m.Dispatch("op-w5-pin", pinGrants())
	if d.Status != "dispatched" {
		t.Fatalf("dispatch = %q: %s", d.Status, d.Detail)
	}
	// the commit event is also a caller-visible return: mutating it must not
	// reach the pin used by later durable events
	if d.Event == nil || d.Event.Identity.LogicalExecution == nil {
		t.Fatal("dispatch event lost the logical execution")
	}
	d.Event.Identity.LogicalExecution.IterationPath = "8"
	if d.Event.Identity.ExecutionGeneration != nil {
		*d.Event.Identity.ExecutionGeneration = 88
	}
	if u := m.MarkUnresolved("op-w5-pin"); u.Status != "unresolved" {
		t.Fatalf("unresolved = %q: %s", u.Status, u.Detail)
	}
	if c := m.MarkCompleted("op-w5-pin"); c.Status != "completed" {
		t.Fatalf("completed = %q: %s", c.Status, c.Detail)
	}
	events, err := m.Events()
	if err != nil {
		t.Fatalf("Events() failed: %v", err)
	}
	for i, e := range events {
		if e.Identity.LogicalExecution == nil || e.Identity.LogicalExecution.IterationPath != "0" ||
			e.Identity.ExecutionGeneration == nil || *e.Identity.ExecutionGeneration != 0 {
			t.Fatalf("event %d (%s) logical identity forked: %+v", i, e.Outcome.Status, e.Identity)
		}
	}
}

// W5 permanent probe: an operation id that spells an authority key is refused
// at adoption. The handle namespace and the derived-key namespace must be
// disjoint; otherwise a client-chosen handle shadows another row on the
// query face.
func TestW5ReservedPrefixOperationIDRejected(t *testing.T) {
	for _, op := range []string{"o1:03a08f8cb0f0d4a61d6fff088d761b4a2a3f580fd1e82e9327060d72aa6df6db", "a1:victim"} {
		m := freshMemory(t)
		out := m.Adopt(testRequest(op, digestA, pinGrants()))
		if out.Status != "rejected" || !strings.Contains(out.Detail, "reserved") {
			t.Fatalf("operation_id %q adoption = %q / %q, want rejected with reserved-prefix detail", op, out.Status, out.Detail)
		}
	}
}

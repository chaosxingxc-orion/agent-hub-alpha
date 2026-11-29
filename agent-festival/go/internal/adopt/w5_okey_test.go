package adopt

import (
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

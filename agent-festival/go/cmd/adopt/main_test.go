package main

import (
	"strings"
	"testing"

	"github.com/openjiuwen/agent-festival/go/internal/suite"
)

// TestAdoptionSuiteGreenAndCounted pins the driver's verdict AND the corpus
// size (D93 count-floor, same rationale as cmd/ledger's).
func TestAdoptionSuiteGreenAndCounted(t *testing.T) {
	buf := suite.Capture(func() { run() })
	// 3+6 since W5 (G1, 2026-11-29): +adoption-request-logical.json (ACCEPT)
	// and +adoption-version-010.json (REJECT) — synced with the python-side
	// count pin in schema/adoption.py (same provenance note).
	if !strings.Contains(buf, "[adoption] 3 must-accept + 6 must-reject, 0 failures") {
		t.Fatalf("adoption summary line wrong (corpus count changed or suite red):\n%s", buf)
	}
	if !strings.Contains(buf, "ALL GREEN") {
		t.Fatalf("suite not green:\n%s", buf)
	}
}

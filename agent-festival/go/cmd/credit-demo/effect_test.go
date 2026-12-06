package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openjiuwen/agent-festival/go/internal/adopt"
)

func TestEffectDispatchProjection(t *testing.T) {
	for _, tc := range []struct {
		name     string
		revoked  bool
		wantHTTP int
		wantApps int
		want     adopt.State
	}{
		{name: "granted", wantHTTP: http.StatusOK, wantApps: 1, want: adopt.StateCompleted},
		{name: "revoked", revoked: true, wantHTTP: http.StatusUnprocessableEntity, want: adopt.StateAdopted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newAR04(t, true)
			s := e.open()
			p, r := e.proposeAndApprove(s)
			job, err := s.LeaseAs("worker", "model-a")
			if err != nil || job == nil {
				t.Fatalf("lease: %v", err)
			}
			if err := s.StepPut(r.ID, job.Token, "related", "verified evidence"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Judgment(r.ID, job.Token, "judge", `{"level":"grant-50000","evidence_steps":["related"],"rationale":"grant before revocation"}`); err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.StepGet(r.ID, job.Token, "submit"); err != nil {
				t.Fatal(err)
			}
			if tc.revoked {
				pkg := p.scenario()
				grants := pkg.CallerHolds
				t.Cleanup(func() { pkg.CallerHolds = grants })
				pkg.CallerHolds = nil
			}
			s.bank.AcceptDelay = time.Millisecond
			s.bank.TerminalDelay = time.Millisecond
			mux := http.NewServeMux()
			s.routes(mux)
			payload, err := json.Marshal(map[string]string{"run_id": r.ID, "token": job.Token, "step": "submit"})
			if err != nil {
				t.Fatal(err)
			}
			out := httptest.NewRecorder()
			mux.ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/exec/effect", bytes.NewReader(payload)))
			s.bank.mu.Lock()
			apps := len(s.bank.apps)
			s.bank.mu.Unlock()
			state := s.machines[r.ID].State(r.DecisionOp)
			if out.Code != tc.wantHTTP || apps != tc.wantApps || state != tc.want {
				t.Fatalf("effect: HTTP %d, applications %d, state %s, response %s", out.Code, apps, state, out.Body)
			}
			if !tc.revoked {
				if !strings.Contains(out.Body.String(), "RECEIPT=APPROVED") {
					t.Fatalf("authorized effect has no approved receipt: %s", out.Body)
				}
				return
			}

			reason := "live grant set no longer covers"
			if !strings.Contains(out.Body.String(), reason) || r.Receipt != "" || r.ReceiptOf != "" {
				t.Fatalf("revoked effect: response %s, receipt %q/%q", out.Body, r.Receipt, r.ReceiptOf)
			}
			if err := s.Done(r.ID, job.Token, nil, "", out.Body.String()); err == nil {
				t.Fatal("withdrawn lease accepted completion")
			}
			if err := s.ResumeRun(r.ID); err == nil {
				t.Fatal("ordinary resume cleared a policy block")
			}
			stored := e.open().st.Runs[r.ID]
			if submit := stored.Steps["submit"]; submit.Status != "blocked" || submit.Activity != "派发被拒，等待控制面重新确认" || submit.FinishedAt != "" {
				t.Fatalf("persisted submit step: status=%q activity=%q finished_at=%q", submit.Status, submit.Activity, submit.FinishedAt)
			}
			graphResponse := httptest.NewRecorder()
			mux.ServeHTTP(graphResponse, httptest.NewRequest(http.MethodGet, "/api/graph?run="+r.ID, nil))
			var graph Graph
			if err := json.Unmarshal(graphResponse.Body.Bytes(), &graph); graphResponse.Code != http.StatusOK || err != nil || graph.Run == nil || graph.Run.Status != "blocked" {
				t.Fatalf("graph: HTTP %d, error %v, response %s", graphResponse.Code, err, graphResponse.Body)
			}
			var submit GraphNode
			for _, node := range graph.Nodes {
				if node.ID == "submit" {
					submit = node
					break
				}
			}
			if submit.Status != "blocked" || submit.Activity != "派发被拒，等待控制面重新确认" {
				t.Fatalf("projected submit node: status=%q, activity=%q", submit.Status, submit.Activity)
			}
			page := httptest.NewRecorder()
			mux.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/ui/run/"+r.ID, nil))
			if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "/api/graph?run="+r.ID) {
				t.Fatalf("run page does not use the graph projection: HTTP %d", page.Code)
			}
			audit, err := os.ReadFile(filepath.Join(e.dir, "runs", r.ID, "adopt.jsonl"))
			if err != nil || !strings.Contains(string(audit), reason) || !strings.Contains(string(audit), `"status":"rejected"`) || strings.Contains(string(audit), `"status":"dispatched"`) {
				t.Fatalf("revocation audit: %v, %s", err, audit)
			}
		})
	}
}

func TestDispatchAppendFailureDoesNotPublishDispatch(t *testing.T) {
	e := newAR04(t, false)
	s := e.open()
	_, r := e.proposeAndApprove(s)
	job := leaseForRun(t, s, r)
	publishEvidence(t, s, job)
	if _, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("grant-50000", "ready")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(e.dir, "runs", r.ID, "adopt.jsonl")
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	_, err := s.Effect(r.ID, job.Token, "submit")
	if status, code := errorCode(err); status != 503 || code != "STORAGE_UNAVAILABLE" {
		t.Fatalf("storage response: %v", err)
	}
	if len(r.ReplaySteps) != 1 || len(s.bank.apps) != 0 || r.Blocked != nil {
		t.Fatal("uncommitted dispatch published")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".saved", path); err != nil {
		t.Fatal(err)
	}
	reopened := e.open()
	stored := reopened.st.Runs[r.ID]
	if stored.Blocked != nil || stored.Reconciliation != nil || len(stored.ReplaySteps) != 1 || len(reopened.bank.apps) != 0 {
		t.Fatalf("repair/reopen: %+v", stored)
	}
}

type lostReceiptBank struct{ submits, queries []string }

func (b *lostReceiptBank) Submit(id, scenario string) (string, error) {
	b.submits = append(b.submits, id)
	return "", errors.New("response lost")
}
func (b *lostReceiptBank) Query(id string) string {
	b.queries = append(b.queries, id)
	return "approved"
}

func TestUnknownCreditDispatchQueriesOriginalWithoutResending(t *testing.T) {
	e := newAR04(t, false)
	s := e.open()
	_, r := e.proposeAndApprove(s)
	job := leaseForRun(t, s, r)
	publishEvidence(t, s, job)
	if _, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("grant-50000", "ready")); err != nil {
		t.Fatal(err)
	}
	bank := new(lostReceiptBank)
	for i := 0; i < 2; i++ {
		line, err := s.effectWithBank(r.ID, job.Token, "submit", bank, time.Second)
		if err != nil || !strings.Contains(line, "RECEIPT=APPROVED") {
			t.Fatalf("receipt: %s %v", line, err)
		}
	}
	if len(bank.submits) != 1 || bank.submits[0] != r.BusinessReq || len(bank.queries) < 1 {
		t.Fatalf("bank calls: %+v", bank)
	}
	for _, id := range bank.queries {
		if id != r.BusinessReq {
			t.Fatalf("queried %s, want %s", id, r.BusinessReq)
		}
	}
	m, err := s.machine(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := m.Events()
	if err != nil || len(events) != 4 || events[2].Outcome.Status != "unresolved" || events[3].Outcome.Status != "completed" {
		t.Fatalf("events: %+v %v", events, err)
	}
}

type pendingCreditBank struct {
	lostReceiptBank
	status string
}

func (b *pendingCreditBank) Query(id string) string {
	b.queries = append(b.queries, id)
	return b.status
}

func TestPendingCreditResumesByQueryAfterRestart(t *testing.T) {
	for _, pending := range []string{"pending", ""} {
		t.Run("reported-"+pending, func(t *testing.T) {
			e := newAR04(t, false)
			s := e.open()
			_, r := e.proposeAndApprove(s)
			job := leaseForRun(t, s, r)
			publishEvidence(t, s, job)
			if _, err := s.Judgment(r.ID, job.Token, "judge", judgeRaw("grant-50000", "ready")); err != nil {
				t.Fatal(err)
			}
			bank := &pendingCreditBank{status: pending}
			out, err := s.effectWithBank(r.ID, job.Token, "submit", bank, 0)
			if httpStatus, code := errorCode(err); out != "" || httpStatus != 409 || code != "RESULT_UNKNOWN" {
				t.Fatalf("pending acknowledged: %q %v", out, err)
			}
			if err := s.Done(r.ID, job.Token, nil, "", "worker saw timeout"); !errors.Is(err, errFenced) {
				t.Fatalf("old worker could finish: %v", err)
			}
			s = e.open()
			stored := s.st.Runs[r.ID]
			if stored.Status != "waiting" || stored.Steps["submit"].Status != "waiting" || stored.ReceiptOf != "unknown" || stored.Blocked != nil {
				t.Fatalf("pending after restart: %+v", stored)
			}
			if err := s.ResumeRun(r.ID); err != nil {
				t.Fatal(err)
			}
			job = leaseForRun(t, s, stored)
			bank.status = "approved"
			out, err = s.effectWithBank(r.ID, job.Token, "submit", bank, 0)
			if err != nil || !strings.Contains(out, "RECEIPT=APPROVED") || len(bank.submits) != 1 || len(bank.queries) != 2 {
				t.Fatalf("resume: %q %v %+v", out, err, bank)
			}
			if bank.submits[0] != r.BusinessReq || bank.queries[0] != r.BusinessReq || bank.queries[1] != r.BusinessReq {
				t.Fatalf("request changed: %+v", bank)
			}
			m, err := s.machine(r.ID)
			if err != nil {
				t.Fatal(err)
			}
			events, err := m.Events()
			if err != nil || len(events) != 4 || events[2].Outcome.Status != "unresolved" || events[3].Outcome.Status != "completed" {
				t.Fatalf("events: %+v %v", events, err)
			}
		})
	}
}

func TestCreditBankTraceCountsDuplicateSubmitsBeforeDedup(t *testing.T) {
	var trace bytes.Buffer
	bank := NewProvider(func(string, string, string) {})
	bank.trace = log.New(&trace, "", 0)
	bank.TerminalDelay = time.Hour
	bank.AcceptDelay = 0
	if _, err := bank.Submit("br-demo", "lost_receipt"); err == nil {
		t.Fatal("expected lost reply")
	}
	if _, err := bank.Submit("br-demo", "lost_receipt"); err != nil {
		t.Fatal(err)
	}
	if got := bank.Query("br-demo"); got != "pending" {
		t.Fatalf("query = %q", got)
	}
	if got := bank.Query("br-absent"); got != "" {
		t.Fatalf("missing query = %q", got)
	}
	want := []string{
		`credit_bank method=Submit request_id="br-demo" existing=false`,
		`credit_bank method=Submit request_id="br-demo" existing=true`,
		`credit_bank method=Query request_id="br-demo" status="pending"`,
		`credit_bank method=Query request_id="br-absent" status=""`,
	}
	if got := strings.TrimSpace(trace.String()); got != strings.Join(want, "\n") {
		t.Fatalf("unexpected bank trace: %s", got)
	}
}

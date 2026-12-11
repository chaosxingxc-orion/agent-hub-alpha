package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/openjiuwen/agent-festival/go/internal/adopt"
	"github.com/openjiuwen/agent-festival/go/internal/compose"
	"github.com/openjiuwen/agent-festival/go/internal/evidlog"
	"github.com/openjiuwen/agent-festival/go/internal/judgment"
	"github.com/openjiuwen/agent-festival/go/internal/ledger"
)

type Config struct {
	H03Profile           *H03Profile
	H03RuntimeCredential string
	BuilderHubEnabled    bool
	BuilderPublication   *builderPublicationConfig
	BuilderBuild         *builderBuildClient
	Addr                 string
	DataDir              string
	OrchestratorURL      string
	PublicURL            string   // where browsers reach this service: a path behind the front proxy, e.g. /credit
	Origins              []string // browser origins of the WorkSwarm UI; the MCP App may fetch /api/graph from them
	MemberMCPURL         string
	Model                string
	SpecPath             string
	LeaseSeconds         int
	BusRegistryURL       string
	BusRegistryToken     string
	BusTenant            string
	ScenarioDir          string // operator-imported approved scenario packages (*.json); built-in packages always load
}

// StepRec is the authoritative record of one blueprint step in a run.
type StepRec struct {
	ID         string      `json:"id"`
	Expert     string      `json:"expert"`
	Status     string      `json:"status"` // pending running done skipped failed
	Output     string      `json:"output,omitempty"`
	Reused     int         `json:"reused,omitempty"`
	StartedAt  string      `json:"started_at,omitempty"`
	FinishedAt string      `json:"finished_at,omitempty"`
	Epoch      int         `json:"epoch,omitempty"`
	Branches   []Branch    `json:"branches,omitempty"`
	Activity   string      `json:"activity,omitempty"` // what the step is doing right now, for the live graph
	Call       *RemoteCall `json:"remote_call,omitempty"`
}

// Branch is one sub-goal a black-box (Loop Forest) step forked at run time.
type Branch struct {
	Goal     string `json:"goal"`
	Status   string `json:"status"` // started finished interrupted
	Chars    int    `json:"chars,omitempty"`
	At       string `json:"at"`
	Read     string `json:"read,omitempty"`     // the related company whose data this branch read
	Activity string `json:"activity,omitempty"` // what the branch is doing right now
}

type Run struct {
	ID          string              `json:"id"`
	PlanID      string              `json:"plan_id"`
	PlanVersion int                 `json:"plan_version"`
	PlanHash    string              `json:"plan_hash"`
	Binding     *ExecBinding        `json:"exec_binding,omitempty"` // what the run resolves for its whole life (AR-04)
	CaseID      string              `json:"case_id"`
	Status      string              `json:"status"` // queued running done failed
	ApprovedBy  string              `json:"approved_by"`
	ApprovedVia *Via                `json:"approved_via,omitempty"`
	CreatedAt   string              `json:"created_at"`
	FinishedAt  string              `json:"finished_at,omitempty"`
	Token       string              `json:"-"`
	TokenSaved  string              `json:"token,omitempty"`
	LeaseUntil  time.Time           `json:"lease_until"`
	Epoch       int                 `json:"epoch"`
	Leases      []string            `json:"leases,omitempty"`
	Steps       map[string]*StepRec `json:"steps"`
	Order       []string            `json:"order"`
	Violations  []string            `json:"violations,omitempty"`
	Decision    map[string]any      `json:"decision,omitempty"`
	DecisionOp  string              `json:"decision_op,omitempty"`
	BusinessReq string              `json:"business_request,omitempty"`
	Receipt     string              `json:"receipt,omitempty"`
	ReceiptOf   string              `json:"receipt_status,omitempty"` // approved declined cancelled unknown
	ReplaySteps []map[string]any    `json:"replay_steps,omitempty"`
	// LeaseRefusals: executors on another model that asked for this run (AR-04 review P2).
	LeaseRefusals []LeaseRefusal `json:"lease_refusals,omitempty"`

	Confirmations []CreditConfirmationReceipt `json:"credit_confirmations,omitempty"`

	// Blocked says why a blocked run stopped, as a stable code and a short
	// note built from fixed text and identifiers only (never a raw error).
	Blocked *BlockReason `json:"blocked,omitempty"`
	// Reconciliation flags a run with nothing left to execute whose records
	// failed the startup check; its status and final output are kept.
	Reconciliation *BlockReason `json:"reconciliation,omitempty"`
	Scenario       string       `json:"scenario,omitempty"`
	Final          string       `json:"final_output,omitempty"`
}

type State struct {
	BuilderActions map[string]builderActionIntent `json:"builder_actions,omitempty"`
	Plans          map[string][]*Plan             `json:"plans"`
	Runs           map[string]*Run                `json:"runs"`
	NextPlan       int                            `json:"next_plan"`
	NextRun        int                            `json:"next_run"`
	// Selections are the capability selection records plans were proposed from.
	Selections    map[string]*SelectionRecord `json:"selections,omitempty"`
	NextSelection int                         `json:"next_selection,omitempty"`
	// Rev counts saved changes. It is persisted, so it only grows, even across
	// restarts: a front end drops any snapshot older than one it has shown.
	Rev int64 `json:"rev"`
}

type Service struct {
	cfg        Config
	mu         sync.Mutex
	st         *State
	cat        *Catalog
	bank       *Provider
	spec       map[string]any
	levels     []string
	specDigest string                // digest of the currently published judgment spec
	specCache  map[string]*boundSpec // archived specs resolved for older runs; guarded by mu
	machines   map[string]*adopt.Machine
	logs       map[string]*evidlog.Log
	lastSaved  []byte
	storageErr error
	writeState func(string, any) error
	// instance is the data directory's lock, held from OpenService until
	// Close. It is nil for a service built without opening a data directory.
	instance *instanceLock
	// effectWait is how long an effect polls the bank for a terminal answer.
	// It is a field so tests can shorten it.
	effectWait time.Duration
}

// OpenService opens cfg.DataDir for this process alone: the data directory's
// instance lock is taken before any state is read, and it is released again
// if opening fails, so a second service on one data directory is refused.
func OpenService(cfg Config) (*Service, error) {
	compose.RegisterGraph()
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "runs"), 0o755); err != nil {
		return nil, err
	}
	lock, err := acquireInstanceLock(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	s, err := loadService(cfg)
	if err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	s.instance = lock
	return s, nil
}

// Close releases the data directory's instance lock. Do not use the service
// afterwards.
func (s *Service) Close() error {
	lock := s.instance
	s.instance = nil
	return lock.Close()
}

// loadService loads the catalog, the judgment spec and state.json and
// reconciles adoptions. The caller holds the data directory's instance lock,
// so each read here sees the latest write.
func loadService(cfg Config) (*Service, error) {
	if err := loadScenarioDir(cfg.ScenarioDir); err != nil {
		return nil, err
	}
	cat, err := LoadCatalog(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(cfg.SpecPath)
	if err != nil {
		return nil, fmt.Errorf("judgment spec: %w", err)
	}
	var spec map[string]any
	if err := json.Unmarshal(raw, &spec); err != nil {
		return nil, err
	}
	for k := range spec {
		if strings.HasPrefix(k, "_") {
			delete(spec, k)
		}
	}
	if errs := judgment.CheckSpec(spec); len(errs) > 0 {
		return nil, fmt.Errorf("judgment spec rejected: %v", errs)
	}
	s := &Service{cfg: cfg, cat: cat, spec: spec, machines: map[string]*adopt.Machine{}, logs: map[string]*evidlog.Log{},
		st: &State{Plans: map[string][]*Plan{}, Runs: map[string]*Run{}}}
	s.levels = levelsOf(spec)
	if s.specDigest, err = s.archiveSpec(spec); err != nil {
		return nil, fmt.Errorf("archive judgment spec: %w", err)
	}
	if raw, err := os.ReadFile(filepath.Join(cfg.DataDir, "state.json")); err == nil {
		if err := json.Unmarshal(raw, s.st); err != nil {
			return nil, fmt.Errorf("state.json: %w", err)
		}
		for _, r := range s.st.Runs {
			r.Token = r.TokenSaved
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read state: %w", err)
	}
	s.lastSaved, _ = json.Marshal(s.st)
	s.writeState = writeJSON
	if err := s.reconcileAdoptions(); err != nil {
		return nil, fmt.Errorf("persist startup reconciliation: %w", err)
	}
	s.bank = NewProvider(func(string, string, string) {})
	s.bank.TerminalDelay = 4 * time.Second
	s.effectWait = defaultEffectWait
	return s, nil
}

// defaultEffectWait is how long an effect waits for the bank's terminal
// answer when no other wait is set.
const defaultEffectWait = 40 * time.Second // the wait the service starts with and falls back to

// save must be called with s.mu held.
var errStorage = errors.New("persistent record unavailable; restart after repairing storage")

func (s *Service) save() error {
	if s.storageErr != nil {
		return s.storageErr
	}
	s.st.Rev++
	for _, r := range s.st.Runs {
		r.TokenSaved = r.Token
	}
	if err := s.writeState(filepath.Join(s.cfg.DataDir, "state.json"), s.st); err != nil {
		// A failure after rename can have an uncertain on-disk outcome. Freeze
		// mutations until restart reconciles disk; never publish dirty memory.
		var restored State
		_ = json.Unmarshal(s.lastSaved, &restored)
		for _, r := range restored.Runs {
			r.Token = r.TokenSaved
		}
		s.st = &restored
		s.storageErr = fmt.Errorf("%w: %v", errStorage, err)
		return s.storageErr
	}
	s.lastSaved, _ = json.Marshal(s.st)
	return nil
}

func (s *Service) machine(runID string) (*adopt.Machine, error) {
	if m, ok := s.machines[runID]; ok {
		return m, nil
	}
	dir := filepath.Join(s.cfg.DataDir, "runs", runID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	m, err := adopt.Open(filepath.Join(dir, "adopt.jsonl"))
	if err != nil {
		return nil, err
	}
	s.machines[runID] = m
	return m, nil
}

func (s *Service) evidLog(runID, step string) (*evidlog.Log, error) {
	key := runID + "/" + step
	if l, ok := s.logs[key]; ok {
		return l, nil
	}
	dir := filepath.Join(s.cfg.DataDir, "runs", runID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	l, err := evidlog.Open(filepath.Join(dir, "evid-"+step+".jsonl"))
	if err != nil {
		return nil, err
	}
	s.logs[key] = l
	return l, nil
}

// ---------- plans ----------

type ProposeInput struct {
	CaseID      string      `json:"case_id,omitempty" jsonschema:"case id such as C006; leave empty with selection_id"`
	Goal        string      `json:"goal" jsonschema:"what the team must deliver"`
	PlanID      string      `json:"plan_id,omitempty" jsonschema:"set to revise an existing plan (creates a new version)"`
	SelectionID string      `json:"selection_id,omitempty" jsonschema:"selection record from select_capabilities; required for scenarios that publish a selection policy"`
	Agents      []PlanAgent `json:"agents,omitempty" jsonschema:"team members, each bound to a registered expert; with selection_id, may be omitted to adopt the selected team"`
}

func (s *Service) Propose(in ProposeInput) (*Plan, error) {
	pkg := scenarios.get(defaultScenario)
	var sel *SelectionRecord
	if in.SelectionID != "" {
		var err error
		if pkg, sel, err = s.fromSelection(&in); err != nil {
			return nil, err
		}
	} else {
		in.CaseID = strings.ToUpper(strings.TrimSpace(in.CaseID))
		if _, ok := cases[in.CaseID]; !ok {
			return nil, fmt.Errorf("unknown case %q", in.CaseID)
		}
	}
	if pkg == nil {
		return nil, fmt.Errorf("scenario %s is not loaded", defaultScenario)
	}
	if s.cfg.H03Profile != nil && (pkg.Package != s.cfg.H03Profile.Package.ID || sel == nil) {
		return nil, fmt.Errorf("controlled engineering deployment only accepts its selected profile")
	}
	if err := checkAgents(pkg, in.Agents); err != nil {
		return nil, err
	}
	res, team, err := s.compile(in.Agents, pkg)
	if err != nil {
		return nil, err
	}
	p := &Plan{CaseID: in.CaseID, Goal: in.Goal, Agents: in.Agents, Blueprint: res.Blueprint, SpecDigest: res.SpecDigest,
		Team: team, Type: res.Type, Steps: res.Steps, ProposedAt: now(), Scenario: pkg.Package}
	if sel != nil {
		p.Selection = &SelectionRef{ID: sel.ID, Digest: sel.Digest}
	}
	if p.Layers, err = layers(p.Steps); err != nil {
		return nil, err
	}
	if err := s.h03Bind(p, sel); err != nil {
		return nil, err
	}
	p.Precheck = precheck(p)
	if err := s.bindPlan(p); err != nil {
		return nil, err
	}
	p.Binding = &ExecBinding{JudgmentSpec: s.specDigest, SpecVersion: specVersion(s.spec), Model: s.cfg.Model}
	p.Hash = planHash(p, s.cat.Hashes)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.storageErr != nil {
		return nil, s.storageErr
	}
	if in.PlanID != "" {
		vs, ok := s.st.Plans[in.PlanID]
		if !ok {
			return nil, fmt.Errorf("unknown plan %q", in.PlanID)
		}
		if prev := vs[len(vs)-1].scenario(); prev != nil && prev.Package != p.Scenario {
			return nil, fmt.Errorf("plan %s belongs to scenario %s; propose a new plan for %s", in.PlanID, prev.Package, p.Scenario)
		}
		p.ID = in.PlanID
	} else {
		s.st.NextPlan++
		p.ID = fmt.Sprintf("P%d", s.st.NextPlan)
	}
	p.Version = len(s.st.Plans[p.ID]) + 1
	s.st.Plans[p.ID] = append(s.st.Plans[p.ID], p)
	if err := s.save(); err != nil {
		return nil, err
	}
	return p, nil
}

// PlanSummary is one line of the workbench's plan list.
type PlanSummary struct {
	Plan       string `json:"plan"`
	Version    int    `json:"version"`
	Case       string `json:"case"`
	Goal       string `json:"goal"`
	OK         bool   `json:"ok"`
	ProposedAt string `json:"proposed_at"`
	Run        string `json:"run,omitempty"`
	RunStatus  string `json:"run_status,omitempty"`
	// Blocked / Reconciliation: code and short note, as on the run's graph.
	Blocked        *BlockReason `json:"blocked,omitempty"`
	Reconciliation *BlockReason `json:"reconciliation,omitempty"`
}

// RecentPlans lists the latest version of each plan, newest first.
// adoptionVersion is the adoption request protocol this service writes and
// replays; records of another version are not judged by the current replay.
const adoptionVersion = "0.2.0"

func (s *Service) RecentPlans(limit int) []PlanSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []PlanSummary{}
	for _, vs := range s.st.Plans {
		p := vs[len(vs)-1]
		row := PlanSummary{Plan: p.ID, Version: p.Version, Case: p.CaseID, Goal: p.Goal, OK: p.Precheck.OK, ProposedAt: p.ProposedAt, Run: p.RunID}
		if r := s.st.Runs[p.RunID]; r != nil {
			row.RunStatus, row.Blocked = r.Status, blockReasonOf(r)
			if r.Reconciliation != nil {
				c := *r.Reconciliation
				row.Reconciliation = &c
			}
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		a, _ := strconv.Atoi(strings.TrimPrefix(out[i].Plan, "P"))
		b, _ := strconv.Atoi(strings.TrimPrefix(out[j].Plan, "P"))
		return a > b
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (s *Service) Plan(id string, version int) (*Plan, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	vs := s.st.Plans[id]
	if len(vs) == 0 {
		return nil, false
	}
	if version <= 0 || version > len(vs) {
		return vs[len(vs)-1], true
	}
	return vs[version-1], true
}

// Approve is only reachable from the signed-in confirm page: the planner
// has no tool for it. The approved hash must be the one shown.
// Via records where an approval came from. The demo checks a demo account's
// password; the user names a front end passes along are kept for audit only:
// Declared is what the client said, Authenticated what its gateway verified.
type Via struct {
	Channel       string `json:"channel"`
	Declared      string `json:"declared_user,omitempty"`
	Authenticated string `json:"authenticated_user,omitempty"`
}

func (s *Service) Approve(planID string, version int, hash, user string, via *Via) (*Run, error) {
	p, ok := s.Plan(planID, version)
	if !ok || p.Version != version {
		return nil, fmt.Errorf("unknown plan version")
	}
	if s.cfg.H03Profile != nil && p.ExecutionBinding == nil {
		return nil, fmt.Errorf("legacy adoption disabled in controlled profile deployment")
	}
	if err := s.h03Ready(p, false); err != nil {
		return nil, err
	}
	if p.Hash != hash || planHash(p, s.cat.Hashes) != hash {
		return nil, fmt.Errorf("the plan changed after it was shown — reload and review again")
	}
	// A new run uses the currently published rules: a plan shown under other
	// rules or another execution config must be proposed and reviewed again.
	if p.Binding == nil {
		return nil, fmt.Errorf("this plan predates version binding — propose it again and review the new version")
	}
	if p.Binding.JudgmentSpec != s.specDigest || p.Binding.Model != s.cfg.Model {
		return nil, fmt.Errorf("the judgment spec or execution config changed after the plan was shown (now %s, model %s) — propose it again and review the new version",
			specVersion(s.spec), s.cfg.Model)
	}
	if pc := precheck(p); !pc.OK {
		return nil, fmt.Errorf("precheck rejects this plan")
	}
	if err := s.checkBindings(p); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.storageErr != nil {
		return nil, s.storageErr
	}
	if p.ExecutionBinding != nil {
		if user == "" {
			return nil, fmt.Errorf("authenticated approval required")
		}
		if err := s.h03Ready(p, true); err != nil {
			return nil, err
		}
	}
	if p.Selection != nil {
		if rec := s.st.Selections[p.Selection.ID]; rec == nil || rec.Digest != p.Selection.Digest || rec.digest() != rec.Digest {
			return nil, fmt.Errorf("the capability selection behind this plan is missing or changed — select and propose again")
		}
	}
	if p.RunID != "" {
		return s.st.Runs[p.RunID], nil
	}
	s.st.NextRun++
	binding := *p.Binding
	r := &Run{ID: fmt.Sprintf("R%d", s.st.NextRun), PlanID: p.ID, PlanVersion: p.Version, PlanHash: p.Hash, Binding: &binding, CaseID: p.CaseID,
		Status: "queued", ApprovedBy: user, ApprovedVia: via, CreatedAt: now(), Steps: map[string]*StepRec{}, Scenario: os.Getenv("CREDIT_BANK_SCENARIO")}
	for _, l := range p.Layers {
		for _, id := range l {
			a := p.agent(id)
			r.Steps[id] = &StepRec{ID: id, Expert: a.Expert, Status: "pending"}
			r.Order = append(r.Order, id)
		}
	}
	p.ApprovedBy, p.RunID = user, r.ID
	s.st.Runs[r.ID] = r
	if err := s.save(); err != nil {
		return nil, err
	}
	return r, nil
}

func (s *Service) RunByID(id string) (*Run, *Plan, bool) {
	s.mu.Lock()
	r, ok := s.st.Runs[id]
	s.mu.Unlock()
	if !ok {
		return nil, nil, false
	}
	p, _ := s.Plan(r.PlanID, r.PlanVersion)
	return r, p, true
}

func (s *Service) RunForPlan(planID string) (*Run, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	vs := s.st.Plans[planID]
	for i := len(vs) - 1; i >= 0; i-- {
		if vs[i].RunID != "" {
			return s.st.Runs[vs[i].RunID], true
		}
	}
	return nil, false
}

// ---------- executor protocol (lease, steps, judgment, effect) ----------

type Job struct {
	ExecutionProfile string                    `json:"execution_profile,omitempty"`
	RunID            string                    `json:"run_id"`
	Token            string                    `json:"token"`
	Epoch            int                       `json:"epoch"`
	Mode             string                    `json:"mode"`
	Team             []map[string]any          `json:"team"`
	SpecDigest       string                    `json:"spec_digest"`
	UserInput        string                    `json:"user_input"`
	Members          map[string]map[string]any `json:"members"`
	MemberMCPURL     string                    `json:"member_mcp_url"`
	LeaseSeconds     int                       `json:"lease_seconds"`
	GraphRevision    string                    `json:"graph_revision"`
	Model            string                    `json:"model"` // the run's bound model; the executor must run exactly this
}

func newToken() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Lease hands one runnable run to an executor. A run whose lease expired is
// taken over with a new token; the old executor's writes are then fenced.
// Lease is LeaseAs for an in-process executor configured like the service.
func (s *Service) Lease(worker string) (*Job, error) {
	return s.LeaseAs(worker, s.cfg.Model)
}

// LeaseAs hands a run only to an executor whose actual model is the run's
// bound model (AR-04 M1). An executor on another model, or one that does not
// report its model, gets nothing for that run: the run stays queued for an
// executor on its bound model and keeps the refusal so the projection can say
// why it is not running. One mismatched poller is not evidence that no
// matching executor exists, so it does not block the run (review P2).
func (s *Service) LeaseAs(worker, executorModel string) (*Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.storageErr != nil {
		return nil, s.storageErr
	}
	ids := make([]string, 0, len(s.st.Runs))
	for id := range s.st.Runs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		r := s.st.Runs[id]
		if r.Status != "queued" && !(r.Status == "running" && time.Now().After(r.LeaseUntil)) {
			continue
		}
		vs := s.st.Plans[r.PlanID]
		p := vs[r.PlanVersion-1]
		if s.cfg.H03Profile != nil && p.ExecutionBinding == nil {
			continue
		}
		if p.ExecutionBinding != nil {
			if err := s.h03Ready(p, false); err != nil || p.Hash != r.PlanHash || planHash(p, s.cat.Hashes) != p.Hash {
				r.Status = "blocked"
				r.Final = "adopted profile dependencies unavailable or changed"
				if err := s.save(); err != nil {
					return nil, err
				}
				continue
			}
		}
		// A run whose bound spec cannot be resolved stops here, explicitly; it
		// is never resumed under the currently published spec.
		var spec *boundSpec
		if p.hasJudge() {
			var err error
			if spec, err = s.runSpec(r); err != nil {
				s.blockRun(r, BlockReason{Code: "SPEC_UNRESOLVABLE", Note: "任务绑定的判断规约版本无法解析，已在接管时停止；不会改用当前规约继续"},
					"规约版本不可解析，任务已停止："+err.Error()+"。不会改用当前规约继续，需人工处理。")
				if err := s.save(); err != nil {
					return nil, err
				}
				continue
			}
		}
		if bound := s.runModel(r); executorModel != bound {
			if s.noteLeaseRefusal(r, worker, executorModel, bound) {
				if err := s.save(); err != nil {
					return nil, err
				}
			}
			continue
		}
		r.Epoch++
		r.Token = newToken()
		r.LeaseUntil = time.Now().Add(time.Duration(s.cfg.LeaseSeconds) * time.Second)
		r.Status = "running"
		r.Leases = append(r.Leases, fmt.Sprintf("%s 第 %d 次领取（%s，模型 %s）", now(), r.Epoch, worker, executorModel))
		for _, st := range r.Steps {
			if st.Status == "running" {
				st.Status = "pending"
			}
			if st.Status != "done" {
				for i := range st.Branches {
					if st.Branches[i].Status == "started" {
						st.Branches[i].Status = "interrupted" // forked by the executor that lost its lease
					}
				}
			}
		}
		if err := s.save(); err != nil {
			return nil, err
		}
		executionProfile := ""
		if p.ExecutionBinding != nil {
			executionProfile = p.ExecutionBinding.Profile
		}
		members := map[string]map[string]any{}
		for _, a := range p.Agents {
			e := p.expert(a.Expert)
			m := map[string]any{"kind": e.Kind, "expert": e.ID, "name": e.Name, "tools": e.Tools}
			if binding, ok := p.BusBindings[a.ID]; ok {
				m["bus_binding"] = binding
			}
			if p.ExecutionBinding != nil {
				m["node_contract"] = p.ExecutionBinding.NodeContracts[a.ID]
			}
			if e.Kind == "judge" {
				var deps []string
				for _, st := range p.Steps {
					if st.ID == a.ID {
						deps = st.DependsOn
					}
				}
				m["judge_prompt"] = judgePromptFor(spec) + fmt.Sprintf("\nevidence_steps 只能填上游产物开头 [step:xxx] 标注的步骤 id，可选：%s。\n", strings.Join(deps, "、"))
			}
			members[a.ID] = m
		}
		input := fmt.Sprintf("案件号：%s。任务：%s", r.CaseID, p.Goal)
		if p.Selection != nil {
			if rec := s.st.Selections[p.Selection.ID]; rec != nil {
				q := rec.Query
				period := q.Period
				if q.ComparePeriod != "" {
					period += "（对比 " + q.ComparePeriod + "）"
				}
				input = fmt.Sprintf("主体：%s。口径：%s。期间：%s。材料：%s。交付模板：%s。任务：%s",
					q.Entity, q.Basis, period, strings.Join(q.Materials, "、"), q.Deliverable, p.Goal)
			}
		}
		return &Job{ExecutionProfile: executionProfile, RunID: r.ID, Token: r.Token, Epoch: r.Epoch, Mode: "graph", Team: p.Team, SpecDigest: p.SpecDigest,
			UserInput: input,
			Members:   members, MemberMCPURL: s.cfg.MemberMCPURL, LeaseSeconds: s.cfg.LeaseSeconds, GraphRevision: p.Key(), Model: executorModel}, nil
	}
	return nil, nil
}

// errModelBinding: an executor is about to run a model other than the run's
// bound model. Mapped to HTTP 409 with this code; the call is not made.
var errModelBinding = errors.New("MODEL_BINDING_MISMATCH")

// BlockReason is what users and operators see about a stopped run. Final
// keeps the full operator text.
type BlockReason struct {
	Code  string `json:"code"`            // SPEC_UNRESOLVABLE MODEL_BINDING_MISMATCH RECONCILIATION_REQUIRED
	Cause string `json:"cause,omitempty"` // for RECONCILIATION_REQUIRED: which check failed
	Note  string `json:"note"`
	At    string `json:"at"`
	// Startup reconciliation only: the record the disposition rests on and
	// what was done (BLOCKED FLAGGED RESTORED PENDING_REVIEW).
	Source      string `json:"source,omitempty"`
	Disposition string `json:"disposition,omitempty"`

	Confirmation *CreditConfirmation `json:"confirmation,omitempty"`
}

// blockReasonOf is the projected reason of a blocked run. Runs blocked before
// the reason was recorded get the code their final text starts with.
func blockReasonOf(r *Run) *BlockReason {
	if r.Status != "blocked" {
		return nil
	}
	if r.Blocked != nil {
		b := *r.Blocked
		return &b
	}
	switch {
	case strings.HasPrefix(r.Final, "RECONCILIATION_REQUIRED"):
		return &BlockReason{Code: "RECONCILIATION_REQUIRED", Note: "启动对账未通过，需人工核对"}
	case strings.HasPrefix(r.Final, "规约版本不可解析"):
		return &BlockReason{Code: "SPEC_UNRESOLVABLE", Note: "任务绑定的判断规约版本无法解析"}
	case strings.HasPrefix(r.Final, "执行端模型与任务绑定不一致"):
		return &BlockReason{Code: "MODEL_BINDING_MISMATCH", Note: "执行端模型与任务绑定不一致"}
	}
	return &BlockReason{Code: "BLOCKED", Note: "任务已停止，需人工处理"}
}

func modelMismatch(bound, who, actual string) string {
	if actual == "" {
		actual = "（未上报）"
	}
	return fmt.Sprintf("执行端模型与任务绑定不一致，已在调用模型前停止：任务绑定 %s，%s 上报 %s。不会改用其他模型继续，需人工处理。", bound, who, actual)
}

// LeaseRefusal records executors that asked for a run but run another model.
type LeaseRefusal struct {
	Worker string `json:"worker"`
	Model  string `json:"model"` // what the executor reported ("" if nothing)
	Bound  string `json:"bound"`
	First  string `json:"first"`
	Last   string `json:"last"`
	Count  int    `json:"count"`
}

// noteLeaseRefusal keeps the latest refusals on the run. It reports whether a
// new (worker, model) pair was added, so repeated polls do not rewrite state.
// Must hold s.mu.
func (s *Service) noteLeaseRefusal(r *Run, worker, model, bound string) bool {
	for i := range r.LeaseRefusals {
		if f := &r.LeaseRefusals[i]; f.Worker == worker && f.Model == model {
			f.Last, f.Count = now(), f.Count+1
			return false
		}
	}
	r.LeaseRefusals = append(r.LeaseRefusals, LeaseRefusal{Worker: worker, Model: model, Bound: bound, First: now(), Last: now(), Count: 1})
	if len(r.LeaseRefusals) > 20 {
		r.LeaseRefusals = r.LeaseRefusals[len(r.LeaseRefusals)-20:]
	}
	return true
}

// blockRun stops a run for an operator decision and withdraws the current
// executor's lease, so it can write nothing further. Must hold s.mu.
func (s *Service) blockRun(r *Run, why BlockReason, reason string) {
	why.At = now()
	r.Status, r.Final, r.Token, r.Blocked = "blocked", reason, "", &why
}

var errFenced = fmt.Errorf("fenced: this executor's lease was taken over")

// fence checks the caller's token; must be called with s.mu held.
func (s *Service) fence(runID, token string) (*Run, error) {
	if s.storageErr != nil {
		return nil, s.storageErr
	}
	r, ok := s.st.Runs[runID]
	if !ok {
		return nil, fmt.Errorf("unknown run")
	}
	if p := s.h03RunPlan(r); p != nil && p.ExecutionBinding != nil && (s.cfg.H03Profile == nil || p.ExecutionBinding.BusTenant != s.cfg.BusTenant) {
		return nil, errFenced
	}
	if p := s.h03RunPlan(r); p != nil && s.cfg.H03Profile != nil && p.ExecutionBinding == nil {
		return nil, errFenced
	}
	if token == "" || r.Token != token {
		return nil, errFenced
	}
	return r, nil
}

func (s *Service) Heartbeat(runID, token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.fence(runID, token)
	if err != nil {
		return err
	}
	r.LeaseUntil = time.Now().Add(time.Duration(s.cfg.LeaseSeconds) * time.Second)
	return nil
}

// StepGet returns the recorded output if the step already ran (the replay
// reuses it, no model call); otherwise marks it running.
func (s *Service) StepGet(runID, token, step string) (bool, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.fence(runID, token)
	if err != nil {
		return false, "", err
	}
	st, ok := r.Steps[step]
	if !ok {
		return false, "", fmt.Errorf("step %q is not in the approved plan", step)
	}
	if _, remote := s.st.Plans[r.PlanID][r.PlanVersion-1].BusBindings[step]; remote {
		return false, "", fmt.Errorf("remote node requires input-bound call endpoint")
	}
	if st.Status == "done" {
		st.Reused++
		if err := s.save(); err != nil {
			return false, "", err
		}
		return true, st.Output, nil
	}
	st.Status, st.StartedAt, st.Epoch = "running", now(), r.Epoch
	st.Activity = startActivity[expertByID(st.Expert).Kind]
	if err := s.save(); err != nil {
		return false, "", err
	}
	return false, "", nil
}

// toolActs are short enough to fit under a node in the live graph.
var toolActs = map[string]string{
	"get_application":      "读申请材料",
	"get_financials":       "读财务数据",
	"get_industry_report":  "读行业报告",
	"query_bureau_summary": "查征信摘要",
	"query_bureau_full":    "查完整征信",
	"get_related_parties":  "读关联方名单",
	"query_company_bureau": "查关联企业征信",
}

var startActivity = map[string]string{
	"investigate": "开始调查",
	"blackbox":    "拆分子目标",
	"judge":       "按规约判断",
	"write":       "撰写尽调报告",
	"effect":      "准备经网关提交",
}

func (s *Service) StepPut(runID, token, step, output string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.fence(runID, token)
	if err != nil {
		return err
	}
	st, ok := r.Steps[step]
	if !ok {
		return fmt.Errorf("step %q is not in the approved plan", step)
	}
	if st.Status == "done" {
		if st.Output != output {
			return errCallConflict
		}
		return nil
	}
	if st.Call != nil {
		return fmt.Errorf("remote result requires the call commit endpoint")
	}
	if _, remote := s.st.Plans[r.PlanID][r.PlanVersion-1].BusBindings[step]; remote {
		return fmt.Errorf("remote result requires the call commit endpoint")
	}
	st.Status, st.Output, st.FinishedAt = "done", output, now()
	return s.save()
}

// BranchEvent records a fork of a black-box step: the inside of the box is
// not planned ahead, but what it did is still on the record.
func (s *Service) BranchEvent(runID, token, step, goal, status string, chars int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.fence(runID, token)
	if err != nil {
		return err
	}
	st, ok := r.Steps[step]
	if !ok {
		return fmt.Errorf("step %q is not in the approved plan", step)
	}
	if status == "finished" {
		st.Activity = "分支完成：" + goal
		for i := len(st.Branches) - 1; i >= 0; i-- {
			if st.Branches[i].Goal == goal && st.Branches[i].Status == "started" {
				st.Branches[i].Status, st.Branches[i].Chars = "finished", chars
				return s.save()
			}
		}
	}
	st.Activity = "分叉：" + goal
	st.Branches = append(st.Branches, Branch{Goal: goal, Status: status, Chars: chars, At: now()})
	return s.save()
}

func (s *Service) Done(runID, token string, skipped []string, final string, failed string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.fence(runID, token)
	if err != nil {
		return err
	}
	for _, st := range r.Steps {
		if st.Call != nil && st.Status != "done" && st.Status != "failed" {
			if st.Call.Status == "dispatching" {
				st.Call.Status = "unknown"
				st.Status = "unknown"
			}
			r.Status, r.Final = "waiting", "等待远端结果；未确认的调用不会自动重发"
			r.Token = ""
			return s.save()
		}
	}
	if p := s.h03RunPlan(r); p != nil && p.ExecutionBinding != nil {
		if len(skipped) > 0 {
			return fmt.Errorf("required nodes cannot be skipped")
		}
		if failed == "" {
			if err := s.h03DoneCheck(r, p, skipped); err != nil {
				return err
			}
		}
	}
	for _, id := range skipped {
		if st, ok := r.Steps[id]; ok && st.Status != "done" {
			st.Status = "skipped"
		}
	}
	r.Final, r.FinishedAt = final, now()
	r.Status = "done"
	if failed != "" {
		r.Status = "failed"
		r.Final = failed
	}
	r.Token = ""
	return s.save()
}

func judgePromptFor(bs *boundSpec) string {
	var b strings.Builder
	q, _ := bs.spec["question"].(map[string]any)
	fmt.Fprintf(&b, "你是风险判断员。只按已发布的判断规约 %v@%v 作判断，不得自行补充规则。\n\n规则（precedence 越小越优先）：\n", q["question_id"], q["spec_version"])
	if rules, ok := bs.spec["rules"].([]any); ok {
		for _, r := range rules {
			if m, ok := r.(map[string]any); ok {
				fmt.Fprintf(&b, "- precedence %v：%v；例外：%v\n", m["precedence"], m["coverage"], m["exceptions"])
			}
		}
	}
	if res, ok := bs.spec["resolution"].(map[string]any); ok {
		fmt.Fprintf(&b, "\n证据缺失时：%v\n规则未覆盖时：%v\n", res["on_missing_evidence"], res["on_undefined_rule"])
	}
	fmt.Fprintf(&b, "\n术语：资产单位为 USD-millions；逾期按征信记录中的逾期事件计，近六个月窗口只约束上档规则。\n")
	fmt.Fprintf(&b, "规则里的资产和逾期都只指申请人本人：关联方、行业等其它上游产物写进报告，不作为规则事实。\n")
	fmt.Fprintf(&b, "\n可选结论：%s。\n", strings.Join(bs.levels, " | "))
	b.WriteString("\n只输出一个 JSON 对象，不要输出其它文字：\n{\"level\": \"<可选结论之一>\", \"rationale\": \"<一句话依据，引用具体数字>\", \"evidence_steps\": [\"<你依据的上游步骤 id>\"]}\n")
	return b.String()
}

func extractJSON(raw string) (map[string]any, error) {
	i, j := strings.Index(raw, "{"), strings.LastIndex(raw, "}")
	if i < 0 || j <= i {
		return nil, fmt.Errorf("no JSON object in the judgment")
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw[i:j+1]), &m); err != nil {
		return nil, fmt.Errorf("judgment is not valid JSON: %v", err)
	}
	return m, nil
}

func sha(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// nodeExecution is the node execution instance o of one node in a run: the
// four components of adjudication case A (2026-11-30) as this host maps them.
type nodeExecution struct {
	taskID        string
	graphVersion  string
	nodePath      string
	iterationPath string
}

// nodeExecutionOf returns o for one node of the run's current plan. task_id is
// the run, graph_version the plan key, node_path the step, iteration_path the
// loop iteration. Every durable identity of a node execution is built here —
// the adoption operation of a judge node, the remote call, the bound input —
// so the component values are picked in one place, and the operation id and
// the ledger's structured form of o derive from the same four values. The
// graph_version value (the plan revision key, not the plan hash) is the host's
// existing choice; the platform-side ruling on the component values is still
// pending.
func nodeExecutionOf(r *Run, p *Plan, node string) nodeExecution {
	return nodeExecution{taskID: r.ID, graphVersion: p.Key(), nodePath: node, iterationPath: "iteration:0"}
}

// operationID is o as the operation id: the digest of its four components.
func (o nodeExecution) operationID() string {
	return sha(o.taskID, o.graphVersion, o.nodePath, o.iterationPath)
}

// logicalExecution is o in the ledger's structured form, a new value per call.
// The adoption machine keeps the identity it is given, pointer fields
// included, and stamps it on that operation's later effect events. A value
// shared between requests would let a later request change the o that an
// earlier operation's effect events carry. Those events would then differ
// from its adopted event, and the ledger's attribution check would reject
// the file on reopen.
func (o nodeExecution) logicalExecution() *ledger.LogicalExecution {
	return &ledger.LogicalExecution{TaskID: o.taskID, GraphVersion: o.graphVersion,
		NodePath: o.nodePath, IterationPath: o.iterationPath}
}

// adoptionIdentity is the ledger identity of a judgment adoption. The business
// request id stays per run (the outer dedup); the operation id and the
// structured o both come from o. The generation e is not set: its semantics
// are still to be ruled on.
func adoptionIdentity(r *Run, o nodeExecution) ledger.Identity {
	return ledger.Identity{
		BusinessRequestID:  "br-" + strings.ToLower(r.CaseID) + "-" + strings.ToLower(r.ID),
		EvaluationRevision: "er-1",
		OperationID:        o.operationID(),
		LogicalExecution:   o.logicalExecution(),
	}
}

var effectGrants = []ledger.Grant{{Kind: "tool", Selector: "credit.apply", Actions: []string{"execute"}, Effect: "irreversible"}}

// liveGrants are the approver's grants under the run's scenario package.
func (s *Service) liveGrants(r *Run) []ledger.Grant {
	out := []ledger.Grant{}
	for _, g := range s.st.Plans[r.PlanID][r.PlanVersion-1].scenario().holds() {
		out = append(out, ledger.Grant{Kind: g.kind, Selector: g.selector, Actions: g.actions, Effect: g.effect})
	}
	return out
}

// Judgment validates the risk judgment against the published spec and adopts it
// through the festival adoption machine. Returns the normalized step output.
func (s *Service) Judgment(runID, token, step, raw string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.fence(runID, token)
	if err != nil {
		return "", err
	}
	st := r.Steps[step]
	if st == nil || expertByID(st.Expert) == nil || expertByID(st.Expert).Kind != "judge" || st.Call != nil {
		return "", fmt.Errorf("%w: not a local judgment node", errAdoptionRejected)
	}
	bs, err := s.runSpec(r)
	if err != nil {
		return "", err
	}
	j, err := extractJSON(raw)
	if err != nil {
		return "", fmt.Errorf("%w: %v", errJudgmentRejected, err)
	}
	level := fmt.Sprint(j["level"])
	if !contains(bs.levels, level) {
		return "", fmt.Errorf("%w: level %q is not one of %v", errJudgmentRejected, level, bs.levels)
	}
	var evidence []string
	if ev, ok := j["evidence_steps"].([]any); ok {
		for _, e := range ev {
			id := strings.Trim(strings.TrimSpace(fmt.Sprint(e)), "[]")
			id = strings.TrimPrefix(id, "step:")
			st, ok := r.Steps[id]
			if !ok || st.Status != "done" {
				return "", fmt.Errorf("%w: evidence step %q did not run in this case", errJudgmentRejected, id)
			}
			evidence = append(evidence, id+"="+st.Output)
		}
	}
	if len(evidence) == 0 {
		return "", fmt.Errorf("%w: evidence_steps is empty", errJudgmentRejected)
	}
	m, err := s.machine(runID)
	if err != nil {
		return "", s.freeze("adoption ledger", err)
	}
	decision := map[string]any{"level": level, "rationale": j["rationale"], "evidence_steps": j["evidence_steps"], "case": r.CaseID}
	digest, err := adopt.Digest(decision)
	if err != nil {
		return "", err
	}
	grants := []ledger.Grant{{Kind: "data", Selector: "data:credit/evidence/*", Actions: []string{"read"}, Effect: "none"}}
	if strings.HasPrefix(level, "grant-") {
		grants = effectGrants
	}
	q, _ := bs.spec["question"].(map[string]any)
	plan := s.st.Plans[r.PlanID][r.PlanVersion-1]
	o := nodeExecutionOf(r, plan, step)
	identity := adoptionIdentity(r, o)
	// A published legacy judgment keeps its original ledger key on retry.
	// A newly executed node still gets its own structured identity.
	if legacy := "op-" + r.ID; st.Status == "done" && m.State(o.operationID()) == "" && m.State(legacy) != "" {
		identity.OperationID, identity.LogicalExecution = legacy, nil
	}
	req := &adopt.Request{
		AdoptionVersion: adoptionVersion,
		Identity:        identity,
		Versions: ledger.Versions{Evidence: sha(evidence...), Rule: fmt.Sprintf("%v@%v", q["question_id"], q["spec_version"]),
			Model: s.runModel(r), Readout: "risk-readout-1", Policy: r.PlanHash},
		PayloadDigest:    digest,
		GrantsAtDecision: grants,
		Accountability:   &ledger.Accountability{Session: r.ID, Skill: "risk-judge", Role: "customer-manager"},
	}
	// The formal record is the judgment's one commit. It is written before the
	// ledger and the snapshot, so a crash can leave them behind it, not ahead.
	fresh, err := s.commitJudgment(r, o, req, decision, step)
	if err != nil {
		return "", err
	}
	return s.adoptJudgment(r, m, req, judgmentContent{decision: decision, node: step, level: level}, fresh)
}

// adoptJudgment is the ledger half of a judgment: the adoption machine's
// decision, its replay step and, when the machine adopts, the run's published
// decision and node result. A retry the machine has already adopted is served
// with the stored result. A record this call has just written is discarded
// when the machine refuses: a refused request is no formal result.
func (s *Service) adoptJudgment(r *Run, m *adopt.Machine, req *adopt.Request, content judgmentContent,
	fresh *formalRecord) (string, error) {
	out := m.Adopt(req)
	if ledgerWriteFailed(out) {
		// Do not publish a replay step or grant new writes after an uncertain
		// ledger write. Repair/reopen is required, never another model answer.
		s.storageErr = fmt.Errorf("%w: %s", errStorage, out.Detail)
		return "", s.storageErr
	}
	r.ReplaySteps = append(r.ReplaySteps, map[string]any{"op": "adopt", "request": jsonDoc(req)})
	if out.Status != "adopted" && out.Status != "reused" {
		if fresh != nil {
			if err := s.discardFormal(r.ID, req.Identity.OperationID, kindJudgment); err != nil {
				return "", s.freeze("formal record", err)
			}
		}
		if err := s.save(); err != nil {
			return "", err
		}
		if out.Failure == adopt.FailureConflict {
			return "", fmt.Errorf("%w: %s", errCallConflict, out.Detail)
		}
		return "", fmt.Errorf("%w: %s", errAdoptionRejected, out.Detail)
	}
	st := r.Steps[content.node]
	if out.Status == "reused" {
		return s.serveReusedJudgment(st, content.node, content.decision)
	}
	r.Decision, r.DecisionOp = content.decision, req.Identity.OperationID
	r.BusinessReq = req.Identity.BusinessRequestID
	output := judgmentOutput(content.decision)
	// Publish the adopted value and the reusable node result in one snapshot.
	// The executor's later StepPut is idempotent, including a lost HTTP reply.
	st.Activity = "判断已采纳：" + content.level
	st.Status, st.Output, st.FinishedAt = "done", "[step:"+content.node+"]\n"+output, now()
	if err := s.save(); err != nil {
		return "", err
	}
	return output, nil
}

// serveReusedJudgment answers a retry of a judgment the machine has already
// adopted, with the result the node stored. The stored result must be the one
// this retry asks for. The task's decision is not touched: a retry of an
// earlier node does not make that node the decision again.
func (s *Service) serveReusedJudgment(st *StepRec, step string, decision map[string]any) (string, error) {
	prefix := "[step:" + step + "]\n"
	if st.Status != "done" || st.Output != prefix+judgmentOutput(decision) {
		s.storageErr = fmt.Errorf("%w: missing or inconsistent stored judgment for %q", errStorage, step)
		return "", s.storageErr
	}
	if err := s.save(); err != nil {
		return "", err
	}
	return strings.TrimPrefix(st.Output, prefix), nil
}

// record appends a replay step of an effect to the snapshot. op is the
// operation the step is about. It is not read from the run's current decision:
// another judge node may be adopted while an effect waits for the bank, and
// the step must name the operation the ledger files the event under.
func (s *Service) record(r *Run, op, step string, extra map[string]any) {
	entry := map[string]any{"op": step, "op_id": op}
	for k, v := range extra {
		entry[k] = v
	}
	r.ReplaySteps = append(r.ReplaySteps, jsonDoc(entry))
}

// Effect submits the credit application through the gateway: the adoption
// machine must permit the dispatch, the bank is called with the business
// request id as idempotency key, and an unknown outcome is queried, never
// blindly resent.
func (s *Service) Effect(runID, token, step string) (string, error) {
	return s.effectWithBank(runID, token, step, s.bank, s.effectWait)
}

type effectBank interface {
	Submit(string, string) (string, error)
	Query(string) string
}

func (s *Service) effectWithBank(runID, token, step string, bank effectBank, queryWindow time.Duration) (string, error) {
	s.mu.Lock()
	r, err := s.fence(runID, token)
	if err != nil {
		s.mu.Unlock()
		return "", err
	}
	if !s.creditEffectNode(r, step) {
		s.mu.Unlock()
		return "", errAdoptionRejected
	}
	if r.Decision == nil {
		s.mu.Unlock()
		return "", fmt.Errorf("no adopted judgment: nothing may be dispatched")
	}
	level := fmt.Sprint(r.Decision["level"])
	if !strings.HasPrefix(level, "grant-") {
		s.mu.Unlock()
		return "", fmt.Errorf("adopted judgment is %s: no credit application is allowed", level)
	}
	m, err := s.machine(runID)
	if err != nil {
		s.mu.Unlock()
		return "", err
	}
	op, br := r.DecisionOp, r.BusinessReq
	digest, err := adopt.Digest(r.Decision)
	if err != nil {
		s.mu.Unlock()
		return "", err
	}
	scenario := r.Scenario
	rec, err := s.readFormal(runID, op, kindEffect)
	if err != nil {
		err = s.freeze("formal record", err)
		s.mu.Unlock()
		return "", err
	}
	if rec != nil {
		defer s.mu.Unlock()
		if rec.Digest != digest || string(m.State(op)) != effectMachineState(rec.Status) {
			return "", errCallConflict
		}
		return effectOutput(rec.Status, br, level), nil
	}
	state := m.State(op)
	if state == adopt.StateCompleted || state == adopt.StateFailed {
		status := r.ReceiptOf
		s.mu.Unlock()
		if !terminalCreditStatus(status) {
			return "", errAdoptionRejected
		}
		return effectOutput(status, br, level), nil
	}
	if state != adopt.StateAdopted && state != adopt.StateDispatched && state != adopt.StateUnresolved {
		s.mu.Unlock()
		return "", errAdoptionRejected
	}
	if state == adopt.StateAdopted {
		// A released refusal authorizes only its original command.
		if n := len(r.Confirmations); n > 0 {
			b := r.Confirmations[n-1].Binding
			if r.Binding == nil || b != creditConfirmation(r, step, b.RefusalSeq) {
				s.mu.Unlock()
				return "", errCallConflict
			}
		}
		grants := s.liveGrants(r)
		out := m.Dispatch(op, grants)
		if out.Failure == adopt.FailureStorage {
			s.storageErr = fmt.Errorf("%w: %s", errStorage, out.Detail)
			err := s.storageErr
			s.mu.Unlock()
			return "", err
		}
		if out.Event != nil {
			s.record(r, op, "dispatch", map[string]any{"grants": grants})
		}
		if out.Status != "dispatched" {
			failure := errAdoptionRejected
			if out.Failure == adopt.FailurePolicy {
				failure = errJudgmentRejected
				if st := r.Steps[step]; st != nil {
					st.Status, st.Activity, st.FinishedAt = "blocked", "派发被拒，等待控制面重新确认", ""
				}
				var binding *CreditConfirmation
				if r.Binding != nil && out.Event != nil {
					b := creditConfirmation(r, step, out.Event.ArbitrationSeq)
					binding = &b
				}
				s.blockRun(r, BlockReason{Confirmation: binding, Code: "POLICY_REJECTED", Cause: "GRANT_REVOKED", Disposition: "BLOCKED",
					Note: "等待控制面按获准规约重新确认"}, out.Detail)
			}
			saveErr := s.save()
			s.mu.Unlock()
			if saveErr != nil {
				return "", saveErr
			}
			return "", fmt.Errorf("%w: %s", failure, out.Detail)
		}
		if st := r.Steps[step]; st != nil {
			st.Status, st.Activity, st.FinishedAt = "running", "已派发，等银行回执", ""
		}
		saveErr := s.save()
		s.mu.Unlock()
		if saveErr != nil {
			return "", saveErr
		}
		if _, err := bank.Submit(br, scenario); err != nil {
			s.mu.Lock()
			if err := s.recordEffectTransition(r, "mark_unresolved", m.MarkUnresolved(op)); err != nil {
				s.mu.Unlock()
				return "", err
			}
			if r.DecisionOp == op && r.BusinessReq == br && r.Token == token {
				r.Receipt = "结果未知：" + err.Error() + "（不重发，改为查询）"
				r.ReceiptOf = "unknown"
			}
			saveErr := s.save()
			s.mu.Unlock()
			if saveErr != nil {
				return "", saveErr
			}
		}
	} else {
		s.mu.Unlock()
	}
	// The query window limits waiting; only a terminal provider status can
	// complete the step. Resume uses the original ledger operation and bank key.
	deadline := time.Now().Add(queryWindow)
	status := bank.Query(br)
	for !terminalCreditStatus(status) && time.Now().Before(deadline) {
		time.Sleep(min(500*time.Millisecond, time.Until(deadline)))
		status = bank.Query(br)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, leaseErr := s.fence(runID, token)
	if s.storageErr != nil {
		return "", s.storageErr
	}
	current := r.DecisionOp == op && r.BusinessReq == br
	if terminalCreditStatus(status) {
		switch m.State(op) {
		case adopt.StateDispatched, adopt.StateUnresolved:
			if err := s.commitEffect(r, op, digest, effectAnswer{status: status, br: br, level: level}); err != nil {
				return "", err
			}
			if err := s.finishEffect(r, m, op, status); err != nil {
				return "", err
			}
		default:
			rec, err := s.readFormal(runID, op, kindEffect)
			if err != nil {
				return "", s.freeze("formal record", err)
			}
			if rec == nil || rec.Status != status || rec.Digest != digest {
				return "", errCallConflict
			}
		}
		if current && leaseErr == nil {
			r.Receipt, r.ReceiptOf = effectReceipt(status, br, level), status
		}
		if err := s.save(); err != nil {
			return "", err
		}
		if leaseErr != nil {
			return "", leaseErr
		}
		if !current {
			return "", errCallConflict
		}
		return effectOutput(status, br, level), nil
	}
	if leaseErr != nil {
		return "", leaseErr
	}
	if !current {
		return "", errCallConflict
	}
	// A concurrent query may have settled while this caller was waiting.
	// A later nonterminal observation must never regress that terminal result.
	if state := m.State(op); state == adopt.StateCompleted || state == adopt.StateFailed {
		rec, err := s.readFormal(runID, op, kindEffect)
		if err != nil {
			return "", s.freeze("formal record", err)
		}
		if rec != nil && rec.Digest == digest {
			return effectOutput(rec.Status, br, level), nil
		}
		if op == "op-"+r.ID && terminalCreditStatus(r.ReceiptOf) {
			return effectOutput(r.ReceiptOf, br, level), nil
		}
		return "", errCallConflict
	}
	if m.State(op) == adopt.StateDispatched {
		if err := s.recordEffectTransition(r, "mark_unresolved", m.MarkUnresolved(op)); err != nil {
			return "", err
		}
	}
	r.Status, r.Final, r.Token = "waiting", "银行结果待确认，恢复后查询原业务请求", ""
	r.Receipt, r.ReceiptOf = r.Final, "unknown"
	if st := r.Steps[step]; st != nil {
		st.Status, st.Activity = "waiting", r.Final
	}
	if err := s.save(); err != nil {
		return "", err
	}
	return "", errBankOutcomeUnknown
}

func terminalCreditStatus(status string) bool {
	return status == "approved" || status == "declined" || status == "cancelled"
}

// Called under the service lock. Only a committed transition can enter replay.
func (s *Service) recordEffectTransition(r *Run, name string, out adopt.Outcome) error {
	if out.Failure == adopt.FailureStorage {
		s.storageErr = fmt.Errorf("%w: %s", errStorage, out.Detail)
		return s.storageErr
	}
	if out.Event == nil || out.Status == "rejected" {
		return fmt.Errorf("%w: %s", errAdoptionRejected, out.Detail)
	}
	s.record(r, out.Event.Identity.OperationID, name, nil)
	return nil
}

// finishEffect writes the bank's terminal answer into the adoption ledger
// and records the replay step. The record is committed already. When the
// ledger write fails, nothing follows it: no replay step, no receipt, no
// snapshot. The service is frozen, and the next startup completes the ledger
// and the snapshot from the record. It must be called with s.mu held.
func (s *Service) finishEffect(r *Run, m *adopt.Machine, op, status string) error {
	var out adopt.Outcome
	step := "mark_failed"
	if status == "approved" {
		out, step = m.MarkCompleted(op), "mark_completed"
	} else {
		out = m.MarkFailed(op)
	}
	if ledgerWriteFailed(out) {
		return s.freeze("adoption ledger", errors.New(out.Detail))
	}
	s.record(r, op, step, nil)
	return nil
}

// ToolCall serves a member's read-only data tool: the step's contract must
// grant the selector and the case must be this run's; permitted reads go to
// the step's evidence log, refused ones are recorded as violations.
func (s *Service) ToolCall(runID, token, step, tool, arg string) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.fence(runID, token)
	if err != nil {
		r, _, err = s.agentCall(CallCommand{RunID: runID, Token: token, Step: step})
	}
	if err != nil {
		return nil, err
	}
	if p := s.h03RunPlan(r); p != nil && p.ExecutionBinding != nil {
		return nil, fmt.Errorf("engineering profile exposes no member tools")
	}
	st, ok := r.Steps[step]
	if !ok {
		return nil, fmt.Errorf("step %q is not in the approved plan", step)
	}
	e := expertByID(st.Expert)
	t := memberToolByName(tool)
	if t == nil {
		return nil, fmt.Errorf("unknown tool %s", tool)
	}
	sel := t.selector(arg)
	refuse := func(why string) (map[string]any, error) {
		st.Activity = "调用被拒：" + why
		r.Violations = append(r.Violations, fmt.Sprintf("%s %s（%s）调用 %s(%s) 被拒绝：%s", now(), step, e.Name, tool, arg, why))
		if err := s.save(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("refused by contract: %s", why)
	}
	if !contains(e.Tools, tool) {
		return refuse("该专家的契约没有这个工具")
	}
	if !allowedBy(e, sel) {
		return refuse("契约未授权读取 " + sel)
	}
	if t.arg == "case_id" && !strings.EqualFold(arg, r.CaseID) {
		return refuse("只能读取本案件 " + r.CaseID + " 的数据")
	}
	if t.arg == "company_id" && !relatedTo(r.CaseID, arg) {
		return refuse(arg + " 不是本案件的关联方")
	}
	doc, ok := t.fetch(arg)
	if !ok {
		return nil, fmt.Errorf("no data for %s", sel)
	}
	l, err := s.evidLog(runID, step)
	if err != nil {
		return nil, err
	}
	raw, _ := json.Marshal(doc)
	if err := l.Append(evidlog.Entry{Tool: tool, Selector: sel, Caller: step, At: now(), ResultRef: sha(string(raw))}); err != nil {
		return nil, err
	}
	st.Activity = toolActs[tool] + " · " + arg
	if t.arg == "company_id" {
		// Branches run side by side under one step; the company id in the
		// sub-goal tells which branch made this call.
		for i := len(st.Branches) - 1; i >= 0; i-- {
			b := &st.Branches[i]
			if id, _, _ := relatedParty(r.CaseID, b.Goal); b.Status == "started" && strings.EqualFold(id, arg) {
				b.Read, b.Activity = id, toolActs[tool]
				break
			}
		}
	}
	return doc, nil
}

func contains(ss []string, v string) bool {
	for _, s := range ss {
		if s == v {
			return true
		}
	}
	return false
}

// branches must be called with s.mu held.

// credit-demo shows a dynamic plan (f) made explicit and then executed under
// agent-festival contracts: WorkSwarm's planner proposes a team of registered
// experts, yaojun's orchestration module compiles it into a blueprint, the
// festival checkers gate it before approval, an openJiuwen executor runs it
// step by step against this service's ledger, and the festival replay
// verifies the record afterwards. Demo only — not a production component.
package main

import (
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func main() {
	lease, _ := strconv.Atoi(envOr("CREDIT_LEASE_SECONDS", "30"))
	publication, err := builderPublicationFromEnv()
	if err != nil {
		log.Fatal("invalid Builder publication reference configuration")
	}
	queryClient, err := builderHubFromEnv()
	if err != nil {
		log.Fatal("invalid Builder read-only query configuration")
	}
	buildClient, err := builderBuildFromEnv(queryClient)
	if err != nil {
		log.Fatal("invalid Builder build configuration")
	}
	h03Profile, h03Credential, err := h03FromEnv()
	if err != nil {
		log.Fatal("invalid H03 profile configuration")
	}
	cfg := Config{
		H03Profile: h03Profile, H03RuntimeCredential: h03Credential,
		BuilderHubEnabled:  queryClient != nil,
		BuilderPublication: publication,
		BuilderBuild:       buildClient,
		Addr:               envOr("CREDIT_ADDR", ":8091"),
		DataDir:            envOr("CREDIT_DATA", "/data"),
		OrchestratorURL:    envOr("CREDIT_ORCHESTRATOR_URL", "http://orchestrator:8195"),
		PublicURL:          strings.TrimRight(envOr("CREDIT_PUBLIC_URL", ""), "/"),
		Origins:            strings.Split(envOr("CREDIT_ORIGINS", "http://localhost:15192"), ","),
		MemberMCPURL:       envOr("CREDIT_MEMBER_MCP_URL", "http://credit:8091/member-mcp"),
		Model:              envOr("CREDIT_MODEL", "qwen-plus"),
		SpecPath:           envOr("CREDIT_SPEC", "judgment-spec-credit.json"),
		LeaseSeconds:       lease,
		BusRegistryURL:     envOr("CREDIT_RDC_URL", ""),
		BusRegistryToken:   envOr("RDC_REGISTRY_API_TOKEN", ""),
		BusTenant:          envOr("CREDIT_BUS_TENANT", "issue16"),
		ScenarioDir:        envOr("CREDIT_SCENARIO_DIR", ""),
	}
	s, err := OpenService(cfg)
	if err != nil {
		log.Fatal(err)
	}
	if envOr("CREDIT_BANK_TRACE", "") == "1" {
		s.bank.trace = log.Default()
	}
	if raw := envOr("CREDIT_BANK_TERMINAL_DELAY", ""); raw != "" {
		delay, err := time.ParseDuration(raw)
		if err != nil || delay <= 0 {
			log.Fatalf("CREDIT_BANK_TERMINAL_DELAY must be a positive duration, got %q", raw)
		}
		s.bank.TerminalDelay = delay
	}
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcpHandler(s.plannerServer()))
	for _, e := range experts {
		if e.Kind == "investigate" || e.Kind == "blackbox" {
			mux.Handle("/member-mcp/"+e.ID, mcpHandler(s.memberServer(e)))
		}
	}
	s.routes(mux)
	s.builderHubRoutes(mux, queryClient)
	s.builderPublicationRoutes(mux)
	s.builderBuildRoutes(mux, buildClient)
	log.Printf("credit-demo on %s (planner MCP /mcp, member MCP /member-mcp, UI /ui/)", cfg.Addr)
	log.Fatal(http.ListenAndServe(cfg.Addr, s.h03ControlHandler(mux)))
}

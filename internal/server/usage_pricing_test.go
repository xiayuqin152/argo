package server

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"loom/internal/configfile"
	"loom/internal/usagestats"
)

func TestUsagePricingAgentWriteWaitsForApproval(t *testing.T) {
	if isolate(t) {
		return
	}
	// newEnv installs private HOME/XDG paths before constructing registrars.
	e := newEnv(t)
	configPath, err := configfile.Path()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(configPath), 0700); err != nil {
		t.Fatal(err)
	}
	initial := `{"gateway":{"listen":"127.0.0.1:0"},"usage":{"currency":"USD","pricing":{"old":{"input":1}}}}`
	if err := os.WriteFile(configPath, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}
	svc, err := usagestats.New(usagestats.Options{
		StateFile: filepath.Join(e.home, "usage-stats.json"), ConfigFile: configPath, Homes: []usagestats.Home{},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.s.Handler()
	svc.Register(e.s.apiMux)
	caller := cliCaller{Run: "pricing-agent", Agent: true}
	read := agentCLI(t, e, caller, http.MethodGet, "/api/usage/pricing", nil)
	if read.Status != http.StatusOK {
		t.Fatalf("Agent price read: %d %s", read.Status, read.Body)
	}
	write := agentCLI(t, e, caller, http.MethodPut, "/api/usage/pricing", map[string]any{
		"currency": "CNY", "pricing": map[string]any{"new": map[string]float64{"input": 2}},
	})
	if write.Status != http.StatusAccepted || len(e.s.approvals.pending()) != 1 {
		t.Fatalf("Agent price write did not wait for approval: %d %s", write.Status, write.Body)
	}
	got, err := os.ReadFile(configPath)
	if err != nil || string(got) != initial {
		t.Fatalf("unapproved request changed config.json: %s (%v)", got, err)
	}
}

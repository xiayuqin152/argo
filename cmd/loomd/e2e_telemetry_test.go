package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

// This fake stands in for both claude and a Claude-engine wrapper. It never
// calls an Agent CLI or a model; the Go test is the fake OTLP exporter.
const telemetryFakeCLI = `#!/bin/sh
# Write the environment atomically (dump + trailer): the Go test starts
# reading as soon as the file looks ready, and a partial env dump under
# load must not be mistaken for a complete one.
{ env; echo ENV_DONE=1; } > "$LOOM_RUN_DIR/fake-env.tmp" && mv "$LOOM_RUN_DIR/fake-env.tmp" "$LOOM_RUN_DIR/fake-env"
echo "fake agent ready"
while IFS= read -r line; do :; done
`

func TestSessionTelemetryEndToEnd(t *testing.T) {
	e := newE2E(t)
	e.env = append(e.env, "XDG_CACHE_HOME="+filepath.Join(e.base, "cache"), "XDG_RUNTIME_DIR="+filepath.Join(e.base, "runtime"),
		"OTEL_EXPORTER_OTLP_ENDPOINT=http://collector.invalid", "OTEL_EXPORTER_OTLP_HEADERS=Authorization=external-token",
		"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT=http://logs.invalid", "OTEL_EXPORTER_OTLP_LOGS_PROTOCOL=grpc", "OTEL_EXPORTER_OTLP_LOGS_HEADERS=Authorization=other-token")
	writeFile(t, filepath.Join(e.base, "bin", "fakeotelcc"), telemetryFakeCLI, 0755)
	t.Parallel()
	config := filepath.Join(e.base, "config", "loom", "config.json")
	writeFile(t, config, `{"gateway":{"listen":"127.0.0.1:0"},"profiles":[{"name":"FakeOTel","engine":"claude","command":"fakeotelcc"}]}`, 0600)
	// Finish the port fixture after Parallel and before the immutability
	// snapshot. Startup and telemetry must preserve this ready configuration.
	e.prepareGateway()
	home := filepath.Join(e.base, "home")
	// The daemon must resolve native Claude/Codex state in this private HOME,
	// not in a CLAUDE_CONFIG_DIR/CODEX_HOME inherited from the caller.
	claudeHome := filepath.Join(home, ".claude")
	codexHome := filepath.Join(home, ".codex")
	if err := os.MkdirAll(claudeHome, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(codexHome, 0700); err != nil {
		t.Fatal(err)
	}
	e.env = append(e.env, "CLAUDE_CONFIG_DIR="+claudeHome, "CODEX_HOME="+codexHome)
	writeFile(t, filepath.Join(home, ".claude", "settings.json"), `{"model":"user-model","env":{"OTEL_METRICS_EXPORTER":"console"}}`, 0600)
	writeFile(t, filepath.Join(home, ".codex", "config.toml"), "model = \"user-model\"\n", 0600)
	beforeClaude, beforeCodex := treeHash(t, filepath.Join(home, ".claude")), treeHash(t, filepath.Join(home, ".codex"))
	beforeConfig, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	e.startDaemon()
	token, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(token)
	proj := filepath.Join(home, "project")
	writeFile(t, filepath.Join(proj, "README.md"), "OTel test\n", 0644)
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("telemetry", []string{proj}, &ws); c != 200 {
		t.Fatalf("workspace: %d", c)
	}
	var source term
	if c := e.api("POST", "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": "FakeOTel"}, &source); c != 200 || source.Agent == nil {
		t.Fatalf("agent launch: %d", c)
	}
	env := telemetryTestEnvironment(t, e, source.Agent.Run)
	if env["CLAUDE_CODE_ENABLE_TELEMETRY"] != "1" || env["OTEL_EXPORTER_OTLP_PROTOCOL"] != "http/json" || env["OTEL_EXPORTER_OTLP_LOGS_PROTOCOL"] != "http/json" || !strings.HasPrefix(env["OTEL_EXPORTER_OTLP_ENDPOINT"], "http://127.0.0.1:") || env["OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"] != env["OTEL_EXPORTER_OTLP_ENDPOINT"]+"/v1/logs" || env["OTEL_EXPORTER_OTLP_LOGS_HEADERS"] != env["OTEL_EXPORTER_OTLP_HEADERS"] {
		t.Fatal("agent did not receive the local session exporter overrides")
	}
	if strings.Contains(env["OTEL_EXPORTER_OTLP_HEADERS"], "external-token") || strings.Contains(env["OTEL_EXPORTER_OTLP_HEADERS"], "other-token") {
		t.Fatal("user headers merged into local credential")
	}
	// Give native fork a completed message. The same CLI gets a new run and
	// credential through the shared launch path.
	runDir := filepath.Join(e.base, "state", "loom", "sessions", source.Agent.Run)
	var manifest model.Manifest
	b, err := os.ReadFile(filepath.Join(runDir, "manifest.json"))
	if err != nil || json.Unmarshal(b, &manifest) != nil {
		t.Fatal("cannot read source manifest")
	}
	transcript := filepath.Join(home, ".claude", "projects", providers.ClaudeProjectPath(proj), manifest.RootSessionID+".jsonl")
	if treeHash(t, filepath.Join(home, ".claude")) != beforeClaude {
		t.Fatal("agent launch changed global Claude configuration")
	}
	writeFile(t, transcript, `{"type":"assistant","timestamp":"2026-10-31T00:00:00Z","message":{"role":"assistant","content":[{"type":"text","text":"ready"}],"usage":{"input_tokens":100,"output_tokens":20,"cache_read_input_tokens":900}}}`+"\n", 0600)
	// Native records are allowed to grow; only global configuration is fixed.
	beforeClaude = treeHash(t, filepath.Join(home, ".claude"))
	var fork term
	if c := e.api("POST", "/api/agents/"+source.Agent.Run+"/fork", map[string]any{}, &fork); c != 200 || fork.Agent == nil {
		t.Fatalf("native fork: %d", c)
	}
	forkEnv := telemetryTestEnvironment(t, e, fork.Agent.Run)
	if forkEnv["OTEL_EXPORTER_OTLP_HEADERS"] == env["OTEL_EXPORTER_OTLP_HEADERS"] {
		t.Fatal("fork shares source credential")
	}
	// Native OTel logs carry no trusted Loom run id: a forged run attribute
	// cannot route this source export into the fork.
	body := `{"resourceLogs":[{"scopeLogs":[{"logRecords":[{"body":{"stringValue":"claude_code.api_request"},"attributes":[{"key":"duration_ms","value":{"stringValue":"250"}},{"key":"input_tokens","value":{"intValue":"100"}},{"key":"cache_read_tokens","value":{"intValue":"900"}},{"key":"loom.run_id","value":{"stringValue":"` + fork.Agent.Run + `"}}]}]}]}]}`
	telemetryTestExport(t, env, body)
	var team struct {
		Usage struct {
			Context   int                   `json:"context"`
			Telemetry *model.TelemetryUsage `json:"telemetry"`
		} `json:"usage"`
		Revision string `json:"revision"`
	}
	waitUsage := func(count int64) {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			if c := e.api("GET", "/api/agents/"+source.Agent.Run, nil, &team); c == 200 && team.Usage.Telemetry != nil && team.Usage.Telemetry.Requests == count {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("usage never reached %d: %+v", count, team.Usage.Telemetry)
	}
	waitUsage(1)
	if team.Usage.Context != 1000 || team.Usage.Telemetry.CacheHitRate != 0.9 || team.Usage.Telemetry.Latest.DurationMS != 250 {
		t.Fatalf("native/OTLP team usage: %+v", team.Usage)
	}
	firstRevision := team.Revision
	var cards []struct {
		Run   string `json:"run"`
		Usage struct {
			Telemetry *model.TelemetryUsage `json:"telemetry"`
		} `json:"usage"`
	}
	if c := e.api("GET", "/api/agents?ws="+ws.ID, nil, &cards); c != 200 {
		t.Fatalf("agent cards: %d", c)
	}
	for _, card := range cards {
		if card.Run == source.Agent.Run && (card.Usage.Telemetry == nil || card.Usage.Telemetry.Requests != 1) {
			t.Fatal("card omitted run usage")
		}
		if card.Run == fork.Agent.Run && card.Usage.Telemetry != nil {
			t.Fatal("forged payload crossed run boundary")
		}
	}
	// Restarting serve leaves both the PTY and its existing OTLP endpoint alive.
	if out, err := e.loomd("stop"); err != nil {
		t.Fatalf("stop: %v %s", err, out)
	}
	e.startDaemon()
	telemetryTestExport(t, env, `{"resourceLogs":[{"scopeLogs":[{"logRecords":[{"body":{"stringValue":"claude_code.api_error"},"attributes":[{"key":"status_code","value":{"intValue":"429"}},{"key":"error","value":{"stringValue":"rate limited"}},{"key":"duration_ms","value":{"doubleValue":40}}]}]}]}]}`)
	waitUsage(2)
	if team.Usage.Telemetry.Errors != 1 || team.Usage.Telemetry.LastError == nil || team.Usage.Telemetry.LastError.StatusCode != 429 || team.Revision == firstRevision {
		t.Fatalf("restart/error accounting: %+v", team.Usage.Telemetry)
	}
	var terms []term
	if c := e.api("GET", "/api/terminals?ws="+ws.ID, nil, &terms); c != 200 {
		t.Fatalf("terminals: %d", c)
	}
	for _, tm := range terms {
		if !tm.Alive {
			t.Fatalf("serve restart ended fake agent %s", tm.ID)
		}
	}
	if after, err := os.ReadFile(config); err != nil || string(after) != string(beforeConfig) || treeHash(t, filepath.Join(home, ".claude")) != beforeClaude || treeHash(t, filepath.Join(home, ".codex")) != beforeCodex {
		t.Fatal("telemetry changed global configuration")
	}
}

func telemetryTestEnvironment(t *testing.T, e *e2e, run string) map[string]string {
	t.Helper()
	path := filepath.Join(e.base, "state", "loom", "sessions", run, "fake-env")
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil && strings.Contains(string(b), "ENV_DONE=1") {
			env := map[string]string{}
			for _, line := range strings.Split(string(b), "\n") {
				k, v, ok := strings.Cut(line, "=")
				if ok {
					env[k] = v
				}
			}
			return env
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("fake agent did not receive exporter environment")
	return nil
}

func telemetryTestExport(t *testing.T, env map[string]string, payload string) {
	t.Helper()
	req, err := http.NewRequest("POST", env["OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"], strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	k, v, _ := strings.Cut(env["OTEL_EXPORTER_OTLP_HEADERS"], "=")
	req.Header.Set(k, v)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 || strings.TrimSpace(string(b)) != "{}" {
		t.Fatalf("fake exporter: %d %s %v", resp.StatusCode, b, err)
	}
}

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/testisolate"
)

func TestE2ETaskWithSharedRules(t *testing.T) {
	e := newE2E(t)
	bin := filepath.Join(e.base, "bin")
	installFakeClaude(t, bin)
	t.Parallel()
	for i, kv := range e.env {
		if strings.HasPrefix(kv, "PATH=") {
			e.env[i] = "PATH=" + testisolate.Path(bin)
		}
	}
	e.env = append(e.env, "LOOM_CLI_PATH="+bin)
	if err := os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(`{"tasks":{"maxCPU":1,"maxMem":1},"profiles":[{"name":"CC","command":"claude","engine":"claude"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(e.base, "repo")
	workloadRepo(t, repo)
	rulesA, rulesB := filepath.Join(e.base, "a.md"), filepath.Join(e.base, "b.md")
	if err := os.WriteFile(rulesA, []byte("规则甲：先写测试"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rulesB, []byte("规则乙：中文注释"), 0600); err != nil {
		t.Fatal(err)
	}
	firstID := func(out string) string { return strings.TrimSpace(strings.SplitN(out, "\n", 2)[0]) }
	promptOf := func(id string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(e.state, "loom", "tasks", id, "prompt.md"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	out, code := e.loomdIn(nil, "task", "start", "--cli", "CC", "--autonomy", "full", "-w", repo,
		"--with", rulesA, "--with", rulesB, "实现导出")
	if code != 0 {
		t.Fatalf("start with rules: %d %s", code, out)
	}
	id := firstID(out)
	if out, code := e.loomdIn(nil, "task", "wait", id, "--timeout", "30"); code != 0 {
		t.Fatalf("wait: %d %s", code, out)
	}
	prompt := promptOf(id)
	ia, ib, task := strings.Index(prompt, "规则甲：先写测试"), strings.Index(prompt, "规则乙：中文注释"), strings.Index(prompt, "任务：\n实现导出")
	if ia < 0 || ib < 0 || ia >= ib || ib >= task {
		t.Fatalf("prompt order: %q", prompt)
	}
	var meta struct {
		With []struct {
			Path   string `json:"path"`
			SHA256 string `json:"sha256"`
		} `json:"with"`
	}
	statusOut, code := e.loomdIn(nil, "task", "status", id, "--json")
	if code != 0 || json.Unmarshal([]byte(statusOut), &meta) != nil || len(meta.With) != 2 || meta.With[0].Path != rulesA || meta.With[1].Path != rulesB || meta.With[0].SHA256 == "" {
		t.Fatalf("with meta: %d %s", code, statusOut)
	}

	// send does not reattach the shared rules.
	out, code = e.loomdIn(nil, "task", "send", id, "-t", "继续")
	if code != 0 {
		t.Fatalf("send: %d %s", code, out)
	}
	sent := firstID(out)
	if out, code := e.loomdIn(nil, "task", "wait", sent, "--timeout", "30"); code != 0 {
		t.Fatalf("wait sent: %d %s", code, out)
	}
	if p := promptOf(sent); strings.Contains(p, "规则甲") || strings.Contains(p, "规则乙") {
		t.Fatalf("send reattached rules: %q", p)
	}

	// --again reuses the original prompt, including the rules.
	out, code = e.loomdIn(nil, "task", "start", "--again", id)
	if code != 0 {
		t.Fatalf("again: %d %s", code, out)
	}
	again := firstID(out)
	if out, code := e.loomdIn(nil, "task", "wait", again, "--timeout", "30"); code != 0 {
		t.Fatalf("wait again: %d %s", code, out)
	}
	if p := promptOf(again); !strings.Contains(p, "规则甲") || !strings.Contains(p, "规则乙") {
		t.Fatalf("again lost rules: %q", p)
	}
	if out, code := e.loomdIn(nil, "task", "start", "--again", id, "--with", rulesA); code == 0 || !strings.Contains(out, "--with") {
		t.Fatalf("again accepted --with: %d %s", code, out)
	}
	if out, code := e.loomdIn(nil, "task", "start", "--cli", "CC", "-w", repo, "--with", filepath.Join(e.base, "missing.md"), "x"); code == 0 || !strings.Contains(out, "读取共享规则") {
		t.Fatalf("missing rule accepted: %d %s", code, out)
	}
}

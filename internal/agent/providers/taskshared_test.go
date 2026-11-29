package providers

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrependSharedRulesKeepsOrderAndHashes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.md"), filepath.Join(dir, "b.md")
	if err := os.WriteFile(a, []byte("规则 A"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte("规则 B\n"), 0600); err != nil {
		t.Fatal(err)
	}
	prompt, with, err := prependSharedRules("做任务", []string{a, b})
	if err != nil {
		t.Fatal(err)
	}
	if len(with) != 2 || with[0].Path != a || with[1].Path != b {
		t.Fatalf("meta: %+v", with)
	}
	sum := sha256.Sum256([]byte("规则 A"))
	if with[0].SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("hash: %s", with[0].SHA256)
	}
	ia, ib, task := strings.Index(prompt, "规则 A"), strings.Index(prompt, "规则 B"), strings.Index(prompt, "任务：\n做任务")
	if ia < 0 || ib < 0 || ia >= ib || ib >= task {
		t.Fatalf("order: %q", prompt)
	}
	if _, _, err := prependSharedRules("x", []string{filepath.Join(dir, "missing.md")}); err == nil || !strings.Contains(err.Error(), "读取共享规则") {
		t.Fatalf("missing file: %v", err)
	}
	if _, _, err := prependSharedRules("x", []string{dir}); err == nil || !strings.Contains(err.Error(), "目录") {
		t.Fatalf("directory: %v", err)
	}
}

func TestStartTaskRecordsWithFilesAndDoesNotRepeatOnSendOrAgain(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	rules := filepath.Join(dir, "rules.md")
	if err := os.WriteFile(rules, []byte("必须跑 go test"), 0600); err != nil {
		t.Fatal(err)
	}
	fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "rec"), jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	runner := testRunner(t, dir)
	done := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "claude", Workdir: dir, Prompt: "实现导出", With: []string{rules}}, runner))
	if len(done.With) != 1 || done.With[0].Path != rules || done.With[0].SHA256 == "" {
		t.Fatalf("meta with: %+v", done.With)
	}
	prompt, err := os.ReadFile(filepath.Join(mustTaskDir(t, done.ID), "prompt.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(prompt), "必须跑 go test") || !strings.Contains(string(prompt), "任务：\n实现导出") {
		t.Fatalf("prompt: %s", prompt)
	}

	// send continues the native session; the rule text is not reattached.
	sent := tasker{t}.await(SendTask(done.ID, "继续", testRunner(t, dir)))
	if out, err := os.ReadFile(filepath.Join(mustTaskDir(t, sent.ID), "prompt.md")); err != nil || strings.Contains(string(out), "必须跑 go test") {
		t.Fatalf("send reattached rules: %s %v", out, err)
	}
	// --again reuses the original prompt (rules included) and records the
	// same rule metadata.
	again := tasker{t}.await(AgainTask(done.ID, TaskSpec{}, testRunner(t, dir)))
	if len(again.With) != 1 || again.With[0].Path != rules {
		t.Fatalf("again with: %+v", again.With)
	}
	if out, err := os.ReadFile(filepath.Join(mustTaskDir(t, again.ID), "prompt.md")); err != nil || !strings.Contains(string(out), "必须跑 go test") {
		t.Fatalf("again prompt: %s %v", out, err)
	}
	if _, err := AgainTask(done.ID, TaskSpec{With: []string{rules}}, testRunner(t, dir)); err == nil || !strings.Contains(err.Error(), "--with") {
		t.Fatalf("again with rules: %v", err)
	}
}

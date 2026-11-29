package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/skills"
)

func TestArgoCLISkillsInstallAndRollback(t *testing.T) {
	e := newE2E(t)
	var cli *argoCLIE2E
	request := func(args ...string) (string, error) {
		if cli != nil {
			return cli.approvedCall(append([]string{"skills"}, args...)...)
		}
		cmd := exec.Command(e.bin, append([]string{"cli", "skills"}, args...)...)
		cmd.Env = e.env
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	call := func(out any, args ...string) {
		t.Helper()
		b, err := request(args...)
		if err != nil {
			t.Fatalf("skills %v: %s %v", args, b, err)
		}
		if out != nil {
			if err = json.Unmarshal([]byte(b), out); err != nil {
				t.Fatalf("%s: %v", b, err)
			}
		}
	}
	var list struct{ Skills []skills.Package }
	call(&list, "list")
	if len(list.Skills) != 1 || list.Skills[0].Name != "argo-cli" {
		t.Fatal("offline embedded list", list)
	}
	e.startDaemon()
	cli = newArgoCLIE2E(e, "", "")
	source := filepath.Join(e.base, "source")
	if err := os.MkdirAll(source, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(version string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(source, "SKILL.md"), []byte("# "+version), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("v1")
	var review skills.Review
	call(&review, "install", "--scope", "global", "--cli", "claude", "--name", "cli-demo", "--source", source)
	if review.ID == "" {
		t.Fatal("no review returned")
	}
	var content struct{ Content string }
	call(&content, "show", "--review", review.ID, "--path", "SKILL.md")
	if content.Content != "# v1" {
		t.Fatal("review content", content)
	}
	target := filepath.Join(e.base, "home/.claude/skills/cli-demo/SKILL.md")
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("preview changed user target", err)
	}
	// A reviewed install remains pending, and a rejection leaves the target
	// absent. Neither the Agent nor the bearer API can act as the user page.
	pending, err := cli.call("skills", "install", "--review", review.ID)
	if err != nil {
		t.Fatalf("submit install: %v %s", err, pending)
	}
	var receipt struct {
		ID, StatusURL string
		Pending       bool
	}
	if err := json.Unmarshal([]byte(pending), &receipt); err != nil || !receipt.Pending || receipt.ID == "" {
		t.Fatalf("install approval: %s (%v)", pending, err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("pending install changed target", err)
	}
	if raw, err := cli.call("api", "POST", receipt.StatusURL+"/approve"); err == nil || !strings.Contains(raw, "JSON 接口列表") {
		t.Fatalf("Agent self-approval: %v %s", err, raw)
	}
	if code := e.api("POST", receipt.StatusURL+"/approve", nil, nil); code != 403 {
		t.Fatalf("bearer approved Agent request: %d", code)
	}
	if view := cli.decide(pending, "reject"); view.Status != "rejected" || len(view.Result) != 0 {
		t.Fatalf("reject install: %+v", view)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("rejected install changed target", err)
	}
	call(nil, "install", "--review", review.ID)
	write("v2")
	call(&review, "install", "--scope", "global", "--cli", "claude", "--name", "cli-demo", "--source", source)
	call(nil, "install", "--review", review.ID)
	call(&review, "rollback", "--scope", "global", "--cli", "claude", "--name", "cli-demo")
	if review.Action != "rollback" {
		t.Fatal("not rollback", review)
	}
	call(nil, "rollback", "--review", review.ID)
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "# v1" {
		t.Fatal("rollback content", string(data), err)
	}
	call(&list, "list", "--scope", "global", "--cli", "claude")
	if len(list.Skills) != 1 || list.Skills[0].Name != "cli-demo" {
		t.Fatal("selected discovery", list)
	}
	var show struct{ History []skills.Record }
	call(&show, "show", "--scope", "global", "--cli", "claude", "--name", "cli-demo")
	if len(show.History) != 3 {
		t.Fatal("missing history", show)
	}
	b, err := request("install", "--source", source)
	if err == nil || !strings.Contains(string(b), "请选择") {
		t.Fatal("missing explicit target accepted", string(b), err)
	}
	// Uninstall requires both --confirm and the user page approval before the
	// skill directory and its backups are removed.
	if b, err = request("uninstall", "--scope", "global", "--cli", "claude", "--name", "cli-demo"); err == nil || !strings.Contains(string(b), "--confirm") {
		t.Fatal("uninstall without confirmation accepted", string(b), err)
	}
	if _, err = os.Stat(target); err != nil {
		t.Fatal("refused uninstall changed the target", err)
	}
	if b, err = request("uninstall", "--scope", "global", "--cli", "claude", "--name", "cli-demo", "--confirm"); err != nil {
		t.Fatalf("confirmed uninstall: %s %v", b, err)
	}
	if _, err = os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("uninstall left the skill directory", err)
	}
	versionDir := filepath.Join(e.state, "loom", "skills", "versions")
	if vers, _ := os.ReadDir(versionDir); len(vers) != 0 {
		t.Fatalf("uninstall left version backups: %d", len(vers))
	}
	if b, err = request("uninstall", "--scope", "builtin", "--cli", "claude", "--name", "x", "--confirm"); err == nil || (!strings.Contains(string(b), "global|workspace") && !strings.Contains(string(b), "builtin")) {
		t.Fatal("builtin uninstall accepted", string(b), err)
	}
}

func TestArgoCLISessionShowRejectsLegacyBeforeAfter(t *testing.T) {
	e := newE2E(t)
	for _, flag := range []string{"--before", "--after=10"} {
		cmd := exec.Command(e.bin, "cli", "session", "show", "abc123", flag)
		cmd.Env = e.env
		b, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("session show %s accepted", flag)
		}
		if !strings.Contains(string(b), "session transcript") {
			t.Fatalf("session show %s did not point to transcript: %s", flag, b)
		}
	}
}

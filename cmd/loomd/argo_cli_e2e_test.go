package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"loom/internal/auth"
)

// argoCLIE2E runs CLI calls below a real managed fake Agent, so the control
// socket proves the caller's workspace independently of the test runner's
// process ancestry. Global/destructive calls still require the private page's
// approval; --review and --confirm are never treated as that approval.
type argoCLIE2E struct {
	e        *e2e
	terminal string
	dir      string
	cookie   *http.Cookie
	pageKey  string
}

type cliApprovalView struct {
	ID, Status, Error string
	HTTPStatus        int
	Result            json.RawMessage
}

func newArgoCLIE2E(e *e2e, ws, cwd string) *argoCLIE2E {
	e.t.Helper()
	token, err := e.loomd("token")
	if err != nil {
		e.t.Fatal(err)
	}
	e.token = strings.TrimSpace(token)
	if ws == "" {
		cwd = filepath.Join(e.base, "cli-caller")
		if err := os.MkdirAll(cwd, 0700); err != nil {
			e.t.Fatal(err)
		}
		var workspace struct{ ID string }
		if code := e.project("CLI caller", []string{cwd}, &workspace); code != http.StatusOK || workspace.ID == "" {
			e.t.Fatalf("caller workspace: %d %+v", code, workspace)
		}
		ws = workspace.ID
	}
	fake := filepath.Join(e.base, "bin", "cli-caller")
	script := e.fakeCLI("#!/bin/sh\n" +
		"if [ -z \"$LOOM_RUN_ID\" ] || [ \"$1\" = --version ]; then echo codex-cli-fixture; exit 0; fi\n" +
		"D=" + shellQuote(filepath.Join(e.base, "cli-calls")) + "/\"$LOOM_RUN_ID\"\n" +
		"mkdir -p \"$D\"\n" +
		"printf ready > \"$D/ready\"\n" +
		"while :; do\n" +
		"  if [ -f \"$D/request\" ]; then\n" +
		"    /bin/sh \"$D/request\" > \"$D/output\" 2>&1\n" +
		"    code=$?\n" +
		"    rm \"$D/request\"\n" +
		"    printf '%s' \"$code\" > \"$D/code.tmp\"\n" +
		"    mv \"$D/code.tmp\" \"$D/code\"\n" +
		"  fi\n" +
		"  sleep 0.05\n" +
		"done\n")
	if err := os.WriteFile(fake, []byte(script), 0700); err != nil {
		e.t.Fatal(err)
	}
	if code := e.api("POST", "/api/agents/profiles", map[string]string{"action": "add", "command": fake, "name": "CLI caller fixture", "engine": "codex"}, nil); code != http.StatusOK {
		e.t.Fatalf("caller profile: %d", code)
	}
	c := &argoCLIE2E{e: e}
	c.bind(ws, cwd)
	return c
}

func (c *argoCLIE2E) bind(ws, cwd string) {
	c.e.t.Helper()
	if c.terminal != "" {
		if code := c.e.api("DELETE", "/api/terminals/"+c.terminal, nil, nil); code != http.StatusOK {
			c.e.t.Fatalf("close previous caller: %d", code)
		}
	}
	var caller term
	if code := c.e.api("POST", "/api/agents", map[string]string{"ws": ws, "cwd": cwd, "profile": "CLI caller fixture"}, &caller); code != http.StatusOK || caller.ID == "" || caller.Agent == nil {
		c.e.t.Fatalf("caller Agent: %d %+v", code, caller)
	}
	c.terminal = caller.ID
	c.dir = filepath.Join(c.e.base, "cli-calls", caller.Agent.Run)
	waitFor(c.e.t, filepath.Join(c.dir, "ready"), func(s string) bool { return s == "ready" }, "fake CLI caller ready")
	raw, err := c.call("context")
	var identity struct{ Run, Terminal, Workspace string }
	if err != nil || json.Unmarshal([]byte(raw), &identity) != nil || identity.Workspace != ws || identity.Run != caller.Agent.Run || identity.Terminal != caller.ID {
		c.e.t.Fatalf("authenticated caller context: %s (%v)", raw, err)
	}
}

func (c *argoCLIE2E) call(args ...string) (string, error) {
	c.e.t.Helper()
	if err := os.Remove(filepath.Join(c.dir, "code")); err != nil && !os.IsNotExist(err) {
		c.e.t.Fatal(err)
	}
	parts := []string{shellQuote(c.e.bin), "cli"}
	for _, arg := range args {
		parts = append(parts, shellQuote(arg))
	}
	if err := os.WriteFile(filepath.Join(c.dir, "request.tmp"), []byte(strings.Join(parts, " ")+"\n"), 0600); err != nil {
		c.e.t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(c.dir, "request.tmp"), filepath.Join(c.dir, "request")); err != nil {
		c.e.t.Fatal(err)
	}
	waitFor(c.e.t, filepath.Join(c.dir, "code"), func(s string) bool { return s != "" }, "CLI "+strings.Join(args, " "))
	raw, err := os.ReadFile(filepath.Join(c.dir, "output"))
	if err != nil {
		c.e.t.Fatal(err)
	}
	status, err := os.ReadFile(filepath.Join(c.dir, "code"))
	if err != nil {
		c.e.t.Fatal(err)
	}
	code, err := strconv.Atoi(string(status))
	if err != nil {
		c.e.t.Fatal(err)
	}
	if code != 0 {
		return string(raw), fmt.Errorf("CLI exit %d", code)
	}
	return string(raw), nil
}

func (c *argoCLIE2E) approvedCall(args ...string) (string, error) {
	c.e.t.Helper()
	raw, err := c.call(args...)
	var receipt struct{ Pending bool }
	if err != nil || json.Unmarshal([]byte(raw), &receipt) != nil || !receipt.Pending {
		return raw, err
	}
	view := c.decide(raw, "approve")
	if view.Status == "failed" {
		return string(view.Result), fmt.Errorf("HTTP %d: %s", view.HTTPStatus, view.Error)
	}
	if view.Status != "executed" || view.HTTPStatus < 200 || view.HTTPStatus >= 300 {
		c.e.t.Fatalf("approval did not execute: %+v", view)
	}
	return string(view.Result), nil
}

func (c *argoCLIE2E) decide(raw, action string) cliApprovalView {
	c.e.t.Helper()
	var receipt struct {
		Pending       bool
		ID, StatusURL string
	}
	if err := json.Unmarshal([]byte(raw), &receipt); err != nil || !receipt.Pending || receipt.ID == "" || receipt.StatusURL != "/api/agent-approvals/"+receipt.ID {
		c.e.t.Fatalf("missing pending approval: %s (%v)", raw, err)
	}
	var pending cliApprovalView
	status, err := c.call("api", "GET", receipt.StatusURL)
	if err != nil || json.Unmarshal([]byte(status), &pending) != nil || pending.Status != "pending" || len(pending.Result) != 0 {
		c.e.t.Fatalf("pending approval: %s (%v)", status, err)
	}
	if c.cookie == nil {
		c.openPage()
	}
	base := fmt.Sprintf("http://127.0.0.1:%d", c.e.port())
	req, err := http.NewRequest("POST", base+receipt.StatusURL+"/"+action, nil)
	if err != nil {
		c.e.t.Fatal(err)
	}
	req.AddCookie(c.cookie)
	req.Header.Set("Origin", base)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set(auth.PageKeyHeader, c.pageKey)
	resp, err := client.Do(req)
	if err != nil {
		c.e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		c.e.t.Fatal(err)
	}
	var view cliApprovalView
	if err := json.Unmarshal(b, &view); err != nil || resp.StatusCode != http.StatusOK || view.ID != receipt.ID {
		c.e.t.Fatalf("page %s: HTTP %d %s (%v)", action, resp.StatusCode, b, err)
	}
	status, err = c.call("api", "GET", receipt.StatusURL)
	var observed cliApprovalView
	if err != nil || json.Unmarshal([]byte(status), &observed) != nil || observed.ID != view.ID || observed.Status != view.Status || observed.HTTPStatus != view.HTTPStatus {
		c.e.t.Fatalf("caller approval result: %s (%v), page result %+v", status, err, view)
	}
	c.e.t.Logf("page %s approval %s: %s (HTTP %d)", action, view.ID, view.Status, view.HTTPStatus)
	return observed
}

func (c *argoCLIE2E) openPage() {
	c.e.t.Helper()
	noRedirect := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	base := fmt.Sprintf("http://127.0.0.1:%d", c.e.port())
	req, err := http.NewRequest("GET", base+"/?t="+c.e.token, nil)
	if err != nil {
		c.e.t.Fatal(err)
	}
	req.Header.Set("Sec-Fetch-Site", "none")
	resp, err := noRedirect.Do(req)
	if err != nil {
		c.e.t.Fatal(err)
	}
	defer resp.Body.Close()
	_, key, _ := strings.Cut(resp.Header.Get("Location"), "#loom-key=")
	key, _, _ = strings.Cut(key, "&loom-editor=")
	if resp.StatusCode != http.StatusSeeOther || len(resp.Cookies()) != 1 || len(key) != 64 {
		c.e.t.Fatalf("page token link: HTTP %d, cookies=%d, key length=%d", resp.StatusCode, len(resp.Cookies()), len(key))
	}
	c.cookie, c.pageKey = resp.Cookies()[0], key
}

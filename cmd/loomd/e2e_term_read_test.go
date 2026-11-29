package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// FT107-01 through the real binary: a script in an Argo terminal (LOOM_* set
// by ptyd) lists, reads and waits on another terminal of its workspace, is
// refused another workspace's (also when it claims to be that workspace's
// terminal), and gets the documented exit statuses. A call from outside any
// terminal and one from a readonly background task are refused before
// anything is read.
func TestTerminalReadCLI(t *testing.T) {
	e := newE2E(t)
	out := filepath.Join(e.base, "out")
	projA, projB := filepath.Join(e.base, "home", "a"), filepath.Join(e.base, "home", "b")
	for _, d := range []string{out, projA, projB} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	// A readonly task the caller claims to belong to (LOOM_TASK_ID).
	task := filepath.Join(e.state, "loom", "tasks", "t-ro", "meta.json")
	os.MkdirAll(filepath.Dir(task), 0700)
	if err := os.WriteFile(task, []byte(`{"id":"t-ro","autonomy":"readonly","status":"running","engine":"claude","cli":"claude"}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Parallel()
	e.startDaemon()
	tok, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(tok)
	var wsA, wsB struct {
		ID string `json:"id"`
	}
	if e.project("a", []string{projA}, &wsA) != http.StatusOK || e.project("b", []string{projB}, &wsB) != http.StatusOK {
		t.Fatal("workspaces")
	}
	open := func(ws, cwd, script string) string {
		t.Helper()
		var v term
		if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": cwd, "command": []string{"/bin/sh", "-c", script}}, &v); c != http.StatusOK {
			t.Fatalf("terminal: %d", c)
		}
		t.Cleanup(func() { e.api(http.MethodDelete, "/api/terminals/"+v.ID, nil, nil) })
		return v.ID
	}
	target := open(wsA.ID, projA, "echo hello; echo password=hunter2secret; while [ ! -e "+out+"/ready ]; do sleep 0.1; done; echo DONE; exec sleep 60")
	other := open(wsB.ID, projB, "echo other-out; exec sleep 60")
	run := func(name, args string) string {
		return "\"$L\" terminal " + args + " >" + out + "/" + name + ".out 2>" + out + "/" + name + ".err; echo $? >" + out + "/" + name + ".rc; "
	}
	caller := open(wsA.ID, projA, "L='"+e.bin+"'; sleep 0.5; "+
		run("list", "list --json")+
		run("read", "read "+target)+
		run("cross", "read "+other)+
		// Claiming to be the other workspace's terminal is refused by the
		// control gate: the claim is not in this process tree (BG9-01).
		"LOOM_TERMINAL_ID="+other+" "+run("forged", "read "+other)+
		run("timeout", "wait "+target+" --for text:DONE --timeout 1")+
		"LOOM_TASK_ID=t-ro "+run("task", "read "+target)+
		// The documented order: the mark of a read taken before the trigger,
		// so output printed before the wait starts still counts.
		"mark=$(sed -n 's/.*mark \\([0-9]*\\).*/\\1/p' "+out+"/read.err); touch "+out+"/ready; "+
		run("wait", "wait "+target+" --for text:DONE --timeout 20 --since \"$mark\"")+
		"exec sleep 60")
	file := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(out, name))
		return strings.TrimSpace(string(b))
	}
	for deadline := time.Now().Add(40 * time.Second); file("wait.rc") == ""; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("caller script did not finish; files: list=%q read=%q timeout=%q", file("list.rc"), file("read.rc"), file("timeout.rc"))
		}
	}

	var list struct {
		WS        string `json:"ws"`
		Terminals []struct {
			ID   string `json:"id"`
			Self bool   `json:"self"`
		} `json:"terminals"`
	}
	if err := json.Unmarshal([]byte(file("list.out")), &list); err != nil || file("list.rc") != "0" || list.WS != wsA.ID {
		t.Fatalf("list: rc %s %v %q", file("list.rc"), err, file("list.out"))
	}
	seen := map[string]bool{}
	for _, row := range list.Terminals {
		seen[row.ID] = true
		if row.Self != (row.ID == caller) {
			t.Errorf("self mark on %+v", row)
		}
	}
	if !seen[target] || !seen[caller] || seen[other] {
		t.Errorf("list rows %+v (target %s caller %s other %s)", list.Terminals, target, caller, other)
	}
	if r := file("read.out"); file("read.rc") != "0" || !strings.Contains(r, "hello") || !strings.Contains(r, "password=***") || strings.Contains(r, "hunter2secret") || !strings.Contains(file("read.err"), "--since") {
		t.Errorf("read: rc %s out %q err %q", file("read.rc"), r, file("read.err"))
	}
	if file("cross.rc") != "1" || !strings.Contains(file("cross.err"), "拒绝访问") || strings.Contains(file("cross.out"), "other-out") {
		t.Errorf("cross-workspace read: rc %s out %q err %q", file("cross.rc"), file("cross.out"), file("cross.err"))
	}
	if file("forged.rc") != "2" || !strings.Contains(file("forged.err"), "LOOM_TERMINAL_ID") || strings.Contains(file("forged.out"), "other-out") {
		t.Errorf("forged terminal claim: rc %s out %q err %q", file("forged.rc"), file("forged.out"), file("forged.err"))
	}
	if file("timeout.rc") != "124" || !strings.Contains(file("timeout.err"), "再调一次") {
		t.Errorf("timeout: rc %s err %q", file("timeout.rc"), file("timeout.err"))
	}
	if file("task.rc") != "1" || !strings.Contains(file("task.err"), "t-ro") || strings.Contains(file("task.out"), "hello") {
		t.Errorf("readonly task: rc %s out %q err %q", file("task.rc"), file("task.out"), file("task.err"))
	}
	if file("wait.rc") != "0" || !strings.Contains(file("wait.out"), "出现匹配：DONE") {
		t.Errorf("wait: rc %s out %q err %q", file("wait.rc"), file("wait.out"), file("wait.err"))
	}
	// Outside any Argo terminal there is no workspace to read in.
	if o, err := e.loomd("terminal", "list"); err == nil || !strings.Contains(o, "拒绝访问") {
		t.Errorf("list without a caller: %v %q", err, o)
	}
}

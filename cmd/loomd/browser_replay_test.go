package main

import (
	"encoding/json"
	"loom/internal/browser"
	"loom/internal/control"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseReplayStep(t *testing.T) {
	p := filepath.Join(t.TempDir(), "demo.json")
	if err := os.WriteFile(p, []byte(`{"version":1,"url":"https://a.test/","steps":[{"action":"fill","target":{"role":"textbox","name":"密码","css":"#pw","framePath":[0]},"text":"{{password}}"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	st, err := parseBrowserStep([]string{"replay", p, "--var", "password=a=b", "--from", "1", "--to", "1", "--dry-run", "--tab", "t3"})
	if err != nil {
		t.Fatal(err)
	}
	var a browser.ReplayArgs
	json.Unmarshal(st.params.Args, &a)
	if st.params.Op != "replay" || st.params.Tab != "t3" || !a.DryRun || a.Vars["password"] != "a=b" || a.From != 1 || a.To != 1 {
		t.Fatalf("%+v %+v", st, a)
	}
	for _, args := range [][]string{{p}, {p, "--var", "password"}, {p, "--from", "0"}, {p, "--to", "2", "--var", "password=x"}, {p, "--unknown"}, {p, p}, {}} {
		_, err := parseReplayStep(args)
		if err == nil || control.ExitCode(err) != 2 {
			t.Fatalf("%v: %v", args, err)
		}
	}
	// FT127-02: a library reference is resolved by loomd, not read here.
	st, err = parseReplayStep([]string{"demo:登录 [*?] 演示", "--var", "password=x", "--dry-run"})
	a = browser.ReplayArgs{}
	json.Unmarshal(st.params.Args, &a)
	if err != nil || a.Ref != "demo:登录 [*?] 演示" || a.Demo.Version != 0 || a.Vars["password"] != "x" || !a.DryRun {
		t.Fatalf("ref: %v %+v", err, a)
	}
	if !strings.Contains(browserHelp, "replay <demo.json|demo:<id|名称>>") {
		t.Fatal("missing help")
	}
}

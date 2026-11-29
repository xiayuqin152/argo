package heal

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func testEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	return dir
}

func writeConfigFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func fakeCommand(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDefaultRulesAreExamplesNotAutomations(t *testing.T) {
	testEnv(t)
	rules, builtin, _, err := Rules()
	if err != nil || !builtin || len(DefaultRules()) < 2 || len(rules) != len(DefaultRules()) {
		t.Fatalf("defaults: %v %v %d", builtin, err, len(rules))
	}
	if rules[0].ID != "upstream-refresh" || len(rules[0].Command) == 0 {
		t.Fatalf("example: %+v", rules[0])
	}
}

func TestSaveRulesValidatesAndKeepsOtherKeys(t *testing.T) {
	testEnv(t)
	path := writeConfigFile(t, `{"proxy":"http://127.0.0.1:7890","ext":true}`)
	good := []Rule{{ID: "fix", Match: `(?i)429`, Description: "退避后重试", Command: []string{"true", "--now"}, TimeoutSeconds: 5}}
	if err := SaveRules(good); err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &top) != nil {
		t.Fatalf("config: %s %v", b, err)
	}
	if string(top["proxy"]) != `"http://127.0.0.1:7890"` || string(top["ext"]) != "true" || top["heal"] == nil {
		t.Fatalf("other keys lost: %s", b)
	}
	rules, builtin, _, err := Rules()
	if err != nil || builtin || len(rules) != 1 || rules[0].ID != "fix" || rules[0].Command[1] != "--now" {
		t.Fatalf("saved rules: %+v %v %v", rules, builtin, err)
	}
	for _, bad := range [][]Rule{
		{{ID: "x", Match: `(`, Command: []string{"true"}}},
		{{ID: "x", Match: "a", Command: nil}},
		{{ID: "x", Match: "a", Command: []string{"true\nfalse"}}},
		{{ID: "x", Match: "a", Command: []string{"true"}}, {ID: "x", Match: "b", Command: []string{"true"}}},
		{{ID: "bad id", Match: "a", Command: []string{"true"}}},
		{{ID: "x", Match: "a", Command: []string{"true"}, TimeoutSeconds: 9999}},
	} {
		if err := SaveRules(bad); err == nil {
			t.Errorf("accepted broken rules %+v", bad)
		}
	}
	// An explicitly empty list disables the examples.
	if err := SaveRules(nil); err != nil {
		t.Fatal(err)
	}
	rules, builtin, _, err = Rules()
	if err != nil || builtin || len(rules) != 0 {
		t.Fatalf("empty rules: %+v %v %v", rules, builtin, err)
	}
}

func TestRunUsesAnArgumentArrayWithoutAShell(t *testing.T) {
	testEnv(t)
	dir := t.TempDir()
	script := fakeCommand(t, "recover", `printf 'arg1=<%s> arg2=<%s>\n' "$1" "$2"`)
	evil := filepath.Join(dir, "pwned")
	rule := []Rule{{ID: "fix", Match: "429", Command: []string{script, "a b", "$(touch " + evil + ")"}}}
	if err := SaveRules(rule); err != nil {
		t.Fatal(err)
	}
	svc := New()
	res, err := svc.Run("fix", "")
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("run: %+v %v", res, err)
	}
	if !strings.Contains(res.Output, "arg1=<a b>") || !strings.Contains(res.Output, "arg2=<$(touch ") {
		t.Fatalf("args were not passed literally: %q", res.Output)
	}
	if _, err := os.Stat(evil); !os.IsNotExist(err) {
		t.Fatal("an argument was evaluated by a shell")
	}
	if _, err := svc.Run("missing", ""); err == nil {
		t.Fatal("unknown rule accepted")
	}
}

func TestRunTimeoutAndResultPersistence(t *testing.T) {
	testEnv(t)
	dir := t.TempDir()
	if err := store.Create(model.Manifest{ID: "run1", CWD: dir, Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	script := fakeCommand(t, "slow", "exec sleep 5")
	if err := SaveRules([]Rule{{ID: "slow", Match: "x", Command: []string{script}, TimeoutSeconds: 1}}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	res, err := New().Run("slow", "run1")
	if err != nil || !strings.Contains(res.Error, "超时") || res.ExitCode != -1 {
		t.Fatalf("timeout: %+v %v", res, err)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatalf("timeout took %v", time.Since(start))
	}
	latest, err := Latest("run1")
	if err != nil || latest == nil || latest.Rule != "slow" || latest.Run != "run1" || !strings.Contains(latest.Error, "超时") {
		t.Fatalf("latest: %+v %v", latest, err)
	}
	if latest, err := Latest("unknown-run"); err != nil || latest != nil {
		t.Fatalf("unknown run latest: %+v %v", latest, err)
	}
	if _, err := New().Run("slow", "../escape"); err == nil {
		t.Fatal("invalid run id accepted")
	}
}

func TestHTTPRoutes(t *testing.T) {
	testEnv(t)
	script := fakeCommand(t, "recover", `printf 'healthy\n'`)
	mux := http.NewServeMux()
	New().Register(mux)
	call := func(method, target string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var b bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&b).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		r := httptest.NewRequest(method, target, &b)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	w := call(http.MethodGet, "/api/heal/rules", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"builtin":true`) || !strings.Contains(w.Body.String(), `"defaults"`) {
		t.Fatalf("GET rules: %d %s", w.Code, w.Body)
	}
	rules := []Rule{{ID: "fix", Match: `(?i)429`, Command: []string{script}}}
	if w := call(http.MethodPut, "/api/heal/rules", map[string]any{"rules": rules}); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"builtin":false`) {
		t.Fatalf("PUT rules: %d %s", w.Code, w.Body)
	}
	if w := call(http.MethodPut, "/api/heal/rules", map[string]any{"rules": []Rule{{ID: "x", Match: "(", Command: []string{"true"}}}}); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid PUT: %d %s", w.Code, w.Body)
	}
	var res Result
	w = call(http.MethodPost, "/api/heal/run", map[string]any{"rule": "fix"})
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.ExitCode != 0 || !strings.Contains(res.Output, "healthy") {
		t.Fatalf("POST run: %d %s", w.Code, w.Body)
	}
	if w := call(http.MethodPost, "/api/heal/run", map[string]any{"rule": "nope"}); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown rule: %d %s", w.Code, w.Body)
	}
	w = call(http.MethodGet, "/api/heal/latest?run=run1", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"result":null`) {
		t.Fatalf("latest without a run: %d %s", w.Code, w.Body)
	}
}

// A wrapper whose child keeps the output pipe open must still end at the
// timeout, and the child must be killed with it.
func TestRunTimeoutKillsTheProcessGroup(t *testing.T) {
	testEnv(t)
	marker := filepath.Join(t.TempDir(), "child.pid")
	script := fakeCommand(t, "wrapper", `sleep 30 &
echo $! > "`+marker+`"
wait`)
	if err := SaveRules([]Rule{{ID: "slow", Match: "x", Command: []string{script}, TimeoutSeconds: 1}}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	res, err := New().Run("slow", "")
	if err != nil || !strings.Contains(res.Error, "超时") {
		t.Fatalf("timeout: %+v %v", res, err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("a child holding the pipe kept the request for %v", time.Since(start))
	}
	b, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	deadline := time.Now().Add(2 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("the wrapper's child survived the timeout")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// testdata/default-rules.json is DefaultRules as the page receives them; the
// node test (web/dev/test/heal.test.mjs) matches real error text against it.
// Update with LOOM_UPDATE_GOLDEN=1.
func TestDefaultRulesGolden(t *testing.T) {
	got, err := json.MarshalIndent(DefaultRules(), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", "default-rules.json")
	if os.Getenv("LOOM_UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil || string(want) != string(got) {
		t.Fatalf("%s is stale (LOOM_UPDATE_GOLDEN=1 rewrites it): %v\n%s", path, err, got)
	}
}

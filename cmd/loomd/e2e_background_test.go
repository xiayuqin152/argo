package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The real serve/ptyd and embedded UI, with native Claude and a wrapper both
// replaced on PATH. newE2E owns the random ports, isolated HOME/XDG config,
// gateway listen 127.0.0.1:0 and cleanup of every daemon and temporary file.
func TestE2EBackgroundSessions(t *testing.T) {
	e := newE2E(t)
	bin := filepath.Join(e.base, "bin")
	root := filepath.Join(e.base, "home", "project")
	sub := filepath.Join(root, "src")
	if err := os.MkdirAll(sub, 0700); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
set -eu
case "$1" in
  --version) echo '2.1.289 (Claude Code)';;
  agents) [ "$2" = --json ]; /bin/cat "$0.sessions.json";;
  logs) [ "$#" = 2 ]; printf '\033[2J\033[H\033[1;31mfake log of %s\033[0m\033[3;5Hsecond row' "$2";;
  rm) [ "$#" = 2 ]; echo "kept $2 — 1 unpushed commit; run claude rm $2 --discard-unpushed 0123abcd@wt1"; exit 1;;
  attach) printf 'fake-bg-attached %s cwd=%s context=%s\n' "$2" "$PWD" "$LOOM_CONTEXT"; exec /bin/sleep 60;;
  *) echo unexpected-command >&2; exit 9;;
esac
`
	for _, name := range []string{"claude", "gemcc"} {
		path := filepath.Join(bin, name)
		if err := os.WriteFile(path, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		fixture, _ := json.Marshal([]map[string]any{
			{"kind": "background", "id": "bg123", "sessionId": "native-bg123", "cwd": sub, "name": "background " + name, "state": "blocked", "status": "waiting"},
			{"kind": "interactive", "sessionId": "foreground", "cwd": root},
			{"kind": "background", "id": "foreign", "cwd": e.base, "state": "working"},
		})
		if err := os.WriteFile(path+".sessions.json", fixture, 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Parallel()
	cfg, _ := json.Marshal(map[string]any{
		"gateway": map[string]string{"listen": "127.0.0.1:0"},
		"profiles": []map[string]string{
			{"name": "Native", "engine": "claude", "command": "claude"},
			{"name": "Wrapper", "engine": "claude", "command": "gemcc"},
		},
	})
	if err := os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), cfg, 0600); err != nil {
		t.Fatal(err)
	}
	e.env = append(e.env, "LOOM_CLI_PATH="+bin, "CLAUDE_CONFIG_DIR="+filepath.Join(e.base, "home", ".claude"))
	e.startDaemon()
	token, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(token)
	var ws struct{ ID string }
	if c := e.project("background", []string{root}, &ws); c != 200 {
		t.Fatalf("workspace: %d", c)
	}
	var listing struct {
		Profile  string
		Sessions []struct{ ID, CWD, Context, Name string }
	}
	for _, profile := range []string{"Native", "Wrapper"} {
		if c := e.api("GET", "/api/agents/background?ws="+ws.ID+"&profile="+url.QueryEscape(profile), nil, &listing); c != 200 || listing.Profile != profile || len(listing.Sessions) != 1 || listing.Sessions[0].ID != "bg123" || listing.Sessions[0].Context != "root:"+root {
			t.Fatalf("%s listing: %d %+v", profile, c, listing)
		}
	}
	// All imports and the feature's CSS are included in the daemon's embedded
	// files and pass through the ordinary auth/static handlers; the page's import
	// map names each of them at its hashed URL.
	fetch := func(path string) (int, []byte) {
		req, _ := http.NewRequest("GET", "http://127.0.0.1:"+strconv.Itoa(e.port())+path, nil)
		req.Header.Set("Authorization", "Bearer "+e.token)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, data
	}
	code, page := fetch("/")
	m := regexp.MustCompile(`<script type="importmap">(.*?)</script>`).FindSubmatch(page)
	if code != 200 || m == nil {
		t.Fatalf("page: %d, no import map in %q", code, page)
	}
	var importMap struct{ Imports map[string]string }
	if err := json.Unmarshal(m[1], &importMap); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/js/background.js", "/js/background-model.js", "/css/background.css"} {
		hashed := importMap.Imports[path]
		if hashed == "" {
			t.Fatalf("embedded %s is not in the page's import map", path)
		}
		if code, data := fetch(hashed); code != 200 || len(data) == 0 {
			t.Fatalf("embedded %s (%s): %d", path, hashed, code)
		}
	}
	// logs/rm through the daemon: the raw stream is rendered as text, and the
	// CLI's refusal is a 409 (its value and text: internal/server tests).
	var logs struct{ Text string }
	if c := e.api("POST", "/api/agents/background/logs", map[string]any{"ws": ws.ID, "profile": "Wrapper", "id": "bg123"}, &logs); c != 200 || logs.Text != "fake log of bg123\n\n    second row" {
		t.Fatalf("logs: %d %q", c, logs.Text)
	}
	if c := e.api("POST", "/api/agents/background/rm", map[string]any{"ws": ws.ID, "profile": "Native", "id": "bg123"}, nil); c != 409 {
		t.Fatalf("rm refusal: %d", c)
	}
	var terminal struct {
		ID, CWD, Context string
		Command          []string
	}
	if c := e.api("POST", "/api/agents/background/attach", map[string]any{"ws": ws.ID, "profile": "Wrapper", "id": "bg123"}, &terminal); c != 200 {
		t.Fatalf("attach: %d", c)
	}
	if terminal.CWD != sub || terminal.Context != "root:"+root || !reflect.DeepEqual(terminal.Command, []string{filepath.Join(bin, "gemcc"), "attach", "bg123"}) {
		t.Fatalf("attached terminal: %+v", terminal)
	}
	conn := e.attach(terminal.ID)
	defer conn.CloseNow()
	screenUntil(t, conn, "fake-bg-attached bg123 cwd="+sub+" context=root:"+root)
	if c := e.api("DELETE", "/api/terminals/"+terminal.ID, nil, nil); c != 200 {
		t.Fatalf("cleanup terminal: %d", c)
	}
}

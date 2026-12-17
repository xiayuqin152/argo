package server

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/ptyd"
)

func TestTerminalDialogReadAndAnswer(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root, _ := e.repos()
	ws := e.workspace(root)
	sid := "82111111-2222-4333-8444-666666666666"
	cli := filepath.Join(e.home, "bin", "claude")
	writeExec(t, cli, "#!/bin/sh\nwhile :; do sleep 1; done\n")
	write(t, providers.ClaudeTranscriptPath(filepath.Join(e.home, ".claude"), root, sid), `{"type":"user","sessionId":"`+sid+`","cwd":"`+root+`","message":{"content":"hello"}}`+"\n")
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &term)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": cli + " --session-id " + sid + "\n"}, nil)
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Session != nil })
	info, err := e.s.PTY.Get(term.ID)
	if err != nil {
		t.Fatal(err)
	}
	u := e.s.unmanagedOf(info)

	dialogScreen := ptyd.Screen{
		Lines: []string{
			" git status",
			"╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌",
			" Do you want to proceed?",
			" ❯ 1. Yes",
			"   2. Yes, and don't ask again for git status",
			"   3. No",
			" Esc to cancel",
		},
		CursorX: 1,
		CursorY: 3,
	}
	origScreen, origInput := resumeScreen, interruptInput
	defer func() { resumeScreen, interruptInput = origScreen, origInput }()

	var written []string
	interruptInput = func(_ *Server, _ context.Context, got ptyd.Info, data []byte, check func() error) error {
		if got.ID != term.ID {
			t.Fatalf("unexpected terminal %s", got.ID)
		}
		if check != nil {
			if err := check(); err != nil {
				return err
			}
		}
		written = append(written, string(data))
		return nil
	}
	resumeScreen = func(*Server, string) (ptyd.Screen, error) { return dialogScreen, nil }

	var view struct {
		Open bool `json:"open"`
		Menu struct {
			Prompt      string   `json:"prompt"`
			Detail      string   `json:"detail"`
			Options     []string `json:"options"`
			Fingerprint string   `json:"fingerprint"`
		} `json:"menu"`
	}
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/dialog", nil, &view)
	if !view.Open || view.Menu.Prompt != "Do you want to proceed?" || len(view.Menu.Options) != 3 {
		t.Fatalf("unexpected dialog view: %+v", view)
	}

	// Mismatched fingerprint is rejected without writing to PTY.
	wBad := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/dialog", map[string]any{
		"target":      u.identity,
		"fingerprint": "stale-fingerprint",
		"index":       0,
		"label":       "Yes",
	}, bearer)
	if wBad.Code != http.StatusConflict || len(written) != 0 {
		t.Fatalf("stale fingerprint accepted: %d %s written=%v", wBad.Code, wBad.Body, written)
	}

	// Exact match sends the chosen digit key ('3' for No).
	wOK := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/dialog", map[string]any{
		"target":      u.identity,
		"fingerprint": view.Menu.Fingerprint,
		"index":       2,
		"label":       "No",
	}, bearer)
	if wOK.Code != http.StatusOK || len(written) != 1 || written[0] != "3" {
		t.Fatalf("dialog answer failed: %d %s written=%v", wOK.Code, wOK.Body, written)
	}
	var resp map[string]any
	if err := json.Unmarshal(wOK.Body.Bytes(), &resp); err != nil || resp["sent"] != true {
		t.Fatalf("unexpected response: %s", wOK.Body)
	}
}

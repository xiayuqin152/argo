package server

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/restore"
)

// The native binding can move after the model dialog's initial identity check
// but before the old wrapper has exited and restore starts. Relaunch must not
// turn the user's confirmation for native-A into a launch of native-B.
func TestChatModelRestartRechecksSessionBeforeRelaunch(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Run("another-session", func(t *testing.T) { checkChatModelRebind(t, false) })
	t.Run("same-session-another-home", func(t *testing.T) { checkChatModelRebind(t, true) })
}

func checkChatModelRebind(t *testing.T, changeHome bool) {
	a := startRestartAgent(t, false)
	a.resumable(t)
	m, err := store.Manifest(a.run)
	if err != nil {
		t.Fatal(err)
	}
	expected := managedOrigin(m)
	real := a.reopenModel
	a.reopenModel = func(ws, run, context, title string, cols, rows int, to *model.Profile, update model.CodexContextUpdate, expectedSession restore.SessionKey, viewer ...bool) (ptyd.Info, bool, error) {
		home, other := providers.NativeHome(m), "native-other"
		if changeHome {
			home, other = t.TempDir(), expected.Session
		}
		transcript := providers.ClaudeTranscriptPath(home, m.CWD, other)
		write(t, transcript, `{"type":"user","cwd":"`+m.CWD+`"}`+"\n")
		if err := store.Write(a.run, "binding.json", providers.Binding{SessionID: other, Transcript: transcript}); err != nil {
			t.Fatal(err)
		}
		return real(ws, run, context, title, cols, rows, to, update, expectedSession, viewer...)
	}
	code, res, body := a.restart(t, map[string]any{"model": "fixture-new", "target": expected})
	dir, _ := store.Dir(a.run)
	launches := readFile(t, filepath.Join(dir, "args.log"))
	if code != http.StatusConflict || !strings.Contains(body, "原聊天会话已变化") {
		t.Fatalf("accepted an unconfirmed native rebind: code=%d body=%s result=%+v launches=%q", code, body, res, launches)
	}
	if strings.Count(launches, "\n") != 1 {
		t.Fatalf("stale model restart launched another CLI: %q", launches)
	}
}

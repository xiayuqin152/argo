package server

import (
	"encoding/json"
	"os"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/ptyd"
	"loom/internal/restore"
)

func TestTerminalCombinationChatExpectedSession(t *testing.T) {
	file := os.Getenv("LOOM_COMBINATION_CHAT_TARGET")
	if file == "" {
		t.Skip("frontend target artifact not requested")
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var request struct {
		Run  string `json:"run"`
		Body struct {
			Target terminalAgentIdentity `json:"target"`
		} `json:"body"`
	}
	if err := json.Unmarshal(data, &request); err != nil {
		t.Fatal(err)
	}
	if request.Run != "run-A" || request.Body.Target.Run != request.Run || request.Body.Target.Session != "shared" {
		t.Fatalf("wrong frontend target: %+v", request)
	}
	called := false
	service := &Server{ReopenAgentModel: func(ws, run, context, title string, cols, rows int, profile *model.Profile, update model.CodexContextUpdate, expectedSession restore.SessionKey, viewer ...bool) (ptyd.Info, bool, error) {
		called = true
		if ws != "ws" || run != "run-A" || expectedSession.ID != request.Body.Target.Session || cols != 40 || rows != 4 {
			t.Fatalf("expectedSession target crossed identity: %q %q %q %d %d", ws, run, expectedSession.ID, cols, rows)
		}
		return ptyd.Info{}, false, restore.ErrSessionChanged
	}}
	_, err = service.relaunch(model.Manifest{ID: request.Run, WorkspaceID: "ws"}, nil, "old", "ctx", "", 40, 4, model.CodexContextUpdate{}, restore.SessionKey{ID: request.Body.Target.Session})
	if !called || err == nil || err.Error() != "原聊天会话已变化，请重新打开模型选择" {
		t.Fatalf("stale identity not refused: called=%v err=%v", called, err)
	}
}

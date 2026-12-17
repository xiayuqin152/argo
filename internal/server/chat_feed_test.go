package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/events"
)

func TestChatFeedFollowsOnlySubscribedNativeRecords(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	root, _ := e.repos()
	ws := e.workspace(root)
	terminal := func() (chatTarget, string) {
		term, m := notificationAgent(t, e, ws, root)
		path := providers.ClaudeTranscriptPath(providers.NativeHome(m), root, m.RootSessionID)
		write(t, path, `{"type":"user","message":{"content":"first"}}`+"\n")
		return chatTarget{ID: term.ID, WS: ws, Session: m.RootSessionID}, path
	}
	first, one := terminal()
	second, two := terminal()
	otherWS, _ := terminal()
	otherWS.WS = "another-workspace"
	otherSession, _ := terminal()
	otherSession.Session = second.Session

	c := e.window(t)
	c.Subscribe("chat", "", map[string]any{"terminals": []any{map[string]string{"path": one}}})
	if f := c.NextError("chat", time.Second); f.Code != events.CodeInvalid {
		t.Fatalf("invalid chat target: %+v", f)
	}
	expect := func(sub uint64, id string) {
		t.Helper()
		f := c.Next(3 * time.Second)
		var ids []string
		if f.Sub != sub || f.Src != "chat" || json.Unmarshal(f.Data, &ids) != nil || len(ids) != 1 || ids[0] != id {
			t.Fatalf("want only terminal %s, got %+v %s", id, f, f.Data)
		}
	}
	// size=0 simulates the client reading just before an append. Same folder
	// and even the same terminal name are insufficient without the binding.
	sub := c.Subscribe("chat", "", map[string]any{"terminals": []chatTarget{first, otherWS, otherSession}})
	expect(sub, first.ID)
	write(t, two, "unsubscribed")
	write(t, one+".new", "replacement")
	if err := os.Rename(one+".new", one); err != nil {
		t.Fatal(err)
	}
	expect(sub, first.ID)

	first.Size = int64(len("replacement"))
	sub = c.Subscribe("chat", "", map[string]any{"terminals": []chatTarget{first, second}})
	expect(sub, second.ID)
	if err := os.Remove(two); err != nil {
		t.Fatal(err)
	}
	expect(sub, second.ID)
	// Subscribe before the first write to a session file. The size
	// difference on the other target tells us registration is complete.
	first.Size = 0
	sub = c.Subscribe("chat", "", map[string]any{"terminals": []chatTarget{first, second}})
	expect(sub, first.ID)
	write(t, two, "recreated")
	expect(sub, second.ID)

	// The CLI can replace the project directory, not just a single file.
	// The existing view is invalidated and rebinds after the first read.
	sub = c.Subscribe("chat", "", map[string]any{"terminals": []chatTarget{first}})
	expect(sub, first.ID)
	dir := filepath.Dir(one)
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	expect(sub, first.ID)
	write(t, one, "first write in new directory")
	sub = c.Subscribe("chat", "", map[string]any{"terminals": []chatTarget{first}})
	expect(sub, first.ID)
	write(t, one, "next append")
	expect(sub, first.ID)
	c.Unsubscribe("chat")
	c.Subscribe("chat", "", nil)
	if f := c.NextError("chat", time.Second); f.Code != events.CodeInvalid {
		t.Fatalf("empty subscription: %+v", f)
	}
	if filepath.Dir(one) != filepath.Dir(two) {
		t.Fatal("test requires a shared native log directory")
	}
}

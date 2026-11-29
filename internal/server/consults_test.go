package server

import (
	"net/http"
	"testing"

	"loom/internal/workspace"
)

func TestConsultAPI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root, _ := e.repos()
	ws := e.workspace(root)
	body := map[string]any{
		"question": "哪个方案更稳？", "evidence": "当前选区",
		"targets": []map[string]any{{"run": "a", "name": "甲", "engine": "claude", "autonomy": "readonly"}, {"run": "b", "name": "乙", "engine": "codex", "autonomy": "full"}},
	}
	var created struct {
		Item workspace.Consultation `json:"item"`
	}
	e.api(http.MethodPost, "/api/workspaces/"+ws+"/consults", body, &created)
	c := created.Item
	if c.ID == "" || len(c.Targets) != 2 || c.Targets[0].Replies[0].Status != workspace.ConsultSending {
		t.Fatalf("created: %+v", c)
	}
	var list struct {
		Items []workspace.Consultation `json:"items"`
	}
	e.api(http.MethodGet, "/api/workspaces/"+ws+"/consults", nil, &list)
	if len(list.Items) != 1 || list.Items[0].ID != c.ID {
		t.Fatalf("list: %+v", list)
	}
	path := "/api/workspaces/" + ws + "/consults/" + c.ID + "/targets/a/replies/" + c.Targets[0].Replies[0].ID
	turn, prompt, empty := 2, "native-a", ""
	e.api(http.MethodPatch, path, map[string]any{"status": "waiting", "fromTurn": turn, "prompt": prompt, "error": empty}, &created)
	answer := "甲的结论"
	e.api(http.MethodPatch, path, map[string]any{"status": "answered", "answer": answer, "error": empty}, &created)
	if created.Item.Targets[0].Replies[0].Answer != answer || created.Item.Targets[1].Replies[0].Status != workspace.ConsultSending {
		t.Fatalf("answer merge: %+v", created.Item)
	}
	e.api(http.MethodPost, "/api/workspaces/"+ws+"/consults/"+c.ID+"/targets/a/replies", map[string]any{"question": "补充依据"}, &created)
	if len(created.Item.Targets[0].Replies) != 2 || created.Item.Targets[0].Replies[0].Answer != answer {
		t.Fatalf("follow-up: %+v", created.Item)
	}
	if w := e.do(http.MethodPost, "/api/workspaces/"+ws+"/consults/"+c.ID+"/targets/b/replies", map[string]any{"question": "还不能追问"}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("pending follow-up: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPatch, path, map[string]any{"status": "winner"}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown status: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPatch, path, map[string]any{"status": "answered", "answer": ""}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("empty answer: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodGet, "/api/workspaces/missing/consults", nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown workspace: %d", w.Code)
	}
	if w := e.do(http.MethodPatch, "/api/workspaces/"+ws+"/consults/"+c.ID+"/targets/a/replies/missing", map[string]any{"status": "waiting"}, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown reply: %d", w.Code)
	}
	body["targets"] = body["targets"].([]map[string]any)[:1]
	if w := e.do(http.MethodPost, "/api/workspaces/"+ws+"/consults", body, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("one target: %d %s", w.Code, w.Body)
	}
}

// The page sends the revision it read with every collector write: a window
// whose snapshot is older gets a conflict instead of overwriting a newer
// answer, and an answered column cannot be downgraded even by a client that
// sends no revision.
func TestConsultAPIRefusesStaleReplyWrites(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root, _ := e.repos()
	ws := e.workspace(root)
	var created struct {
		Item workspace.Consultation `json:"item"`
	}
	e.api(http.MethodPost, "/api/workspaces/"+ws+"/consults", map[string]any{
		"question": "哪个方案更稳？",
		"targets": []map[string]any{
			{"run": "a", "name": "甲", "engine": "claude"},
			{"run": "b", "name": "乙", "engine": "codex"},
		},
	}, &created)
	c := created.Item
	path := "/api/workspaces/" + ws + "/consults/" + c.ID + "/targets/a/replies/" + c.Targets[0].Replies[0].ID
	stale := c.Targets[0].Replies[0].Updated
	if stale.IsZero() {
		t.Fatal("the initial reply has no revision")
	}
	// Window A answers with the revision it read.
	e.api(http.MethodPatch, path, map[string]any{"status": "answered", "answer": "甲的结论", "updated": stale}, &created)
	// Window B still holds that snapshot and writes a timeout later: refused.
	if w := e.do(http.MethodPatch, path, map[string]any{"status": "timeout", "updated": stale}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("stale write: %d %s", w.Code, w.Body)
	}
	// An older client without a revision cannot downgrade an answered column.
	if w := e.do(http.MethodPatch, path, map[string]any{"status": "waiting"}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("answered downgrade: %d %s", w.Code, w.Body)
	}
	var list struct {
		Items []workspace.Consultation `json:"items"`
	}
	e.api(http.MethodGet, "/api/workspaces/"+ws+"/consults", nil, &list)
	reply := list.Items[0].Targets[0].Replies[0]
	if reply.Status != workspace.ConsultAnswered || reply.Answer != "甲的结论" || reply.AnsweredAt.IsZero() {
		t.Fatalf("refused writes changed the column: %+v", reply)
	}
	// The current revision may still update the answer.
	e.api(http.MethodPatch, path, map[string]any{"status": "answered", "answer": "甲的新结论", "updated": reply.Updated}, &created)
	if got := created.Item.Targets[0].Replies[0]; got.Answer != "甲的新结论" || got.AnsweredAt.IsZero() {
		t.Fatalf("current revision write: %+v", got)
	}
	// A stale revision is refused even when the status change itself is
	// allowed (error → timeout): `updated` is a real precondition.
	pathB := "/api/workspaces/" + ws + "/consults/" + c.ID + "/targets/b/replies/" + c.Targets[1].Replies[0].ID
	readB := c.Targets[1].Replies[0].Updated
	e.api(http.MethodPatch, pathB, map[string]any{"status": "error", "error": "旧错误", "updated": readB}, &created)
	if w := e.do(http.MethodPatch, pathB, map[string]any{"status": "timeout", "error": "超时", "updated": readB}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("stale non-downgrade write: %d %s", w.Code, w.Body)
	}
	currentB := created.Item.Targets[1].Replies[0].Updated
	e.api(http.MethodPatch, pathB, map[string]any{"status": "timeout", "error": "超时", "updated": currentB}, &created)
	if got := created.Item.Targets[1].Replies[0]; got.Status != workspace.ConsultTimeout {
		t.Fatalf("current revision on the other column: %+v", got)
	}
}

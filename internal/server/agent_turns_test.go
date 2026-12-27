package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/statefile"
)

// FT93-01: an earlier turn stays in the live windows only while its prompt
// entry is there and no step since it was dropped; cutBefore ends the agent
// right before the next prompt's entry.
func TestTurnWindow(t *testing.T) {
	at := func(s int) time.Time { return time.Date(2026, 11, 5, 10, 0, s, 0, time.UTC) }
	turns := []model.Entry{{NativeID: "u1", Time: at(10)}, {NativeID: "u2", Time: at(20)}}
	prompt := model.Entry{Role: "user", NativeID: "u1", Time: at(10)}
	steps := func(from int) []model.Entry {
		out := make([]model.Entry, model.MaxSteps)
		for i := range out {
			out[i] = model.Entry{Role: "Bash", Time: at(from + i)}
		}
		return out
	}
	for _, c := range []struct {
		name    string
		entries []model.Entry
		steps   []model.Entry
		want    bool
	}{
		{"whole", []model.Entry{prompt}, steps(5), true},
		{"prompt left the entries", []model.Entry{{Role: "assistant", Time: at(11)}}, nil, false},
		{"steps since the prompt dropped", []model.Entry{prompt}, steps(10), false},
	} {
		if got := turnWindow(model.Agent{Entries: c.entries, Steps: c.steps, UserTurns: turns}, 0); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	next := model.Entry{Role: "user", NativeID: "u2", Time: at(20)}
	cut, ok := cutBefore(model.Agent{Entries: []model.Entry{prompt, {Role: "assistant", Time: at(19)}, next, {Role: "assistant", Time: at(20)}}, Steps: steps(15), UserTurns: turns}, turns[1])
	if !ok || len(cut.Entries) != 2 || len(cut.Steps) != 5 || len(cut.UserTurns) != 1 {
		t.Fatalf("cutBefore: ok %v, %d entries, %d steps, %d turns", ok, len(cut.Entries), len(cut.Steps), len(cut.UserTurns))
	}
	if _, ok := cutBefore(model.Agent{Entries: []model.Entry{prompt}, UserTurns: turns}, turns[1]); ok {
		t.Fatal("cutBefore without the next prompt's entry")
	}
}

// claudeRecord is one native Claude transcript line.
func claudeRecord(kind, id string, at time.Time, content any) string {
	role := "assistant"
	if kind == "user" {
		role = "user"
	}
	b, _ := json.Marshal(map[string]any{"type": kind, "uuid": id, "timestamp": at, "message": map[string]any{"role": role, "content": content}})
	return string(b)
}

func claudeText(text string) []any { return []any{map[string]any{"type": "text", "text": text}} }

// replaceFile swaps path for a new file, as a CLI rewriting its transcript.
func replaceFile(t *testing.T, path string, lines []string) {
	t.Helper()
	write(t, path+".new", strings.Join(lines, "\n")+"\n")
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}

// FT93-01: GET /answer?turn=<n> / ?prompt=<native id> splits an earlier turn
// exactly like the latest one, also once the turn has left the live entry
// window (read again from the transcript), and an index made stale by a
// rewritten transcript is rebuilt instead of answering 409 for ever.
func TestAgentAnswerTurns(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	t0 := time.Now().UTC().Add(-time.Hour)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	tool := func(cmd string) []any {
		return []any{map[string]any{"type": "tool_use", "id": "call-" + cmd, "name": "Bash", "input": map[string]any{"command": cmd}}}
	}
	lines := []string{
		claudeRecord("user", "u1", at(0), "253 会不会关不掉"),
		claudeRecord("assistant", "a1", at(1), claudeText("253 不会")),
		claudeRecord("user", "u2", at(2), "190 呢"),
		claudeRecord("assistant", "a2-pre", at(3), claudeText("我查一下")),
		claudeRecord("assistant", "a2-tool", at(4), tool("rg 190")),
		claudeRecord("assistant", "a2", at(5), claudeText("190 会")),
		claudeRecord("user", "u3", at(6), "1 出 N 呢"),
	}
	// More than the 100-entry window after u3: turns 1 and 2 leave it.
	for i := range 110 {
		lines = append(lines, claudeRecord("assistant", fmt.Sprintf("f%d", i), at(7+i), claudeText(fmt.Sprintf("第 %d 段", i))))
	}
	lines = append(lines, claudeRecord("assistant", "a3-tool", at(200), tool("rg 179")), claudeRecord("assistant", "a3", at(201), claudeText("只剩一条，也被否决了")))
	transcript := filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(a), m.RootSessionID+".jsonl")
	write(t, transcript, strings.Join(lines, "\n")+"\n")
	path := "/api/agents/" + m.ID + "/answer"
	get := func(query string) answerView {
		var v answerView
		e.api(http.MethodGet, path+query, nil, &v)
		return v
	}
	deadline := time.Now().Add(10 * time.Second)
	for get("").Text != "只剩一条，也被否决了" && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	for _, c := range []struct {
		query, prompt, text string
		turn, process       int
	}{
		{"", "", "只剩一条，也被否决了", 3, -1},
		{"?turn=2", "190 呢", "190 会", 2, 2}, // 「我查一下」 and the tool call
		{"?prompt=u2", "190 呢", "190 会", 2, 2},
		{"?turn=1", "253 会不会关不掉", "253 不会", 1, 0},
	} {
		v := get(c.query)
		if v.Text != c.text || v.Turn != c.turn || v.Turns != 3 || !v.Final || c.prompt != "" && (v.Prompt == nil || v.Prompt.Text != c.prompt) || c.process >= 0 && len(v.Process) != c.process {
			t.Fatalf("%q: turn %d/%d text %q prompt %+v process %d final %v", c.query, v.Turn, v.Turns, v.Text, v.Prompt, len(v.Process), v.Final)
		}
	}
	for query, code := range map[string]int{"?turn=4": http.StatusNotFound, "?prompt=gone": http.StatusNotFound, "?turn=0": http.StatusBadRequest, "?turn=x": http.StatusBadRequest} {
		if w := e.do(http.MethodGet, path+query, nil, bearer); w.Code != code {
			t.Fatalf("%s: %d %s, want %d", query, w.Code, w.Body, code)
		}
	}
	// The CLI rewrites the transcript: turn 1's answer has a new record.
	lines[1] = claudeRecord("assistant", "a1-new", at(1), claudeText("253 不会（改写后）"))
	replaceFile(t, transcript, lines)
	var v answerView
	for deadline = time.Now().Add(10 * time.Second); v.Text != "253 不会（改写后）" && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if w := e.do(http.MethodGet, path+"?turn=1", nil, bearer); w.Code == http.StatusOK {
			v = answerView{}
			json.Unmarshal(w.Body.Bytes(), &v)
		}
	}
	if v.Text != "253 不会（改写后）" {
		t.Fatalf("after the rewrite turn 1 is %q", v.Text)
	}
}

// FT93-01: 「记为结论」 keeps its list in the run's own state directory, in
// conversation order, in the session pane's view; a failed write leaves the
// list and directory as they were and the retry succeeds.
func TestAgentConclusions(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	path := "/api/agents/" + m.ID + "/conclusions"
	t0 := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	item := func(turn int, prompt, text string, s int) map[string]any {
		return map[string]any{"turn": turn, "prompt": prompt, "at": t0.Add(time.Duration(s) * time.Second), "question": "190 呢\n第二行", "text": text}
	}
	for name, body := range map[string]map[string]any{
		"no prompt":  item(1, "", "会", 0),
		"no turn":    item(0, "u1", "会", 0),
		"blank text": item(1, "u1", " \n", 0),
		"extra":      {"turn": 1, "prompt": "u1", "text": "会", "who": "x"},
	} {
		if w := e.do(http.MethodPost, path, body, bearer); w.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	var l conclusionList
	e.api(http.MethodPost, path, item(2, "u2", "190 会", 5), &l)
	e.api(http.MethodPost, path, item(1, "u1", "253 不会", 1), &l)
	if len(l.Items) != 2 || l.Items[0].Prompt != "u1" || l.Items[0].ID != "2" || l.Items[1].Question != "190 呢 第二行" {
		t.Fatalf("list: %+v", l.Items)
	}
	var team teamView
	e.api(http.MethodGet, "/api/agents/"+m.ID, nil, &team)
	if len(team.Conclusions) != 2 || team.Conclusions[1].Text != "190 会" || team.ConclusionsNotice != "" {
		t.Fatalf("session pane view: %+v %q", team.Conclusions, team.ConclusionsNotice)
	}

	dir, _ := store.Dir(m.ID)
	if err := store.WithRunLock(m.ID, func() error { return nil }); err != nil { // the lock file exists before the directory is locked
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(dir, conclusionsFile))
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	w := e.do(http.MethodPost, path, item(3, "u3", "只剩一条", 9), bearer)
	os.Chmod(dir, 0o700)
	after, _ := os.ReadFile(filepath.Join(dir, conclusionsFile))
	temps, _ := filepath.Glob(filepath.Join(dir, ".write-*"))
	if w.Code != http.StatusInternalServerError || string(after) != string(before) || len(temps) != 0 {
		t.Fatalf("failed write: %d %s, file changed %v, temp files %v", w.Code, w.Body, string(after) != string(before), temps)
	}
	e.api(http.MethodPost, path, item(3, "u3", "只剩一条", 9), &l)
	gone := l.Items[0]
	e.api(http.MethodDelete, path+"/2", nil, &l)
	if gone.ID != "2" || len(l.Items) != 2 || l.Items[0].Prompt != "u2" || l.Items[1].Prompt != "u3" {
		t.Fatalf("after retry and delete: %+v", l.Items)
	}
	if w := e.do(http.MethodDelete, path+"/2", nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("delete twice: %d %s", w.Code, w.Body)
	}
	// BG125-02: 撤销 puts the deleted one back with its id, time and place;
	// only an id this list handed out and does not hold.
	back := map[string]any{"id": gone.ID, "saved": gone.Saved, "turn": gone.Turn, "prompt": gone.Prompt, "at": gone.At, "question": gone.Question, "text": gone.Text}
	e.api(http.MethodPost, path, back, &l)
	if len(l.Items) != 3 || l.Items[0].ID != gone.ID || !l.Items[0].Saved.Equal(gone.Saved) || l.Next != 4 {
		t.Fatalf("undo: %+v next %d", l.Items, l.Next)
	}
	for id, code := range map[string]int{gone.ID: http.StatusConflict, "9": http.StatusBadRequest, "x": http.StatusBadRequest} {
		back["id"] = id
		if w := e.do(http.MethodPost, path, back, bearer); w.Code != code {
			t.Fatalf("put back id %q: %d %s, want %d", id, w.Code, w.Body, code)
		}
	}
	if w := e.do(http.MethodPost, "/api/agents/missing-run/conclusions", item(1, "u1", "x", 0), bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown run: %d %s", w.Code, w.Body)
	}
}

// BG122-01 (D68): conclusions.json is a registered state kind. A file from
// the first format (no version) is upgraded once after a backup; a broken
// file is set aside with a restore hint and the list works again at once; a
// newer build's file is shown read-only and never overwritten; the rolling
// backup holds the file and `restore --only` brings it back.
func TestConclusionsStateFile(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	run := "run-conclusions"
	ledgerRun(t, run)
	dir, _ := store.Dir(run)
	file := filepath.Join(dir, conclusionsFile)
	path := "/api/agents/" + run + "/conclusions"
	add := map[string]any{"turn": 2, "prompt": "u2", "question": "190 呢", "text": "190 会"}
	old := `{"next": 2, "items": [{"id": "1", "turn": 1, "prompt": "u1", "question": "253 呢", "text": "253 不会", "saved": "2026-11-05T10:00:00Z"}]}`
	siblings := func(infix string) []string {
		m, _ := filepath.Glob(filepath.Join(dir, conclusionsFile+infix+"*"))
		return m
	}
	reset := func(b string) {
		for _, p := range append(siblings(".pre-v"), siblings(".invalid-")...) {
			os.Remove(p)
		}
		write(t, file, b)
	}

	reset(old) // the first format
	var l conclusionList
	e.api(http.MethodPost, path, add, &l)
	disk, _ := os.ReadFile(file)
	if len(l.Items) != 2 || l.Items[0].Text != "253 不会" || !strings.Contains(string(disk), `"version": 1`) || len(siblings(".pre-v1-")) != 1 {
		t.Fatalf("upgrade: %+v, file %s, backups %v", l.Items, disk, siblings(".pre-v1-"))
	}

	reset("{broken")
	_, notice, err := loadConclusions(run)
	if err != nil || !strings.Contains(notice, "已隔离") || !strings.Contains(notice, "argo state") || len(siblings(".invalid-")) != 1 {
		t.Fatalf("broken file: notice %q err %v set aside %v", notice, err, siblings(".invalid-"))
	}
	if kept, _ := os.ReadFile(siblings(".invalid-")[0]); string(kept) != "{broken" {
		t.Fatalf("set-aside copy %q", kept)
	}
	e.api(http.MethodPost, path, add, &l) // not stuck: the next change starts a new list
	if len(l.Items) != 1 {
		t.Fatalf("after the broken file: %+v", l.Items)
	}

	newer := `{"version": 2, "next": 2, "items": [{"id": "1", "turn": 1, "prompt": "u1", "question": "253 呢", "text": "253 不会"}], "tags": ["新字段"]}`
	reset(newer)
	got, notice, err := loadConclusions(run)
	if err != nil || len(got.Items) != 1 || !got.ReadOnly || !strings.Contains(notice, "只读") {
		t.Fatalf("newer file: %+v notice %q err %v", got, notice, err)
	}
	if w := e.do(http.MethodPost, path, add, bearer); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "只读") {
		t.Fatalf("write over a newer file: %d %s", w.Code, w.Body)
	}
	if disk, _ := os.ReadFile(file); string(disk) != newer {
		t.Fatalf("the newer file changed: %s", disk)
	}
	// Resuming does not copy a newer build's list down to this version.
	ledgerRun(t, "run-conclusions-resumed")
	if err := carryConclusions(run, "run-conclusions-resumed"); err != nil {
		t.Fatal(err)
	}
	if to, _ := conclusionsPath("run-conclusions-resumed"); func() bool { _, err := os.Stat(to); return err == nil }() {
		t.Fatal("a newer build's conclusions were copied at this build's version")
	}

	reset(old)
	e.api(http.MethodPost, path, add, &l)
	d, err := statefile.DefaultDirs()
	if err != nil {
		t.Fatal(err)
	}
	snap, err := statefile.TakeSnapshot(d, "hourly", "", false)
	if err != nil {
		t.Fatal(err)
	}
	rel := "sessions/" + run + "/" + conclusionsFile
	if !slices.ContainsFunc(snap.Files, func(f statefile.SnapFile) bool { return f.Rel == rel && f.Kind == "run-conclusions" && f.Version == 1 }) {
		t.Fatalf("snapshot files %+v", snap.Files)
	}
	write(t, file, "{broken")
	loadConclusions(run) // sets it aside
	if _, err := statefile.Restore(d, "runs", time.Time{}, "", statefile.RestoreOptions{Only: rel}); err != nil {
		t.Fatal(err)
	}
	if got, _, err := loadConclusions(run); err != nil || len(got.Items) != 2 {
		t.Fatalf("restored: %+v %v", got.Items, err)
	}
}

// BG121-03: two prompts written in the same instant (queued messages
// flushed together) are still two turns: ?turn= picks the turn by its
// prompt, in the live window and from the index alike.
func TestAgentAnswerTurnsSameInstant(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	t0 := time.Now().UTC().Add(-time.Hour)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	lines := []string{
		claudeRecord("user", "u1", at(0), "253 会不会"),
		claudeRecord("assistant", "a1", at(1), claudeText("253 不会")),
		claudeRecord("user", "u2", at(2), "190 呢"),
		claudeRecord("user", "u3", at(2), "179 呢"),
		claudeRecord("assistant", "a3", at(3), claudeText("190 会，179 不会")),
	}
	transcript := filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(a), m.RootSessionID+".jsonl")
	write(t, transcript, strings.Join(lines, "\n")+"\n")
	path := "/api/agents/" + m.ID + "/answer"
	get := func(query string) answerView {
		var v answerView
		e.api(http.MethodGet, path+query, nil, &v)
		return v
	}
	type want struct{ query, prompt, text string }
	earlier := []want{{"?turn=1", "253 会不会", "253 不会"}, {"?turn=2", "190 呢", ""}}
	check := func(where string, cases []want) {
		t.Helper()
		for _, c := range cases {
			v := get(c.query)
			if v.Prompt == nil || v.Prompt.Text != c.prompt || v.Text != c.text {
				t.Fatalf("%s %s: prompt %+v text %q", where, c.query, v.Prompt, v.Text)
			}
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for get("").Turns != 3 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	check("window", append(earlier, want{"?turn=3", "179 呢", "190 会，179 不会"}))
	var more []string // 110 more messages push turns 1 and 2 out of the live window
	for i := range 110 {
		more = append(more, claudeRecord("assistant", fmt.Sprintf("f%d", i), at(4+i), claudeText(fmt.Sprintf("第 %d 段", i))))
	}
	f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(strings.Join(more, "\n") + "\n")
	f.Close()
	for !strings.Contains(get("").Text, "第 109 段") && time.Now().Before(deadline.Add(10*time.Second)) {
		time.Sleep(20 * time.Millisecond)
	}
	check("index", earlier)
}

// BG163-01: every reader of conclusions.json outside a change — the session
// pane's GET, the resume carry and the purge's rewrite — waits for the run's
// lock, since reading can upgrade the file or set it aside. The lock is held here; a reader that
// returns meanwhile read without it.
func TestConclusionsReadersWaitForTheLock(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	ledgerRun(t, "run-conclusions-carried")
	file, _ := conclusionsPath(m.ID)
	for _, c := range []struct {
		name string
		read func()
	}{
		{"session pane", func() { e.do(http.MethodGet, "/api/agents/"+m.ID, nil, bearer) }},
		{"resume carry", func() { carryConclusions(m.ID, "run-conclusions-carried") }},
		// The purge of internal links rewrites the file behind the owner's back (BG212-02).
		{"purge rewrite", func() { conclusionsKind.WithTextLock(file, func() error { return nil }) }},
	} {
		write(t, file, `{"next": 2, "items": [{"id": "1", "turn": 1, "prompt": "u1", "question": "q", "text": "旧", "saved": "2026-11-05T10:00:00Z"}]}`)
		returned := make(chan struct{})
		store.WithRunLock(m.ID, func() error {
			go func() { c.read(); close(returned) }()
			select {
			case <-returned:
				t.Errorf("%s read conclusions.json without the run lock", c.name)
			case <-time.After(300 * time.Millisecond):
			}
			return nil
		})
		<-returned
	}
}

func TestViewConclusionsSetAsideNoticeAndCache(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	dir, err := store.Dir(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, conclusionsFile)
	apiPath := "/api/agents/" + m.ID + "/conclusions"

	// 1) Settled directory with no conclusions.json and no quarantine copy keeps
	// the O(1) lock-free absent fast path.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-2 * time.Second)
	if err := os.Chtimes(dir, past, past); err != nil {
		t.Fatal(err)
	}
	l, notice, err := viewConclusions(m.ID)
	if err != nil || len(l.Items) != 0 || notice != "" {
		t.Fatalf("empty run: items=%+v notice=%q err=%v", l.Items, notice, err)
	}
	if err := store.WithRunLock(m.ID, func() error {
		done := make(chan struct{})
		go func() {
			gl, gn, gerr := viewConclusions(m.ID)
			if gerr != nil || len(gl.Items) != 0 || gn != "" {
				t.Errorf("absent fast path under lock: items=%+v notice=%q err=%v", gl.Items, gn, gerr)
			}
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
			t.Error("absent fast path blocked on run lock when no quarantine file exists")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 2) Corrupt conclusions.json: first viewConclusions quarantines it; every
	// subsequent viewConclusions and GET /api/agents/{run} keeps surfacing the
	// set-aside notice instead of short-circuiting on os.ErrNotExist.
	write(t, file, "{broken")
	l1, notice1, err := viewConclusions(m.ID)
	if err != nil || len(l1.Items) != 0 || !strings.Contains(notice1, "已隔离") || !strings.Contains(notice1, "argo state") {
		t.Fatalf("first viewConclusions: items=%+v notice=%q err=%v", l1.Items, notice1, err)
	}
	if _, statErr := os.Stat(file); !os.IsNotExist(statErr) {
		t.Fatalf("expected %s to be quarantined, stat err=%v", file, statErr)
	}
	l2, notice2, err := viewConclusions(m.ID)
	if err != nil || len(l2.Items) != 0 || !strings.Contains(notice2, dir) || !strings.Contains(notice2, "隔离") || !strings.Contains(notice2, "argo state") {
		t.Fatalf("second viewConclusions hid set-aside notice: items=%+v notice=%q err=%v", l2.Items, notice2, err)
	}
	for i := range 2 {
		var team teamView
		e.api(http.MethodGet, "/api/agents/"+m.ID, nil, &team)
		if !strings.Contains(team.ConclusionsNotice, dir) || !strings.Contains(team.ConclusionsNotice, "隔离") || !strings.Contains(team.ConclusionsNotice, "argo state") {
			t.Fatalf("GET /api/agents/%s #%d: conclusionsNotice=%q, want quarantine/restore notice", m.ID, i+1, team.ConclusionsNotice)
		}
	}

	// 3) Saving a new conclusion clears the set-aside notice.
	var saved conclusionList
	e.api(http.MethodPost, apiPath, map[string]any{
		"turn": 1, "prompt": "u1", "question": "q1", "text": "新结论",
	}, &saved)
	var team teamView
	e.api(http.MethodGet, "/api/agents/"+m.ID, nil, &team)
	if team.ConclusionsNotice != "" || len(team.Conclusions) != 1 || team.Conclusions[0].Text != "新结论" {
		t.Fatalf("after saving new conclusion: notice=%q items=%+v", team.ConclusionsNotice, team.Conclusions)
	}

	// 4) Restoring conclusions.json after another corruption also clears the notice.
	goodBytes, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	write(t, file, "{broken-again")
	for i := range 2 {
		var tv teamView
		e.api(http.MethodGet, "/api/agents/"+m.ID, nil, &tv)
		if tv.ConclusionsNotice == "" || !strings.Contains(tv.ConclusionsNotice, "隔离") || !strings.Contains(tv.ConclusionsNotice, "argo state") {
			t.Fatalf("second corruption GET #%d: conclusionsNotice=%q", i+1, tv.ConclusionsNotice)
		}
	}
	tmpRestore := file + ".restore"
	write(t, tmpRestore, string(goodBytes))
	if err := os.Rename(tmpRestore, file); err != nil {
		t.Fatal(err)
	}
	team = teamView{}
	e.api(http.MethodGet, "/api/agents/"+m.ID, nil, &team)
	if team.ConclusionsNotice != "" || len(team.Conclusions) != 1 || team.Conclusions[0].Text != "新结论" {
		t.Fatalf("after restoring conclusions.json: notice=%q items=%+v", team.ConclusionsNotice, team.Conclusions)
	}

	// 5) Same-size same-mtime atomic replacement must invalidate conclusionsCache
	// via full fileStamp (inode/ctime) rather than serving stale cached data.
	vA := `{"version":1,"next":2,"items":[{"id":"1","turn":1,"prompt":"u1","question":"q","text":"AAA","saved":"2026-11-05T10:00:00Z"}]}`
	vB := `{"version":1,"next":2,"items":[{"id":"1","turn":1,"prompt":"u1","question":"q","text":"BBB","saved":"2026-11-05T10:00:00Z"}]}`
	write(t, file, vA)
	gotA, _, err := viewConclusions(m.ID)
	if err != nil || len(gotA.Items) != 1 || gotA.Items[0].Text != "AAA" {
		t.Fatalf("initial cached read: %+v err=%v", gotA.Items, err)
	}
	infoA, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	tmpSwap := file + ".swap"
	write(t, tmpSwap, vB)
	if err := os.Chtimes(tmpSwap, infoA.ModTime(), infoA.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpSwap, file); err != nil {
		t.Fatal(err)
	}
	infoB, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if infoB.Size() != infoA.Size() || !infoB.ModTime().Equal(infoA.ModTime()) {
		t.Fatalf("test fixture did not preserve size/mtime: A=(%d,%v) B=(%d,%v)", infoA.Size(), infoA.ModTime(), infoB.Size(), infoB.ModTime())
	}
	gotB, _, err := viewConclusions(m.ID)
	if err != nil || len(gotB.Items) != 1 || gotB.Items[0].Text != "BBB" {
		t.Fatalf("same-size same-mtime atomic replacement served stale data: %+v err=%v", gotB.Items, err)
	}
}

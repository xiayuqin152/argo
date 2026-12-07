package notify

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/statefile"
	"loom/internal/statefile/statefiletest"
)

func TestA2NotifyTargetsReadBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notify.json")
	raw := statefiletest.Install(t, "config/notify.json", path)
	var want config
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	s, err := New(Options{ConfigFile: path})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if len(s.cfg.Targets) != 2 || s.cfg.PublicURL != want.PublicURL {
		t.Fatalf("read back %+v", s.cfg)
	}
	for i, got := range s.cfg.Targets {
		w := want.Targets[i]
		if got.ID != w.ID || got.Name != w.Name || got.URL != w.URL || got.Secret != w.Secret || strings.Join(got.Events, ",") != strings.Join(w.Events, ",") || got.Enabled != w.Enabled {
			t.Fatalf("target %d: %+v, want %+v", i, got, w)
		}
	}
	if !bytes.Equal(statefiletest.Read(t, path), raw) {
		t.Fatal("a current file was rewritten at startup")
	}
}

func TestNotifyConfigIsNeverResetOrRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notify.json")
	statefiletest.Write(t, path, []byte(`{"version":`))
	s, err := New(Options{ConfigFile: path})
	if err != nil {
		t.Fatalf("corrupt file refused startup: %v", err)
	}
	s.Close()
	if q := statefiletest.Siblings(t, path, ".invalid-"); len(q) != 1 || string(statefiletest.Read(t, q[0])) != `{"version":` {
		t.Fatalf("not quarantined: %v", q)
	}

	newer := statefiletest.WithVersion(t, statefiletest.A2(t, "config/notify.json"), 2)
	statefiletest.Write(t, path, newer)
	s, err = New(Options{ConfigFile: path})
	if err != nil {
		t.Fatalf("newer file refused startup: %v", err)
	}
	defer s.Close()
	if len(s.cfg.Targets) != 2 {
		t.Fatalf("newer file not read: %+v", s.cfg)
	}
	var ro *statefile.ReadOnlyError
	if _, err := s.SetTargets(nil, nil); !errors.As(err, &ro) {
		t.Fatalf("newer file overwritten: %v", err)
	}
	if !bytes.Equal(statefiletest.Read(t, path), newer) {
		t.Fatal("newer file changed")
	}
}

func TestOneInvalidNotifyTargetIsIsolated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notify.json")
	var c config
	if err := json.Unmarshal(statefiletest.A2(t, "config/notify.json"), &c); err != nil {
		t.Fatal(err)
	}
	c.Targets = append(c.Targets, Target{ID: "bad1", Name: "外网明文", Kind: KindJSON, URL: "http://example.com/hook", Events: []string{EventTaskDone}})
	b, _ := json.Marshal(c)
	statefiletest.Write(t, path, b)
	s, err := New(Options{ConfigFile: path})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if len(s.cfg.Targets) != 2 {
		t.Fatalf("kept %+v", s.cfg.Targets)
	}
	q := statefiletest.Siblings(t, path, ".invalid-items-")
	if len(q) != 1 || !strings.Contains(string(statefiletest.Read(t, q[0])), "外网明文") {
		t.Fatalf("isolated %v", q)
	}
	if again, err := readConfig(path); err != nil || len(again.Targets) != 2 {
		t.Fatalf("not written back: %+v %v", again, err)
	}
}

// BG54-02: values a newer build added without a version bump (an event, a
// target kind, a member) are that build's data. A rollback or downgrade must
// not set them aside or drop them: the known part works, the rest stays in
// the file and survives this build's own saves.
func TestNewerBuildValuesAreKept(t *testing.T) {
	f := newFake(t)
	path := filepath.Join(t.TempDir(), "notify.json")
	body := `{"version":1,"publicUrl":"","later":{"a":1},"targets":[` +
		`{"id":"lark1","name":"飞书","kind":"json","url":"` + f.url + `/hook","events":["agent.question","agent.future"],"includeBody":false,"onlyWhenAway":false,"enabled":true,"filters":{"ws":["w1"]}},` +
		`{"id":"teams1","name":"Teams","kind":"teams","url":"https://example.com/t","events":["agent.question"],"enabled":true,"secret":"s3"}]}`
	statefiletest.Write(t, path, []byte(body))
	s, err := New(Options{ConfigFile: path, OutboxFile: filepath.Join(filepath.Dir(path), "notify-outbox.json"), Client: f.client, RetryDelays: []time.Duration{time.Millisecond}, OutboxPoll: 2 * time.Millisecond,
		AgentInfo: func(run string) (AgentInfo, bool) { return AgentInfo{WS: "ws1", Run: run, Title: "t"}, true }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if string(statefiletest.Read(t, path)) != body || len(statefiletest.Siblings(t, path, ".invalid")) != 0 {
		t.Fatalf("file rewritten or set aside: %s", statefiletest.Read(t, path))
	}
	if v := s.view(); len(v.Targets) != 1 || v.Targets[0].ID != "lark1" {
		t.Fatalf("view %+v", v)
	}
	s.HandleAgentState("ws1", "run-q", "working", time.Now())
	s.HandleAgentState("ws1", "run-q", "waiting", time.Now())
	if c := waitOne(t, f.ch); c.raw["event"] != EventAgentQuestion {
		t.Fatalf("known event not sent: %v", c.raw)
	}
	waitNone(t, f.ch, 200*time.Millisecond) // the teams target is not this build's to send

	// Edit the known target as the page does (it sends back what it got),
	// add one, and try to take the newer target's id.
	v := s.view()
	if _, err := s.SetTargets(nil, []TargetRequest{{ID: "teams1", Name: "x", Kind: KindJSON, URL: f.url + "/x", Events: []string{EventTaskDone}}}); err == nil {
		t.Fatal("the newer target's id was taken")
	}
	edit := TargetRequest{ID: "lark1", Name: "飞书群", Kind: KindJSON, URL: f.url + "/hook", Events: append(v.Targets[0].Events, EventTaskDone)}
	if _, err := s.SetTargets(nil, []TargetRequest{edit, target(f.url+"/new", KindJSON, EventTaskFailed)}); err != nil {
		t.Fatal(err)
	}
	var disk struct {
		Later   json.RawMessage `json:"later"`
		Targets []map[string]json.RawMessage
	}
	if err := json.Unmarshal(statefiletest.Read(t, path), &disk); err != nil || len(disk.Targets) != 3 || compact(disk.Later) != `{"a":1}` {
		t.Fatalf("saved %s %v", statefiletest.Read(t, path), err)
	}
	byID := map[string]map[string]json.RawMessage{}
	for _, m := range disk.Targets {
		var id string
		json.Unmarshal(m["id"], &id)
		byID[id] = m
	}
	if l := byID["lark1"]; compact(l["filters"]) != `{"ws":["w1"]}` || !strings.Contains(string(l["events"]), "agent.future") || !strings.Contains(string(l["name"]), "飞书群") {
		t.Fatalf("edited target lost newer members: %v", l)
	}
	if tm := byID["teams1"]; string(tm["kind"]) != `"teams"` || string(tm["secret"]) != `"s3"` {
		t.Fatalf("newer target not kept: %v", tm)
	}
	// A page that sends back only the events it knows keeps the newer one too.
	edit.Events = []string{EventAgentError}
	if _, err := s.SetTargets(nil, []TargetRequest{edit}); err != nil {
		t.Fatal(err)
	}
	if b := statefiletest.Read(t, path); !bytes.Contains(b, []byte("agent.future")) || !bytes.Contains(b, []byte("agent.error")) || !bytes.Contains(b, []byte("teams1")) {
		t.Fatalf("known-only edit: %s", b)
	}

	// Delete the known target and undo it via RestoreTarget: foreign targets,
	// top-level extra fields, and per-target extra fields must all survive on
	// disk and in memory.
	if _, err := s.SetTargets(nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RestoreTarget("lark1"); err != nil {
		t.Fatalf("RestoreTarget: %v", err)
	}
	var restoredDisk struct {
		Later   json.RawMessage `json:"later"`
		Targets []map[string]json.RawMessage
	}
	rawAfter := statefiletest.Read(t, path)
	if err := json.Unmarshal(rawAfter, &restoredDisk); err != nil || len(restoredDisk.Targets) != 2 || compact(restoredDisk.Later) != `{"a":1}` {
		t.Fatalf("after RestoreTarget disk = %s (err=%v)", rawAfter, err)
	}
	restoredByID := map[string]map[string]json.RawMessage{}
	for _, m := range restoredDisk.Targets {
		var id string
		_ = json.Unmarshal(m["id"], &id)
		restoredByID[id] = m
	}
	if l := restoredByID["lark1"]; l == nil || compact(l["filters"]) != `{"ws":["w1"]}` || !strings.Contains(string(l["events"]), "agent.future") {
		t.Fatalf("restored target lost per-target extra/unknown fields: %v", l)
	}
	if tm := restoredByID["teams1"]; tm == nil || string(tm["kind"]) != `"teams"` || string(tm["secret"]) != `"s3"` {
		t.Fatalf("RestoreTarget dropped foreign target on disk: %v", tm)
	}
	s.mu.RLock()
	hasForeign := len(s.cfg.foreign) == 1 && bytes.Contains(s.cfg.foreign[0], []byte(`"teams1"`))
	hasTopExtra := compact(s.cfg.extra["later"]) == `{"a":1}`
	hasTargetExtra := len(s.cfg.Targets) == 1 && compact(s.cfg.Targets[0].extra["filters"]) == `{"ws":["w1"]}`
	s.mu.RUnlock()
	if !hasForeign || !hasTopExtra || !hasTargetExtra {
		t.Fatalf("RestoreTarget lost in-memory state: foreign=%v topExtra=%v targetExtra=%v", hasForeign, hasTopExtra, hasTargetExtra)
	}
}

func compact(b []byte) string {
	var out bytes.Buffer
	json.Compact(&out, b)
	return out.String()
}

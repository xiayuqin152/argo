package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

var vaultEndAt = time.Date(2026, 11, 14, 6, 0, 0, 0, time.UTC)

func vaultEndRun(t *testing.T, id string, created time.Time, rt model.Runtime) model.Manifest {
	t.Helper()
	m := model.Manifest{Version: 1, ID: store.NewID(), LaunchID: "current", RootSessionID: id,
		Created: created, Profile: model.Profile{Name: "fixture", Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if rt.LaunchID == "" {
		rt.LaunchID = m.LaunchID
	}
	if err := store.Write(m.ID, "runtime.json", rt); err != nil {
		t.Fatal(err)
	}
	return m
}

func vaultEndedRuntime(reason string, code *int, at time.Time) model.Runtime {
	return model.Runtime{Exited: &at, EndReason: reason, ExitCode: code}
}

func vaultEndIDs(rows []vaultRow) []string {
	out := []string{}
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

func vaultEndScan(t *testing.T, s *Server) {
	t.Helper()
	if err := s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestVaultEndedClassification(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := sessionRoot(t, &env{home: home}, "ended")
	zero, bad := 0, 7
	cases := []struct {
		id string
		rt model.Runtime
	}{
		{"exit0", vaultEndedRuntime(model.EndExit, &zero, vaultEndAt)},
		{"exit7", vaultEndedRuntime(model.EndExit, &bad, vaultEndAt)},
		{"closed", vaultEndedRuntime(model.EndUserClose, nil, vaultEndAt)},
		{"unknown-code", vaultEndedRuntime(model.EndExit, nil, vaultEndAt)},
		{"unknown-reason", vaultEndedRuntime("", nil, vaultEndAt)},
		{"running", model.Runtime{}},
		{"lost", model.Runtime{}},
		{"old-launch", model.Runtime{LaunchID: "previous", Exited: &vaultEndAt, EndReason: model.EndExit, ExitCode: &zero}},
		{"resumed", vaultEndedRuntime(model.EndExit, &zero, vaultEndAt)},
	}
	for _, c := range cases {
		writeClaudeSession(t, home, root, c.id, "ENDNEEDLE", c.id)
		m := vaultEndRun(t, c.id, vaultEndAt, c.rt)
		if c.id == "lost" {
			if err := store.Write(m.ID, "end_note.json", model.EndNote{LaunchID: m.LaunchID, LostAt: &vaultEndAt}); err != nil {
				t.Fatal(err)
			}
		}
		if c.id == "resumed" {
			vaultEndRun(t, c.id, vaultEndAt.Add(time.Hour), model.Runtime{})
		}
	}
	writeClaudeSession(t, home, root, "external", "ENDNEEDLE", "external")
	writeClaudeSession(t, home, root, "no-runtime", "ENDNEEDLE", "no-runtime")
	m := model.Manifest{Version: 1, ID: store.NewID(), Created: vaultEndAt, RootSessionID: "no-runtime", LaunchID: "current", Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	vaultEndScan(t, s)
	get := func(q string) vaultBodyResponse {
		return decodeVaultBody(t, vaultBodyRequest(s, "/api/sessions/vault?"+q))
	}
	all := get("end=any")
	if got, want := vaultEndIDs(all.Sessions), []string{"closed", "exit0", "exit7", "unknown-code", "unknown-reason"}; !reflect.DeepEqual(got, want) || all.Total != len(want) {
		t.Fatalf("classification: ids=%v total=%d, want %v", got, all.Total, want)
	}
	for _, row := range all.Sessions {
		if row.Run == "" || !row.Ended.Equal(vaultEndAt) {
			t.Fatalf("missing authoritative end projection: %+v", row)
		}
	}
	if got := vaultEndIDs(get("end=exit").Sessions); !reflect.DeepEqual(got, []string{"exit0"}) {
		t.Fatalf("normal exit guessed from absent code/reason: %v", got)
	}
	plain := vaultBodyRequest(s, "/api/sessions/vault")
	if got := decodeVaultBody(t, plain); got.Total != 11 {
		t.Fatalf("default path dropped sessions: %+v", got)
	}
	if strings.Contains(plain.Body.String(), `"ended"`) || strings.Contains(plain.Body.String(), `"exitCode"`) {
		t.Fatalf("default response acquired end metadata: %s", plain.Body)
	}
	if w := vaultBodyRequest(s, "/api/sessions/vault?end=success"); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid filter: %d %s", w.Code, w.Body)
	}
}

func TestVaultEndedPagingAndBodyCache(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := sessionRoot(t, &env{home: home}, "ended-pages")
	ws, err := workspacetest.Create(s.WS, "ended-pages", []workspace.Root{{Path: root}})
	if err != nil {
		t.Fatal(err)
	}
	zero := 0
	runs := map[string]model.Manifest{}
	for i, id := range []string{"a", "b", "c", "d", "e"} {
		p := writeClaudeSession(t, home, root, id, "ENDNEEDLE", id)
		// Transcript update order is the reverse of the desired end order.
		updated := vaultEndAt.Add(time.Duration(i) * time.Hour)
		if err := os.Chtimes(p, updated, updated); err != nil {
			t.Fatal(err)
		}
		at := vaultEndAt.Add(-time.Duration(i/2) * time.Hour)
		runs[id] = vaultEndRun(t, id, vaultEndAt, vaultEndedRuntime(model.EndExit, &zero, at))
	}
	other := sessionRoot(t, &env{home: home}, "elsewhere")
	writeClaudeSession(t, home, other, "other-ws", "ENDNEEDLE", "other")
	m := vaultEndRun(t, "other-ws", vaultEndAt, model.Runtime{})
	// An unreadable end record outside the requested workspace must not be read.
	if err := store.WriteFile(m.ID, "runtime.json", []byte("{broken")); err != nil {
		t.Fatal(err)
	}
	vaultEndScan(t, s)
	rg, counts := countRG(t)
	s.RG = func() string { return rg }
	base := "/api/sessions/vault?ws=" + ws.ID + "&q=ENDNEEDLE&limit=2"
	get := func(q string) vaultBodyResponse { return decodeVaultBody(t, vaultBodyRequest(s, base+q)) }
	for _, body := range []string{"", "&body=1"} {
		ids := []string{}
		for offset := 0; ; {
			page := get(fmt.Sprintf("%s&end=any&offset=%d", body, offset))
			if page.Total != 5 || len(page.Sessions) > 2 || page.Offset != offset {
				t.Fatalf("page: %+v", page)
			}
			ids = append(ids, vaultEndIDs(page.Sessions)...)
			if page.NextOffset == 0 {
				break
			}
			if page.NextOffset != offset+2 {
				t.Fatalf("nextOffset=%d from %d", page.NextOffset, offset)
			}
			offset = page.NextOffset
		}
		if !reflect.DeepEqual(ids, []string{"a", "b", "c", "d", "e"}) {
			t.Fatalf("body=%q filtered/sorted after pagination or unstable ties: %v", body, ids)
		}
	}
	// Default cache must remain reusable even after an end-filtered search.
	plain := get("&body=1")
	before := rgCalls(t, counts)
	get("&body=1")
	if rgCalls(t, counts) != before {
		t.Fatal("default query stopped reusing its body cache")
	}
	_, scanBefore := s.sessions.Snapshot()
	get("&body=1&end=exit")
	if rgCalls(t, counts) != before+1 {
		t.Fatal("end-filtered query reused default cache")
	}
	// Resume changes only a runtime; there is no transcript/index publication.
	if err := store.Write(runs["a"].ID, "runtime.json", model.Runtime{LaunchID: "current"}); err != nil {
		t.Fatal(err)
	}
	changed := get("&body=1&end=exit")
	_, scanAfter := s.sessions.Snapshot()
	if scanBefore.Generation != scanAfter.Generation || changed.Total != 4 || !reflect.DeepEqual(vaultEndIDs(changed.Sessions), []string{"b", "c"}) || rgCalls(t, counts) != before+2 {
		t.Fatalf("stale end-filter cache: gen %v/%v, result %+v, rg calls %d", scanBefore.Generation, scanAfter.Generation, changed, rgCalls(t, counts))
	}
	if got := get("&body=1"); got.Total != plain.Total || !reflect.DeepEqual(vaultEndIDs(got.Sessions), vaultEndIDs(plain.Sessions)) || rgCalls(t, counts) != before+2 {
		t.Fatalf("end search overwrote default cache: %+v", got)
	}
}

func TestVaultEndedReadErrors(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := sessionRoot(t, &env{home: home}, "end-errors")
	writeClaudeSession(t, home, root, "broken", "ENDNEEDLE", "broken")
	m := vaultEndRun(t, "broken", vaultEndAt, model.Runtime{})
	vaultEndScan(t, s)
	for _, file := range []string{"runtime.json", "end_note.json"} {
		if err := store.WriteFile(m.ID, file, []byte("{broken")); err != nil {
			t.Fatal(err)
		}
		for _, end := range []string{"any", "exit"} {
			w := vaultBodyRequest(s, "/api/sessions/vault?end="+end)
			if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "error") {
				t.Fatalf("%s error hidden by %s: %d %s", file, end, w.Code, w.Body)
			}
		}
		decodeVaultBody(t, vaultBodyRequest(s, "/api/sessions/vault"))
		if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: "current"}); err != nil {
			t.Fatal(err)
		}
	}
	// A prior launch's note cannot settle the current running launch.
	if err := store.Write(m.ID, "end_note.json", model.EndNote{LaunchID: "old", LostAt: &vaultEndAt}); err != nil {
		t.Fatal(err)
	}
	if got := decodeVaultBody(t, vaultBodyRequest(s, "/api/sessions/vault?end=any")); got.Total != 0 {
		t.Fatalf("prior launch note leaked: %+v", got)
	}
}

func TestVaultEndedEngineIdentity(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := sessionRoot(t, &env{home: home}, "end-identity")
	id := "0199aaaa-0000-7000-8000-000000000008"
	writeClaudeSession(t, home, root, id, "ENDNEEDLE", "Claude identity")
	write(t, filepath.Join(home, ".codex", "sessions", "2026", "11", "14", "rollout.jsonl"),
		`{"type":"session_meta","payload":{"id":"`+id+`","cwd":"`+root+`"}}`+"\n"+
			`{"type":"response_item","payload":{"type":"message","role":"user","content":"ENDNEEDLE"}}`+"\n")
	zero, bad := 0, 7
	vaultEndRun(t, id, vaultEndAt, vaultEndedRuntime(model.EndExit, &zero, vaultEndAt))
	codex := vaultEndRun(t, id, vaultEndAt, vaultEndedRuntime(model.EndExit, &bad, vaultEndAt))
	codex.Profile.Engine = "codex"
	if err := store.Write(codex.ID, "manifest.json", codex); err != nil {
		t.Fatal(err)
	}
	vaultEndScan(t, s)
	get := func(q string) vaultBodyResponse {
		return decodeVaultBody(t, vaultBodyRequest(s, "/api/sessions/vault?"+q))
	}
	all := get("end=any")
	if all.Total != 2 || all.Sessions[0].Engine != "claude" || all.Sessions[1].Engine != "codex" || *all.Sessions[0].ExitCode != 0 || *all.Sessions[1].ExitCode != 7 {
		t.Fatalf("same native id crossed engines: %+v", all)
	}
	normal := get("end=exit")
	if normal.Total != 1 || normal.Sessions[0].Engine != "claude" || normal.Sessions[0].ID != id {
		t.Fatalf("end filter lost engine identity: %+v", normal)
	}
	if got := get("end=exit&engine=codex"); got.Total != 0 {
		t.Fatalf("engine filter inherited another source's end: %+v", got)
	}
}

// Bounded fixture cost only; this is not a Mac/UI latency measurement.
func TestVaultEndedFilterCost(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, n := range []int{100, 300} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			s, home := newVaultBodyCacheServer(t)
			root := sessionRoot(t, &env{home: home}, "end-cost")
			zero := 0
			for i := 0; i < n; i++ {
				id := fmt.Sprintf("cost-%03d", i)
				writeClaudeSession(t, home, root, id, "ENDNEEDLE", id)
				vaultEndRun(t, id, vaultEndAt, vaultEndedRuntime(model.EndExit, &zero, vaultEndAt.Add(time.Duration(i)*time.Minute)))
			}
			vaultEndScan(t, s)
			for _, end := range []string{"", "any", "exit"} {
				start := time.Now()
				got := decodeVaultBody(t, vaultBodyRequest(s, "/api/sessions/vault?limit=100&end="+end))
				elapsed := time.Since(start)
				if got.Total != n || len(got.Sessions) != 100 {
					t.Fatalf("n=%d end=%q: %+v", n, end, got)
				}
				t.Logf("fixture n=%d end=%q wall=%s returned=%d total=%d", n, end, elapsed, len(got.Sessions), got.Total)
			}
			// Prove fixtures stayed in the temporary HOME, not a real run store.
			rootDir, err := store.Root()
			if err != nil || !strings.HasPrefix(rootDir, filepath.Clean(home)+string(os.PathSeparator)) {
				t.Fatalf("fixture root: %q %v", rootDir, err)
			}
		})
	}
}

// UX-37: end-filtered vault queries exclude sessions that are live right now
// (resumed manually or owned by an active task), while unfiltered vault queries
// still return them and corrupt runtime files still return HTTP 500.
func TestVaultEndedExcludesLiveResumedSessionAndKeepsErrors(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := sessionRoot(t, &env{home: home}, "vault-live")
	zero := 0

	sidEnded := "6f0c6a7e-8888-4000-8000-000000000001"
	sidLiveTask := "6f0c6a7e-8888-4000-8000-000000000002"
	sidLiveProc := "6f0c6a7e-8888-4000-8000-000000000003"
	sidCorrupt := "6f0c6a7e-8888-4000-8000-000000000004"

	for _, id := range []string{sidEnded, sidLiveTask, sidLiveProc} {
		writeClaudeSession(t, home, root, id, "ENDNEEDLE", id)
		vaultEndRun(t, id, vaultEndAt, vaultEndedRuntime(model.EndExit, &zero, vaultEndAt))
	}
	vaultEndScan(t, s)

	// Mark sidLiveTask active via a queued background task.
	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	taskDir := filepath.Join(tasksDir, "task-vault-live")
	if err := os.MkdirAll(taskDir, 0700); err != nil {
		t.Fatal(err)
	}
	taskBytes, err := json.Marshal(providers.TaskMeta{
		ID:         "task-vault-live",
		Name:       "task-vault-live",
		Engine:     "claude",
		SessionID:  sidLiveTask,
		NativeHome: filepath.Join(home, ".claude"),
		Status:     providers.TaskQueued,
		Workdir:    root,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskDir, "meta.json"), taskBytes, 0600); err != nil {
		t.Fatal(err)
	}

	// On Linux, also mark sidLiveProc live via Claude's process registry.
	if runtime.GOOS == "linux" {
		writeLiveClaudeRegistry(t, filepath.Join(home, ".claude"), root, sidLiveProc)
	}

	wantEnded := []string{sidEnded}
	if runtime.GOOS != "linux" {
		wantEnded = []string{sidEnded, sidLiveProc}
	}

	for _, filter := range []string{"end=any", "end=exit"} {
		got := decodeVaultBody(t, vaultBodyRequest(s, "/api/sessions/vault?"+filter))
		if ids := vaultEndIDs(got.Sessions); !reflect.DeepEqual(ids, wantEnded) || got.Total != len(wantEnded) {
			t.Fatalf("%s returned ids=%v total=%d, want %v", filter, ids, got.Total, wantEnded)
		}
	}

	// Unfiltered /api/sessions/vault still includes all 3 sessions.
	plain := decodeVaultBody(t, vaultBodyRequest(s, "/api/sessions/vault"))
	if plain.Total != 3 {
		t.Fatalf("unfiltered vault total=%d, want 3", plain.Total)
	}

	// Corrupt runtime.json must still propagate HTTP 500 even if the session is live.
	writeClaudeSession(t, home, root, sidCorrupt, "ENDNEEDLE", sidCorrupt)
	corruptRun := vaultEndRun(t, sidCorrupt, vaultEndAt, model.Runtime{})
	if err := store.WriteFile(corruptRun.ID, "runtime.json", []byte("{broken")); err != nil {
		t.Fatal(err)
	}
	corruptTaskDir := filepath.Join(tasksDir, "task-vault-corrupt")
	if err := os.MkdirAll(corruptTaskDir, 0700); err != nil {
		t.Fatal(err)
	}
	corruptTaskBytes, _ := json.Marshal(providers.TaskMeta{
		ID:         "task-vault-corrupt",
		Name:       "task-vault-corrupt",
		Engine:     "claude",
		SessionID:  sidCorrupt,
		NativeHome: filepath.Join(home, ".claude"),
		Status:     providers.TaskRunning,
		Workdir:    root,
	})
	if err := os.WriteFile(filepath.Join(corruptTaskDir, "meta.json"), corruptTaskBytes, 0600); err != nil {
		t.Fatal(err)
	}
	vaultEndScan(t, s)
	if w := vaultBodyRequest(s, "/api/sessions/vault?end=any"); w.Code != http.StatusInternalServerError {
		t.Fatalf("corrupt runtime hidden by live session: status=%d body=%s", w.Code, w.Body)
	}
}

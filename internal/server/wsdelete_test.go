package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/checkpoints"
	"loom/internal/ptyd"
	"loom/internal/wsdata"
)

// fakeOwner records its calls, checks that each one names the deleted
// workspace and a backup directory, and fails the operations in fail.
type fakeOwner struct {
	t     *testing.T
	ws    string
	fail      map[string]error
	calls     []string
	moved     bool // between BackupData and RestoreData
	onRestore func(string)
}

func (f *fakeOwner) Kind() string { return "fake" }
func (f *fakeOwner) Summary(_ context.Context, ws string) (wsdata.Summary, error) {
	f.check(ws, "")
	return wsdata.Summary{Count: 2, Bytes: 7, Keys: []string{"x", "y"}}, f.fail["summary"]
}
func (f *fakeOwner) check(ws, dir string) {
	f.t.Helper()
	root, _ := deletedRoot()
	if (f.ws != "" && ws != f.ws) || (dir != "" && filepath.Dir(dir) != root) {
		f.t.Errorf("fake owner called with ws %q dir %q (want ws %q under %s)", ws, dir, f.ws, root)
	}
}
func (f *fakeOwner) BackupData(ws, dir, name string) error {
	f.check(ws, dir)
	if name != filepath.Base(dir) {
		f.t.Errorf("backup name %q for dir %q", name, dir)
	}
	f.calls = append(f.calls, "backup")
	if err := f.fail["backup"]; err != nil {
		return err
	}
	f.moved = true
	return nil
}
func (f *fakeOwner) RestoreData(ws, dir string) error {
	f.check(ws, dir)
	f.calls = append(f.calls, "restore")
	if f.onRestore != nil {
		f.onRestore(dir)
	}
	if err := f.fail["restore"]; err != nil {
		return err
	}
	f.moved = false
	return nil
}
func (f *fakeOwner) PurgeData(_ string, dir string) error {
	f.check(f.ws, dir)
	f.calls = append(f.calls, "purge:"+filepath.Base(dir))
	return f.fail["purge"]
}

// wsDeleteEnv is one workspace with a checkpoint (the real service, so
// refs really move) and a live terminal.
func wsDeleteEnv(t *testing.T) (*env, string, *checkpoints.Service, terminalView) {
	e := newEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	cps, err := checkpoints.New(checkpoints.Options{Store: e.s.WS})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cps.Close() })
	if _, err := cps.Create(ws, checkpoints.TriggerManual, "", ""); err != nil {
		t.Fatal(err)
	}
	e.s.WorkspaceData = []wsdata.Owner{cps}
	var term terminalView
	e.api("POST", "/api/terminals", map[string]any{"ws": ws, "cwd": a, "command": []string{"/bin/sleep", "60"}}, &term)
	return e, ws, cps, term
}

func (e *env) deletePlan(ws string) deletePlan {
	var p deletePlan
	e.api("GET", "/api/workspaces/"+ws+"/delete-plan", nil, &p)
	return p
}

func (e *env) refusal(method, target string) (int, string) {
	w := e.do(method, target, nil, bearer)
	var body struct{ Code, Error string }
	json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body.Code
}

func (e *env) alive(id string) bool {
	info, err := e.s.PTY.Get(id)
	return err == nil && info.Alive
}

// The plan lists what deleting ends and what it backs up; running
// terminals need close=1; the data comes back with 恢复.
func TestDeleteWorkspaceClosesTerminalsAndRestores(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, cps, term := wsDeleteEnv(t)
	p := e.deletePlan(ws)
	if len(p.Terminals) != 1 || p.Terminals[0].ID != term.ID || p.Data["checkpoints"].Count != 1 || p.Keep != keptDeletedWorkspaces || p.Token == "" {
		t.Fatalf("plan %+v", p)
	}
	if code, c := e.refusal("DELETE", "/api/workspaces/"+ws+"?plan="+p.Token); code != http.StatusConflict || c != "terminals_running" {
		t.Fatalf("delete without close: %d %s", code, c)
	}
	if _, err := e.s.WS.Get(ws); err != nil || !e.alive(term.ID) {
		t.Fatalf("refused delete changed something: %v", err)
	}
	var res struct {
		Backup string `json:"backup"`
		Closed int    `json:"closed"`
	}
	e.api("DELETE", "/api/workspaces/"+ws+"?plan="+p.Token+"&close=1", nil, &res)
	if res.Closed != 1 || e.alive(term.ID) {
		t.Fatalf("terminal still running after delete: %+v", res)
	}
	if _, err := e.s.WS.Get(ws); err == nil {
		t.Fatal("workspace record kept")
	}
	var list []deletedView
	e.api("GET", "/api/workspaces/deleted", nil, &list)
	if len(list) != 1 || list[0].Name != res.Backup || list[0].ID != ws || list[0].Data["checkpoints"].Count != 1 {
		t.Fatalf("backups %+v", list)
	}
	var restored struct {
		Workspace wsView
		Warnings  []string
	}
	e.api("POST", "/api/workspaces/deleted/"+res.Backup+"/restore", nil, &restored)
	if restored.Workspace.ID != ws || len(restored.Warnings) != 0 {
		t.Fatalf("restored %+v", restored)
	}
	if cl, err := cps.List(ws); err != nil || len(cl) != 1 {
		t.Fatalf("checkpoints after restore %+v %v", cl, err)
	}
	e.api("GET", "/api/workspaces/deleted", nil, &list)
	if len(list) != 0 {
		t.Fatalf("restored backup still listed: %+v", list)
	}
}

// A terminal started after the user confirmed changes the plan: the
// deletion refuses and nothing is closed or moved.
func TestDeleteWorkspaceRefusesAChangedPlan(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, cps, term := wsDeleteEnv(t)
	p := e.deletePlan(ws)
	a := e.home + "/repos/a/main"
	var late terminalView
	e.api("POST", "/api/terminals", map[string]any{"ws": ws, "cwd": a, "command": []string{"/bin/sleep", "60"}}, &late)
	if code, c := e.refusal("DELETE", "/api/workspaces/"+ws+"?plan="+p.Token+"&close=1"); code != http.StatusConflict || c != "plan_changed" {
		t.Fatalf("stale plan: %d %s", code, c)
	}
	if _, err := e.s.WS.Get(ws); err != nil || !e.alive(term.ID) || !e.alive(late.ID) {
		t.Fatalf("stale plan changed something: %v", err)
	}
	if cl, _ := cps.List(ws); len(cl) != 1 {
		t.Fatalf("checkpoints moved: %+v", cl)
	}
}

// A failing backup puts back the owners already moved and the record; the
// retry after the cause is gone succeeds and leaves one backup.
func TestDeleteWorkspaceBackupFailureRollsBack(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, cps, term := wsDeleteEnv(t)
	fake := &fakeOwner{t: t, ws: ws, fail: map[string]error{"backup": errors.New("disk full")}}
	e.s.WorkspaceData = append(e.s.WorkspaceData, fake)
	e.api("DELETE", "/api/terminals/"+term.ID, nil, nil)
	w := e.do("DELETE", "/api/workspaces/"+ws, nil, bearer)
	if w.Code == http.StatusOK || !strings.Contains(w.Body.String(), "disk full") {
		t.Fatalf("failed backup: %d %s", w.Code, w.Body)
	}
	if _, err := e.s.WS.Get(ws); err != nil {
		t.Fatalf("workspace not restored: %v", err)
	}
	if cl, err := cps.List(ws); err != nil || len(cl) != 1 {
		t.Fatalf("checkpoints not restored: %+v %v", cl, err)
	}
	root, _ := deletedRoot()
	if ents, _ := os.ReadDir(root); len(ents) != 0 {
		t.Fatalf("backup left behind: %v", ents)
	}
	delete(fake.fail, "backup")
	e.api("DELETE", "/api/workspaces/"+ws, nil, nil)
	if ents, _ := os.ReadDir(root); len(ents) != 1 || !fake.moved {
		t.Fatalf("retry: backups %v moved %v", ents, fake.moved)
	}
}

// A failing restore moves the owners already restored back into the
// backup, which stays listed.
func TestRestoreFailureKeepsTheBackup(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, cps, term := wsDeleteEnv(t)
	fake := &fakeOwner{t: t, ws: ws, fail: map[string]error{"restore": errors.New("busy")}}
	e.s.WorkspaceData = append(e.s.WorkspaceData, fake)
	e.api("DELETE", "/api/terminals/"+term.ID, nil, nil)
	var res struct{ Backup string }
	e.api("DELETE", "/api/workspaces/"+ws, nil, &res)
	if w := e.do("POST", "/api/workspaces/deleted/"+res.Backup+"/restore", nil, bearer); w.Code == http.StatusOK {
		t.Fatalf("restore succeeded: %s", w.Body)
	}
	if _, err := e.s.WS.Get(ws); err == nil {
		t.Fatal("workspace record came back without its data")
	}
	if cl, _ := cps.List(ws); len(cl) != 0 {
		t.Fatalf("checkpoints left restored: %+v", cl)
	}
	delete(fake.fail, "restore")
	e.api("POST", "/api/workspaces/deleted/"+res.Backup+"/restore", nil, nil)
	if cl, _ := cps.List(ws); len(cl) != 1 || fake.moved {
		t.Fatalf("retry: checkpoints %+v moved %v", cl, fake.moved)
	}
}

// Only the newest keptDeletedWorkspaces backups stay; older ones are
// purged through every owner.
func TestDeletedWorkspaceRetention(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	var first string
	for i := 0; i <= keptDeletedWorkspaces; i++ {
		var v wsView
		e.createProject(fmt.Sprintf("p%d", i), []string{a}, &v)
		fake := &fakeOwner{t: t, ws: v.ID}
		if i == 0 {
			first = v.ID
		}
		e.s.WorkspaceData = []wsdata.Owner{fake}
		e.api("DELETE", "/api/workspaces/"+v.ID, nil, nil)
		if want := "backup"; i < keptDeletedWorkspaces && strings.Join(fake.calls, ",") != want {
			t.Fatalf("delete %d: calls %v", i, fake.calls)
		}
		if i == keptDeletedWorkspaces && (len(fake.calls) != 2 || !strings.HasPrefix(fake.calls[1], "purge:") || !strings.HasSuffix(fake.calls[1], "-"+first)) {
			t.Fatalf("calls %v, want the oldest backup purged", fake.calls)
		}
	}
	var list []deletedView
	e.api("GET", "/api/workspaces/deleted", nil, &list)
	if len(list) != keptDeletedWorkspaces {
		t.Fatalf("%d backups kept", len(list))
	}
	for _, v := range list {
		if v.ID == first {
			t.Fatal("oldest backup kept")
		}
	}
}

// BG28-01: a terminal that already exited keeps its output through the
// deletion (the plan names it), comes back with the restored workspace,
// and goes only when its backup is purged.
func TestDeleteWorkspaceKeepsEndedTerminalOutput(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, _, term := wsDeleteEnv(t)
	e.api("DELETE", "/api/terminals/"+term.ID, nil, nil)
	a := e.home + "/repos/a/main"
	var ended terminalView
	e.api("POST", "/api/terminals", map[string]any{"ws": ws, "cwd": a, "command": []string{"/bin/sh", "-c", "echo build-failed-here; exit 3"}}, &ended)
	for deadline := time.Now().Add(10 * time.Second); e.alive(ended.ID); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the terminal never exited")
		}
	}
	if p := e.deletePlan(ws); p.Ended != 1 || len(p.Terminals) != 0 {
		t.Fatalf("plan %+v", p)
	}
	var res struct {
		Backup   string
		Warnings []string
	}
	e.api("DELETE", "/api/workspaces/"+ws, nil, &res)
	if info, err := e.s.PTY.Get(ended.ID); err != nil || info.Alive || len(res.Warnings) != 0 {
		t.Fatalf("ended terminal after delete: %+v %v, warnings %q", info, err, res.Warnings)
	}
	e.api("POST", "/api/workspaces/deleted/"+res.Backup+"/restore", nil, nil)
	if _, err := e.s.PTY.Get(ended.ID); err != nil {
		t.Fatalf("ended terminal after restore: %v", err)
	}
	// Deleting again and pushing the backup out of retention ends it.
	e.api("DELETE", "/api/workspaces/"+ws, nil, nil)
	root, _ := deletedRoot()
	for i := 0; i < keptDeletedWorkspaces; i++ {
		var v wsView
		e.createProject(fmt.Sprintf("p%d", i), []string{a}, &v)
		e.api("DELETE", "/api/workspaces/"+v.ID, nil, nil)
	}
	if list, _ := listDeleted(root); len(list) != keptDeletedWorkspaces {
		t.Fatalf("%d backups", len(list))
	}
	if _, err := e.s.PTY.Get(ended.ID); err == nil {
		t.Fatal("ended terminal kept after its backup was purged")
	}
}

// BG104-02: a cleanup that fails is reported, naming what stayed; the
// backup stays listed and the next deletion retries it.
func TestDeleteWorkspaceReportsFailedCleanup(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	fake := &fakeOwner{t: t}
	e.s.WorkspaceData = []wsdata.Owner{fake}
	var res struct{ Warnings []string }
	for i := 0; i <= keptDeletedWorkspaces; i++ {
		if i == keptDeletedWorkspaces {
			fake.fail = map[string]error{"purge": errors.New("permission denied")}
		}
		var v wsView
		e.createProject(fmt.Sprintf("p%d", i), []string{a}, &v)
		e.api("DELETE", "/api/workspaces/"+v.ID, nil, &res)
	}
	root, _ := deletedRoot()
	list, _ := listDeleted(root)
	oldest := list[len(list)-1].Name
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], oldest) || !strings.Contains(res.Warnings[0], "permission denied") {
		t.Fatalf("warnings %q, want the oldest backup %s named", res.Warnings, oldest)
	}
	if len(list) != keptDeletedWorkspaces+1 {
		t.Fatalf("%d backups, the failed purge must keep its backup", len(list))
	}
	delete(fake.fail, "purge")
	var v wsView
	e.createProject("again", []string{a}, &v)
	e.api("DELETE", "/api/workspaces/"+v.ID, nil, &res)
	if list, _ := listDeleted(root); len(list) != keptDeletedWorkspaces || len(res.Warnings) != 0 {
		t.Fatalf("retry: %d backups, warnings %q", len(list), res.Warnings)
	}
}

// BG175-01: a backup that cannot be read (broken JSON, a newer version)
// is never purged and does not take one of the kept places; the list
// says why and where it is.
func TestUnreadableBackupsAreNeverPurged(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	root, _ := deletedRoot()
	for name, body := range map[string]string{
		"20000101T000000.000000000Z-broken": "{not json",
		"20000101T000000.000000001Z-newer":  `{"version":2,"workspace":{"id":"0123456789abcdef"}}`,
	} {
		write(t, filepath.Join(root, name, deletedRecordName), body)
	}
	fake := &fakeOwner{t: t}
	e.s.WorkspaceData = []wsdata.Owner{fake}
	for i := 0; i < keptDeletedWorkspaces; i++ {
		var v wsView
		e.createProject(fmt.Sprintf("p%d", i), []string{a}, &v)
		e.api("DELETE", "/api/workspaces/"+v.ID, nil, nil)
	}
	var list []deletedView
	e.api("GET", "/api/workspaces/deleted", nil, &list)
	var unreadable []deletedView
	for _, v := range list {
		if v.Error != "" {
			unreadable = append(unreadable, v)
		}
	}
	if len(list) != keptDeletedWorkspaces+2 || len(unreadable) != 2 {
		t.Fatalf("list %+v", list)
	}
	for _, v := range unreadable {
		if v.Path != filepath.Join(root, v.Name) {
			t.Fatalf("unreadable backup without its path: %+v", v)
		}
	}
	for _, c := range fake.calls {
		if strings.HasPrefix(c, "purge:") {
			t.Fatalf("purged %s", c)
		}
	}
}

// BG175-02: a restored workspace is never touched by a later purge — not
// its terminals, not its data — even if a listed backup still names it
// (a leftover the restore could not remove).
func TestPurgeNeverTouchesALiveWorkspace(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, cps, term := wsDeleteEnv(t)
	e.api("DELETE", "/api/terminals/"+term.ID, nil, nil)
	var res struct{ Backup string }
	e.api("DELETE", "/api/workspaces/"+ws, nil, &res)
	root, _ := deletedRoot()
	// The leftover: an old-style copy of the backup's record that a
	// restore failed to remove, now the oldest entry.
	rec, err := os.ReadFile(filepath.Join(root, res.Backup, deletedRecordName))
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "20000101T000000.000000000Z-"+ws, deletedRecordName), string(rec))
	e.api("POST", "/api/workspaces/deleted/"+res.Backup+"/restore", nil, nil)
	a := e.home + "/repos/a/main"
	var live terminalView
	e.api("POST", "/api/terminals", map[string]any{"ws": ws, "cwd": a, "command": []string{"/bin/sleep", "60"}}, &live)
	var list []deletedView
	e.api("GET", "/api/workspaces/deleted", nil, &list)
	if len(list) != 1 || !list[0].Restored {
		t.Fatalf("leftover not marked restored: %+v", list)
	}
	if w := e.do("POST", "/api/workspaces/deleted/"+list[0].Name+"/restore", nil, bearer); w.Code != http.StatusConflict {
		t.Fatalf("restoring a leftover: %d", w.Code)
	}
	fake := &fakeOwner{t: t}
	e.s.WorkspaceData = []wsdata.Owner{cps, fake}
	for i := 0; i < keptDeletedWorkspaces; i++ {
		var v wsView
		e.createProject(fmt.Sprintf("p%d", i), []string{a}, &v)
		e.api("DELETE", "/api/workspaces/"+v.ID, nil, nil)
	}
	if !e.alive(live.ID) {
		t.Fatal("a purge ended a terminal of a live workspace")
	}
	if cl, err := cps.List(ws); err != nil || len(cl) != 1 {
		t.Fatalf("a purge took the live workspace's checkpoints: %+v %v", cl, err)
	}
	if _, err := os.Stat(filepath.Join(root, "20000101T000000.000000000Z-"+ws)); !os.IsNotExist(err) {
		t.Fatalf("leftover not removed: %v", err)
	}
	for _, c := range fake.calls {
		if strings.Contains(c, ws) {
			t.Fatalf("owner purged the live workspace's leftover: %v", fake.calls)
		}
	}
}

// BG175-02: a restore whose backup directory cannot be removed leaves no
// listed backup behind.
func TestRestoreLeftoverIsNotListed(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, _, term := wsDeleteEnv(t)
	e.api("DELETE", "/api/terminals/"+term.ID, nil, nil)
	var res struct{ Backup string }
	e.api("DELETE", "/api/workspaces/"+ws, nil, &res)
	root, _ := deletedRoot()
	stuck := filepath.Join(root, res.Backup, "stuck")
	write(t, filepath.Join(stuck, "f"), "x")
	os.Chmod(stuck, 0500)
	t.Cleanup(func() {
		filepath.Walk(root, func(p string, _ os.FileInfo, _ error) error { os.Chmod(p, 0700); return nil })
	})
	var restored struct{ Warnings []string }
	e.api("POST", "/api/workspaces/deleted/"+res.Backup+"/restore", nil, &restored)
	if len(restored.Warnings) != 1 {
		t.Fatalf("warnings %q", restored.Warnings)
	}
	var list []deletedView
	e.api("GET", "/api/workspaces/deleted", nil, &list)
	if len(list) != 0 {
		t.Fatalf("leftover listed: %+v", list)
	}
}

// BG175-03: a terminal opened while the deletion runs (after the plan was
// read) is not ended: the response names it, a restore shows it again.
func TestDeleteLeavesTerminalsOutsideThePlan(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, _, term := wsDeleteEnv(t)
	a := e.home + "/repos/a/main"
	var late ptyd.Info
	beforeWorkspaceRecordDelete = func(id string) {
		info, err := e.s.PTY.Create(ptyd.CreateSpec{WS: id, CWD: a, Command: []string{"/bin/sleep", "60"}, Title: "late-one"})
		if err != nil {
			t.Error(err)
		}
		late = info
	}
	t.Cleanup(func() { beforeWorkspaceRecordDelete = func(string) {} })
	p := e.deletePlan(ws)
	var res struct{ Warnings []string }
	e.api("DELETE", "/api/workspaces/"+ws+"?plan="+p.Token+"&close=1", nil, &res)
	beforeWorkspaceRecordDelete = func(string) {}
	if e.alive(term.ID) {
		t.Fatal("the planned terminal still runs")
	}
	if !e.alive(late.ID) {
		t.Fatal("a terminal outside the plan was ended")
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "late-one") {
		t.Fatalf("warnings %q", res.Warnings)
	}
	// Pushing that backup out of retention still ends nothing: the purge
	// keeps it and says why (BG175-02).
	for i := 0; i < keptDeletedWorkspaces; i++ {
		var v wsView
		e.createProject(fmt.Sprintf("p%d", i), []string{a}, &v)
		e.api("DELETE", "/api/workspaces/"+v.ID, nil, &res)
	}
	if !e.alive(late.ID) {
		t.Fatal("a purge ended a running terminal")
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "在运行") {
		t.Fatalf("purge warnings %q", res.Warnings)
	}
	root, _ := deletedRoot()
	if list, _ := listDeleted(root); len(list) != keptDeletedWorkspaces+1 {
		t.Fatalf("%d backups, the one with a running terminal must stay", len(list))
	}
}

// BG191-01: a purge that keeps a backup because a terminal still runs under
// it ends nothing at all — the exited terminals' output stays for the
// restore the warning asks for.
func TestKeptBackupKeepsEndedTerminalOutput(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, _, term := wsDeleteEnv(t)
	e.api("DELETE", "/api/terminals/"+term.ID, nil, nil)
	a := e.home + "/repos/a/main"
	var ended terminalView
	e.api("POST", "/api/terminals", map[string]any{"ws": ws, "cwd": a, "command": []string{"/bin/sh", "-c", "echo agent-said-this; exit 1"}}, &ended)
	for deadline := time.Now().Add(10 * time.Second); e.alive(ended.ID); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the terminal never exited")
		}
	}
	// A running terminal that stays under the deleted id (opened while the
	// deletion ran).
	var running ptyd.Info
	beforeWorkspaceRecordDelete = func(id string) {
		running, _ = e.s.PTY.Create(ptyd.CreateSpec{WS: id, CWD: a, Command: []string{"/bin/sleep", "60"}})
	}
	t.Cleanup(func() { beforeWorkspaceRecordDelete = func(string) {} })
	e.api("DELETE", "/api/workspaces/"+ws, nil, nil)
	beforeWorkspaceRecordDelete = func(string) {}
	for i := 0; i < keptDeletedWorkspaces; i++ {
		var v wsView
		e.createProject(fmt.Sprintf("p%d", i), []string{a}, &v)
		e.api("DELETE", "/api/workspaces/"+v.ID, nil, nil)
	}
	if !e.alive(running.ID) {
		t.Fatal("the running terminal was ended")
	}
	if _, err := e.s.PTY.Get(ended.ID); err != nil {
		t.Fatalf("the kept backup lost its ended terminal: %v", err)
	}
}

// BG191-01, the same rule one step later: a purge whose data cleanup fails
// keeps the backup, and with it the exited terminals' output.
func TestFailedPurgeKeepsEndedTerminalOutput(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, _, term := wsDeleteEnv(t)
	e.api("DELETE", "/api/terminals/"+term.ID, nil, nil)
	a := e.home + "/repos/a/main"
	var ended terminalView
	e.api("POST", "/api/terminals", map[string]any{"ws": ws, "cwd": a, "command": []string{"/bin/sh", "-c", "exit 1"}}, &ended)
	for deadline := time.Now().Add(10 * time.Second); e.alive(ended.ID); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the terminal never exited")
		}
	}
	e.api("DELETE", "/api/workspaces/"+ws, nil, nil)
	fake := &fakeOwner{t: t, fail: map[string]error{"purge": errors.New("permission denied")}}
	e.s.WorkspaceData = []wsdata.Owner{fake}
	for i := 0; i < keptDeletedWorkspaces; i++ {
		var v wsView
		e.createProject(fmt.Sprintf("p%d", i), []string{a}, &v)
		e.api("DELETE", "/api/workspaces/"+v.ID, nil, nil)
	}
	if _, err := e.s.PTY.Get(ended.ID); err != nil {
		t.Fatalf("a failed purge ended the kept backup's terminal: %v", err)
	}
}

// The checkpoints' startup sweep (C-04) cleans up the refs of a workspace
// whose record is gone; a deleted workspace's checkpoints belong to its
// backup instead. The sweep must leave them alone while a deletion runs and
// after one that stopped before its data moved (loomd killed between the
// record and the backup), and that backup must still restore them.
func TestSweepLeavesBackedUpCheckpoints(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, cps, term := wsDeleteEnv(t)
	e.api("DELETE", "/api/terminals/"+term.ID, nil, nil)
	held := true
	beforeWorkspaceRecordDelete = func(string) {
		if release, ok := e.s.HoldDeletedWorkspace(ws); ok {
			release()
			held = false
		}
	}
	t.Cleanup(func() { beforeWorkspaceRecordDelete = func(string) {} })
	var res struct{ Backup string }
	e.api("DELETE", "/api/workspaces/"+ws, nil, &res)
	if !held {
		t.Fatal("the sweep could run during a deletion")
	}
	beforeWorkspaceRecordDelete = func(string) {}
	e.api("POST", "/api/workspaces/deleted/"+res.Backup+"/restore", nil, nil)

	// Interrupted: the backup record is written and the workspace record
	// deleted, the checkpoints are still in place.
	w, err := e.s.WS.Get(ws)
	if err != nil {
		t.Fatal(err)
	}
	root, _ := deletedRoot()
	name := time.Now().UTC().Format("20060102T150405.000000000Z") + "-" + ws
	if err := writeDeletedRecord(filepath.Join(root, name), deletedRecord{Version: 1, Workspace: w, Deleted: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.WS.Delete(ws); err != nil {
		t.Fatal(err)
	}
	if n := cps.SweepDeletedWorkspaces(e.s.HoldDeletedWorkspace); n != 0 {
		t.Fatalf("sweep cleaned up %d backed-up workspaces", n)
	}
	var restored struct{ Warnings []string }
	e.api("POST", "/api/workspaces/deleted/"+name+"/restore", nil, &restored)
	if cl, err := cps.List(ws); err != nil || len(cl) != 1 || len(restored.Warnings) != 0 {
		t.Fatalf("checkpoints after restoring the interrupted deletion %+v %v %v", cl, err, restored.Warnings)
	}
	// Neither guard holds the lock afterwards.
	if release, ok := e.s.HoldDeletedWorkspace(ws); !ok {
		t.Fatal("hold refused with no deletion and no backup")
	} else {
		release()
	}
	e.api("DELETE", "/api/workspaces/"+ws, nil, nil)
}

func TestRestoreOnlyCurrentDeletionOnce(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newHandlerEnv(t, New)
	repo, _ := e.repos()
	_, ws := createTestProject(t, e.s.WS, "task", repo)
	cps, err := checkpoints.New(checkpoints.Options{Store: e.s.WS})
	if err != nil {
		t.Fatal(err)
	}
	defer cps.Close()
	e.s.WorkspaceData = []wsdata.Owner{cps}
	cp, err := cps.Create(ws.ID, checkpoints.TriggerManual, "", "")
	if err != nil {
		t.Fatal(err)
	}
	root, err := deletedRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	old, current := "20000101T000000.000000000Z-"+ws.ID, "20000102T000000.000000000Z-"+ws.ID
	for _, name := range []string{old, current} {
		if err := writeDeletedRecord(filepath.Join(root, name), deletedRecord{Version: 1, Workspace: ws}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.s.WS.Delete(ws.ID); err != nil {
		t.Fatal(err)
	}
	if err := cps.BackupData(ws.ID, filepath.Join(root, current), current); err != nil {
		t.Fatal(err)
	}
	restore := func(name string) int {
		return e.do("POST", "/api/workspaces/deleted/"+name+"/restore", nil, bearer).Code
	}
	if code := restore(old); code != http.StatusConflict {
		t.Fatalf("stale restore: %d", code)
	}
	record := filepath.Join(root, current, deletedRecordName)
	if err := os.Rename(record, record+".away"); err != nil {
		t.Fatal(err)
	}
	if err := e.s.purgeDeleted(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, old, deletedRecordName)); err != nil {
		t.Fatal("an unreadable successor caused cleanup of the only readable record")
	}
	if err := os.Rename(record+".away", record); err != nil {
		t.Fatal(err)
	}
	if err := e.s.purgeDeleted(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, old)); !os.IsNotExist(err) {
		t.Fatalf("stale record left behind: %v", err)
	}
	codes := make(chan int, 2)
	for range 2 {
		go func() { codes <- restore(current) }()
	}
	a, b := <-codes, <-codes
	if min(a, b) != http.StatusOK || max(a, b) != http.StatusNotFound {
		t.Fatalf("concurrent restore: %d, %d", a, b)
	}
	if _, err := cps.Get(ws.ID, cp.Checkpoint.ID); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreCleanupPreservesReplacement(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newHandlerEnv(t, New)
	_, ws := createTestProject(t, e.s.WS, "task", e.home)
	root, err := deletedRoot()
	if err != nil {
		t.Fatal(err)
	}
	name := "20000101T000000.000000000Z-" + ws.ID
	dir := filepath.Join(root, name)
	body, err := json.Marshal(deletedRecord{Version: 1, Workspace: ws})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, deletedRecordName), string(body))
	if err := e.s.WS.Delete(ws.ID); err != nil {
		t.Fatal(err)
	}
	owner := &fakeOwner{t: t, ws: ws.ID, onRestore: func(dir string) {
		if err := os.Rename(dir, dir+".old"); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, deletedRecordName), string(body))
		write(t, filepath.Join(dir, "downloads", "new"), "keep")
	}}
	e.s.WorkspaceData = []wsdata.Owner{owner}
	w := e.do("POST", "/api/workspaces/deleted/"+name+"/restore", nil, bearer)
	if w.Code != http.StatusConflict || len(owner.calls) != 1 {
		t.Fatalf("stale request consumed or rolled back into the new backup: %d %v", w.Code, owner.calls)
	}
	if _, err := e.s.WS.Get(ws.ID); err == nil {
		t.Fatal("restored a different deletion")
	}
	// A failed cleanup can also leave a reused hidden directory.
	gone := filepath.Join(root, restoredPrefix+name)
	if err := os.Rename(dir, gone); err != nil {
		t.Fatal(err)
	}
	if err := e.s.purgeDeleted(root); err == nil || mustRead(t, filepath.Join(gone, "downloads", "new")) != "keep" {
		t.Fatal("discarded pending owner data")
	}
}

func TestDeleteUndoFailureKeepsBackupAndEndedTerminal(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, cps, term := wsDeleteEnv(t)
	e.api("DELETE", "/api/terminals/"+term.ID, nil, nil)
	a := e.home + "/repos/a/main"
	var ended terminalView
	e.api("POST", "/api/terminals", map[string]any{"ws": ws, "cwd": a, "command": []string{"/bin/sh", "-c", "echo keep-replay; exit 1"}}, &ended)
	for deadline := time.Now().Add(10 * time.Second); e.alive(ended.ID); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the terminal never exited")
		}
	}
	first := &fakeOwner{t: t, ws: ws, fail: map[string]error{"restore": errors.New("restore blocked")}}
	second := &fakeOwner{t: t, ws: ws, fail: map[string]error{"backup": errors.New("disk full")}}
	e.s.WorkspaceData = []wsdata.Owner{cps, first, second}
	w := e.do("DELETE", "/api/workspaces/"+ws, nil, bearer)
	if w.Code == http.StatusOK || !strings.Contains(w.Body.String(), "撤回也失败") {
		t.Fatalf("delete with failed undo: %d %s", w.Code, w.Body)
	}
	// Must not publish a live workspace while an owner failed to undo.
	if _, err := e.s.WS.Get(ws); err == nil {
		t.Fatal("published live workspace despite failed undo")
	}
	if _, err := e.s.PTY.Get(ended.ID); err != nil {
		t.Fatalf("lost ended terminal replay after failed undo: %v", err)
	}
	var list []deletedView
	e.api("GET", "/api/workspaces/deleted", nil, &list)
	if len(list) != 1 || list[0].ID != ws || list[0].Restored {
		t.Fatalf("backup after failed undo: %+v", list)
	}
	// Once the blocker clears, restoring the backup recovers everything.
	delete(first.fail, "restore")
	e.api("POST", "/api/workspaces/deleted/"+list[0].Name+"/restore", nil, nil)
	if cl, err := cps.List(ws); err != nil || len(cl) != 1 {
		t.Fatalf("checkpoints after recovery: %+v %v", cl, err)
	}
	if _, err := e.s.PTY.Get(ended.ID); err != nil {
		t.Fatalf("ended terminal after recovery: %v", err)
	}
}

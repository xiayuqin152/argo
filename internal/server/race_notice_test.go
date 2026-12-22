package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/paths"
)

const attentionRaceFixture = "../../mac/Tests/LoomKitTests/Fixtures/attention-race.json"

// FT56-03: a two-member race in /api/attention while it runs and once it
// settled. The live JSON keeps the shape and values the Mac shell's tests
// decode (attention-race.json); the unscoped Agent event socket wakes the
// shell when the race settles; a pick takes the race off the list.
func TestAttentionRaceSettlesOnceWithItsWorkspace(t *testing.T) {
	if isolate(t) {
		return
	}
	raceWatchEvery = 20 * time.Millisecond
	e := newEnv(t)
	repo, _ := e.repos()
	// The workspace root is a symlink; the member records hold the real path.
	link := filepath.Join(e.home, "repo-link")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}
	ws := e.workspace(link)
	dir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	member := func(name, status string, check *providers.TaskCheck) {
		meta := providers.TaskMeta{
			ID: "race-1-" + name, Name: "race-1/" + name, CLI: "claude", Engine: "claude", Autonomy: providers.AutonomyFull,
			Status: status, Created: now, Workdir: repo, Check: check, ProtocolVersion: providers.TaskProtocolVersion,
			Worktree: &providers.TaskWorktree{Repo: repo, Branch: "race/race-1/" + name, Path: filepath.Join(e.home, "wt", name)},
			Race:     &providers.TaskRace{ID: "race-1", Member: name, Members: []string{"alpha", "beta"}, Check: "make test"},
		}
		if status == providers.TaskDone { // reported_done: a v1 result frame with a verified step
			meta.Finished = &now
			meta.Coordination = &providers.TaskCoordination{NativeComplete: true}
			meta.Report = &providers.TaskReport{Status: "done", Summary: "ok", Verified: []providers.VerifiedStep{{Cmd: "make", OK: true}}}
		}
		b, err := json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, meta.ID, "meta.json"), string(b))
	}
	member("alpha", providers.TaskDone, &providers.TaskCheck{State: providers.CheckStatePassed, Command: "make test"})
	member("beta", providers.TaskStarting, nil) // no runner yet: still starting, not crashed

	data, err := os.ReadFile(attentionRaceFixture)
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Before map[string]any `json:"before"`
		After  map[string]any `json:"after"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	snapshot := func() map[string]any {
		var v map[string]any
		e.api(http.MethodGet, "/api/attention", nil, &v)
		return v
	}
	matchRaces := func(name string, live, want map[string]any) {
		t.Helper()
		keys := func(m map[string]any) []string {
			out := []string{}
			for k := range m {
				out = append(out, k)
			}
			sort.Strings(out)
			return out
		}
		if !reflect.DeepEqual(keys(live), keys(want)) {
			t.Fatalf("%s: snapshot fields %v, fixture %v", name, keys(live), keys(want))
		}
		got, exp := live["races"].([]any), want["races"].([]any)
		if len(got) != len(exp) {
			t.Fatalf("%s: races %v, fixture %v", name, got, exp)
		}
		for i := range exp {
			g, w := got[i].(map[string]any), exp[i].(map[string]any)
			if g["ws"] == ws {
				g["ws"] = "ws-1"
			}
			if !reflect.DeepEqual(g, w) {
				t.Fatalf("%s: race %v, fixture %v", name, g, w)
			}
		}
	}

	events, _, err := e.dial("/api/agents/events?t="+testToken, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer events.CloseNow()
	woke := make(chan struct{}, 4)
	go func() {
		for {
			_, b, err := events.Read(context.Background())
			if err != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(b, &m) == nil && m["race"] == true {
				woke <- struct{}{}
			}
		}
	}()
	// The page's window "agents" feed is unscoped too, but it is not the
	// shell's: it never hears race changes (OR-014).
	page := e.window(t)
	page.Subscribe("agents", "", nil)
	e.s.StartRaceWatch()
	// The first poll looks for runs lost on another ptyd (FT74-01); until it
	// has, the snapshot also says scanning, which the fixture does not show.
	eventually(t, "the lost-run scan", func() bool { _, on := snapshot()["scanning"]; return !on })
	matchRaces("before", snapshot(), fixture.Before)

	// The records cannot be read for a while: the race stays listed (the
	// shell must not forget it), nothing wakes, and the next scan retries.
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * raceWatchEvery)
	matchRaces("unreadable", snapshot(), fixture.Before)
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	select {
	case <-woke:
		t.Fatal("an unreadable scan woke the shell")
	default:
	}

	member("beta", providers.TaskDone, &providers.TaskCheck{State: providers.CheckStateFailed, Command: "make test"})
	select {
	case <-woke:
	case <-time.After(5 * time.Second):
		t.Fatal("the unscoped event socket was not woken when the race settled")
	}
	for {
		f, err := page.TryNext(300 * time.Millisecond)
		if err != nil {
			break
		}
		if f.Src == "agents" && strings.Contains(string(f.Data), `"race"`) {
			t.Fatalf("the page's agents feed got %s", f.Data)
		}
	}
	matchRaces("after", snapshot(), fixture.After)

	state, err := paths.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(state, "races", "race-1.json"), `{"id":"race-1","winner":"alpha"}`)
	if races := snapshot()["races"].([]any); len(races) != 0 {
		t.Fatalf("a picked race stays listed: %v", races)
	}
}

// BG137-01: until a scan of the task records has succeeded, the snapshot
// omits races instead of reporting an empty list; the shell would read []
// as "every race left" and withdraw its notices and forget running races.
func TestAttentionOmitsRacesUntilAScanSucceeds(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	dir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	races := func() (any, bool) {
		var v map[string]any
		e.api(http.MethodGet, "/api/attention", nil, &v)
		r, ok := v["races"]
		return r, ok
	}
	if r, ok := races(); ok {
		t.Fatalf("an unreadable first scan reported races %v; want the field omitted", r)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if r, ok := races(); !ok || len(r.([]any)) != 0 {
		t.Fatalf("a readable scan with no races = %v (present %v); want []", r, ok)
	}
}

// Member records that turn unreadable after they were read (permissions, an
// IO error) keep their last state; dropping them made the race vanish from
// the list and the shell withdraw and forget it, as in BG137-01 (seen as a
// flake of TestAttentionRaceSettlesOnceWithItsWorkspace: a scan already past
// ReadDir when the directory went unreadable).
func TestARaceMemberThatTurnsUnreadableKeepsItsLastState(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	repo, _ := e.repos()
	e.workspace(repo)
	dir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"alpha", "beta"} {
		meta := providers.TaskMeta{ID: "race-2-" + name, Status: providers.TaskStarting, Created: time.Now().UTC(), Workdir: repo,
			Worktree: &providers.TaskWorktree{Repo: repo}, Race: &providers.TaskRace{ID: "race-2", Member: name, Members: []string{"alpha", "beta"}}}
		b, _ := json.Marshal(meta)
		write(t, filepath.Join(dir, meta.ID, "meta.json"), string(b))
	}
	ids := func() []string {
		var v struct {
			Races []attentionRace `json:"races"`
		}
		e.api(http.MethodGet, "/api/attention", nil, &v)
		out := []string{}
		for _, r := range v.Races {
			out = append(out, r.ID)
		}
		return out
	}
	if got := ids(); !reflect.DeepEqual(got, []string{"race-2"}) {
		t.Fatalf("races = %v", got)
	}
	// The directory still lists, but no member record can be read.
	for _, name := range []string{"alpha", "beta"} {
		member := filepath.Join(dir, "race-2-"+name)
		if err := os.Chmod(member, 0); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(member, 0o700)
	}
	e.s.scanRaces()
	if got := ids(); !reflect.DeepEqual(got, []string{"race-2"}) {
		t.Fatalf("with the member records unreadable races = %v; want the race kept", got)
	}
	// A scan already past ReadDir when the tasks directory itself went
	// unreadable: the member directories cannot be checked either.
	e.s.races.mu.Lock()
	kept := e.s.races.members
	e.s.races.mu.Unlock()
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	out := []providers.TaskMeta{}
	for _, m := range kept {
		if _, err := os.Lstat(filepath.Join(dir, m.ID)); err == nil {
			t.Fatal("the fixture did not make the member directory unreadable")
		}
		out = append(out, m)
	}
	got := e.s.raceMembersFrom(nil)
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(out) {
		t.Fatalf("members kept with an unreadable tasks directory = %d; want %d", len(got), len(out))
	}
	// Removed task directories do take the race away.
	for _, name := range []string{"alpha", "beta"} {
		member := filepath.Join(dir, "race-2-"+name)
		os.Chmod(member, 0o700)
		if err := os.RemoveAll(member); err != nil {
			t.Fatal(err)
		}
	}
	e.s.scanRaces()
	if got := ids(); len(got) != 0 {
		t.Fatalf("after the member records were removed races = %v; want none", got)
	}
}

func TestRaceWorkspaceResolutionDoesNotStallOrThrashHub(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	repo, _ := e.repos()
	ws := e.workspace(repo)
	wsObj, err := e.s.WS.Get(ws)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()

	writeRace := func(raceID, runID, repoPath string, settled bool) {
		t.Helper()
		for _, name := range []string{"alpha", "beta"} {
			meta := providers.TaskMeta{
				ID: raceID + "-" + name, Name: raceID + "/" + name, CLI: "claude", Engine: "claude",
				Autonomy: providers.AutonomyFull, Status: providers.TaskStarting, Created: now,
				Workdir: repoPath, Run: runID, ProtocolVersion: providers.TaskProtocolVersion,
				Race: &providers.TaskRace{ID: raceID, Member: name, Members: []string{"alpha", "beta"}},
			}
			if repoPath != "" {
				meta.Worktree = &providers.TaskWorktree{Repo: repoPath, Branch: "race/" + raceID + "/" + name, Path: filepath.Join(e.home, "wt", raceID, name)}
			}
			if settled {
				meta.Status = providers.TaskDone
				meta.Finished = &now
				meta.Outcome = providers.OutcomeReportedDone
				meta.Coordination = &providers.TaskCoordination{NativeComplete: true}
				meta.Report = &providers.TaskReport{Status: "done", Summary: "ok"}
			}
			b, err := json.Marshal(meta)
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(dir, meta.ID, "meta.json"), string(b))
		}
	}

	// (1) Live race leader with blocked wholeLoad does not stall GET /api/attention
	// past listLoadWait while resolving ws/workspace.
	liveManifest, liveTerm, _ := codexAgentTerminal(t, e, ws, repo, "sess-race-live", codexStarted)
	started, release := holdWholeLoad(t, liveManifest.ID, 0)
	writeRace("race-live", liveManifest.ID, "", false)

	var snap struct {
		Races   []attentionRace `json:"races"`
		Loading int             `json:"loading"`
	}
	elapsed := timed(t, "GET /api/attention with blocked race leader", 500*time.Millisecond, func() {
		e.api(http.MethodGet, "/api/attention", nil, &snap)
	})
	// Ensure wholeLoad was actually triggered by the agent loop (not stalled in raceRunWorkspace).
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("expected blocked wholeLoad for live leader")
	}
	if elapsed > 400*time.Millisecond {
		t.Fatalf("GET /api/attention took %v, stalled on blocked race leader", elapsed)
	}
	if snap.Loading < 1 {
		t.Fatalf("expected loading >= 1 for blocked leader, got %d", snap.Loading)
	}
	var foundLive *attentionRace
	for i := range snap.Races {
		if snap.Races[i].ID == "race-live" {
			foundLive = &snap.Races[i]
		}
	}
	if foundLive == nil || foundLive.WS != ws || foundLive.Workspace != wsObj.Name {
		t.Fatalf("live race resolution = %+v, want ws=%q workspace=%q", foundLive, ws, wsObj.Name)
	}
	release()
	// Let liveManifest finish loading and remove its terminal so step (2) isolates closed-leader behavior.
	if _, err := e.s.agents.team(liveManifest.ID, liveTerm.ID); err != nil {
		t.Fatal(err)
	}
	_ = e.s.PTY.Kill(liveTerm.ID)
	// Remove live race so next checks isolate settled closed-leader behavior.
	for _, name := range []string{"alpha", "beta"} {
		_ = os.RemoveAll(filepath.Join(dir, "race-live-"+name))
	}

	// (2) Settled race with closed leader terminal resolves ws/workspace without
	// inserting into s.agents.runs, invoking wholeLoad, or bumping filesGen.
	closedID := store.NewID()
	if err := store.Create(model.Manifest{
		ID: closedID, WorkspaceID: ws, CWD: repo, Created: now.Add(-time.Hour),
		Profile: model.Profile{Name: "Claude", Engine: "claude"},
	}); err != nil {
		t.Fatal(err)
	}
	writeRace("race-closed", closedID, "", true)

	var closedLoads atomic.Int32
	oldWhole := wholeLoad.Load()
	spy := func(l *providers.Loader, m model.Manifest) model.Snapshot {
		if m.ID == closedID {
			closedLoads.Add(1)
		}
		return defaultWholeLoad(l, m)
	}
	wholeLoad.Store(&spy)
	t.Cleanup(func() { wholeLoad.Store(oldWhole) })

	e.s.agents.mu.Lock()
	_, residentBefore := e.s.agents.runs[closedID]
	e.s.agents.mu.Unlock()
	if residentBefore {
		t.Fatal("closed leader should not be resident before attention poll")
	}
	genBefore := e.s.agents.filesGen.Load()

	var snap2 struct {
		Races []attentionRace `json:"races"`
	}
	e.api(http.MethodGet, "/api/attention", nil, &snap2)
	// Also test direct attentionRaces (terms==nil path).
	direct := e.s.attentionRaces(time.Now())
	if direct == nil {
		t.Fatal("direct attentionRaces returned nil")
	}

	var foundClosed *attentionRace
	for i := range snap2.Races {
		if snap2.Races[i].ID == "race-closed" {
			foundClosed = &snap2.Races[i]
		}
	}
	if foundClosed == nil || foundClosed.WS != ws || foundClosed.Workspace != wsObj.Name {
		t.Fatalf("closed race resolution = %+v, want ws=%q workspace=%q", foundClosed, ws, wsObj.Name)
	}
	if closedLoads.Load() != 0 {
		t.Fatalf("wholeLoad called %d times for closed race leader, want 0", closedLoads.Load())
	}
	e.s.agents.mu.Lock()
	_, residentAfter := e.s.agents.runs[closedID]
	e.s.agents.mu.Unlock()
	if residentAfter {
		t.Fatal("closed race leader was inserted into s.agents.runs")
	}
	if genAfter := e.s.agents.filesGen.Load(); genAfter != genBefore {
		t.Fatalf("filesGen bumped from %d to %d", genBefore, genAfter)
	}

	// (3) Missing or corrupt manifest falls back to r.Repo.
	corruptID := store.NewID()
	corruptDir, err := store.Dir(corruptID)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(corruptDir, "manifest.json"), "{not-json")
	writeRace("race-corrupt", corruptID, repo, true)
	writeRace("race-missing", "nonexistent-run-id", repo, true)

	var snap3 struct {
		Races []attentionRace `json:"races"`
	}
	e.api(http.MethodGet, "/api/attention", nil, &snap3)
	byID := map[string]attentionRace{}
	for _, r := range snap3.Races {
		byID[r.ID] = r
	}
	for _, id := range []string{"race-corrupt", "race-missing"} {
		got, ok := byID[id]
		if !ok || got.WS != ws || got.Workspace != wsObj.Name {
			t.Fatalf("%s fallback = %+v (found=%v), want ws=%q workspace=%q", id, got, ok, ws, wsObj.Name)
		}
	}
}

func TestRaceWatchInitialScanWakesOnReconnectAndAvoidsStaleAttention(t *testing.T) {
	if isolate(t) {
		return
	}
	oldEvery := raceWatchEvery
	t.Cleanup(func() { raceWatchEvery = oldEvery })
	raceWatchEvery = time.Hour // ticker must not mask a missed initial-scan wakeup

	e := newEnv(t)
	repo, _ := e.repos()
	e.workspace(repo)
	dir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	writeMember := func(raceID, name, status string) {
		t.Helper()
		meta := providers.TaskMeta{
			ID: raceID + "-" + name, Name: raceID + "/" + name, CLI: "claude", Engine: "claude",
			Autonomy: providers.AutonomyFull, Status: status, Created: now, Workdir: repo,
			ProtocolVersion: providers.TaskProtocolVersion,
			Worktree:        &providers.TaskWorktree{Repo: repo, Branch: "race/" + raceID + "/" + name, Path: filepath.Join(e.home, "wt", raceID, name)},
			Race:            &providers.TaskRace{ID: raceID, Member: name, Members: []string{"alpha", "beta"}},
		}
		if status == providers.TaskDone {
			meta.Finished = &now
			meta.Coordination = &providers.TaskCoordination{NativeComplete: true}
			meta.Report = &providers.TaskReport{Status: "done", Summary: "ok"}
		}
		b, err := json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, meta.ID, "meta.json"), string(b))
	}
	raceSettled := func(raceID string) (bool, bool) {
		var snap struct {
			Races []attentionRace `json:"races"`
		}
		e.api(http.MethodGet, "/api/attention", nil, &snap)
		for _, r := range snap.Races {
			if r.ID == raceID {
				return r.Settled, true
			}
		}
		return false, false
	}
	dialRaceEvents := func() (func(), <-chan struct{}) {
		conn, _, err := e.dial("/api/agents/events?t="+testToken, nil)
		if err != nil {
			t.Fatal(err)
		}
		woke := make(chan struct{}, 4)
		go func() {
			for {
				_, b, err := conn.Read(context.Background())
				if err != nil {
					return
				}
				var m map[string]any
				if json.Unmarshal(b, &m) == nil && m["race"] == true {
					woke <- struct{}{}
				}
			}
		}()
		return func() { _ = conn.CloseNow() }, woke
	}

	e.s.StartRaceWatch()

	// (1) On-demand GET /api/attention populates s.races.tallies while watching == false,
	// then the race settles while zero subscribers are connected. Subscribing must wake
	// on the initial scan without waiting for raceWatchEvery.
	writeMember("race-reconn", "alpha", providers.TaskDone)
	writeMember("race-reconn", "beta", providers.TaskStarting)
	if settled, found := raceSettled("race-reconn"); !found || settled {
		t.Fatalf("before settle: found=%v settled=%v, want true/false", found, settled)
	}
	e.s.races.mu.Lock()
	if !e.s.races.scanned || e.s.races.watching {
		e.s.races.mu.Unlock()
		t.Fatalf("expected scanned=true watching=false before subscribe")
	}
	e.s.races.mu.Unlock()

	writeMember("race-reconn", "beta", providers.TaskDone)
	closeFirst, wokeFirst := dialRaceEvents()
	select {
	case <-wokeFirst:
	case <-time.After(3 * time.Second):
		t.Fatal("initial scan on subscribe did not wake subscriber after race settled offline")
	}
	if settled, found := raceSettled("race-reconn"); !found || !settled {
		t.Fatalf("after initial scan wake: found=%v settled=%v, want true/true", found, settled)
	}
	closeFirst()
	eventually(t, "watcher stops after last subscriber disconnects", func() bool {
		e.s.races.mu.Lock()
		defer e.s.races.mu.Unlock()
		return !e.s.races.watching && !e.s.races.warming
	})

	// (2) While disconnected, a new unsettled race is observed on demand, then settles
	// on disk. On reconnect, hold scanMu so the initial watcher scan stays in warming
	// state while GET /api/attention arrives concurrently: GET /api/attention must NOT
	// return stale Settled:false tallies, and the subscriber must still receive {"race":true}.
	writeMember("race-warmup", "alpha", providers.TaskDone)
	writeMember("race-warmup", "beta", providers.TaskStarting)
	if settled, found := raceSettled("race-warmup"); !found || settled {
		t.Fatalf("warmup race before settle: found=%v settled=%v, want true/false", found, settled)
	}
	writeMember("race-warmup", "beta", providers.TaskDone)

	e.s.races.scanMu.Lock()
	closeSecond, wokeSecond := dialRaceEvents()
	defer closeSecond()
	eventually(t, "watcher enters warming state on reconnect", func() bool {
		e.s.races.mu.Lock()
		defer e.s.races.mu.Unlock()
		return e.s.races.watching && e.s.races.warming
	})

	type attnResult struct {
		settled bool
		found   bool
	}
	attnDone := make(chan attnResult, 1)
	go func() {
		settled, found := raceSettled("race-warmup")
		attnDone <- attnResult{settled: settled, found: found}
	}()
	select {
	case res := <-attnDone:
		e.s.races.scanMu.Unlock()
		t.Fatalf("GET /api/attention returned stale tallies during warmup: %+v", res)
	case <-time.After(60 * time.Millisecond):
	}
	e.s.races.scanMu.Unlock()

	select {
	case res := <-attnDone:
		if !res.found || !res.settled {
			t.Fatalf("concurrent GET /api/attention during warmup = %+v, want found=true settled=true", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for GET /api/attention after releasing scanMu")
	}
	select {
	case <-wokeSecond:
	case <-time.After(3 * time.Second):
		t.Fatal("reconnected subscriber missed {\"race\":true} wakeup during concurrent GET /api/attention")
	}
	eventually(t, "warming clears after initial scan", func() bool {
		e.s.races.mu.Lock()
		defer e.s.races.mu.Unlock()
		return e.s.races.watching && !e.s.races.warming
	})
	closeSecond()
	eventually(t, "watcher stops after second disconnect", func() bool {
		e.s.races.mu.Lock()
		defer e.s.races.mu.Unlock()
		return !e.s.races.watching && !e.s.races.warming
	})

	// (3) Subscribing after Server.Close() (goBG returns false) leaves watching/warming false.
	if err := e.s.Close(); err != nil {
		t.Fatalf("Server.Close: %v", err)
	}
	_, unsub := e.s.races.subscribe()
	defer unsub()
	e.s.races.mu.Lock()
	watching, warming, stopCh := e.s.races.watching, e.s.races.warming, e.s.races.stopCh
	e.s.races.mu.Unlock()
	if watching || warming || stopCh != nil {
		t.Fatalf("after closed subscribe: watching=%v warming=%v stopCh=%v, want false/false/nil", watching, warming, stopCh)
	}
}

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
	"testing"
	"time"

	"loom/internal/agent/providers"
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

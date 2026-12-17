package server

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/sessions"
	"loom/internal/workspace"
)

func TestTerminalWakeFirstTranscript(t *testing.T) {
	ms := providers.ManualSession{Engine: "claude", ID: "first", Binding: "process-session-file", CWD: t.TempDir()}
	ms.Transcript = providers.ClaudeTranscriptPath(t.TempDir(), ms.CWD, ms.ID)
	d := localInputDestination(manualSessionSource(ms), ms.Transcript)
	wake := terminalInput{destination: &d}
	if d.SessionSource == "" || d.Native != "" || !wake.bindWakeSource(ms, d) {
		t.Fatal("missing source before first transcript")
	}
	write(t, ms.Transcript, "{}\n")
	ms.Binding = "process-fd"
	first := localInputDestination(manualSessionSource(ms), ms.Transcript)
	retry := terminalInput{destination: &d, errorAt: time.Now()}
	if retry.bindWakeSource(ms, first) || !wake.bindWakeSource(ms, first) || !d.binds(ms) {
		t.Fatal("only an ordinary wake may bind the first file")
	}
	write(t, ms.Transcript+".new", "{}\n")
	if err := os.Rename(ms.Transcript+".new", ms.Transcript); err != nil {
		t.Fatal(err)
	}
	if wake.bindWakeSource(ms, localInputDestination(manualSessionSource(ms), ms.Transcript)) {
		t.Fatal("wake rebound to a replacement transcript")
	}
}

func TestTerminalWakeUnconfirmedInput(t *testing.T) {
	before := originInputResult([]byte("x"), false, ptyd.ErrNoAnswer)
	after := originInputResult([]byte("x"), true, ptyd.ErrNoAnswer)
	if wakeMayHaveWritten(before) || !wakeMayHaveWritten(after) || !wakeMayHaveWritten(postPasteErr{before}) || !wakeMayHaveWritten(errAgentInputUnknown) {
		t.Fatal("only a confirmed pre-paste failure may retry")
	}
}

func TestTerminalContinueSwitchSource(t *testing.T) {
	s := newContinueServer(t)
	now := time.Now().UTC()
	info := ptyd.Info{ID: "manual", Alive: true}
	origin := storedWakeOrigin()
	root := t.TempDir()
	ms := providers.ManualSession{Engine: origin.Engine, ID: origin.Session, Transcript: filepath.Join(root, "sessions", "a.jsonl")}
	write(t, ms.Transcript, "{}\n")
	other := ms
	other.Transcript = filepath.Join(root, "sessions", "b.jsonl")
	if err := os.Link(ms.Transcript, other.Transcript); err != nil {
		t.Fatal(err)
	}
	u := &terminalUnmanaged{identity: origin, State: "error", Session: &unmanagedSession{Source: manualSessionSource(ms)}}
	native := &unmanagedNative{Session: ms, Snap: &model.Snapshot{Agents: []model.Agent{{Status: model.Failed, StatusAt: now, Upstream: true}}}}
	observe := func() []terminalWake {
		t.Helper()
		if err := s.wakes.observeContinue(info, u, native, now); err != nil {
			t.Fatal(err)
		}
		s.wakes.reload()
		return s.wakes.list(info.ID)
	}
	items := observe()
	if len(items) != 1 || u.Session.Source == "" || !items[0].Destination.binds(ms) {
		t.Fatalf("missing source on persisted retry: %+v", items)
	}
	// The process, session ID and error timestamp are identical in both copies.
	a := terminalInput{origin: origin, errorAt: now, destination: &items[0].Destination}
	wake := terminalInput{origin: origin, destination: a.destination}
	if !a.matchesUnmanaged(u, native) || !wake.matchesUnmanaged(u, native) {
		t.Fatal("stable source rejected")
	}
	alias := ms
	alias.Transcript = filepath.Join(root, "sessions", "link.jsonl")
	if err := os.Symlink(ms.Transcript, alias.Transcript); err != nil {
		t.Fatal(err)
	}
	if !a.destination.binds(alias) {
		t.Fatal("symlink to the same source rejected")
	}
	u.Session.Source, native.Session = manualSessionSource(other), other
	if a.destination.binds(other) || a.matchesUnmanaged(u, native) || wake.matchesUnmanaged(u, native) || s.wakes.continueView(info.ID, origin, localRetryDestination(u, native)) != nil {
		t.Fatal("A's deferred input followed the CLI to B")
	}
	observe()
	items = observe()
	if len(items) != 2 || items[0].Status != "discarded" || !items[1].Destination.binds(other) ||
		items[1].Status != "pending" || items[1].Retry.AutoRound != 1 {
		t.Fatalf("switched source must retire A and dedupe B independently: %+v", items)
	}
	// A replaced file retains its logical source and error budget, but
	// the pending input authorized by the original file must be retired.
	replacement := filepath.Join(root, "new.jsonl")
	write(t, replacement, "{}\n")
	if err := os.Rename(replacement, other.Transcript); err != nil {
		t.Fatal(err)
	}
	items = observe()
	if len(items) != 2 || items[1].Status != "discarded" || items[1].Destination.binds(other) {
		t.Fatalf("replacement file inherited pending input: %+v", items)
	}
}

func TestTerminalContinueUnscopedReceipt(t *testing.T) {
	s := newContinueServer(t)
	now := time.Now().UTC()
	info := ptyd.Info{ID: "manual", Alive: true}
	u := &terminalUnmanaged{identity: storedWakeOrigin(), State: "error", Session: &unmanagedSession{Source: "A"}}
	native := &unmanagedNative{Snap: &model.Snapshot{Agents: []model.Agent{{Status: model.Failed, StatusAt: now, Upstream: true}}}}
	for _, status := range []string{"pending", "cancelled", "delivered"} {
		old := terminalWake{Terminal: info.ID, Origin: u.identity, Source: terminalContinueSource,
			Status: status, Retry: terminalRetry{ErrorAt: now, AutoRound: 2, AutoLimit: autoResumeLimit}}
		installWakeHistory(t, s.wakes, []terminalWake{old})
		for range 2 {
			if err := s.wakes.observeContinue(info, u, native, now); err != nil {
				t.Fatal(err)
			}
			s.wakes.reload()
		}
		want := status
		if status == "pending" {
			want = "discarded"
		}
		if items := s.wakes.list(info.ID); len(items) != 1 || items[0].Status != want {
			t.Fatalf("replayed %s retry: %+v", status, items)
		}
	}
}

func TestRetryRetentionAcrossSources(t *testing.T) {
	now := time.Now().UTC()
	for _, kind := range []string{"", "tmux"} {
		var items []terminalWake
		for _, source := range []string{"A", "B"} {
			// Two different paths may even be hard links to one file.
			d := deliveryDestination{Kind: kind, SessionSource: source, Native: "1:2"}
			items = append(items, terminalWake{ID: source, Terminal: "term", Origin: storedWakeOrigin(),
				Source: terminalContinueSource, Destination: d, Status: "cancelled", FinishedAt: now.Add(-time.Hour)})
		}
		if items[0].target() != items[1].target() {
			t.Fatal("source change lost the shared submit cooldown")
		}
		for range terminalWakeHistoryMax {
			items = append(items, terminalWake{Source: "wake", Status: "cancelled", FinishedAt: now})
		}
		got := retainTerminalWakes(items, now)
		if len(got) != terminalWakeHistoryMax || !slices.Equal(got[:2], items[:2]) {
			t.Errorf("kind=%q: lost cancelled retry under history pressure", kind)
		}
	}
}

func TestExternalSettledRetryView(t *testing.T) {
	s := newContinueServer(t)
	root := t.TempDir()
	ws := workspace.Workspace{Roots: []workspace.Root{{Path: root}}}
	a := sessions.External{Engine: "claude", ID: "shared", Live: true, PID: os.Getpid(), ProcessStart: procid.Start(os.Getpid()),
		CWD: root, Home: root, Transcript: filepath.Join(root, "a.jsonl")}
	b := a
	b.Transcript = filepath.Join(root, "b.jsonl")
	write(t, a.Transcript, "{}\n")
	// Even the same process and inode must not merge distinct source paths.
	if err := os.Link(a.Transcript, b.Transcript); err != nil {
		t.Fatal(err)
	}
	makeRetry := func(row sessions.External, id string) terminalWake {
		t.Helper()
		record, _ := row.RecordCandidate()
		e := hostedRowExpectation(row)
		if e == nil {
			t.Fatal("missing fixture process or file identity")
		}
		return terminalWake{ID: id, Terminal: externalRun(row.Engine, row.ID), Origin: e.Origin,
			Destination: deliveryDestination{Kind: "tmux", SessionSource: sessions.SessionSource(record), Native: e.Native},
			Source:      terminalContinueSource, Status: "pending", Retry: terminalRetry{AutoRound: 1}}
	}
	first, other, last := makeRetry(a, "a1"), makeRetry(b, "b1"), makeRetry(a, "a2")
	first.Status = "discarded"
	last.Status, last.Retry.AutoRound, last.Retry.Settled = "discarded", 2, true
	replaced := makeRetry(a, "other-process")
	replaced.Origin.Start = "different"
	installWakeHistory(t, s.wakes, []terminalWake{first, other, last, replaced})
	view := s.externalView(sessions.ExternalReport{Sessions: []sessions.External{a, b}}, ws, "")
	if got := view.Sessions[0].Continue; got != nil {
		t.Fatalf("settled retry exposed stale state: %+v", got)
	}
	if got := view.Sessions[1].Continue; got == nil || got.ID != other.ID || got.Status != "pending" {
		t.Fatalf("A's settlement hid B's pending retry: %+v", got)
	}
}

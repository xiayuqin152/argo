package server

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// Regression (H-04 / Findings [10], [11], [15], [18], [30]): drive agentHub.poll()
// across a lossless ptyd PID transition (100 -> 200), including partial/empty
// unclaimed passes, verifying:
//   - survived live working Agent emits 0 ptyRestarted / Removed events, keeps
//     follow=true, migrates workingAt/termsAt, and receives 0 EndPTYDRestart verdicts;
//   - genuinely vanished working Agent emits ptyRestarted + Removed and receives
//     1 EndPTYDRestart verdict once unclaimed drops to 0.
func TestLosslessPTYDRestartPreservesLiveAgentWithoutFalseAlerts(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := agentEventStreamFixture(t)
	s.ends = newEndRecorder(s)
	s.ends.scannedAt = 100
	s.ends.applying = true // inspect queued verdicts deterministically without background applyLoop
	s.continues = newContinueEngine(s)
	s.continues.loaded = true
	s.trust = newTrustNotices()
	s.queue = &queueHub{}
	s.timing.PollEvery = time.Hour
	s.loadEvery.Store(int64(time.Hour))

	h := s.agents
	t.Cleanup(func() { h.close(); s.bg.Wait() })
	h.checkout.init()
	cwd := t.TempDir()
	h.checkout.dirs[cwd] = checkoutDirs{}

	makeRun := func(termID string) (string, string, ptyd.Info) {
		run := store.NewID()
		launch := store.UUID()
		rootSID := store.UUID()
		m := model.Manifest{
			Version:       1,
			ID:            run,
			WorkspaceID:   "ws1",
			CWD:           cwd,
			LaunchID:      launch,
			RootSessionID: rootSID,
			Created:       time.Now().UTC(),
			Profile:       model.Profile{Name: "Claude", Engine: "claude"},
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		rt := model.Runtime{LaunchID: launch, PID: 4242, Started: now}
		if err := store.Write(run, "runtime.json", rt); err != nil {
			t.Fatal(err)
		}
		evRaw, _ := json.Marshal(providers.HookEvent{Event: "UserPromptSubmit", Received: now, SessionID: rootSID})
		if err := store.WriteFile(run, "events.jsonl", append(evRaw, '\n')); err != nil {
			t.Fatal(err)
		}
		metaRaw, _ := json.Marshal(agentMeta{Run: run, Launch: launch, Profile: "Claude", Engine: "claude"})
		return run, launch, ptyd.Info{
			ID:    termID,
			WS:    "ws1",
			CWD:   cwd,
			Alive: true,
			PID:   4242,
			Agent: metaRaw,
		}
	}

	liveRun, liveLaunch, liveTerm := makeRun("t-live")
	lostRun, lostLaunch, lostTerm := makeRun("t-lost")
	h.setFollow(liveRun, true)
	h.setFollow(lostRun, true)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if !h.ensureLoadedByContext(ctx, liveRun, time.Now().Add(2*time.Second)) || !h.ensureLoadedByContext(ctx, lostRun, time.Now().Add(2*time.Second)) {
		t.Fatal("initial transcript load failed")
	}
	_, sub, stop := h.subscribeContext(agentWatchState)
	defer stop()

	step := 0
	h.listUnclaimed = func(context.Context) ([]ptyd.Info, int, int, error) {
		step++
		h.wakeSoon()
		switch step {
		case 1:
			return []ptyd.Info{liveTerm, lostTerm}, 100, 0, nil
		case 2:
			// Replacement ptyd 200 has unclaimed=2, empty list -> transient!
			return nil, 200, 2, nil
		case 3:
			// Partial readopt: liveTerm readopted, 1 still unclaimed -> defer eviction!
			return []ptyd.Info{liveTerm}, 200, 1, nil
		case 4:
			// Unclaimed settled to 0: liveTerm survived, lostTerm vanished!
			return []ptyd.Info{liveTerm}, 200, 0, nil
		default:
			cancel()
			return []ptyd.Info{liveTerm}, 200, 0, nil
		}
	}

	h.poll(ctx)

	var got []agentEvent
	for len(sub.C) > 0 {
		got = append(got, <-sub.C)
	}

	var liveRestarted, liveRemoved, lostRestarted, lostRemoved int
	for _, ev := range got {
		switch ev.Run {
		case liveRun:
			if ev.ptyRestarted {
				liveRestarted++
			}
			if ev.Removed {
				liveRemoved++
			}
		case lostRun:
			if ev.ptyRestarted {
				lostRestarted++
			}
			if ev.Removed {
				lostRemoved++
			}
		}
	}
	if liveRestarted != 0 || liveRemoved != 0 {
		t.Fatalf("survived liveRun got false restart/remove events: restarted=%d removed=%d all=%+v", liveRestarted, liveRemoved, got)
	}
	if lostRestarted != 1 || lostRemoved != 1 {
		t.Fatalf("vanished lostRun events: restarted=%d removed=%d (want 1, 1); all=%+v", lostRestarted, lostRemoved, got)
	}
	if !h.followed(liveRun) {
		t.Fatal("follow state was wiped for survived liveRun")
	}
	if h.followed(lostRun) {
		t.Fatal("follow state was not cleared for vanished lostRun")
	}
	entLive := h.runs[liveRun]
	if entLive == nil || !entLive.workingAt[200] || entLive.workingAt[100] {
		t.Fatalf("migrateWorkingAtPTYContext did not migrate 100->200 cleanly: %+v", entLive)
	}

	s.ends.mu.Lock()
	_, hasLiveVerdict := s.ends.pending[liveRun]
	gotAliveLaunch := s.ends.alive[liveRun]
	lostVerdict, hasLostVerdict := s.ends.pending[lostRun]
	s.ends.mu.Unlock()
	if hasLiveVerdict || gotAliveLaunch != liveLaunch {
		t.Fatalf("observePTYD liveRun state: hasVerdict=%v aliveLaunch=%q want=%q", hasLiveVerdict, gotAliveLaunch, liveLaunch)
	}
	if !hasLostVerdict || lostVerdict.launch != lostLaunch || lostVerdict.reason != model.EndPTYDRestart {
		t.Fatalf("observePTYD verdict for vanished lostRun = (%+v, %v), want launch=%s reason=%s", lostVerdict, hasLostVerdict, lostLaunch, model.EndPTYDRestart)
	}
}

// Regression (H-06): scanConditionText detects a changed StreamEpoch across a
// lossless ptyd restart and immediately reports "gap" rather than scanning
// mismatched byte offsets.
func TestScanConditionTextReportsGapOnStreamEpochChange(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	cond := wakeCondition{
		Kind:        "text",
		Pattern:     "DONE_MARKER",
		Since:       0,
		Offset:      5,
		StreamEpoch: "epoch-old",
	}
	rep := conditionReplay{
		replay: newReplay(0, []byte("hello DONE_MARKER\n"), true),
		epoch:  "epoch-new",
		end:    18,
		open:   true,
	}
	if got := scanConditionText(&cond, rep, now); got != "gap" {
		t.Fatalf("scanConditionText across mismatched StreamEpoch = %q, want \"gap\"", got)
	}

	cond.StreamEpoch = "epoch-new"
	if got := scanConditionText(&cond, rep, now); got != "met" {
		t.Fatalf("scanConditionText with matching StreamEpoch = %q, want \"met\"", got)
	}
}

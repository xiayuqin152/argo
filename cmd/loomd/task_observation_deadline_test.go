package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/pprof"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/control"
)

func observationDeadlineFDs(path string) int {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return -1
	}
	count := 0
	for _, entry := range entries {
		if target, _ := os.Readlink(filepath.Join("/proc/self/fd", entry.Name())); target == path {
			count++
		}
	}
	return count
}

func observationDeadlineWaiters(t *testing.T) int {
	t.Helper()
	var stacks bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&stacks, 2); err != nil {
		t.Fatal(err)
	}
	waiters := 0
	for _, stack := range strings.Split(stacks.String(), "\n\n") {
		if strings.Contains(stack, "providers.waitTasks(") || strings.Contains(stack, "providers.EventsTask(") {
			waiters++
		}
	}
	return waiters
}

func TestTaskWaitDeadlineReread(t *testing.T) {
	if isolate(t) {
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("generation-lock FD barrier requires Linux")
	}
	for _, scenario := range []string{"successful-successor", "successor-settling", "ancestor-settling", "published-question", "unreported-successor", "process-only-unreported"} {
		t.Run(scenario, func(t *testing.T) {
			summaryTestEnv(t)
			parent := summaryTestMeta("deadline-parent")
			parent.Prev, parent.Again, parent.Report = "", "", nil
			parent.Status = providers.TaskStarting
			parent.Created = time.Now().Add(-providers.StartTimeout - time.Second)
			parent.Profile, parent.CLI, parent.Engine = "Codex", "codex", "codex"
			parent.SessionID, parent.NativeHome, parent.Workdir = "private-native", t.TempDir(), t.TempDir()
			parent.AutoContinue = 1
			writeTeamTask(t, parent)
			peer := summaryTestMeta("pending-peer")
			peer.Prev, peer.Again, peer.Report = "", "", nil
			peer.Status, peer.PID = providers.TaskRunning, os.Getpid()
			if scenario == "successful-successor" {
				peer.Status = "future-status" // Unknown metadata stays pending.
			}
			writeTeamTask(t, peer)
			lock, err := providers.TaskFile(parent.ID, "lock")
			if err != nil {
				t.Fatal(err)
			}
			generation, err := os.OpenFile(lock, os.O_CREATE|os.O_RDWR, 0600)
			if err != nil {
				t.Fatal(err)
			}
			defer generation.Close()
			if err := syscall.Flock(int(generation.Fd()), syscall.LOCK_EX); err != nil {
				t.Fatal(err)
			}
			baseWaiters := observationDeadlineWaiters(t)
			type response struct {
				out string
				err error
			}
			done := make(chan response, 1)
			joined := false
			defer func() {
				generation.Close()
				if !joined {
					select {
					case <-done:
					case <-time.After(2 * time.Second):
						t.Error("CLI observation did not join after releasing fixture lock")
					}
				}
			}()
			started := time.Now()
			args := []string{parent.ID, peer.ID, "--any", "--json", "--timeout", "600ms"}
			if scenario == "process-only-unreported" {
				args = append(args, "--process-only")
			}
			go func() {
				out, err := capture(t, func() error {
					return taskWait(args)
				})
				done <- response{out, err}
			}()
			barrier := time.NewTicker(10 * time.Millisecond)
			defer barrier.Stop()
			watchdog := time.NewTimer(250 * time.Millisecond)
			defer watchdog.Stop()
			for observationDeadlineFDs(lock) != 2 {
				select {
				case <-barrier.C:
				case <-watchdog.C:
					t.Fatal("CLI did not enter the contended generation lock")
				}
			}
			next := parent
			next.ID, next.Prev, next.AutoReason, next.Resume = "successful-successor", parent.ID, "unreported", true
			next.Status, next.AutoContinue = providers.TaskDone, 0
			next.Report = summaryTestMeta("unused").Report
			wantID, wantOutcome, wantCode := next.ID, providers.OutcomeReportedDone, 0
			if scenario == "unreported-successor" || scenario == "process-only-unreported" {
				next.Report, wantOutcome = nil, providers.OutcomeUnreported
				if scenario == "unreported-successor" {
					wantCode = 4
				}
			}
			if scenario != "published-question" {
				writeTeamTask(t, next)
			}
			var runner *os.File
			if scenario == "successor-settling" || scenario == "ancestor-settling" {
				id := next.ID
				if scenario == "ancestor-settling" {
					id = parent.ID
				}
				path, err := providers.TaskFile(id, "runner.lock")
				if err != nil {
					t.Fatal(err)
				}
				runner, err = os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
				if err != nil {
					t.Fatal(err)
				}
				defer runner.Close()
				if err := syscall.Flock(int(runner.Fd()), syscall.LOCK_EX); err != nil {
					t.Fatal(err)
				}
			}
			// Publish a legal automatic successor before the writer's AutoNext
			// index update. Persisted Prev/identity must be sufficient to follow it.
			parent.Status = providers.TaskDone
			observedIDs := []string{parent.ID, next.ID, peer.ID}
			if scenario == "published-question" {
				parent.Status, parent.PID = providers.TaskRunning, os.Getpid()
				parent.Coordination.NativeComplete = false
				parent.Coordination.Sequence = 5
				parent.Coordination.Messages = []providers.TaskMessage{{
					TaskFrame: providers.TaskFrame{Version: 1, Kind: "question", Summary: "published before deadline", Question: &providers.TaskQuestion{Text: "choose format", Blocking: true}},
					ID:        parent.ID + ":r0:5", Seq: 5,
				}}
				wantID, wantOutcome, wantCode = parent.ID, providers.OutcomeBlocked, 3
				observedIDs = []string{parent.ID, peer.ID}
			}
			writeTeamTask(t, parent)
			fresh, err := providers.ReadTask(wantID)
			if err != nil || fresh.Outcome != wantOutcome || time.Since(started) >= 300*time.Millisecond {
				t.Fatalf("fixture did not publish the expected outcome before deadline: %+v %v", fresh, err)
			}
			before := make(map[string][]byte)
			for _, id := range observedIDs {
				path, _ := providers.TaskFile(id, "meta.json")
				before[id], err = os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
			}
			t.Logf("published %s without AutoNext after %s; scenario=%s; budget=600ms", wantOutcome, time.Since(started), scenario)
			var result response
			select {
			case result = <-done:
				joined = true
			case <-time.After(1200 * time.Millisecond):
				t.Fatal("CLI exceeded deadline while publishing generation lock remained held")
			}
			deadlineFD := observationDeadlineFDs(lock)
			deadlineWaiters := observationDeadlineWaiters(t)
			if deadlineFD != 1 {
				t.Errorf("deadline retained observation generation FD: %d, want fixture-only 1", deadlineFD)
			}
			if deadlineWaiters != baseWaiters {
				t.Errorf("deadline retained production observation goroutines: %d, baseline %d", deadlineWaiters, baseWaiters)
			}
			t.Logf("deadline extra generation FD/observation goroutines=%d/%d; baseline waiters=%d", deadlineFD-1, deadlineWaiters-baseWaiters, baseWaiters)
			var envelope struct {
				Ready   []providers.TaskMeta `json:"ready"`
				Pending []string             `json:"pending"`
			}
			if err := json.Unmarshal([]byte(result.out), &envelope); err != nil {
				t.Fatalf("invalid CLI envelope: %s %v", result.out, err)
			}
			code := control.ExitCode(result.err)
			t.Logf("CLI returned exit=%d ready=%d pending=%v; generation FD=1", code, len(envelope.Ready), envelope.Pending)
			if scenario != "successor-settling" && scenario != "ancestor-settling" {
				if code != wantCode || len(envelope.Ready) != 1 || envelope.Ready[0].ID != wantID || envelope.Ready[0].Outcome != wantOutcome || !reflect.DeepEqual(envelope.Pending, []string{peer.ID}) {
					t.Errorf("REVIEW_SUCCESSOR_READY_LOST: exit=%d output=%s", code, result.out)
				}
				if wantOutcome == providers.OutcomeUnreported && len(envelope.Ready) == 1 && envelope.Ready[0].Report != nil {
					t.Error("process completion was promoted to a reported result")
				}
			} else if code != 124 || len(envelope.Ready) != 0 || !reflect.DeepEqual(envelope.Pending, []string{next.ID, peer.ID}) {
				t.Errorf("REVIEW_SETTLING_CLASSIFIED_READY: %s exit=%d output=%s", scenario, code, result.out)
			}
			if scenario == "published-question" {
				view, err := providers.EventsTask(parent.ID, 4, time.Nanosecond)
				if err != nil || view.Cursor != 5 || view.AckedThrough != 4 || len(view.Messages) != 1 || view.Messages[0].ID != parent.ID+":r0:5" {
					t.Fatalf("CLI observation changed question cursor/ack: %+v %v", view, err)
				}
			}
			if scenario == "ancestor-settling" {
				// A direct wait on the successor is already ready. The same ID
				// reached via the busy ancestor must not also appear in pending.
				out, err := capture(t, func() error {
					return taskWait([]string{parent.ID, peer.ID, next.ID, "--any", "--json", "--process-only", "--timeout", "1ns"})
				})
				if err != nil || json.Unmarshal([]byte(out), &envelope) != nil || len(envelope.Ready) != 1 || envelope.Ready[0].ID != next.ID || !reflect.DeepEqual(envelope.Pending, []string{peer.ID}) {
					t.Fatalf("overlapping wait with busy ancestor: %s %v", out, err)
				}
				// Also cover busy on the initial read. Releasing the ancestor
				// cannot retroactively turn that observation into a ready one.
				rows, err := providers.WaitAnyTask([]string{parent.ID, peer.ID}, time.Nanosecond, false)
				if !errors.Is(err, providers.ErrWaitTimeout) || len(rows) != 2 || rows[0].ID != next.ID || providers.TaskReady(rows[0], false) {
					t.Fatalf("initial-read busy snapshot: %+v %v", rows, err)
				}
				runner.Close()
				out, err = capture(t, func() error { return printWaitAny(rows, true, false, false, true, nil, false) })
				if control.ExitCode(err) != 124 || json.Unmarshal([]byte(out), &envelope) != nil || len(envelope.Ready) != 0 || !reflect.DeepEqual(envelope.Pending, []string{next.ID, peer.ID}) {
					t.Fatalf("CLI forgot the observed busy classification after release: %s %v", out, err)
				}
				out, err = capture(t, func() error {
					return taskWait([]string{parent.ID, peer.ID, "--any", "--json", "--timeout", "1ns"})
				})
				if err != nil || json.Unmarshal([]byte(out), &envelope) != nil || len(envelope.Ready) != 1 || envelope.Ready[0].ID != next.ID || envelope.Ready[0].Outcome != providers.OutcomeReportedDone || !reflect.DeepEqual(envelope.Pending, []string{peer.ID}) {
					t.Fatalf("new observation did not become ready after ancestor release: %s %v", out, err)
				}
				t.Log("initial-read busy retained through CLI printing; fresh observation ready after ancestor release")
			}
			for id, want := range before {
				path, _ := providers.TaskFile(id, "meta.json")
				after, err := os.ReadFile(path)
				if err != nil || !reflect.DeepEqual(want, after) {
					t.Errorf("observation changed metadata/cursor/ack for %s: %v", id, err)
				}
			}
		})
	}
}

func TestTaskWaitSettlingReportExitCode(t *testing.T) {
	if isolate(t) {
		return
	}
	summaryTestEnv(t)
	for _, outcome := range []string{providers.OutcomePartial, providers.OutcomeUnreported} {
		t.Run(outcome, func(t *testing.T) {
			task := summaryTestMeta("settling-" + outcome)
			if outcome == providers.OutcomePartial {
				task.Report.Status = "partial"
			} else {
				task.Report = nil
			}
			writeTeamTask(t, task)
			path, err := providers.TaskFile(task.ID, "runner.lock")
			if err != nil {
				t.Fatal(err)
			}
			lock, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
				t.Fatal(err)
			}
			for _, phase := range []struct {
				name        string
				strictCode  int
				processCode int
			}{
				{"runner locked", 124, 124},
				{"runner released", 4, 0},
			} {
				if phase.name == "runner released" {
					if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
						t.Fatal(err)
					}
				}
				for _, mode := range [][]string{nil, {"--any"}, {"--process-only"}, {"--any", "--process-only"}} {
					want := phase.strictCode
					if len(mode) > 0 && mode[len(mode)-1] == "--process-only" {
						want = phase.processCode
					}
					args := append([]string{task.ID, "--json", "--timeout", "1ms"}, mode...)
					out, err := capture(t, func() error { return taskWait(args) })
					if got := control.ExitCode(err); got != want {
						t.Errorf("%s %s %v: exit=%d want=%d; output=%s", phase.name, outcome, mode, got, want, out)
					}
				}
			}
		})
	}
}

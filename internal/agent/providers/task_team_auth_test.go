package providers

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/control"
)

func TestTaskMutationsEnforceVerifiedCallerTeam(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, caller := range []string{"agent", "task", "task-without-run", "terminal"} {
		t.Run(caller, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			state := os.Getenv("XDG_STATE_HOME")
			t.Setenv("LOOM_RUN_ID", "")
			t.Setenv("LOOM_TASK_ID", "")

			original := model.Manifest{
				ID: "team-a-orig", WorkspaceID: "ws-a", Created: time.Now().Add(-time.Hour),
				Profile: model.Profile{Engine: "codex"}, NativeHome: state,
				RootSessionID: "native-a", Transcript: filepath.Join(dir, "native-a.jsonl"),
			}
			resumed := original
			resumed.ID, resumed.Resume, resumed.Created = "team-a-resumed", true, time.Now()
			teamB := model.Manifest{
				ID: "team-b", WorkspaceID: "ws-b", Created: time.Now(),
				Profile: model.Profile{Engine: "codex"}, NativeHome: state,
				RootSessionID: "native-b", Transcript: filepath.Join(dir, "native-b.jsonl"),
			}
			for _, m := range []model.Manifest{original, resumed, teamB} {
				if err := store.Create(m); err != nil {
					t.Fatal(err)
				}
			}

			pid := os.Getpid()
			start := ProcessStart(pid)
			switch caller {
			case "agent":
				if err := store.Write(resumed.ID, "runtime.json", model.Runtime{PID: pid, ProcessStart: start, Started: time.Now()}); err != nil {
					t.Fatal(err)
				}
			case "task", "task-without-run":
				callerRun := resumed.ID
				if caller == "task-without-run" {
					callerRun = ""
				}
				writeTaskFixture(t, TaskMeta{
					ID: "caller-worker", Run: callerRun, Status: TaskRunning, Autonomy: AutonomyFull,
					PID: pid, ProcessStart: start, Created: time.Now(),
				}, "caller")
			}

			// Spoof env vars to team-b to prove kernel identity overrides environment claims.
			t.Setenv("LOOM_RUN_ID", teamB.ID)
			t.Setenv("LOOM_TASK_ID", "tb-stop")
			for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
				t.Setenv(k, "fixture")
			}
			for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
				t.Setenv(k, "fixture@example.invalid")
			}

			repo := newGitRepo(t)
			base := gitFixture(t, repo, "rev-parse", "HEAD")
			integ := filepath.Join(t.TempDir(), "integ")
			gitFixture(t, repo, "worktree", "add", "-q", "-b", "integ", integ, base)

			mkWorktree := func(branch, file, body string, mergeToBase bool) *TaskWorktree {
				t.Helper()
				wt := filepath.Join(t.TempDir(), strings.ReplaceAll(branch, "/", "-"))
				startRef := base
				if mergeToBase {
					startRef = gitFixture(t, repo, "rev-parse", "HEAD")
				}
				gitFixture(t, repo, "worktree", "add", "-q", "-b", branch, wt, startRef)
				if err := os.WriteFile(filepath.Join(wt, file), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				gitFixture(t, wt, "add", file)
				gitFixture(t, wt, "commit", "-qm", "commit "+branch)
				if mergeToBase {
					gitFixture(t, repo, "merge", "--ff-only", "-q", branch)
				}
				return &TaskWorktree{Repo: repo, Branch: branch, Base: "master", BaseCommit: startRef, Path: wt}
			}

			now := time.Now().UTC()
			notesFile := filepath.Join(t.TempDir(), "notes.md")
			if err := os.WriteFile(notesFile, []byte("injected review notes\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			assertRefused := func(op string, err error) {
				t.Helper()
				if err == nil {
					t.Fatalf("%s: unexpectedly succeeded for caller=%s", op, caller)
				}
				if !strings.Contains(err.Error(), "caller's team") {
					t.Fatalf("%s: expected caller's team error, got: %v", op, err)
				}
				if control.ExitCode(err) != control.CodeFailed {
					t.Fatalf("%s: exit code = %d, want %d (err=%v)", op, control.ExitCode(err), control.CodeFailed, err)
				}
				if errors.Is(err, ErrCheckNotQueued) {
					t.Fatalf("%s: team mismatch masked as ErrCheckNotQueued: %v", op, err)
				}
				var re *RaceError
				if errors.As(err, &re) {
					t.Fatalf("%s: team mismatch masked as RaceError(%s): %v", op, re.Kind, err)
				}
			}

			for _, targetRun := range []string{original.ID, teamB.ID, ""} {
				allowed := caller == "terminal" ||
					(caller == "task-without-run" && targetRun == "") ||
					((caller == "agent" || caller == "task") && targetRun == original.ID)
				tag := strings.ReplaceAll(firstNonEmpty(targetRun, "standalone"), "-", "")

				// 1. StopTask
				stopID := "tstop-" + tag
				writeTaskFixture(t, TaskMeta{
					ID: stopID, Run: targetRun, Status: TaskQueued, Autonomy: AutonomyFull, Created: now,
				}, "p")
				err := StopTask(stopID)
				if !allowed {
					assertRefused("StopTask("+targetRun+")", err)
					if got, rerr := ReadTaskReadOnly(stopID); rerr != nil || got.Status != TaskQueued {
						t.Errorf("StopTask mutated foreign task: status=%s err=%v", got.Status, rerr)
					}
				} else if err != nil {
					t.Errorf("StopTask(%s) for caller=%s: %v", targetRun, caller, err)
				}

				// 2. CancelTaskCheck
				checkID := "tchk-" + tag
				writeTaskFixture(t, TaskMeta{
					ID: checkID, Run: targetRun, Status: TaskDone, Finished: &now, Created: now,
					CheckSpec: &TaskCheckSpec{Command: "true", Source: CheckSourceTask},
					Check:     &TaskCheck{Command: "true", State: checkRunning, Queued: &now},
				}, "p")
				_, err = CancelTaskCheck(checkID, "")
				if !allowed {
					assertRefused("CancelTaskCheck("+targetRun+")", err)
					if got, rerr := ReadTaskReadOnly(checkID); rerr != nil || !checkQueued(got.Check) {
						t.Errorf("CancelTaskCheck mutated foreign check: %+v err=%v", got.Check, rerr)
					}
				} else if err != nil {
					t.Errorf("CancelTaskCheck(%s) for caller=%s: %v", targetRun, caller, err)
				}

				// 3. SetTaskReview
				revID := "trev-" + tag
				writeTaskFixture(t, TaskMeta{
					ID: revID, Run: targetRun, Status: TaskDone, Finished: &now, Created: now,
				}, "p")
				_, err = SetTaskReview(revID, ReviewChange{State: ReviewChanges, Notes: notesFile})
				if !allowed {
					assertRefused("SetTaskReview("+targetRun+")", err)
					if rev, rerr := ReadTaskReview(revID); rerr != nil || rev != nil {
						t.Errorf("SetTaskReview created/modified foreign review: %+v err=%v", rev, rerr)
					}
				} else if err != nil {
					t.Errorf("SetTaskReview(%s) for caller=%s: %v", targetRun, caller, err)
				}

				// 4. RemoveTaskWorktree
				rmWT := mkWorktree("feat/rm-"+caller+"-"+tag, "rm-"+tag+".txt", "ok\n", true)
				rmID := "trm-" + tag
				writeTaskFixture(t, TaskMeta{
					ID: rmID, Run: targetRun, Status: TaskDone, Finished: &now, Created: now,
					Workdir: rmWT.Path, WriteRoot: rmWT.Path, Worktree: rmWT,
				}, "p")
				_, err = RemoveTaskWorktree(rmID, RemoveOptions{Force: true, IgnoreProtection: true, IgnoreOccupants: true})
				if !allowed {
					assertRefused("RemoveTaskWorktree("+targetRun+")", err)
					if _, statErr := os.Stat(rmWT.Path); statErr != nil {
						t.Errorf("RemoveTaskWorktree deleted foreign worktree: %v", statErr)
					}
				} else if err != nil {
					t.Errorf("RemoveTaskWorktree(%s) for caller=%s: %v", targetRun, caller, err)
				}

				// 5. MergeTask
				mergeWT := mkWorktree("feat/mg-"+caller+"-"+tag, "mg-"+caller+"-"+tag+".txt", "merge\n", false)
				mergeID := "tmg-" + tag
				writeTaskFixture(t, TaskMeta{
					ID: mergeID, Run: targetRun, Status: TaskDone, Finished: &now, Created: now,
					Workdir: mergeWT.Path, WriteRoot: mergeWT.Path, Worktree: mergeWT,
				}, "p")
				integBefore := gitFixture(t, integ, "rev-parse", "HEAD")
				_, err = MergeTask(mergeID, integ)
				if !allowed {
					assertRefused("MergeTask("+targetRun+")", err)
					if got := gitFixture(t, integ, "rev-parse", "HEAD"); got != integBefore {
						t.Errorf("MergeTask merged foreign branch into integ: %s -> %s", integBefore, got)
					}
				} else if err != nil {
					t.Errorf("MergeTask(%s) for caller=%s: %v", targetRun, caller, err)
				}

				// 6. PickRaceInto (also test legacy rec.Run == "" with member task Run == targetRun!)
				for _, legacyEmptyRecRun := range []bool{false, true} {
					rTag := tag
					recRun := targetRun
					if legacyEmptyRecRun {
						rTag += "leg"
						recRun = ""
					}
					rID := "race-" + rTag
					winWT := mkWorktree("race/"+caller+"-"+rTag+"/alpha", "w-"+caller+"-"+rTag+".txt", "win\n", false)
					loseWT := mkWorktree("race/"+caller+"-"+rTag+"/beta", "l-"+caller+"-"+rTag+".txt", "lose\n", false)
					winID, loseID := "rw-"+rTag, "rl-"+rTag
					// Mark foreign member TaskStarting + old Created to verify PickRaceInto
					// never calls RefreshTask on foreign member tasks.
					winStatus, loseStatus := TaskDone, TaskDone
					winCreated, loseCreated := now, now
					if !allowed {
						winStatus, loseStatus = TaskStarting, TaskStarting
						winCreated, loseCreated = now.Add(-time.Hour), now.Add(-time.Hour)
					}
					writeTaskFixture(t, TaskMeta{
						ID: winID, Run: targetRun, Status: winStatus, Finished: &now, Created: winCreated,
						Workdir: winWT.Path, WriteRoot: winWT.Path, Worktree: winWT,
						Race: &TaskRace{ID: rID, Member: "alpha"},
					}, "p")
					writeTaskFixture(t, TaskMeta{
						ID: loseID, Run: targetRun, Status: loseStatus, Finished: &now, Created: loseCreated,
						Workdir: loseWT.Path, WriteRoot: loseWT.Path, Worktree: loseWT,
						Race: &TaskRace{ID: rID, Member: "beta"},
					}, "p")
					rec := RaceRecord{
						ID: rID, Run: recRun, Repo: repo, Base: "master", BaseCommit: base, Created: now,
						Members: []RaceMember{
							{Name: "alpha", Task: winID, Branch: winWT.Branch, Path: winWT.Path},
							{Name: "beta", Task: loseID, Branch: loseWT.Branch, Path: loseWT.Path},
						},
					}
					if err := saveRace(rec); err != nil {
						t.Fatal(err)
					}
					_, err := PickRaceInto(rID, "alpha", false, "", RemoveOptions{Force: true, IgnoreProtection: true, IgnoreOccupants: true})
					if !allowed {
						assertRefused("PickRaceInto("+targetRun+",legacy="+strings.Join([]string{rTag}, "")+")", err)
						if got, rerr := ReadTaskReadOnly(winID); rerr != nil || got.Status != TaskStarting {
							t.Errorf("PickRaceInto refreshed foreign member task: status=%s err=%v", got.Status, rerr)
						}
						if _, statErr := os.Stat(loseWT.Path); statErr != nil {
							t.Errorf("PickRaceInto removed foreign loser worktree: %v", statErr)
						}
					} else if err != nil {
						t.Errorf("PickRaceInto(%s, legacy=%v) for caller=%s: %v", targetRun, legacyEmptyRecRun, caller, err)
					}
				}
			}

			// Cross-team family round check in SetTaskReview and MergeTask:
			// If round 1 belongs to team-a and round 2 belongs to team-b, a team-a caller is refused.
			if caller == "agent" || caller == "task" {
				famWT := mkWorktree("feat/mixed-fam-"+caller, "fam-"+caller+".txt", "x\n", false)
				writeTaskFixture(t, TaskMeta{
					ID: "fam-r1", TaskID: "fam-r1", Run: original.ID, Status: TaskDone, Finished: &now, Created: now.Add(-time.Minute),
					Workdir: famWT.Path, WriteRoot: famWT.Path, Worktree: famWT,
				}, "p1")
				writeTaskFixture(t, TaskMeta{
					ID: "fam-r2", TaskID: "fam-r1", Prev: "fam-r1", Run: teamB.ID, Status: TaskDone, Finished: &now, Created: now,
					Workdir: famWT.Path, WriteRoot: famWT.Path, Worktree: famWT,
				}, "p2")
				if _, err := SetTaskReview("fam-r1", ReviewChange{State: ReviewChanges, Notes: notesFile}); err == nil || !strings.Contains(err.Error(), "caller's team") {
					t.Errorf("SetTaskReview on mixed-team family: %v", err)
				}
				if _, err := MergeTask("fam-r1", integ); err == nil || !strings.Contains(err.Error(), "caller's team") {
					t.Errorf("MergeTask on mixed-team family: %v", err)
				}
			}

			// Unaffiliated terminal preserves not-found error classes.
			if caller == "terminal" {
				if err := StopTask("no-such-task"); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("unaffiliated StopTask missing: %v", err)
				}
				var re *RaceError
				if _, err := PickRaceInto("no-such-race", "alpha", false, "", RemoveOptions{}); !errors.As(err, &re) || re.Kind != "notfound" {
					t.Errorf("unaffiliated PickRaceInto missing: %v", err)
				}
			}
		})
	}
}

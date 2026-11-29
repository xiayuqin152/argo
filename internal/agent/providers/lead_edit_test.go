package providers

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/configfile"
)

func TestLeadPromptConcurrentRevision(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, mode := range []string{"create", "save", "reset", "save-reset"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			base := LeadPromptInfo{}
			if mode != "create" {
				var err error
				base, err = SaveLeadPrompt("original prompt", "", "/bin/true")
				if err != nil {
					t.Fatal(err)
				}
			}
			const writers = 32
			type result struct {
				state        LeadPromptInfo
				backup, text string
				err          error
			}
			results := make(chan result, writers)
			start := make(chan struct{})
			var ready, done sync.WaitGroup
			ready.Add(writers)
			done.Add(writers)
			for i := 0; i < writers; i++ {
				go func(i int) {
					defer done.Done()
					ready.Done()
					<-start
					var r result
					if mode == "reset" || mode == "save-reset" && i%2 == 0 {
						r.state, r.backup, r.err = ResetLeadPrompt(base.Revision, "/bin/true")
					} else {
						r.text = fmt.Sprintf("writer %d\n", i) + strings.Repeat("new prompt\n", 2000)
						r.state, r.err = SaveLeadPrompt(r.text, base.Revision, "/bin/true")
					}
					results <- r
				}(i)
			}
			ready.Wait()
			close(start)
			done.Wait()
			close(results)
			var winner result
			successes := 0
			for r := range results {
				if r.err == nil {
					successes++
					winner = r
				} else if !errors.Is(r.err, ErrLeadChanged) {
					t.Fatal(r.err)
				}
			}
			if successes != 1 {
				t.Fatalf("%d of %d edits succeeded from one revision; want 1", successes, writers)
			}
			current, err := LeadPromptState("/bin/true")
			if err != nil || current != winner.state {
				t.Fatalf("winner's returned state differs from committed state: %v", err)
			}
			if winner.backup != "" {
				b, err := os.ReadFile(winner.backup)
				if err != nil || string(b) != "original prompt" || current.Source != LeadBuiltin {
					t.Fatalf("reset did not back up exactly the compared revision: %q %v", b, err)
				}
			} else if current.Raw != strings.TrimSpace(winner.text) {
				t.Fatal("saved content does not belong to the winner")
			}
		})
	}
}

func TestLeadPromptAcrossProcesses(t *testing.T) {
	if op := os.Getenv("ARGO_LEAD_PROCESS_OP"); op != "" {
		t.Setenv("XDG_CONFIG_HOME", os.Getenv("ARGO_LEAD_CONFIG"))
		t.Setenv("XDG_STATE_HOME", os.Getenv("ARGO_LEAD_STATE"))
		fmt.Fprintln(os.Stdout, "ready")
		var err error
		if op == "save" {
			_, err = SaveLeadPrompt("child update", os.Getenv("ARGO_LEAD_REVISION"), "/bin/true")
		} else {
			_, _, err = ResetLeadPrompt(os.Getenv("ARGO_LEAD_REVISION"), "/bin/true")
		}
		if !errors.Is(err, ErrLeadChanged) {
			t.Fatalf("child must compare the revision after the other process releases the lock: %v", err)
		}
		return
	}
	if isolate(t) {
		return
	}
	for _, op := range []string{"save", "reset"} {
		t.Run(op, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			base, err := SaveLeadPrompt("original prompt", "", "/bin/true")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLeadPromptAcrossProcesses$")
			cmd.Env = append(os.Environ(), "ARGO_LEAD_PROCESS_OP="+op, "ARGO_LEAD_CONFIG="+os.Getenv("XDG_CONFIG_HOME"), "ARGO_LEAD_STATE="+os.Getenv("XDG_STATE_HOME"), "ARGO_LEAD_REVISION="+base.Revision)
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			var done chan struct{}
			var childErr error
			err = configfile.WithLock(func(_ string) error {
				if err := cmd.Start(); err != nil {
					return err
				}
				ready := make(chan bool, 1)
				go func() { scanner := bufio.NewScanner(stdout); ready <- scanner.Scan() && scanner.Text() == "ready" }()
				select {
				case ok := <-ready:
					if !ok {
						return errors.New("child did not become ready")
					}
				case <-ctx.Done():
					return ctx.Err()
				}
				done = make(chan struct{})
				go func() { childErr = cmd.Wait(); close(done) }()
				select {
				case <-done:
					return fmt.Errorf("child finished while another process held the lock: %v", childErr)
				case <-time.After(200 * time.Millisecond):
				}
				return os.WriteFile(base.Path, []byte("parent update under lock"), 0600)
			})
			if err != nil {
				cancel()
				if done != nil {
					<-done
				} else if cmd.Process != nil {
					cmd.Wait()
				}
				t.Fatalf("lock coordination: %v; %s", err, &stderr)
			}
			<-done
			if childErr != nil {
				t.Fatalf("child: %v; %s", childErr, &stderr)
			}
			b, err := os.ReadFile(base.Path)
			if err != nil || string(b) != "parent update under lock" {
				t.Fatalf("child changed the parent's revision: %q %v", b, err)
			}
		})
	}
}

// FT77-02: the lead prompt as the settings page shows it: built-in, replaced
// by lead.md, or turned off by an empty lead.md, with placeholders expanded.
func TestLeadPromptStateSaveReset(t *testing.T) {
	if isolate(t) {
		return
	}
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, err := LeadPromptPath()
	if err != nil {
		t.Fatal(err)
	}
	s, err := LeadPromptState("/opt/argo/argo")
	if err != nil || s.Source != LeadBuiltin || s.Revision != "" || s.Raw != defaultLeadPrompt ||
		strings.Contains(s.Text, "{{loom}}") || strings.Contains(s.Text, "{{roles}}") || !strings.Contains(s.Text, "/opt/argo/argo task start") {
		t.Fatalf("builtin state %+v err=%v", s.Source, err)
	}
	if s.Chars != utf8.RuneCountInString(s.Text) {
		t.Fatalf("chars %d, runes %d", s.Chars, utf8.RuneCountInString(s.Text))
	}
	// Save expects the revision it was loaded with: "" = no lead.md yet.
	if _, err := SaveLeadPrompt("小任务自己做，大任务用 {{loom}} task start 派出。\n", "stale", "/opt/argo/argo"); !errors.Is(err, ErrLeadChanged) {
		t.Fatalf("save over a missing file with a revision: %v", err)
	}
	s, err = SaveLeadPrompt("小任务自己做，大任务用 {{loom}} task start 派出。\n", "", "/opt/argo/argo")
	if err != nil || s.Source != LeadCustom || s.Text != "小任务自己做，大任务用 /opt/argo/argo task start 派出。" {
		t.Fatalf("custom state %+v err=%v", s, err)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("lead.md: %v %v", st, err)
	}
	// Changed on disk between loading and saving / resetting: refused, untouched.
	loaded := s.Revision
	if err := os.WriteFile(path, []byte("用户在别处改过\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveLeadPrompt("覆盖", loaded, "/opt/argo/argo"); !errors.Is(err, ErrLeadChanged) {
		t.Fatalf("save over a changed file: %v", err)
	}
	if _, _, err := ResetLeadPrompt(loaded, "/opt/argo/argo"); !errors.Is(err, ErrLeadChanged) {
		t.Fatalf("reset of a changed file: %v", err)
	}
	if b, _ := os.ReadFile(path); string(b) != "用户在别处改过\n" {
		t.Fatalf("refused write changed lead.md: %q", b)
	}
	// Empty text turns the prompt off.
	cur, _ := LeadPromptState("/opt/argo/argo")
	if s, err = SaveLeadPrompt("  \n", cur.Revision, "/opt/argo/argo"); err != nil || s.Source != LeadOff || s.Text != "" || s.Chars != 0 {
		t.Fatalf("off state %+v err=%v", s, err)
	}
	// Reset backs the file up first; a failed backup removes nothing.
	backups := filepath.Join(state, "loom", "lead-backups")
	if err := os.MkdirAll(filepath.Dir(backups), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backups, nil, 0600); err != nil { // a file where the directory goes
		t.Fatal(err)
	}
	if _, _, err := ResetLeadPrompt(s.Revision, "/opt/argo/argo"); err == nil {
		t.Fatal("reset without a backup reported success")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("lead.md removed without a backup: %v", err)
	}
	if err := os.Remove(backups); err != nil {
		t.Fatal(err)
	}
	s, backup, err := ResetLeadPrompt(s.Revision, "/opt/argo/argo")
	if err != nil || s.Source != LeadBuiltin {
		t.Fatalf("reset %+v err=%v", s, err)
	}
	if b, err := os.ReadFile(backup); err != nil || string(b) != "  \n" || filepath.Dir(backup) != backups {
		t.Fatalf("backup %s: %q %v", backup, b, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("lead.md still there: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".lead-*")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
	if _, err := SaveLeadPrompt(strings.Repeat("长", leadPromptMax/3+1), "", "/opt/argo/argo"); err == nil {
		t.Fatal("oversized prompt saved")
	}
}

// The launch's kit says which lead prompt it carried and how long, the same
// text the CLI gets.
func TestLaunchKitRecordsTheLeadPrompt(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if _, err := SaveLeadPrompt("自定义：{{loom}} task start", "", "/opt/argo/argo"); err != nil {
		t.Fatal(err)
	}
	for _, engine := range []string{"claude", "codex"} {
		m := model.Manifest{ID: store.NewID(), CWD: t.TempDir(), LaunchID: store.UUID(), RootSessionID: store.UUID(), Leader: true, Profile: model.Profile{Engine: engine, Command: engine}}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		args, err := LaunchArgs(m, "/opt/argo/argo")
		if err != nil {
			t.Fatal(err)
		}
		k, _, _ := store.ReadKit(m)
		want := "自定义：/opt/argo/argo task start"
		if k.Lead == nil || k.Lead.Source != LeadCustom || k.Lead.Chars != utf8.RuneCountInString(want) || !strings.Contains(strings.Join(args, "\n"), want) {
			t.Fatalf("%s: lead %+v", engine, k.Lead)
		}
		m.ID, m.Leader = store.NewID(), false
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if _, err := LaunchArgs(m, "/opt/argo/argo"); err != nil {
			t.Fatal(err)
		}
		if k, _, _ := store.ReadKit(m); k.Lead != nil {
			t.Fatalf("%s: ordinary agent carries a lead prompt: %+v", engine, k.Lead)
		}
	}
}

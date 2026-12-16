package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/argocli"
)

func TestTaskDU(t *testing.T) {
	if isolate(t) {
		return
	}
	state := resolves(t, t.TempDir())
	t.Setenv("XDG_STATE_HOME", state)
	tree := func(name, contents string) string {
		dir := filepath.Join(state, name)
		if err := os.MkdirAll(filepath.Join(dir, "sub"), 0700); err != nil {
			t.Fatal(err)
		}
		for rel, text := range map[string]string{".git": "gitdir: elsewhere", "sub/file": contents} {
			if err := os.WriteFile(filepath.Join(dir, rel), []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	shared := tree("shared", "12345")
	ended := tree("ended", "12")
	gone := filepath.Join(state, "gone")
	other := tree("other", "not selected")
	if err := os.Symlink(other, filepath.Join(shared, "sub", "link")); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	var activeBytes, endedBytes int64
	for _, task := range []providers.TaskMeta{
		{ID: "old", Status: "completed", Worktree: &providers.TaskWorktree{Path: shared + "/."}},
		{ID: "new", Status: providers.TaskQueued, Worktree: &providers.TaskWorktree{Path: shared}},
		{ID: "failed", Status: providers.TaskFailed, Worktree: &providers.TaskWorktree{Path: ended, Adopted: true}},
		{ID: "past", Status: providers.TaskDone, Worktree: &providers.TaskWorktree{Path: gone}},
		{ID: "cancelled", Status: providers.TaskCancelled, Worktree: &providers.TaskWorktree{Path: gone + "/."}},
		{ID: "plain", Status: providers.TaskDone, Workdir: other},
		{ID: "removed", Status: providers.TaskDone, Worktree: &providers.TaskWorktree{Path: other, RemovedAt: &now}},
	} {
		task.Run = "one"
		writeTeamTask(t, task)
		path, _ := providers.TaskFile(task.ID, "meta.json")
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if task.ID == "new" {
			activeBytes += info.Size()
		} else {
			endedBytes += info.Size()
		}
	}
	log, _ := providers.TaskFile("new", "events.jsonl")
	if err := os.WriteFile(log, []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	writeTeamTask(t, providers.TaskMeta{ID: "outside", Run: "two", Status: providers.TaskRunning, Worktree: &providers.TaskWorktree{Path: other}})
	before := inboxState(t, state)
	out, err := capture(t, func() error { return run([]string{"task", "du", "--run", "one", "--json"}) })
	var usage providers.TaskDiskUsage
	if err != nil || json.Unmarshal([]byte(out), &usage) != nil || strings.Contains(out, other) {
		t.Fatalf("task du: %s %v", out, err)
	}
	if g := usage.Records; len(g.Items) != 7 || g.ActiveBytes != activeBytes+3 || g.EndedBytes != endedBytes || g.Bytes != activeBytes+3+endedBytes || g.Unavailable != 0 {
		t.Fatalf("record sizes: %+v", g)
	}
	g := usage.Worktrees
	if len(g.Items) != 3 || g.ActiveBytes != int64(len("gitdir: elsewhere12345")) || g.EndedBytes != int64(len("gitdir: elsewhere12")) || g.Bytes != g.ActiveBytes+g.EndedBytes ||
		g.Items[0].Path != shared || !g.Items[0].Active || !slices.Equal(g.Items[0].IDs, []string{"new", "old"}) || !g.Items[1].Adopted {
		t.Fatalf("checkout sizes: %+v", g)
	}
	if item := g.Items[2]; g.Missing != 1 || g.Unavailable != 0 || !item.Missing || item.Path != gone || item.Bytes != nil || item.Error != "" ||
		!slices.Equal(item.IDs, []string{"cancelled", "past"}) || !strings.Contains(out, `"bytes":null`) {
		t.Fatalf("missing checkout: %s", out)
	}
	out, err = capture(t, func() error { return run([]string{"cli", "task", "du", "--run", "one"}) })
	if err != nil || strings.Count(out, shared) != 1 || !strings.Contains(out, "共享") || !strings.Contains(out, "new,old") ||
		strings.Contains(out, gone) || !strings.Contains(out, "独立工作树 2") || !strings.Contains(out, "缺失 1") {
		t.Fatalf("task du text: %s %v", out, err)
	}
	if !reflect.DeepEqual(before, inboxState(t, state)) {
		t.Fatal("task du changed task or worktree state")
	}
}

func TestTaskDUUnavailable(t *testing.T) {
	if isolate(t) {
		return
	}
	state := resolves(t, t.TempDir())
	t.Setenv("XDG_STATE_HOME", state)
	if argocli.NativeCapabilities["task"]["du"] != argocli.Read {
		t.Fatal("task du must be read-only")
	}
	for _, args := range [][]string{{"du", "unexpected"}, {"du", "--run="}, {"du", "--delete"}} {
		if commandExitCode(taskCommand(args)) != 2 {
			t.Fatalf("accepted %v", args)
		}
	}
	if usage, err := providers.ReadTaskDiskUsage(""); err != nil || usage.Records.Items == nil || usage.Worktrees.Items == nil {
		t.Fatalf("empty inventory: %+v %v", usage, err)
	}
	if _, err := os.Stat(filepath.Join(state, "loom")); !os.IsNotExist(err) {
		t.Fatalf("empty inventory created state: %v", err)
	}
	real := filepath.Join(state, "parent", "checkout")
	if err := os.MkdirAll(real, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(real, ".git"), []byte("gitdir: elsewhere"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(state, "link")
	if err := os.Symlink(filepath.Dir(real), link); err != nil {
		t.Fatal(err)
	}
	rootLink := filepath.Join(state, "root-link")
	if err := os.Symlink(real, rootLink); err != nil {
		t.Fatal(err)
	}
	paths := map[string]string{
		"missing": filepath.Join(state, "gone"), "relative": ".", "ordinary-dir": filepath.Dir(real),
		"root-link": rootLink, "parent-link": filepath.Join(link, "checkout"), "dotdot": link + "/../parent/checkout",
		"missing-before-dotdot": state + "/absent/../parent/checkout",
	}
	if os.Geteuid() != 0 {
		denied := filepath.Join(state, "denied")
		if err := os.Mkdir(denied, 0000); err != nil {
			t.Fatal(err)
		}
		paths["denied"] = filepath.Join(denied, "checkout")
	}
	for id, path := range paths {
		writeTeamTask(t, providers.TaskMeta{ID: id, Status: providers.TaskDone, Worktree: &providers.TaskWorktree{Path: path}})
	}
	writeTeamTask(t, providers.TaskMeta{ID: "active", Status: providers.TaskRunning, Worktree: &providers.TaskWorktree{Path: paths["missing"] + "/."}})
	meta, _ := providers.TaskFile("redirect", "meta.json")
	if err := os.Mkdir(filepath.Dir(meta), 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(state, "unrelated")
	if err := os.WriteFile(target, []byte(`{"id":"redirect","status":"done"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, meta); err != nil {
		t.Fatal(err)
	}
	writeTeamTask(t, providers.TaskMeta{ID: "large", Status: providers.TaskDone, Name: strings.Repeat("x", 1<<20)})
	out, err := capture(t, func() error { return taskCommand([]string{"du", "--json"}) })
	var usage providers.TaskDiskUsage
	if commandExitCode(err) != 1 || json.Unmarshal([]byte(out), &usage) != nil || usage.UnreadableRecords != 2 ||
		len(usage.Records.Items) != len(paths)+1 || usage.Worktrees.Unavailable != len(paths) || usage.Worktrees.Missing != 0 {
		t.Fatalf("partial inventory: %s %v", out, err)
	}
	for _, tree := range usage.Worktrees.Items {
		if tree.Bytes != nil || tree.Error == "" || tree.Missing {
			t.Fatalf("unavailable checkout counted: %+v", tree)
		}
	}
}

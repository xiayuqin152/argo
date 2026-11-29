package checkpoints

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"loom/internal/workspace"
)

// BenchmarkSnapshotIndexModes compares the old empty-index snapshot with the
// real-index-copy path on a repository with more than 30k files. Run it with
//
//	go test ./internal/checkpoints -run '^$' -bench BenchmarkSnapshotIndexModes -benchtime=1x
//
// The benchmark is never part of the normal test run.
func BenchmarkSnapshotIndexModes(b *testing.B) {
	base := b.TempDir()
	b.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	b.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	repo := filepath.Join(base, "big")
	if err := os.MkdirAll(repo, 0755); err != nil {
		b.Fatal(err)
	}
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
		if out, err := cmd.CombinedOutput(); err != nil {
			b.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	run("config", "user.name", "Bench")
	run("config", "user.email", "bench@example.com")
	const files = 32000
	for i := 0; i < files; i++ {
		dir := filepath.Join(repo, fmt.Sprintf("d%02d", i%100))
		if err := os.MkdirAll(dir, 0755); err != nil {
			b.Fatal(err)
		}
		body := fmt.Sprintf("package p\n// file %06d\n", i)
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%06d.txt", i)), []byte(body), 0644); err != nil {
			b.Fatal(err)
		}
	}
	run("add", "-A")
	run("commit", "-qm", "big")
	svc, err := New(Options{Store: workspace.OpenAt(filepath.Join(base, "workspaces.json"))})
	if err != nil {
		b.Fatal(err)
	}
	defer svc.Close()
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		copy bool
	}{{"empty-index", false}, {"copied-index", true}} {
		b.Run(tc.name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if _, err := svc.snapshotWith(ctx, repo, true, tc.copy); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkSnapshotRepo measures a create-path snapshot (copied index) of a
// real-sized repository: clean, with modified files, and with an untracked
// directory over the totals. LOOM_CKPT_BENCH_REPO names a private clone
// (`git clone --shared <repo> /tmp/x`): snapshots write loose objects into
// it, so never point it at a repository in use.
//
//	LOOM_CKPT_BENCH_REPO=/tmp/x go test ./internal/checkpoints -run '^$' -bench BenchmarkSnapshotRepo -benchtime=3x
func BenchmarkSnapshotRepo(b *testing.B) {
	repo := os.Getenv("LOOM_CKPT_BENCH_REPO")
	if repo == "" {
		b.Skip("LOOM_CKPT_BENCH_REPO not set")
	}
	base := b.TempDir()
	b.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	b.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	svc, err := New(Options{Store: workspace.OpenAt(filepath.Join(base, "workspaces.json"))})
	if err != nil {
		b.Fatal(err)
	}
	defer svc.Close()
	ctx := context.Background()
	snap := func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			before := svc.looseBytes(ctx, repo)
			s, err := svc.snapshotWith(ctx, repo, true, true)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportMetric(float64(svc.looseBytes(ctx, repo)-before)/(1<<20), "MB-added")
			b.ReportMetric(float64(len(s.SkippedDirs)), "skipped-dirs")
		}
	}
	b.Run("clean", snap)
	b.Run("modified-1000", func(b *testing.B) {
		out, err := exec.Command("git", "-C", repo, "ls-files", "-z").Output()
		if err != nil {
			b.Fatal(err)
		}
		n := 0
		for _, rel := range splitZ(out) {
			if n == 1000 {
				break
			}
			p := filepath.Join(repo, rel)
			if info, err := os.Lstat(p); err != nil || !info.Mode().IsRegular() {
				continue
			}
			f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				continue
			}
			fmt.Fprintf(f, "\n// bench %d\n", n)
			f.Close()
			n++
		}
		snap(b)
	})
	b.Run("untracked-600MB", func(b *testing.B) {
		dir := filepath.Join(repo, "argo-bench-dataset")
		buf := make([]byte, 2<<20)
		for i := 0; i < 300; i++ {
			for j := range buf {
				buf[j] = byte(i*31 + j*7 + j>>9)
			}
			if err := os.MkdirAll(dir, 0755); err != nil {
				b.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("part%03d.bin", i)), buf, 0644); err != nil {
				b.Fatal(err)
			}
		}
		snap(b)
	})
	// The same tree without the totals guard: what the guard saves.
	b.Run("untracked-600MB-unguarded", func(b *testing.B) {
		limit := svc.maxUntrackedBytes
		svc.maxUntrackedBytes = 1 << 40
		defer func() { svc.maxUntrackedBytes = limit }()
		snap(b)
	})
}

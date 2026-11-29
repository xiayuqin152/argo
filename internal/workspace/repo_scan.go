package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"loom/internal/discover"
)

type RepoScanOptions struct {
	Path         string `json:"path"`
	Depth        int    `json:"depth"`
	Limit        int    `json:"limit"`
	TimeoutMS    int    `json:"timeoutMs"`
	DirTimeoutMS int    `json:"dirTimeoutMs"`
}

type FoundRepository struct {
	Path string `json:"path"`
	Name string `json:"name"`
}

type RepoScanResult struct {
	Repositories []FoundRepository `json:"repositories"`
	Warnings     []string          `json:"warnings"`
	Stopped      string            `json:"stopped,omitempty"`
	Visited      int               `json:"visited"`
}

// A blocked kernel filesystem call cannot be interrupted by a Go context.
// Keep at most eight outstanding directory reads across all scans, including
// timed-out reads, so an unavailable mount cannot accumulate goroutines.
var repoScanSlots = make(chan struct{}, 8)

const scanEntryLimit = 20000

type repoDirectory struct {
	children []string
	repo     bool
	limited  bool
	err      error
}

func readRepoDirectory(ctx context.Context, path string, timeout time.Duration) (repoDirectory, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case repoScanSlots <- struct{}{}:
	case <-ctx.Done():
		return repoDirectory{}, ctx.Err()
	}
	done := make(chan repoDirectory, 1)
	go func() {
		defer func() { <-repoScanSlots }()
		result := repoDirectory{}
		// Lstat refuses symlinks, including the root passed by the user.
		st, err := os.Lstat(path)
		if err != nil || !st.IsDir() {
			if err == nil {
				err = fmt.Errorf("不是普通目录（不跟随软链）")
			}
			result.err = err
			done <- result
			return
		}
		dir, err := os.Open(path)
		if err != nil {
			result.err = err
			done <- result
			return
		}
		defer dir.Close()
		count := 0
		for {
			if ctx.Err() != nil {
				break
			}
			entries, err := dir.ReadDir(256)
			for _, entry := range entries {
				count++
				if entry.Name() == ".git" {
					if entry.Type()&fs.ModeSymlink == 0 {
						_, inspectErr := discover.Inspect(path)
						result.repo = inspectErr == nil
					}
					continue
				}
				if entry.Name() != "node_modules" && entry.Type()&fs.ModeSymlink == 0 && entry.IsDir() {
					result.children = append(result.children, filepath.Join(path, entry.Name()))
				}
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					result.err = err
				}
				break
			}
			if count >= scanEntryLimit {
				result.limited = true
				break
			}
		}
		done <- result
	}()
	select {
	case result := <-done:
		return result, result.err
	case <-ctx.Done():
		return repoDirectory{}, ctx.Err()
	}
}

// ScanRepositories is explicit, read-only discovery for project import. It is
// independent of worktrees.Service, whose registered-repositories rules stay
// unchanged. Results grant neither root membership nor repository trust.
func ScanRepositories(ctx context.Context, opts RepoScanOptions, found func(FoundRepository)) (RepoScanResult, error) {
	result := RepoScanResult{Repositories: []FoundRepository{}, Warnings: []string{}}
	if opts.Depth == 0 {
		opts.Depth = 3
	}
	if opts.Limit == 0 {
		opts.Limit = 200
	}
	if opts.TimeoutMS == 0 {
		opts.TimeoutMS = 10000
	}
	if opts.DirTimeoutMS == 0 {
		opts.DirTimeoutMS = 500
	}
	if !filepath.IsAbs(opts.Path) || opts.Depth < 1 || opts.Depth > 10 || opts.Limit < 1 || opts.Limit > 1000 || opts.TimeoutMS < 1 || opts.TimeoutMS > 30000 || opts.DirTimeoutMS < 1 || opts.DirTimeoutMS > 1000 {
		return result, fmt.Errorf("%w：扫描需绝对路径；深度 1–10、数量 1–1000、时限 1–30000ms、单目录 1–1000ms", ErrInvalid)
	}
	for _, component := range strings.Split(filepath.Clean(opts.Path), string(filepath.Separator)) {
		if component == ".git" || component == "node_modules" {
			return result, fmt.Errorf("%w：不扫描 .git 或 node_modules 内部", ErrInvalid)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(opts.TimeoutMS)*time.Millisecond)
	defer cancel()
	type pending struct {
		path  string
		depth int
	}
	queue := []pending{{filepath.Clean(opts.Path), 0}}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			result.Stopped = "timeout"
			if errors.Is(err, context.Canceled) {
				result.Stopped = "cancelled"
			}
			break
		}
		if result.Visited >= scanEntryLimit {
			result.Stopped = "directories"
			break
		}
		next := queue[0]
		queue = queue[1:]
		result.Visited++
		dir, err := readRepoDirectory(ctx, next.path, time.Duration(opts.DirTimeoutMS)*time.Millisecond)
		if err != nil {
			if len(result.Warnings) < 200 {
				result.Warnings = append(result.Warnings, fmt.Sprintf("跳过 %s：%v", next.path, err))
			}
			continue
		}
		if dir.limited {
			result.Stopped = "entries"
		}
		if dir.repo {
			repo := FoundRepository{Path: next.path, Name: filepath.Base(next.path)}
			result.Repositories = append(result.Repositories, repo)
			if found != nil {
				found(repo)
			}
			if len(result.Repositories) >= opts.Limit {
				result.Stopped = "limit"
				break
			}
		}
		if next.depth < opts.Depth {
			for _, child := range dir.children {
				if len(queue)+result.Visited >= scanEntryLimit {
					result.Stopped = "directories"
					break
				}
				queue = append(queue, pending{child, next.depth + 1})
			}
		}
	}
	if ctx.Err() != nil {
		result.Stopped = "timeout"
		if errors.Is(ctx.Err(), context.Canceled) {
			result.Stopped = "cancelled"
		}
	}
	return result, nil
}

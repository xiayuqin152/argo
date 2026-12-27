package review

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"loom/internal/gitx"
)

const maxPatchBytes = 1 << 20

type patchResponse struct {
	Patch     string `json:"patch"`
	Binary    bool   `json:"binary"`
	Truncated bool   `json:"truncated"`
}

// The destination path identifies a Files row unless a deletion and an
// untracked replacement share the same name. Then status is required.
func filePatch(ctx context.Context, c Compare, path, status string) (patchResponse, error) {
	if err := checkRelPath(path); err != nil {
		return patchResponse{}, err
	}
	if err := checkUTF8Paths(path); err != nil {
		return patchResponse{}, err
	}
	if path == "." || c.Kind == KindAgent && !slices.Contains(c.Paths, path) {
		return patchResponse{}, invalid("path 必须是本次对比中的单个文件")
	}
	if status != "" && (len(status) != 1 || !strings.Contains("AMDRCTU?", status)) {
		return patchResponse{}, invalid("status 必须是文件列表中的状态")
	}
	done, err := c.prepareIndex(ctx)
	if err != nil {
		return patchResponse{}, err
	}
	defer done()
	env := c.sharedIdx.env
	var f File
	var b []byte
	if status != "?" {
		f, b, err = c.trackedPatch(ctx, env, path, status)
		if err != nil {
			return patchResponse{}, err
		}
	}
	if c.separateUntracked() && (status == "" || status == "?") && (f.Path == "" || f.Status == "D") {
		out, err := gitLimitedEnv(ctx, c.Repo, env, int64(len(path)+1), literalPaths, "ls-files", "--others", "--exclude-standard", "-z", "--", path)
		if err != nil {
			return patchResponse{}, err
		}
		if string(out) == path+"\x00" {
			if f.Status == "D" {
				return patchResponse{}, invalid("同一路径有多个改动，请指定 status 为 D 或 ?")
			}
			f, b, err = untrackedPatch(ctx, c.Repo, path)
			if err != nil {
				return patchResponse{}, err
			}
			f.Status = "?"
		}
	}
	if f.Path == "" || status != "" && status != f.Status {
		return patchResponse{}, os.ErrNotExist
	}
	// Check even a line too long to display. Include the rest of a rune
	// spanning the byte limit, but ignore the read-ahead after it.
	end := min(len(b), maxPatchBytes)
	for end < len(b) && !utf8.RuneStart(b[end]) {
		end++
	}
	if f.Binary || !utf8.Valid(b[:end]) {
		return patchResponse{Binary: true}, nil
	}
	truncated := len(b) > maxPatchBytes
	if truncated {
		b = truncatePatch(b)
	}
	return patchResponse{Patch: string(b), Truncated: truncated}, nil
}

// Keep whole lines and recount only the final hunk. Drop a hunk with no
// visible edit (e.g. the first added line alone exceeded the limit).
func truncatePatch(b []byte) []byte {
	end := bytes.LastIndexByte(b[:maxPatchBytes], '\n') + 1
	// Keep a missing-newline marker together with its line.
	if end > 0 && bytes.HasPrefix(b[end:], []byte("\\ ")) {
		end = bytes.LastIndexByte(b[:end-1], '\n') + 1
	}
	b = b[:end]
	// A type change has two file sections. Keep the complete first one.
	if i := bytes.LastIndex(b, []byte("\ndiff --git ")); i >= 0 {
		return b[:i+1]
	}
	start := bytes.LastIndex(b, []byte("\n@@ ")) + 1
	if start == 0 {
		return nil
	}
	previous := b[:start]
	if !bytes.Contains(previous, []byte("\n@@ ")) {
		previous = nil // no preceding hunk
	}
	last := b[start:]
	header, body, _ := bytes.Cut(last, []byte("\n"))
	m := hunkHeader.FindSubmatch(header)
	added, removed := bytes.Count(last, []byte("\n+")), bytes.Count(last, []byte("\n-"))
	if m == nil || added+removed == 0 {
		return previous
	}
	shared := bytes.Count(last, []byte("\n "))
	old := patchSpan(m[1], m[2], shared+removed)
	new := patchSpan(m[3], m[4], shared+added)
	line := fmt.Appendf(nil, "@@ -%s +%s @@%s\n", old, new, header[len(m[0]):])
	if start+len(line)+len(body) > maxPatchBytes {
		return previous
	}
	return bytes.Join([][]byte{b[:start], line, body}, nil)
}

func patchSpan(start, count []byte, kept int) string {
	if kept == 1 {
		return string(start)
	}
	if kept == 0 && string(count) != "0" {
		// An empty range points to the line before the insertion/deletion.
		n, _ := strconv.Atoi(string(start))
		return fmt.Sprintf("%d,0", n-1)
	}
	return fmt.Sprintf("%s,%d", start, kept)
}

func (c Compare) trackedPatch(ctx context.Context, env []string, path, status string) (File, []byte, error) {
	if c.snapshotBase {
		idx, err := c.diffEnv(ctx)
		if err != nil {
			return File{}, nil, err
		}
		env = idx
	}
	var f File
	var b []byte
	var err error
	if status != "R" {
		f, b, err = readPatch(ctx, c.Repo, env, c.diffRange(), path, "")
		if err != nil || f.Status != "A" && f.Status != "D" {
			return f, b, err
		}
	}
	// A path-limited diff splits a rename into an addition and a deletion.
	// Look up the pair in the same scope as Files, never from a caller's oldPath.
	old, err := c.renameSource(ctx, env, path)
	if err != nil || old == path {
		return File{}, nil, err
	}
	if old == "" {
		return f, b, nil
	}
	if err := checkUTF8Paths(old); err != nil {
		return File{}, nil, err
	}
	return readPatch(ctx, c.Repo, env, c.diffRange(), path, old)
}

func (c Compare) renameSource(ctx context.Context, env []string, path string) (string, error) {
	args := diffArgs(c.diffRange(), "-M", "--diff-filter=R", "--name-status", "-z")
	var old, found string
	i := 0
	err := streamGitEnv(ctx, c.Repo, env, 0, func(rec []byte) bool {
		// R<score> NUL old NUL new NUL
		switch i % 3 {
		case 1:
			old = string(rec)
		case 2:
			if old == path || string(rec) == path && (c.Kind != KindAgent || slices.Contains(c.Paths, old)) {
				found = old
				return false
			}
		}
		i++
		return true
	}, append(args, filePathspecs(c.Paths)...)...)
	return found, err
}

// Git's raw and numstat records describe the exact same diff as the patch,
// including binary files, mode changes and empty files.
func readPatch(ctx context.Context, repo string, env, revs []string, path, old string) (File, []byte, error) {
	flags := []string{"--src-prefix=a/", "--dst-prefix=b/",
		"--submodule=short", "--raw", "--numstat", "-z", "-U3", "--inter-hunk-context=0"}
	if old != "" {
		flags = append(flags, "-M", "--diff-filter=R")
	}
	args := []string{"-c", "core.quotepath=false", "-c", "diff.suppressBlankEmpty=false"}
	args = append(args, diffArgs(revs, flags...)...)
	paths := []string{path}
	if old != "" {
		paths = append(paths, old)
	}
	args = append(args, filePathspecs(paths)...)
	// Each path appears twice in the metadata, plus modes, IDs and counts.
	limit := int64(maxPatchBytes + 2*(len(path)+len(old)) + 512)
	env = append(env, "GIT_DIFF_OPTS=")
	out, err := gitLimitedEnv(ctx, repo, env, limit, args...)
	if err != nil || len(out) == 0 {
		return File{}, nil, err
	}
	meta, patch, ok := bytes.Cut(out, []byte{0, 0})
	files := parseRawNumstat(meta)
	if !ok || len(files) != 1 || files[0].Path != path || files[0].OldPath != old {
		return File{}, nil, invalid("差异与请求的文件不匹配")
	}
	if len(patch) == 0 {
		return File{}, nil, nil // stat-only change with autoRefreshIndex off
	}
	return files[0], patch, nil
}

// Isolate both the intent-to-add entry and the empty blob Git can write.
func untrackedPatch(ctx context.Context, repo, path string) (File, []byte, error) {
	dir, err := os.MkdirTemp("", "loom-review-patch-")
	if err != nil {
		return File{}, nil, err
	}
	defer os.RemoveAll(dir)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(dir, "index"), "GIT_OBJECT_DIRECTORY=" + dir}
	args := gitx.WithoutHooks(literalPaths, "-c", "core.splitIndex=false", "-c", "core.sparseCheckout=false", "add", "-N", "--", path)
	if _, err := gitx.RunEnv(ctx, repo, env, nil, args...); err != nil {
		return File{}, nil, err
	}
	return readPatch(ctx, repo, env, nil, path, "")
}

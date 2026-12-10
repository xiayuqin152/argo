package automation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"loom/internal/gitx"
	"loom/internal/review"
	"loom/internal/workspace"
)

// LocalChanges reuses the v1.12 Agent start-commit comparison, restricted to
// the individual member's files. It includes staged, unstaged, committed and
// untracked changes, and uses only read-only git operations.
type LocalChanges struct{ Store *workspace.Store }

func (l LocalChanges) Changes(ctx context.Context, ev AgentEvent) (ChangeSet, error) {
	ws, err := l.Store.Get(ev.WS)
	if err != nil {
		return ChangeSet{}, err
	}
	cwd, err := ws.Resolve(ev.CWD)
	if err != nil {
		return ChangeSet{}, err
	}
	out, err := gitx.Run(ctx, cwd.Real, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return ChangeSet{}, err
	}
	top, err := ws.Resolve(strings.TrimSpace(string(out)))
	if err != nil {
		return ChangeSet{}, err
	}
	c, err := review.Resolve(ctx, top.Real, review.Spec{Kind: review.KindAgent, Run: ev.Run})
	if err != nil {
		return ChangeSet{}, err
	}
	// Native members/background coders can start later than the owning run.
	// Their baseline must exclude work that preceded that member's start.
	if !ev.Started.IsZero() {
		out, err := gitx.Run(ctx, top.Real, nil, "rev-list", "-1", "--before="+ev.Started.UTC().Format(time.RFC3339Nano), "HEAD")
		if err != nil {
			return ChangeSet{}, err
		}
		if sha := strings.TrimSpace(string(out)); sha != "" {
			c.Base = sha
		}
	}
	paths := []string{}
	for _, p := range ev.Paths {
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd.Real, p)
		}
		p, err = resolveMemberPath(ws, p)
		if err != nil {
			return ChangeSet{}, err
		}
		rel, err := filepath.Rel(top.Real, p)
		if err != nil || !filepath.IsLocal(rel) || rel == "." {
			return ChangeSet{}, workspace.ErrForbidden
		}
		if !slices.Contains(paths, rel) {
			paths = append(paths, rel)
		}
	}
	set := ChangeSet{Repo: top.Real, Branch: c.Branch, Base: c.Base}
	if len(paths) == 0 {
		return set, nil
	}
	slices.Sort(paths)
	git := func(args ...string) ([]byte, error) {
		return gitx.Run(ctx, top.Real, nil, append([]string{"--literal-pathspecs"}, args...)...)
	}
	tail := append([]string{"--"}, paths...)
	names, err := git(append([]string{"diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--name-only", "-z", c.Base}, tail...)...)
	if err != nil {
		return set, err
	}
	untracked, err := git(append([]string{"ls-files", "--others", "--exclude-standard", "-z"}, tail...)...)
	if err != nil {
		return set, err
	}
	for _, p := range strings.Split(string(append(names, untracked...)), "\x00") {
		if p != "" && !slices.Contains(set.Paths, p) {
			set.Paths = append(set.Paths, p)
		}
	}
	if len(set.Paths) == 0 {
		return set, nil
	}
	slices.Sort(set.Paths)
	patch, err := git(append([]string{"diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--binary", c.Base}, tail...)...)
	if err != nil {
		return set, err
	}
	var b bytes.Buffer
	b.Write(patch)
	for _, p := range strings.Split(string(untracked), "\x00") {
		if p == "" {
			continue
		}
		res, err := ws.Resolve(filepath.Join(top.Real, p))
		if err != nil {
			return set, err
		}
		f, err := os.OpenFile(res.Real, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return set, err
		}
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			f.Close()
			if err != nil {
				return set, err
			}
			return set, fmt.Errorf("无法审阅非普通文件：%s", p)
		}
		data, err := io.ReadAll(io.LimitReader(f, (4<<20)+1))
		f.Close()
		if err != nil {
			return set, err
		}
		if len(data) > 4<<20 {
			return set, fmt.Errorf("未跟踪文件超过 4 MiB，无法自动审阅：%s", p)
		}
		fmt.Fprintf(&b, "\nUntracked file: %q\n", p)
		if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
			sum := sha256.Sum256(data)
			fmt.Fprintf(&b, "Binary sha256: %x\n", sum)
		} else {
			b.Write(data)
			b.WriteByte('\n')
		}
	}
	sum := sha256.Sum256(b.Bytes())
	set.Revision = hex.EncodeToString(sum[:])
	data := b.Bytes()
	if len(data) > 96<<10 {
		end := 96 << 10
		for end > 0 && !utf8.RuneStart(data[end]) {
			end--
		}
		data, set.Truncated = data[:end], true
	}
	set.Patch = strings.ToValidUTF8(string(data), "�")
	return set, nil
}

// resolveMemberPath resolves an existing or deleted file path inside ws to its
// canonical real path. When the leaf (or parent directories) was deleted, it
// walks up to the nearest existing ancestor via ws.Resolve so symlinked
// workspace/home prefixes are normalized while boundary checks remain intact.
func resolveMemberPath(ws workspace.Workspace, p string) (string, error) {
	p = filepath.Clean(p)
	resolved, err := ws.Resolve(p)
	if err == nil {
		return resolved.Real, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	for anc := filepath.Dir(p); ; anc = filepath.Dir(anc) {
		ancRes, ancErr := ws.Resolve(anc)
		if ancErr == nil {
			tail, relErr := filepath.Rel(anc, p)
			if relErr != nil || !filepath.IsLocal(tail) {
				return "", workspace.ErrForbidden
			}
			return filepath.Join(ancRes.Real, tail), nil
		}
		if !errors.Is(ancErr, os.ErrNotExist) {
			return "", ancErr
		}
		if anc == filepath.Dir(anc) {
			return "", workspace.ErrForbidden
		}
	}
}

type LocalNotes struct{ Review *review.Service }

func (l LocalNotes) CreateFinding(ctx context.Context, f FindingNote) (string, error) {
	in := review.NewNote{Path: f.Finding.Path, Side: f.Finding.Side, StartLine: f.Finding.StartLine, EndLine: f.Finding.EndLine, Body: "[" + f.Finding.Severity + "] " + f.Finding.Body}
	if in.Side == review.SideOld {
		in.Ref = f.Base
	}
	n, err := l.Review.CreateAgentNote(ctx, f.WS, f.Repo, in, f.TaskID, f.CLI)
	return n.ID, err
}

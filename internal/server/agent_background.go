package server

// 「后台 N」 opened (FT120-01): which background commands an Agent left
// running, for how long, and the last lines of their output. Claude names
// each command's output file in the call's result; the parser keeps it only
// inside this user's Claude temp directory under the run's own session
// (providers.claudeTaskOutput). Reading is read-only, from the end of the
// file, never through a symlink. There is no 「停掉」: Argo has no process id
// for these commands and does not guess one.
//
//	GET /api/agents/{run}/background                → {commands: [bgCommand]}
//	GET /api/agents/{run}/background/{id}/output    → {text, truncated}

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"loom/internal/agent/model"
)

// bgCommandTaskRoot is this user's Claude Code temp directory, matching
// providers.claudeTaskRoot; tests replace it.
var bgCommandTaskRoot = func() string { return fmt.Sprintf("/tmp/claude-%d", os.Getuid()) }

const (
	bgTailBytes = 4 << 10 // what a row's last lines are read from
	bgTailLines = 3
	bgFullBytes = 1 << 20 // what the viewer shows: the last 1 MB
)

type bgCommand struct {
	ID          string    `json:"id"`
	Description string    `json:"description"`
	Started     time.Time `json:"started"`
	Seconds     int       `json:"seconds"`
	Output      bool      `json:"output"`         // its output file can be read
	Tail        []string  `json:"tail,omitempty"` // its last non-empty lines
	Note        string    `json:"note,omitempty"` // why the output cannot be shown
}

// bgCommandList is every member's live background commands, oldest first.
func bgCommandList(agents []model.Agent, now time.Time) []bgCommand {
	out := []bgCommand{}
	for _, a := range agents {
		for id, t := range a.Background {
			c := bgCommand{ID: id, Description: t.Description, Started: t.Started, Seconds: int(now.Sub(t.Started) / time.Second)}
			if t.Output != "" {
				if text, _, err := bgCommandOutput(t.Output, bgTailBytes); err != nil {
					c.Note = "读不到输出：" + err.Error()
				} else {
					c.Output, c.Tail = true, bgLastLines(text, bgTailLines)
				}
			}
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Started.Equal(out[j].Started) {
			return out[i].Started.Before(out[j].Started)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// openBgCommandOutput walks from the canonical parent of root down to path one
// component at a time with O_NOFOLLOW|O_NONBLOCK|O_CLOEXEC. Only filepath.Dir(root)
// is resolved through EvalSymlinks (so macOS /tmp -> /private/tmp works while
// root itself and every descendant beneath it are never followed as symlinks).
// Root must be a directory owned by this user and not world-writable; the leaf
// must be a single-link regular file owned by this user.
func openBgCommandOutput(root, path string) (*os.File, os.FileInfo, error) {
	if root == "" || path == "" || strings.ContainsAny(path, "\x00") || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, nil, errors.New("输出路径无效")
	}
	root = filepath.Clean(root)
	if !filepath.IsAbs(root) || root == "/" {
		return nil, nil, errors.New("任务目录无效")
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, nil, errors.New("输出路径超出允许范围")
	}
	parentReal, err := filepath.EvalSymlinks(filepath.Dir(root))
	if err != nil {
		return nil, nil, err
	}
	if !filepath.IsAbs(parentReal) {
		return nil, nil, errors.New("任务目录无效")
	}
	fd, err := syscall.Open("/", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	step := func(part string, dir bool) error {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, "/\x00") {
			syscall.Close(fd)
			return errors.New("输出路径无效")
		}
		flags := syscall.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK | syscall.O_CLOEXEC
		if dir {
			flags |= syscall.O_DIRECTORY
		}
		next, err := unix.Openat(fd, part, flags, 0)
		syscall.Close(fd)
		if err != nil {
			if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
				return errors.New("不是普通文件")
			}
			return err
		}
		fd = next
		return nil
	}
	for _, part := range strings.FieldsFunc(parentReal, func(r rune) bool { return r == '/' }) {
		if err := step(part, true); err != nil {
			return nil, nil, err
		}
	}
	if err := step(filepath.Base(root), true); err != nil {
		return nil, nil, err
	}
	var rootSt syscall.Stat_t
	if err := syscall.Fstat(fd, &rootSt); err != nil {
		syscall.Close(fd)
		return nil, nil, err
	}
	uid := uint32(os.Getuid())
	if rootSt.Mode&syscall.S_IFMT != syscall.S_IFDIR || rootSt.Uid != uid || rootSt.Mode&0o002 != 0 {
		syscall.Close(fd)
		return nil, nil, errors.New("任务目录权限或归属不安全")
	}
	parts := strings.Split(rel, string(filepath.Separator))
	for i, part := range parts {
		if err := step(part, i < len(parts)-1); err != nil {
			return nil, nil, err
		}
	}
	f := os.NewFile(uintptr(fd), path)
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, nil, errors.New("不是普通文件")
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		if sys.Uid != uid {
			f.Close()
			return nil, nil, errors.New("输出文件不属于当前用户")
		}
		if sys.Nlink != 1 {
			f.Close()
			return nil, nil, errors.New("输出文件不允许有多个硬链接")
		}
	}
	if fl, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0); err == nil {
		_, _ = unix.FcntlInt(uintptr(fd), unix.F_SETFL, fl&^unix.O_NONBLOCK)
	}
	return f, st, nil
}

// bgCommandOutput is the last max bytes of a regular output file, from its
// first whole line, without terminal controls; truncated when it started
// later than the file does.
func bgCommandOutput(path string, limit int64) (string, bool, error) {
	f, st, err := openBgCommandOutput(bgCommandTaskRoot(), path)
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	start := max(0, st.Size()-limit)
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return "", false, err
	}
	b, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return "", false, err
	}
	if start > 0 {
		// The window starts inside a line (maybe inside a character).
		if i := strings.IndexByte(string(b), '\n'); i >= 0 {
			b = b[i+1:]
		}
	}
	return model.Clean(string(b)), start > 0, nil
}

// bgLastLines is the last n non-empty lines of text.
func bgLastLines(text string, n int) []string {
	var out []string
	lines := strings.Split(text, "\n")
	for i := len(lines) - 1; i >= 0 && len(out) < n; i-- {
		if l := strings.TrimRight(lines[i], " \t\r"); strings.TrimSpace(l) != "" {
			out = append([]string{l}, out...)
		}
	}
	return out
}

// bgCommandTasks is the run's live background commands by id.
func (s *Server) bgCommandTasks(run string) (map[string]model.BackgroundTask, []model.Agent, error) {
	e, err := s.agents.load(run)
	if err != nil {
		return nil, nil, err
	}
	agents := append([]model.Agent(nil), e.snap.Agents...)
	e.mu.Unlock()
	tasks := map[string]model.BackgroundTask{}
	for _, a := range agents {
		for id, t := range a.Background {
			tasks[id] = t
		}
	}
	return tasks, agents, nil
}

func (s *Server) agentBackground(w http.ResponseWriter, r *http.Request) {
	_, agents, err := s.bgCommandTasks(r.PathValue("run"))
	if err != nil {
		agentFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"commands": bgCommandList(agents, time.Now())})
}

func (s *Server) agentBackgroundOutput(w http.ResponseWriter, r *http.Request) {
	tasks, _, err := s.bgCommandTasks(r.PathValue("run"))
	if err != nil {
		agentFail(w, err)
		return
	}
	t, ok := tasks[r.PathValue("id")]
	if !ok || t.Output == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "这个后台命令没有可读的输出"})
		return
	}
	text, cut, err := bgCommandOutput(t.Output, bgFullBytes)
	if err != nil {
		fail(w, invalid("读不到输出：%v", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"text": text, "truncated": cut})
}

// bgCommandNames is what the card names of the run's background commands
// (FT120-02): the first described ones, oldest first (tie-broken by id so
// parallel same-timestamp launches keep a deterministic order and never flap
// unmanagedFingerprint). It reads no output.
func bgCommandNames(agents []model.Agent) []string {
	type item struct {
		id   string
		task model.BackgroundTask
	}
	byID := map[string]model.BackgroundTask{}
	for _, a := range agents {
		for id, t := range a.Background {
			if t.Description == "" {
				continue
			}
			if prev, ok := byID[id]; !ok || t.Started.Before(prev.Started) {
				byID[id] = t
			}
		}
	}
	tasks := make([]item, 0, len(byID))
	for id, t := range byID {
		tasks = append(tasks, item{id: id, task: t})
	}
	sort.Slice(tasks, func(i, j int) bool {
		if !tasks[i].task.Started.Equal(tasks[j].task.Started) {
			return tasks[i].task.Started.Before(tasks[j].task.Started)
		}
		return tasks[i].id < tasks[j].id
	})
	var out []string
	for _, it := range tasks[:min(len(tasks), 3)] {
		out = append(out, model.Clip(model.OneLine(it.task.Description), 80))
	}
	return out
}

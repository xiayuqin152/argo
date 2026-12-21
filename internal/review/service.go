package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/gitx"
	"loom/internal/paths"
	"loom/internal/workspace"
)

// Service is the review feature of loomd serve: HTTP routes (Register),
// control methods for the agent CLI (RegisterControl), and the event
// stream the page listens on.
type Service struct {
	WS    *workspace.Store
	Notes *Notes
	// MR is the optional code-host backend of MR review (nil: no MR review).
	MR  MRBackend
	Exe string // loomd, for read-only answer tasks
	// Open asks one workspace page to show a review and waits for its receipt.
	Open func(context.Context, control.Request, Event) error
	// StartTask starts a background task (startReadonlyTask by default).
	StartTask func(cli, name, workdir, prompt, executable string) (providers.TaskMeta, error)
	// CheckSendTarget validates a terminal selection against the live workspace.
	CheckSendTarget func(ctx context.Context, ws string, to SentTo) error
	// OnAgentReply is told when an Agent answers a note through `loomd review
	// reply` (WF-08: the page notes it once on that Agent's pane head).
	OnAgentReply func(run string, n Note)
	// CallerWorkspaces resolves the allowed workspace IDs for a control call.
	// bound=false marks an unrestricted plain user caller; bound=true confines
	// the call to the returned workspace IDs.
	CallerWorkspaces func(context.Context, control.Request) ([]string, bool, error)

	hub hub

	reviewWriters sync.Map // repository root → last queued writer's done channel

	sendMu       sync.Mutex
	pendingSends map[string]pendingSend // completed IDs keep only their expiry until the TTL

	submitMu   sync.Mutex
	submitting map[string]bool // MR URL → a submit is running
}

// New returns the service with the notes store in the state directory.
func New(ws *workspace.Store, exe string) (*Service, error) {
	notes, err := OpenNotes()
	if err != nil {
		return nil, err
	}
	return &Service{WS: ws, Notes: notes, Exe: exe, StartTask: startReadonlyTask}, nil
}

// Event is one message on GET /api/review/events.
type Event struct {
	Type string `json:"type"` // open | notes | resync
	WS   string `json:"ws,omitempty"`
	Repo string `json:"repo,omitempty"`
	// open
	Spec  *Spec     `json:"spec,omitempty"`
	Title string    `json:"title,omitempty"`
	MR    *MROpened `json:"mr,omitempty"`
	From  string    `json:"from,omitempty"` // agent:<run> that asked
	// notes
	ID     string `json:"id,omitempty"`
	Change string `json:"change,omitempty"` // created | replied | updated | deleted | sent
}

type hub struct {
	mu   sync.Mutex
	subs map[chan Event]string // → ws filter ("" = all)
}

func (h *hub) subscribe(ws string) (chan Event, func()) {
	ch := make(chan Event, 32)
	h.mu.Lock()
	if h.subs == nil {
		h.subs = map[chan Event]string{}
	}
	h.subs[ch] = ws
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
}

// publish sends ev to the listeners of its workspace and returns how many
// took that event. A full listener is drained and told to resync instead of
// silently losing state transitions.
func (h *hub) publish(ev Event) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for ch, ws := range h.subs {
		if ws != "" && ev.WS != "" && ws != ev.WS {
			continue
		}
		select {
		case ch <- ev:
			n++
		default:
			for full := true; full; {
				select {
				case <-ch:
				default:
					full = false
				}
			}
			ch <- Event{Type: "resync", WS: ev.WS}
		}
	}
	return n
}

func (s *Service) open(ctx context.Context, req control.Request, ev Event) error {
	if s.Open != nil {
		// Independent review listeners can handle the request when there
		// was no page. Never redeliver a rejected or unconfirmed action.
		if err := s.Open(ctx, req, ev); control.ExitCode(err) != control.CodeDisconnected {
			return err
		}
	}
	if s.hub.publish(ev) == 0 {
		return control.Disconnected("审阅视图")
	}
	return nil
}

func (s *Service) notify(ws, repo, id, change string) {
	s.hub.publish(Event{Type: "notes", WS: ws, Repo: repo, ID: id, Change: change})
}

// repoIn resolves p (any path in a repository) to the repository's top
// level, which must itself lie inside one of the workspace's roots.
func repoIn(ws workspace.Workspace, p string) (string, error) {
	return repoInContext(context.Background(), ws, p)
}

func repoInContext(ctx context.Context, ws workspace.Workspace, p string) (string, error) {
	if p == "" {
		return "", invalid("缺少 repo")
	}
	r, err := ws.Resolve(p)
	if err != nil {
		return "", err
	}
	dir := r.Real
	if info, err := os.Stat(dir); err == nil && !info.IsDir() {
		dir = filepath.Dir(dir)
	}
	top, err := gitx.TopLevel(ctx, dir)
	if errors.Is(err, gitx.ErrNotWorkTree) {
		return "", invalid("%s 不在 git 仓库里", p)
	}
	if err != nil {
		return "", err
	}
	if filepath.Clean(top) == r.Real {
		return r.Real, nil
	}
	rt, err := ws.Resolve(top)
	if err != nil {
		return "", err // the repository reaches outside the workspace
	}
	return rt.Real, nil
}

// wsRepos lists the distinct repositories of the workspace's roots.
func wsRepos(ws workspace.Workspace) []string {
	seen := map[string]bool{}
	var out []string
	for _, root := range ws.Roots {
		top, err := repoIn(ws, root.Path)
		if err != nil || seen[top] {
			continue
		}
		seen[top] = true
		out = append(out, top)
	}
	return out
}

// noteInWS checks that a note's repository belongs to the workspace.
func noteInWS(ws workspace.Workspace, n Note) error {
	if _, err := repoIn(ws, n.Repo); err != nil {
		return workspace.ErrForbidden
	}
	return nil
}

// maxFileBytes bounds a file read to anchor or relocate notes.
const maxFileBytes = 4 << 20

var fullSha = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// fileLines reads a repo-relative file at ref ("" = working tree, read
// through the workspace check so a symlink can not leave the roots).
func fileLines(ctx context.Context, ws workspace.Workspace, repo, ref, path string) ([]string, error) {
	if err := checkRelPath(path); err != nil {
		return nil, err
	}
	var b []byte
	if ref == "" {
		r, err := ws.Resolve(filepath.Join(repo, path))
		if err != nil {
			return nil, err
		}
		f, err := paths.OpenRegular(r.Real, os.O_RDONLY, 0)
		if errors.Is(err, paths.ErrNotRegular) {
			return nil, fmt.Errorf("%w：%s %w", errInvalid, path, paths.ErrNotRegular)
		}
		if err != nil {
			return nil, err
		}
		defer f.Close()
		if b, err = io.ReadAll(io.LimitReader(f, maxFileBytes+1)); err != nil {
			return nil, err
		}
	} else {
		sha, err := commitOfBranchOrRef(ctx, repo, ref)
		if err != nil {
			return nil, err
		}
		if b, err = gitLimited(ctx, repo, maxFileBytes, "cat-file", "blob", sha+":"+path); err != nil {
			return nil, os.ErrNotExist
		}
	}
	if len(b) > maxFileBytes {
		return nil, invalid("文件超过 4 MiB")
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n"), nil
}

// anchorOf takes the selected lines and 3 lines of context on each side.
func anchorOf(lines []string, start, end int) (Anchor, error) {
	if !validLineRange(start, end) || end > len(lines) {
		return Anchor{}, invalid("行号超出文件范围（共 %d 行）", len(lines))
	}
	a := Anchor{Selected: strings.Join(lines[start-1:end], "\n"), Before: []string{}, After: []string{}}
	a.Before = append(a.Before, lines[max(0, start-4):start-1]...)
	a.After = append(a.After, lines[end:min(len(lines), end+3)]...)
	return a, nil
}

var errSelectionChanged = errors.New("选中的代码已变化，请刷新差异后重新选择")

// createNote fills the anchor from the file and stores the thread.
func (s *Service) createNote(ctx context.Context, ws workspace.Workspace, repo string, in NewNote, author, cli string) (Note, error) {
	if err := in.check(); err != nil {
		return Note{}, err
	}
	// A note for an MR keeps the commit its lines are on (RP-4): a symbolic
	// ref resolved at publish time could name another version.
	if in.MR != "" && in.Ref != "" {
		sha, err := commitOfBranchOrRef(ctx, repo, in.Ref)
		if err != nil {
			return Note{}, err
		}
		in.Ref = sha
	}
	lines, err := fileLines(ctx, ws, repo, in.Ref, in.Path)
	if err != nil {
		return Note{}, err
	}
	in.Anchor, err = anchorOf(lines, in.StartLine, in.EndLine)
	if in.ExpectedText != nil {
		// Git may normalize CRLF in the diff. Keep the original bytes in
		// the stored anchor, including whitespace on the last line.
		lf := func(s string) string { return strings.ReplaceAll(s+"\n", "\r\n", "\n") }
		if err != nil || lf(*in.ExpectedText) != lf(in.Anchor.Selected) {
			return Note{}, errSelectionChanged
		}
	}
	if err != nil {
		return Note{}, err
	}
	n, err := s.Notes.Create(repo, in, author, cli)
	if err == nil {
		s.notify(ws.ID, repo, n.ID, "created")
	}
	return n, err
}

// listNotes relocates the working-tree and symbolic-ref notes, then lists.
func (s *Service) listNotes(ctx context.Context, ws workspace.Workspace, repo, path string, open bool) ([]Note, error) {
	type key struct{ ref, path string }
	cache := map[key][]string{}
	all, err := s.Notes.relocate(repo, func(ref, p string) ([]string, bool) {
		if fullSha.MatchString(ref) || (path != "" && p != path) {
			return nil, false
		}
		k := key{ref, p}
		if lines, ok := cache[k]; ok {
			return lines, lines != nil
		}
		lines, err := fileLines(ctx, ws, repo, ref, p)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, paths.ErrNotRegular) {
				cache[k] = nil
				return nil, false
			}
			lines = []string{} // deleted or replaced by a non-file
		}
		cache[k] = lines
		return lines, true
	})
	if err != nil {
		return nil, err
	}
	list := make([]Note, 0, len(all))
	for _, note := range all {
		if (path == "" || note.Path == path) && (!open || note.Status != StatusResolved) {
			list = append(list, note)
		}
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].Path != list[j].Path {
			return list[i].Path < list[j].Path
		}
		return list[i].StartLine < list[j].StartLine
	})
	markTouched(ctx, repo, list)
	return list, nil
}

// SendRequest is POST /api/review/notes/send. Terminal delivery is confirmed
// separately through POST /api/review/notes/send/confirm with the same RequestID.
type SendRequest struct {
	WS          string   `json:"ws"`
	IDs         []string `json:"ids"`
	Mode        string   `json:"mode"`   // ask (default) | fix
	Target      string   `json:"target"` // terminal (default: the page writes Text) | new
	CLI         string   `json:"cli"`    // target new: the CLI of the read-only task
	Instruction string   `json:"instruction,omitempty"`
	RequestID   string   `json:"requestId,omitempty"`
	// To is who the page delivers the text to (RV-04); kept on the threads
	// as their follow-up target. A read-only task records its CLI.
	To *SentTo `json:"to,omitempty"`
}

// SendResult is the prepared text for the target terminal, or the started task.
type SendResult struct {
	Text string              `json:"text"`
	Task *providers.TaskMeta `json:"task,omitempty"`
	IDs  []string            `json:"ids"`
}

// ErrSendTarget means the selected terminal no longer matches this workspace and run.
var ErrSendTarget = errors.New("发送目标已失效或不在当前工作区，请重新选择")

const (
	sendConfirmTTL   = 10 * time.Minute
	maxPendingSends  = 100
	maxSendTextBytes = 512 << 10
)

type pendingSend struct {
	ws       string
	repo     string
	ids      []string
	versions map[string]sendVersion
	to       *SentTo
	fix      *sentFix
	expires  time.Time
}

func (s *Service) send(ctx context.Context, ws workspace.Workspace, req SendRequest) (SendResult, error) {
	if len(req.IDs) == 0 || len(req.IDs) > 100 {
		return SendResult{}, invalid("需要 1 到 100 条评论")
	}
	notes := make([]Note, 0, len(req.IDs))
	versions := make(map[string]sendVersion, len(req.IDs))
	var repo string
	for _, id := range req.IDs {
		if _, duplicate := versions[id]; duplicate {
			return SendResult{}, invalid("不能重复发送同一条评论")
		}
		n, err := s.Notes.Get(id)
		if err != nil {
			return SendResult{}, err
		}
		if repo == "" {
			if err := noteInWS(ws, n); err != nil {
				return SendResult{}, err
			}
			repo = n.Repo
		} else if n.Repo != repo {
			return SendResult{}, invalid("一次发送的评论必须在同一个仓库，请按仓库分别发给各自的 Agent")
		}
		versions[id] = versionForSend(n)
		notes = append(notes, n)
	}
	var text string
	switch req.Mode {
	case "", SendAsk:
		parts := make([]string, len(notes))
		for i, n := range notes {
			parts[i] = AskText(n)
		}
		text = strings.Join(parts, "\n\n")
	case SendFix:
		text = FixText(notes, req.Instruction)
	default:
		return SendResult{}, invalid("mode 只能是 ask 或 fix")
	}
	if len(text) > maxSendTextBytes {
		return SendResult{}, invalid("一次发送的评论内容超过 512 KiB 上限，请减少评论条数或拆分后分批发送")
	}
	res := SendResult{Text: text, IDs: req.IDs}
	p := pendingSend{ws: ws.ID, repo: repo, ids: slices.Clone(req.IDs), versions: versions}
	if req.To != nil {
		to := *req.To
		if err := to.check(); err != nil {
			return SendResult{}, err
		}
		p.to = &to
	}
	switch req.Target {
	case "", "terminal":
		if req.RequestID == "" {
			return SendResult{}, invalid("终端发送需要 1 到 128 字符的 requestId")
		}
		if p.to != nil && s.CheckSendTarget != nil {
			if err := s.CheckSendTarget(ctx, ws.ID, *p.to); err != nil {
				return SendResult{}, err
			}
		}
	case "new":
		if req.CLI == "" {
			return SendResult{}, invalid("新开只读解答需要指定 cli")
		}
		// StartTask accepts profile names as well as commands.
		p.to = &SentTo{CLI: req.CLI, Name: "只读解答（" + req.CLI + "）"}
	default:
		return SendResult{}, invalid("target 只能是 terminal 或 new")
	}
	if req.RequestID != "" {
		if err := s.reserveSend(req.RequestID); err != nil {
			return SendResult{}, err
		}
	}
	if req.Mode == SendFix {
		// RV-01: what the user handed over is the state 「上次审阅之后」
		// starts from; FT71-03: each thread remembers where its lines were.
		// The snapshot is taken before delivery, but recorded only after it.
		p.fix = s.fixPoint(ctx, repo, notes)
	}
	if req.Target == "new" {
		t, err := s.StartTask(req.CLI, "解答评论 "+notes[0].Path, repo, ReadOnlyPrefix+text, s.Exe)
		if err != nil {
			s.sendMu.Lock()
			delete(s.pendingSends, req.RequestID)
			s.sendMu.Unlock()
			return SendResult{}, invalid("启动只读解答失败：%v", err)
		}
		res.Task = &t
	}
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	p.expires = time.Now().Add(sendConfirmTTL)
	if res.Task == nil {
		s.pendingSends[req.RequestID] = p
		return res, nil
	}
	// Starting the read-only task already delivered the request. Even a
	// subsequent notes write failure must not start it a second time.
	if req.RequestID != "" {
		s.pendingSends[req.RequestID] = pendingSend{expires: p.expires}
	}
	if err := s.completeSendLocked(p); err != nil {
		return SendResult{}, err
	}
	return res, nil
}

// Reserve before taking a snapshot or starting a task. A zero expiry is in
// preparation and cannot be confirmed. Completed IDs hold no note data.
func (s *Service) reserveSend(requestID string) error {
	if len(requestID) > 128 {
		return invalid("requestId 不能超过 128 字符")
	}
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	now := time.Now()
	active := 0
	for id, p := range s.pendingSends {
		if p.expires.IsZero() {
			active++
		} else if !now.Before(p.expires) {
			delete(s.pendingSends, id)
		} else if len(p.ids) != 0 {
			active++
		}
	}
	if _, exists := s.pendingSends[requestID]; exists {
		return invalid("requestId 已使用，请勿重复发送")
	}
	if active >= maxPendingSends {
		return invalid("等待投递确认的发送过多，请稍后重试")
	}
	if s.pendingSends == nil {
		s.pendingSends = map[string]pendingSend{}
	}
	s.pendingSends[requestID] = pendingSend{}
	return nil
}

func (s *Service) completeSendLocked(p pendingSend) error {
	if err := s.Notes.markSent(p.ids, p.to, p.fix, p.versions); err != nil {
		return err
	}
	// A later selection wins only for the threads it actually delivered.
	// All pending sends have the same TTL, so expiry orders preparations.
	for id, older := range s.pendingSends {
		if older.repo != p.repo || !older.expires.Before(p.expires) {
			continue
		}
		older.ids = slices.DeleteFunc(older.ids, func(id string) bool {
			_, superseded := p.versions[id]
			return superseded
		})
		if len(older.ids) == 0 {
			older = pendingSend{expires: older.expires}
		}
		s.pendingSends[id] = older
	}
	for _, id := range p.ids {
		s.notify(p.ws, p.repo, id, "sent")
	}
	return nil
}

func (s *Service) confirmSend(ws workspace.Workspace, requestID string) error {
	if requestID == "" || len(requestID) > 128 {
		return invalid("需要有效的 requestId")
	}
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	p := s.pendingSends[requestID]
	if len(p.ids) == 0 || p.ws != ws.ID || !time.Now().Before(p.expires) {
		return invalid("发送确认不存在、已处理或已过期，请核对投递结果")
	}
	if r, err := ws.Resolve(p.repo); err != nil || r.Real != p.repo {
		return workspace.ErrForbidden
	}
	err := s.completeSendLocked(p)
	if err == nil || errors.Is(err, errInvalid) || errors.Is(err, ErrNoNote) {
		s.pendingSends[requestID] = pendingSend{expires: p.expires}
	}
	return err
}

// viewedNow returns the paths whose recorded blob is still the current
// one at ref ("" = working tree).
func (s *Service) viewedNow(ctx context.Context, ws workspace.Workspace, repo, ref string) ([]string, error) {
	marks, err := s.Notes.Viewed(repo)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(marks))
	for p := range marks {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	cur := blobsOf(ctx, ws, repo, ref, paths)
	out := []string{}
	for _, p := range paths {
		if b, ok := cur[p]; ok && b == marks[p] {
			out = append(out, p)
		}
	}
	return out, nil
}

// blobsOf is blobOf for many paths with one git process per 500 paths
// (RV-06: the view asks on every save, and a process per viewed file was
// the cost of a large review). Paths it can not read are missing from the
// result; a path git can not take on one line goes through blobOf.
func blobsOf(ctx context.Context, ws workspace.Workspace, repo, ref string, paths []string) map[string]string {
	out := map[string]string{}
	var sha string
	if ref != "" {
		var err error
		if sha, err = commitOfBranchOrRef(ctx, repo, ref); err != nil {
			return out
		}
	}
	var wt *worktreeFileChecker
	if ref == "" {
		wt = &worktreeFileChecker{ctx: ctx, ws: ws}
	}
	batch := make([]string, 0, len(paths))
	for _, p := range paths {
		if checkRelPath(p) != nil {
			continue
		}
		if strings.ContainsAny(p, "\n\r") {
			r := ref
			if sha != "" {
				r = sha
			}
			if b, err := blobOf(ctx, ws, repo, r, p); err == nil {
				out[p] = b
			}
			continue
		}
		if wt != nil && !wt.check(repo, p) {
			continue
		}
		batch = append(batch, p)
	}
	for len(batch) > 0 {
		chunk := batch[:min(len(batch), 500)]
		batch = batch[len(chunk):]
		if ref != "" {
			treeBlobs(ctx, repo, sha, chunk, out)
		} else if err := worktreeBlobs(ctx, repo, chunk, out); err != nil {
			// A file went away while git read the list: ask one by one.
			for _, p := range chunk {
				if b, err := blobOf(ctx, ws, repo, "", p); err == nil {
					out[p] = b
				}
			}
		}
	}
	return out
}

func withinRoot(path, root string) bool {
	if path == root {
		return true
	}
	if root == string(filepath.Separator) {
		return strings.HasPrefix(path, root)
	}
	return strings.HasPrefix(path, root+string(filepath.Separator))
}

// worktreeFileChecker batches workspace root and parent-directory symlink
// resolution across a blobsOf request while preserving regular-file and root
// boundary checks.
type worktreeFileChecker struct {
	ctx        context.Context
	ws         workspace.Workspace
	rootsReady bool
	realRoots  []string
	rootSet    map[string]bool
	dirReal    map[string]string
	dirInWS    map[string]bool
}

func (c *worktreeFileChecker) ensureRoots() {
	if c.rootsReady {
		return
	}
	c.rootsReady = true
	c.realRoots = make([]string, 0, len(c.ws.Roots))
	c.rootSet = make(map[string]bool, len(c.ws.Roots))
	for _, r := range c.ws.Roots {
		real, err := paths.EvalSymlinksContext(c.ctx, r.Path)
		if err == nil {
			c.realRoots = append(c.realRoots, real)
			c.rootSet[real] = true
		}
	}
}

func (c *worktreeFileChecker) check(repo, rel string) bool {
	full := filepath.Clean(filepath.Join(repo, rel))
	if full == "" || !filepath.IsAbs(full) {
		return false
	}
	if err := paths.ValidatePath(full); err != nil {
		return false
	}
	info, err := os.Lstat(full)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if c.ctx.Err() != nil {
		return false
	}
	c.ensureRoots()
	if len(c.realRoots) == 0 {
		return false
	}
	dir := filepath.Dir(full)
	if c.dirInWS == nil {
		c.dirInWS = map[string]bool{}
		c.dirReal = map[string]string{}
	}
	realDir, cached := c.dirReal[dir]
	if !cached {
		realDir, err = paths.EvalSymlinksContext(c.ctx, dir)
		if err != nil {
			c.dirReal[dir] = ""
			c.dirInWS[dir] = false
			return false
		}
		c.dirReal[dir] = realDir
		inWS := false
		for _, root := range c.realRoots {
			if withinRoot(realDir, root) {
				inWS = true
				break
			}
		}
		c.dirInWS[dir] = inWS
	}
	if realDir == "" {
		return false
	}
	if c.dirInWS[dir] {
		return true
	}
	return c.rootSet[filepath.Join(realDir, filepath.Base(full))]
}

// treeBlobs reads the blob ids of paths in commit sha (ls-tree -z).
func treeBlobs(ctx context.Context, repo, sha string, paths []string, out map[string]string) error {
	b, err := git(ctx, repo, append([]string{"ls-tree", "-z", "--full-tree", sha, "--"}, paths...)...)
	if err != nil {
		return err
	}
	for _, rec := range strings.Split(string(b), "\x00") {
		meta, p, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if ok && len(f) == 3 && f[1] == "blob" {
			out[p] = f[2]
		}
	}
	return nil
}

// worktreeBlobs hashes working-tree files as `git hash-object -- path`
// does (same clean filters), all in one process.
func worktreeBlobs(ctx context.Context, repo string, paths []string, out map[string]string) error {
	// A leading double quote tells --stdin-paths to unquote the name.
	input := "./" + strings.Join(paths, "\n./") + "\n"
	b, err := gitx.Run(ctx, repo, []byte(input), "hash-object", "--stdin-paths")
	if err != nil {
		return err
	}
	ids := strings.Fields(string(b))
	if len(ids) != len(paths) {
		return fmt.Errorf("hash-object: %d ids for %d paths", len(ids), len(paths))
	}
	for i, p := range paths {
		out[p] = ids[i]
	}
	return nil
}

// blobOf is the blob id of path at ref, or of the working-tree file
// (regular files inside the workspace only).
func blobOf(ctx context.Context, ws workspace.Workspace, repo, ref, path string) (string, error) {
	if err := checkRelPath(path); err != nil {
		return "", err
	}
	if ref != "" {
		sha, err := commitOfBranchOrRef(ctx, repo, ref)
		if err != nil {
			return "", err
		}
		// As in viewedNow, a tree or gitlink cannot be marked as a file.
		blobs := map[string]string{}
		if err := treeBlobs(ctx, repo, sha, []string{path}, blobs); err != nil {
			return "", err
		}
		if id, ok := blobs[path]; ok {
			return id, nil
		}
		return "", os.ErrNotExist
	}
	full := filepath.Join(repo, path)
	if _, err := ws.Resolve(full); err != nil {
		return "", err
	}
	info, err := os.Lstat(full)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", invalid("不是普通文件")
	}
	return gitLine(ctx, repo, "hash-object", "--", path)
}

// MROpened is the result of opening an MR for review.
type MROpened struct {
	Ref       MRRef           `json:"ref"`
	Info      MRInfo          `json:"info"`
	Raw       json.RawMessage `json:"raw"` // the backend's MR as it printed it
	Identity  string          `json:"identity,omitempty"`
	Repo      string          `json:"repo"` // local checkout, "" when none matches
	Remote    string          `json:"remote,omitempty"`
	Spec      *Spec           `json:"spec,omitempty"` // kind mr, for /api/review/files
	NeedFetch bool            `json:"needFetch"`
	Fetched   bool            `json:"fetched"`
}

// errMRMoved refuses to publish on an outdated MR view.
var errMRMoved = errors.New("MR 已更新（head 变了），请刷新后再发布")

// openMR reads the MR, finds its local checkout among the workspace's
// repositories (or checks the given one) and, only when fetch is set,
// fetches the source and target branches into remote-tracking refs.
func (s *Service) openMR(ctx context.Context, ws workspace.Workspace, ref MRRef, repo string, fetch bool) (MROpened, error) {
	b, err := s.mr()
	if err != nil {
		return MROpened{}, err
	}
	// Opening an MR is an explicit user action: read the current head even if
	// a read cache has a snapshot from a moment ago.
	res, err := readMR(ctx, b, ref, MRReadGet, true)
	if err != nil {
		return MROpened{}, err
	}
	raw, info := res.Raw, res.Info
	out := MROpened{Ref: ref, Raw: raw, Info: info, Identity: res.Identity}
	var candidates []string
	if repo != "" {
		top, err := repoIn(ws, repo)
		if err != nil {
			return out, err
		}
		candidates = []string{top}
	} else {
		candidates = wsRepos(ws)
	}
	best, bestScore := "", -1
	for _, top := range candidates {
		remote := mrRemote(ctx, top, ref)
		if remote == "" {
			continue
		}
		score := 0
		if b := currentBranch(ctx, top); b != "" && b == out.Info.SourceBranch {
			score = 2
		} else if filepath.Base(top) == "main" {
			score = 1
		}
		if score > bestScore {
			best, bestScore, out.Remote = top, score, remote
		}
	}
	if best == "" {
		if repo != "" {
			return out, invalid("%s 的 git remote 不是 %s", repo, ref.Repo)
		}
		return out, nil // no local checkout: the view shows the MR without a diff
	}
	out.Repo = best
	if fetch {
		if err := fetchMR(ctx, best, out.Remote, out.Info); err != nil {
			return out, err
		}
		out.Fetched = true
	}
	head, base := out.Info.HeadCommit, out.Info.BaseCommit
	if base == "" && out.Info.TargetBranch != "" {
		base = "refs/remotes/" + out.Remote + "/" + out.Info.TargetBranch
	}
	if !ValidRef(head) || !ValidRef(base) || !hasCommit(ctx, best, head) || !hasCommit(ctx, best, base) {
		out.NeedFetch = true
		return out, nil
	}
	out.Spec = &Spec{Kind: KindMR, Base: base, Head: head}
	return out, nil
}

// mrRemote is the name of the repository's remote that is the MR's.
func mrRemote(ctx context.Context, top string, ref MRRef) string {
	b, err := git(ctx, top, "config", "--get-regexp", `^remote\..*\.url$`)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		key, u, ok := strings.Cut(line, " ")
		if !ok || !matchesMR(u, ref) {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(key, "remote."), ".url")
		if ValidRef(name) && !strings.Contains(name, "/") {
			return name
		}
	}
	return ""
}

// fetchMR runs git fetch --no-tags -- <remote> +refs/heads/<b>:refs/remotes/<remote>/<b>:
// it only updates remote-tracking refs for the MR branches, never the working
// tree or the index, and prevents same-named remote tags from shadowing branches.
func fetchMR(ctx context.Context, top, remote string, info MRInfo) error {
	args := []string{"fetch", "--no-tags", "--", remote}
	seen := make(map[string]bool, 2)
	for _, b := range []string{info.SourceBranch, info.TargetBranch} {
		if b == "" || seen[b] {
			continue
		}
		seen[b] = true
		if !gitx.ValidBranch(b) {
			return invalid("MR 分支名 %q 不合法", b)
		}
		args = append(args, fmt.Sprintf("+refs/heads/%s:refs/remotes/%s/%s", b, remote, b))
	}
	if len(args) == 4 {
		return invalid("MR 信息里没有分支，无法拉取")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if _, err := git(ctx, top, args...); err != nil {
		return invalid("拉取 MR 提交失败：%v", err)
	}
	return nil
}

// checkMRHead refuses when the MR head is no longer head. This is a write
// guard, so it always asks the backend for the current remote state; it
// returns the MR as just read.
func (s *Service) checkMRHead(ctx context.Context, ref MRRef, head string) (MRInfo, error) {
	b, err := s.mr()
	if err != nil {
		return MRInfo{}, err
	}
	res, err := readMR(ctx, b, ref, MRReadGet, true)
	if err != nil {
		return MRInfo{}, err
	}
	cur := res.Info.HeadCommit
	if cur == "" {
		return res.Info, invalid("无法确认 MR 的 head 提交，拒绝发布")
	}
	if head == "" || cur != head {
		return res.Info, errMRMoved
	}
	return res.Info, nil
}

type mrCommitKey struct {
	repo string
	ref  string
}

type mrRepoBounds struct {
	head  string
	start string
}

type mrCheckCache struct {
	commits map[mrCommitKey]string
	bounds  map[string]mrRepoBounds
}

func (c *mrCheckCache) commitOf(ctx context.Context, repo, ref string) (string, error) {
	if c != nil {
		if sha, ok := c.commits[mrCommitKey{repo, ref}]; ok {
			return sha, nil
		}
	}
	sha, err := commitOfBranchOrRef(ctx, repo, ref)
	if err != nil {
		return "", err
	}
	if c != nil {
		if c.commits == nil {
			c.commits = map[mrCommitKey]string{}
		}
		c.commits[mrCommitKey{repo, ref}] = sha
	}
	return sha, nil
}

// checkNoteOnMR refuses a note that was not written on this MR's current
// diff (RV-14): it must belong to the MR and sit on the version whose line
// numbers the MR uses, the head for the new side and the merge base the MR
// diff starts from for the old side. Lines of any other version (the
// working tree, an older head) would land on other lines of the MR. It
// returns the note's position pinned to those two versions (RP-2).
func checkNoteOnMR(ctx context.Context, n Note, ref MRRef, info MRInfo) (Position, error) {
	return checkNoteOnMRCached(ctx, n, ref, info, nil)
}

func checkNoteOnMRCached(ctx context.Context, n Note, ref MRRef, info MRInfo, cache *mrCheckCache) (Position, error) {
	where := noteWhere(n)
	if n.MR == nil || n.MR.URL != ref.URL {
		return Position{}, invalid("评论 %s 不是在这个 MR 上写的，不能发布到 MR", where)
	}
	if n.Ref == "" {
		return Position{}, invalid("评论 %s 写在工作区上，不是 MR 的版本，行号对不上，不能发布到 MR", where)
	}
	got, err := cache.commitOf(ctx, n.Repo, n.Ref)
	if err != nil {
		return Position{}, invalid("评论 %s 所在的版本 %s 在本地找不到，不能发布到 MR", where, short(n.Ref))
	}
	var head, start string
	if cache != nil {
		if b, ok := cache.bounds[n.Repo]; ok {
			head, start = b.head, b.start
		}
	}
	if head == "" {
		head, err = cache.commitOf(ctx, n.Repo, info.HeadCommit)
		if err != nil {
			return Position{}, invalid("本地没有 MR 当前的 head %s，评论 %s 不能发布，请先拉取 MR 提交", short(info.HeadCommit), where)
		}
		base := info.BaseCommit
		if base == "" {
			remote := mrRemote(ctx, n.Repo, ref)
			if remote == "" || info.TargetBranch == "" {
				return Position{}, invalid("无法确认 MR 的 base 版本，评论 %s 不能发布", where)
			}
			base = "refs/remotes/" + remote + "/" + info.TargetBranch
		}
		sha, err := cache.commitOf(ctx, n.Repo, base)
		if err != nil {
			return Position{}, invalid("本地没有 MR 的 base 版本，评论 %s 不能发布，请先拉取 MR 提交", where)
		}
		start, err = mergeBase(ctx, n.Repo, sha, head)
		if err != nil {
			return Position{}, invalid("无法确认 MR 的 base 版本，评论 %s 不能发布", where)
		}
		if cache != nil {
			if cache.bounds == nil {
				cache.bounds = map[string]mrRepoBounds{}
			}
			cache.bounds[n.Repo] = mrRepoBounds{head: head, start: start}
		}
	}
	want, side := head, "head"
	if n.Side == SideOld {
		want, side = start, "base"
	}
	if got != want {
		return Position{}, invalid("评论 %s 写在 %s 上，不是 MR 现在的 %s %s，行号对不上，不能发布到 MR", where, short(got), side, short(want))
	}
	in := Inline{Path: n.Path, Side: n.Side, StartLine: n.StartLine, EndLine: n.EndLine}
	return Position{Inline: in, OldCommit: start, NewCommit: head}, nil
}

// noteWhere names a note in messages: path:start[-end].
func noteWhere(n Note) string {
	where := n.Path + ":" + strconv.Itoa(n.StartLine)
	if n.EndLine != n.StartLine {
		where += "-" + strconv.Itoa(n.EndLine)
	}
	return where
}

// runWorkspace resolves the workspace bound to an Agent run. A missing or
// unreadable manifest or workspace fails closed rather than falling through
// to unrelated workspaces.
func (s *Service) runWorkspace(run string) (workspace.Workspace, bool, error) {
	if run == "" {
		return workspace.Workspace{}, false, nil
	}
	m, err := store.Manifest(run)
	if err != nil {
		return workspace.Workspace{}, false, fmt.Errorf("无法读取 Agent（%s）的工作区绑定：%w", run, err)
	}
	if m.WorkspaceID == "" {
		return workspace.Workspace{}, false, nil
	}
	ws, err := s.WS.Get(m.WorkspaceID)
	if err != nil {
		return workspace.Workspace{}, false, fmt.Errorf("无法读取 Agent 所属的 Argo 工作区：%w", err)
	}
	return ws, true, nil
}

// callerWorkspaces resolves the workspaces a control caller is allowed to
// access. Plain user callers return (nil, false, nil); Agent callers return a
// non-empty allowed workspace list with bound=true, or fail closed.
func (s *Service) callerWorkspaces(ctx context.Context, req control.Request) ([]workspace.Workspace, bool, error) {
	if s.CallerWorkspaces != nil {
		ids, bound, err := s.CallerWorkspaces(ctx, req)
		if err != nil {
			return nil, true, err
		}
		if !bound {
			return nil, false, nil
		}
		if len(ids) == 0 {
			return nil, true, &control.Error{Msg: "Agent 调用方没有可信的工作区绑定", Code: control.CodeFailed}
		}
		out := make([]workspace.Workspace, 0, len(ids))
		seen := make(map[string]bool, len(ids))
		for _, id := range ids {
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			ws, err := s.WS.Get(id)
			if err != nil {
				return nil, true, fmt.Errorf("无法读取 Agent 所属的 Argo 工作区：%w", err)
			}
			out = append(out, ws)
		}
		if len(out) == 0 {
			return nil, true, &control.Error{Msg: "Agent 调用方没有可信的工作区绑定", Code: control.CodeFailed}
		}
		return out, true, nil
	}
	scopeRun := firstNonEmpty(req.Run, req.TaskRun)
	if scopeRun != "" {
		ws, bound, err := s.runWorkspace(scopeRun)
		if err != nil {
			return nil, true, err
		}
		if bound {
			return []workspace.Workspace{ws}, true, nil
		}
		if req.Agent {
			return nil, true, &control.Error{Msg: "Agent 调用方没有可信的工作区绑定", Code: control.CodeFailed}
		}
		return nil, false, nil
	}
	if req.Agent || req.Task != "" {
		return nil, true, &control.Error{Msg: "Agent 调用方没有可信的工作区绑定", Code: control.CodeFailed}
	}
	return nil, false, nil
}

// findWorkspaceForRequest picks the workspace and repository top level for a
// control request, confining bound callers to their verified workspaces.
func (s *Service) findWorkspaceForRequest(ctx context.Context, req control.Request, path string) (workspace.Workspace, string, error) {
	allowed, bound, err := s.callerWorkspaces(ctx, req)
	if err != nil {
		return workspace.Workspace{}, "", asControlFailed(err)
	}
	if bound {
		for _, ws := range allowed {
			if top, err := repoIn(ws, path); err == nil {
				return ws, top, nil
			}
		}
		return workspace.Workspace{}, "", usage("该路径不在 Agent 所属的 Argo 工作区内：" + path)
	}
	list, err := s.WS.List()
	if err != nil {
		return workspace.Workspace{}, "", asControlFailed(err)
	}
	for _, ws := range list {
		if top, err := repoIn(ws, path); err == nil {
			return ws, top, nil
		}
	}
	return workspace.Workspace{}, "", usage("该路径不在任何 Argo 工作区内：" + path)
}

// findWorkspace picks the workspace for an agent CLI call: the run's own
// workspace when it has one, else the first one containing path. The
// repository must lie inside it.
func (s *Service) findWorkspace(run, path string) (workspace.Workspace, string, error) {
	ws, bound, err := s.runWorkspace(run)
	if err != nil {
		return workspace.Workspace{}, "", err
	}
	if bound {
		top, err := repoIn(ws, path)
		if err != nil {
			return ws, "", errors.New("该路径不在 Agent 所属的 Argo 工作区内：" + path)
		}
		return ws, top, nil
	}
	list, err := s.WS.List()
	if err != nil {
		return workspace.Workspace{}, "", err
	}
	for _, ws := range list {
		if top, err := repoIn(ws, path); err == nil {
			return ws, top, nil
		}
	}
	return workspace.Workspace{}, "", errors.New("该路径不在任何 Argo 工作区内：" + path)
}

// cliName is the CLI an Agent run uses, for the author label.
func cliName(run string) string {
	if run == "" {
		return ""
	}
	m, err := store.Manifest(run)
	if err != nil {
		return ""
	}
	if m.Profile.Name != "" {
		return m.Profile.Name
	}
	return filepath.Base(m.Profile.Command)
}

// startReadonlyTask starts the read-only answer of a review question
// (「新开只读解答」): autonomy readonly (api.md v1.23), not full.
func startReadonlyTask(cli, name, workdir, prompt, executable string) (providers.TaskMeta, error) {
	return providers.StartTaskSpec(providers.TaskSpec{CLI: cli, Name: name, Workdir: workdir, Prompt: prompt, Autonomy: providers.AutonomyReadonly}, executable)
}

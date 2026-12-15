package ptyd

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"loom/internal/herdrcore"
	"loom/internal/paths"
	"loom/internal/procid"
)

const (
	hcAttachHistoryLines   = 5000
	hcInputChunkBytes      = 2048
	hcPlainInputChunkBytes = 64 << 10
	hcCreditBatchBytes     = 16 << 10
	hcUnreadHighWater      = 1024
	hcInputWaitMin         = 2 * time.Millisecond
	hcInputWaitMax         = 50 * time.Millisecond
	maxSelfDocVersions     = 64
)

var (
	unreadSlaveInput    = unreadSlaveInputByPID
	hcInputStallTimeout = 8 * time.Second
)

var (
	ownedSocketRefsMu sync.Mutex
	ownedSocketRefs   = map[string]int{}
)

func retainOwnedSocket(sock string) {
	if sock == "" {
		return
	}
	ownedSocketRefsMu.Lock()
	ownedSocketRefs[sock]++
	ownedSocketRefsMu.Unlock()
}

func releaseOwnedSocket(sock string) bool {
	if sock == "" {
		return false
	}
	ownedSocketRefsMu.Lock()
	defer ownedSocketRefsMu.Unlock()
	n := ownedSocketRefs[sock]
	if n <= 1 {
		delete(ownedSocketRefs, sock)
		return true
	}
	ownedSocketRefs[sock] = n - 1
	return false
}

func randomInstanceID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

func canonicalSocketTarget(socket string) string {
	clean := filepath.Clean(socket)
	if target, err := os.Readlink(clean); err == nil && target != "" {
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(clean), target)
		}
		clean = filepath.Clean(target)
	}
	parent := paths.Canonical(filepath.Dir(clean))
	return filepath.Join(parent, filepath.Base(clean))
}

func instanceIDForSocket(socket string) string {
	canon := canonicalSocketTarget(socket)
	sum := sha256.Sum256([]byte(canon))
	return hex.EncodeToString(sum[:8])
}

type hcBackend struct {
	instanceID string

	mu        sync.Mutex
	server    *Server
	sockPath  string
	owned     bool
	resolved  bool
	fc        *herdrcore.FramedClient
	closed    bool
	closeOnce sync.Once
	retained  bool

	docMu           sync.Mutex
	selfDocVersions map[uint64]struct{}
	selfDocOrder    []uint64
	lastDocTitle    map[string]string
	titleSyncing    map[string]int
	titleSyncMinVer map[string]uint64

	docWatchOnce   sync.Once
	docWatchCancel context.CancelFunc
	docWatchWG     sync.WaitGroup

	syncMu           sync.Mutex
	lastExternalSync time.Time
	probeClient      *herdrcore.Client
	probeSock        string
	probeOwned       bool
}

func newHCBackend(instanceID string) *hcBackend {
	if instanceID == "" {
		instanceID = randomInstanceID()
	}
	return &hcBackend{instanceID: instanceID}
}

func (b *hcBackend) BindServer(s *Server) {
	b.mu.Lock()
	b.server = s
	b.mu.Unlock()
}

func (b *hcBackend) setInstanceID(id string) {
	b.mu.Lock()
	b.instanceID = id
	b.mu.Unlock()
}

func (b *hcBackend) noteSelfDocVersion(ver uint64, addr string) {
	if ver == 0 {
		return
	}
	b.docMu.Lock()
	defer b.docMu.Unlock()
	if addr != "" {
		if b.titleSyncMinVer == nil {
			b.titleSyncMinVer = map[string]uint64{}
		}
		if ver > b.titleSyncMinVer[addr] {
			b.titleSyncMinVer[addr] = ver
		}
	}
	if b.selfDocVersions == nil {
		b.selfDocVersions = make(map[uint64]struct{}, maxSelfDocVersions)
	}
	if _, exists := b.selfDocVersions[ver]; exists {
		return
	}
	if len(b.selfDocOrder) >= maxSelfDocVersions {
		old := b.selfDocOrder[0]
		b.selfDocOrder = b.selfDocOrder[1:]
		delete(b.selfDocVersions, old)
	}
	b.selfDocVersions[ver] = struct{}{}
	b.selfDocOrder = append(b.selfDocOrder, ver)
}

func (b *hcBackend) isSelfDocVersion(ver uint64) bool {
	if ver == 0 {
		return false
	}
	b.docMu.Lock()
	_, ok := b.selfDocVersions[ver]
	b.docMu.Unlock()
	return ok
}

func (b *hcBackend) beginTitleSync(addr, title string) {
	if addr == "" {
		return
	}
	b.docMu.Lock()
	if b.lastDocTitle == nil {
		b.lastDocTitle = map[string]string{}
	}
	if b.titleSyncing == nil {
		b.titleSyncing = map[string]int{}
	}
	b.lastDocTitle[addr] = title
	b.titleSyncing[addr]++
	b.docMu.Unlock()
}

func (b *hcBackend) endTitleSync(addr string) {
	if addr == "" {
		return
	}
	b.docMu.Lock()
	if b.titleSyncing[addr] <= 1 {
		delete(b.titleSyncing, addr)
	} else {
		b.titleSyncing[addr]--
	}
	b.docMu.Unlock()
}

type recordingLayoutClient struct {
	b      *hcBackend
	client herdrcore.LayoutClient
	addr   string
}

func (r recordingLayoutClient) DocGet(ctx context.Context, name string) (*herdrcore.DocGetResult, error) {
	return r.client.DocGet(ctx, name)
}

func (r recordingLayoutClient) DocSet(ctx context.Context, name string, value any, version uint64) (*herdrcore.DocSetResult, error) {
	res, err := r.client.DocSet(ctx, name, value, version)
	if err == nil && res != nil && r.b != nil {
		r.b.noteSelfDocVersion(res.Version, r.addr)
	}
	return res, err
}

func (r recordingLayoutClient) TerminalLabel(ctx context.Context, terminal string, labels map[string]string) (*herdrcore.Terminal, error) {
	return r.client.TerminalLabel(ctx, terminal, labels)
}

type recordingLayoutListClient struct {
	recordingLayoutClient
	list herdrcore.LayoutListClient
}

func (r recordingLayoutListClient) TerminalList(ctx context.Context, params herdrcore.ListParams) (*herdrcore.ListResult, error) {
	return r.list.TerminalList(ctx, params)
}

func (b *hcBackend) layoutClient(cl herdrcore.LayoutClient) herdrcore.LayoutClient {
	return recordingLayoutClient{b: b, client: cl}
}

func (b *hcBackend) layoutClientForAddr(cl herdrcore.LayoutClient, addr string) herdrcore.LayoutClient {
	return recordingLayoutClient{b: b, client: cl, addr: addr}
}

func (b *hcBackend) layoutListClient(cl herdrcore.LayoutListClient) herdrcore.LayoutListClient {
	return recordingLayoutListClient{
		recordingLayoutClient: recordingLayoutClient{b: b, client: cl},
		list:                  cl,
	}
}

func (b *hcBackend) startDocWatchLocked(fc *herdrcore.FramedClient) {
	if fc == nil || b.closed {
		return
	}
	b.docWatchOnce.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		b.docWatchCancel = cancel
		b.docWatchWG.Add(1)
		go func() {
			defer b.docWatchWG.Done()
			b.watchHerdrAppDoc(ctx, fc)
		}()
	})
}

func (b *hcBackend) stopDocWatch() {
	b.mu.Lock()
	cancel := b.docWatchCancel
	b.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	b.docWatchWG.Wait()
}

func resetTimer(t **time.Timer, d time.Duration) *time.Timer {
	if *t == nil {
		*t = time.NewTimer(d)
		return *t
	}
	if !(*t).Stop() {
		select {
		case <-(*t).C:
		default:
		}
	}
	(*t).Reset(d)
	return *t
}

func (b *hcBackend) watchHerdrAppDoc(ctx context.Context, fc *herdrcore.FramedClient) {
	seeded := false
	backoff := 200 * time.Millisecond
	var backoffTimer *time.Timer
	defer func() {
		if backoffTimer != nil {
			backoffTimer.Stop()
		}
	}()
	for {
		if ctx.Err() != nil {
			return
		}
		sub, err := fc.Subscribe(ctx, herdrcore.SubscribeParams{
			Docs: []string{herdrcore.HerdrAppDocName},
		})
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-resetTimer(&backoffTimer, backoff).C:
			}
			if backoff < 2*time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = 200 * time.Millisecond
		if !seeded {
			b.applyHerdrAppDocTitles(ctx, fc, true)
			seeded = true
		} else {
			b.applyHerdrAppDocTitles(ctx, fc, false)
		}
		for {
			ev, err := sub.Next(ctx)
			if err != nil {
				_ = sub.Close()
				b.docMu.Lock()
				b.titleSyncMinVer = nil
				b.docMu.Unlock()
				break
			}
			switch ev.Type {
			case "doc":
				var d struct {
					Name    string `json:"name"`
					Version uint64 `json:"version"`
				}
				if json.Unmarshal(ev.Data, &d) == nil && d.Name == herdrcore.HerdrAppDocName {
					if b.isSelfDocVersion(d.Version) {
						continue
					}
					b.applyHerdrAppDocTitles(ctx, fc, false)
				}
			case "missed":
				b.applyHerdrAppDocTitles(ctx, fc, false)
			}
		}
	}
}

func (b *hcBackend) applyHerdrAppDocTitles(ctx context.Context, fc *herdrcore.FramedClient, seedOnly bool) {
	gctx, gcancel := context.WithTimeout(ctx, 2*time.Second)
	doc, err := fc.DocGet(gctx, herdrcore.HerdrAppDocName)
	gcancel()
	if err != nil || doc == nil {
		return
	}
	if !seedOnly && b.isSelfDocVersion(doc.Version) {
		return
	}
	titles := herdrcore.ExtractHerdrAppTabTitles(doc.Value)
	if titles == nil {
		return
	}

	type titleChange struct {
		addr  string
		title string
	}
	var changes []titleChange

	b.docMu.Lock()
	if b.lastDocTitle == nil {
		b.lastDocTitle = map[string]string{}
	}
	for addr, title := range titles {
		if b.titleSyncing[addr] > 0 {
			continue
		}
		if minVer := b.titleSyncMinVer[addr]; minVer > 0 {
			if doc.Version < minVer {
				continue
			}
			delete(b.titleSyncMinVer, addr)
		}
		prev, seen := b.lastDocTitle[addr]
		b.lastDocTitle[addr] = title
		if !seedOnly && (!seen || prev != title) {
			changes = append(changes, titleChange{addr: addr, title: title})
		}
	}
	for addr := range b.lastDocTitle {
		if _, ok := titles[addr]; !ok && b.titleSyncing[addr] == 0 {
			delete(b.lastDocTitle, addr)
			delete(b.titleSyncMinVer, addr)
		}
	}
	b.docMu.Unlock()

	if seedOnly || len(changes) == 0 {
		return
	}

	b.mu.Lock()
	s := b.server
	b.mu.Unlock()
	if s == nil {
		return
	}

	for _, ch := range changes {
		s.mu.Lock()
		var target *terminal
		if !s.closed {
			for _, t := range s.terms {
				if !t.removing && t.meta.HCAddr == ch.addr {
					target = t
					break
				}
			}
		}
		s.mu.Unlock()
		if target == nil {
			continue
		}
		title := cleanTitle(ch.title)
		emit := true
		target.mu.Lock()
		isAgent := len(target.meta.Agent) > 0
		if !isAgent {
			if (title == "" && !target.pinned) || (title != "" && target.pinned && target.meta.Title == title) {
				emit = false
			} else {
				target.meta.Title, target.pinned = title, title != ""
				if title == "" {
					target.meta.Title = target.autoTitle
				}
				resolved := target.meta.Title
				target.titleSig = titleSignature(resolved)
				target.queueLocked(Event{Type: "title", Title: resolved})
			}
		}
		termID := target.meta.ID
		target.mu.Unlock()
		if emit {
			// Emit with Source="herdr-app" so server updates managed runs or broadcasts
			// plain/external titles without echoing back to DocSet.
			s.publish(Event{Type: "title", ID: termID, Title: title, Source: herdrcore.HerdrAppDocName})
		}
	}
}

func (b *hcBackend) resolveSocketLocked() (string, bool, error) {
	if b.resolved {
		return b.sockPath, b.owned, nil
	}
	sock, owned, err := herdrcore.ResolveSocket()
	if err != nil {
		return "", false, err
	}
	b.sockPath = sock
	b.owned = owned
	b.resolved = true
	if owned && !b.retained {
		retainOwnedSocket(sock)
		b.retained = true
	}
	return sock, owned, nil
}

func (b *hcBackend) ensureFramedClient() (*herdrcore.FramedClient, string, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, "", false, errors.New("ptyd is shutting down")
	}
	sock, owned, err := b.resolveSocketLocked()
	if err != nil {
		return nil, "", false, err
	}
	if b.fc != nil {
		return b.fc, sock, owned, nil
	}
	ownedCopy := owned
	fc, err := herdrcore.NewFramedClient(herdrcore.ClientOptions{
		Socket:    sock,
		Owned:     &ownedCopy,
		AutoStart: true,
	})
	if err != nil {
		return nil, "", false, err
	}
	b.fc = fc
	b.startDocWatchLocked(fc)
	return fc, sock, owned, nil
}

func buildHCChildEnv(entries []string) map[string]string {
	out := make(map[string]string, len(entries))
	for _, kv := range entries {
		key, val, ok := strings.Cut(kv, "=")
		if !ok || key == "" {
			continue
		}
		upper := strings.ToUpper(key)
		if upper == "NO_COLOR" ||
			strings.HasPrefix(upper, "HERDR_") ||
			strings.HasPrefix(upper, "ORCA_") ||
			strings.HasPrefix(upper, "HC_") {
			continue
		}
		out[key] = val
	}
	return out
}

func buildHCLabels(instanceID string, spec sessionStartSpec) map[string]string {
	labels := map[string]string{
		"argo.owned":    "1",
		"argo.instance": instanceID,
		"argo.id":       spec.ID,
	}
	if spec.WS != "" {
		labels["argo.ws"] = spec.WS
	}
	if spec.Context != "" {
		labels["argo.context"] = spec.Context
	}
	if len(spec.Agent) > 0 {
		var ag struct {
			Run    string `json:"run"`
			Launch string `json:"launch"`
		}
		if json.Unmarshal(spec.Agent, &ag) == nil {
			if ag.Run != "" {
				labels["argo.run"] = ag.Run
			}
			if ag.Launch != "" {
				labels["argo.launch"] = ag.Launch
			}
		}
	}
	return labels
}

func mapHCStartError(err error, cwd, origArgv0 string) error {
	if info, stErr := os.Stat(cwd); stErr != nil || !info.IsDir() {
		return fmt.Errorf("cwd %s is not a directory", cwd)
	}
	var hcErr *herdrcore.Error
	if errors.As(err, &hcErr) && hcErr.Kind == "spawn_failed" {
		lower := strings.ToLower(hcErr.Message)
		switch {
		case strings.Contains(lower, "permission denied") || strings.Contains(lower, "os error 13"):
			return fmt.Errorf("fork/exec %s: permission denied", origArgv0)
		case strings.Contains(lower, "not a directory") || strings.Contains(lower, "os error 20"):
			return fmt.Errorf("chdir %s: not a directory", cwd)
		case strings.Contains(lower, "no such file or directory") || strings.Contains(lower, "os error 2"):
			if strings.ContainsRune(origArgv0, filepath.Separator) {
				return fmt.Errorf("fork/exec %s: no such file or directory", origArgv0)
			}
			return fmt.Errorf("exec: %q: executable file not found in $PATH", origArgv0)
		}
	}
	return err
}

func exitCodeFromCloseInfo(info *herdrcore.CloseInfo) (int, bool) {
	if info == nil {
		return 0, false
	}
	if info.Signal != nil && *info.Signal > 0 {
		return 128 + *info.Signal, true
	}
	if info.ExitCode != nil {
		return *info.ExitCode, true
	}
	return 0, false
}

func exitCodeFromHCTerminal(t *herdrcore.Terminal) int {
	if t == nil {
		return 0
	}
	if t.Signal != nil && *t.Signal > 0 {
		return 128 + *t.Signal
	}
	if t.ExitCode != nil {
		return *t.ExitCode
	}
	return 0
}

func precheckSpawnCommand(spec sessionStartSpec) error {
	if len(spec.Command) == 0 {
		return nil
	}
	prog := spec.Command[0]
	if !strings.ContainsRune(prog, filepath.Separator) {
		// resolveExecInEnv in server.go already searched spec.Env's PATH; if prog
		// is still bare, it was not found in PATH.
		return fmt.Errorf("exec: %q: executable file not found in $PATH", spec.OrigArgv0)
	}
	target := prog
	if !filepath.IsAbs(target) && spec.CWD != "" {
		target = filepath.Join(spec.CWD, target)
	}
	st, err := os.Stat(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("fork/exec %s: no such file or directory", spec.OrigArgv0)
		}
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("fork/exec %s: permission denied", spec.OrigArgv0)
		}
		return nil
	}
	if st.IsDir() || unix.Access(target, unix.X_OK) != nil {
		return fmt.Errorf("fork/exec %s: permission denied", spec.OrigArgv0)
	}
	return nil
}

func (b *hcBackend) Start(spec sessionStartSpec) (ptySession, error) {
	if err := precheckSpawnCommand(spec); err != nil {
		return nil, err
	}
	fc, _, _, err := b.ensureFramedClient()
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	instanceID := b.instanceID
	b.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	// Create a one-shot FIFO startup gate so terminal.attach connects BEFORE
	// the child process executes its first instruction and emits OSC/ANSI output.
	// Pre-opening with O_RDWR|O_NONBLOCK holds an open writer fd on the FIFO
	// inode before TerminalRun, so /bin/sh can never block on fifo_open().
	// `exec "$@"` preserves the exact PID, start token, PGID, SID, and TTY.
	runArgv := spec.Command
	var gateDir string
	var gateFile *os.File
	if d, gerr := os.MkdirTemp("", "ahc-gate-"); gerr == nil {
		f := filepath.Join(d, "go")
		if unix.Mkfifo(f, 0600) == nil {
			if gf, oerr := os.OpenFile(f, syscall.O_RDWR|syscall.O_NONBLOCK, 0); oerr == nil {
				gateDir = d
				gateFile = gf
				runArgv = append([]string{
					"/bin/sh", "-c",
					`f=$1; shift; { IFS= read -r _ < "$f"; } 2>/dev/null || true; exec "$@"`,
					"sh", f,
				}, spec.Command...)
			} else {
				_ = os.RemoveAll(d)
			}
		} else {
			_ = os.RemoveAll(d)
		}
	}
	var gateOnce sync.Once
	releaseGate := func() {
		gateOnce.Do(func() {
			if gateFile == nil && gateDir == "" {
				return
			}
			gf, dir := gateFile, gateDir
			gateFile, gateDir = nil, ""
			if gf != nil {
				_, _ = gf.Write([]byte("\n"))
			}
			// Unlink the FIFO path before closing gf so /bin/sh cannot race into
			// opening the FIFO with zero writers left.
			if dir != "" {
				_ = os.RemoveAll(dir)
			}
			if gf != nil {
				_ = gf.Close()
			}
		})
	}
	holdGate := false
	defer func() {
		if !holdGate {
			releaseGate()
		}
	}()

	hcTerm, err := fc.TerminalRun(ctx, herdrcore.RunParams{
		Argv:     runArgv,
		Cwd:      spec.CWD,
		Env:      buildHCChildEnv(spec.Env),
		Labels:   buildHCLabels(instanceID, spec),
		Keep:     false,
		NoParent: true,
		NoNotify: true,
		Rm:       false,
		Size: &herdrcore.InitialSize{
			Cols: uint16(spec.Cols),
			Rows: uint16(spec.Rows),
		},
	})
	if err != nil {
		return nil, mapHCStartError(err, spec.CWD, spec.OrigArgv0)
	}

	sess, err := b.attachSession(ctx, fc, hcTerm, spec.Cols, spec.Rows, false)
	if err != nil {
		return nil, err
	}
	if spec.HoldStartGate {
		sess.releaseGate = releaseGate
		holdGate = true
	} else {
		releaseGate()
	}

	// Best-effort Herdr App / Persona placement sync in background (non-fatal)
	// so terminal.attach happens immediately after terminal.run without latency.
	// Never pass opaque spec.WS (16-hex workspace ID) as space name; use spec.WSName.
	addr := hcTerm.Address
	cwd, wsName, title := spec.CWD, strings.TrimSpace(spec.WSName), spec.Title
	sess.SetWSName(wsName)
	b.beginTitleSync(addr, strings.TrimSpace(title))
	placementDone := make(chan struct{})
	sess.placementDone = placementDone
	go func() {
		defer func() {
			b.endTitleSync(addr)
			close(placementDone)
		}()
		placeCtx, placeCancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer placeCancel()
		_ = herdrcore.SyncHerdrAppPlacement(placeCtx, b.layoutClientForAddr(fc, addr), cwd, wsName, title, addr)
	}()

	return sess, nil
}

func (b *hcBackend) attachSession(
	ctx context.Context,
	fc *herdrcore.FramedClient,
	hcTerm *herdrcore.Terminal,
	cols, rows int,
	resumed bool,
) (*hcSession, error) {
	var pid int
	if hcTerm.PID != nil {
		pid = *hcTerm.PID
	}
	startToken := ""
	if pid > 0 {
		startToken = procid.Start(pid)
	}
	sessCtx, sessCancel := context.WithCancel(context.Background())
	sess := &hcSession{
		backend:    b,
		fc:         fc,
		addr:       hcTerm.Address,
		pid:        pid,
		startToken: startToken,
		cols:       cols,
		rows:       rows,
		fresh:      !resumed,
		firstFrame: true,
		ctx:        sessCtx,
		cancel:     sessCancel,
		exitDone:   make(chan struct{}),
		flushWake:  make(chan struct{}, 1),
	}

	att, err := fc.Attach(ctx, herdrcore.AttachParams{
		Terminal:            hcTerm.Address,
		Cols:                uint16(cols),
		Rows:                uint16(rows),
		History:             hcAttachHistoryLines,
		Observe:             false,
		ResizeNotifications: true,
		Resumed:             resumed,
		ManualCredit:        true,
	})
	if err != nil {
		if herdrcore.IsKind(err, "finished") || herdrcore.IsKind(err, "not_found") {
			// Fast-exit race: command finished before terminal.attach executed.
			got, gerr := fc.TerminalGet(ctx, hcTerm.Address)
			if gerr != nil || got == nil {
				got = hcTerm
			}
			if got.PID != nil && *got.PID > 0 && sess.pid == 0 {
				sess.pid = *got.PID
				sess.startToken = procid.Start(sess.pid)
			}
			var synth []byte
			if got.Title != "" {
				synth = append(synth, ("\x1b]0;" + got.Title + "\x07")...)
			}
			if readRes, rerr := fc.TerminalRead(ctx, hcTerm.Address, hcAttachHistoryLines); rerr == nil && readRes != nil && readRes.Text != "" {
				text := strings.ReplaceAll(readRes.Text, "\n", "\r\n")
				if !strings.HasSuffix(text, "\r\n") {
					text += "\r\n"
				}
				synth = append(synth, text...)
			}
			sess.readBuf = synth
			sess.sawOutput = len(synth) > 0
			sess.recordExitCode(exitCodeFromHCTerminal(got))
			return sess, nil
		}
		sessCancel()
		if !resumed {
			_, _ = fc.TerminalKill(context.Background(), hcTerm.Address)
			_, _ = fc.TerminalRm(context.Background(), hcTerm.Address)
		}
		return nil, err
	}

	sess.att = att
	if att.Result.Terminal.PID != nil && *att.Result.Terminal.PID > 0 && sess.pid == 0 {
		sess.pid = *att.Result.Terminal.PID
		sess.startToken = procid.Start(sess.pid)
	}
	if att.Result.Terminal.State == "finished" {
		sess.recordExitCode(exitCodeFromHCTerminal(&att.Result.Terminal))
	}
	return sess, nil
}

// pruneDeadLayoutReadOnly runs a bounded read-only (AutoStart: false) startup
// sweep of dead local terminals in herdr-app without ever spawning herdr-core.
func (b *hcBackend) pruneDeadLayoutReadOnly() {
	b.mu.Lock()
	resolved := b.resolved
	sock := b.sockPath
	owned := b.owned
	b.mu.Unlock()
	if !resolved {
		var err error
		sock, owned, err = herdrcore.ResolveSocketReadOnly()
		if err != nil || sock == "" {
			return
		}
	} else if sock == "" {
		return
	}
	ownedCopy := owned
	probe, err := herdrcore.NewClient(herdrcore.ClientOptions{
		Socket:       sock,
		Owned:        &ownedCopy,
		AutoStart:    false,
		DialTimeout:  500 * time.Millisecond,
		HelloTimeout: time.Second,
	})
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = herdrcore.PruneDeadHerdrAppTerminals(ctx, b.layoutListClient(probe))
}

// ClaimOrReadopt inspects ptyd-v1-terminals.json on Server.Listen without
// auto-starting herdr-core: any entry still live in herdr-core with matching
// instance, id, and live OS PID is readopted in place; dead entries move to
// ptyd-v1-restore.json. Also sweeps dead local tabs from herdr-app read-only
// even when ptyd-v1-terminals.json is absent.
func (b *hcBackend) ClaimOrReadopt(s *Server, socket string, restorePaths RestorePaths) (int, error) {
	defer b.pruneDeadLayoutReadOnly()

	prev, err := readManifest(restorePaths.Manifest)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		_ = os.Rename(restorePaths.Manifest, restorePaths.Manifest+".bad")
		return 0, err
	}

	b.mu.Lock()
	sock, owned, sockErr := b.resolveSocketLocked()
	instanceID := b.instanceID
	b.mu.Unlock()

	byID := map[string]herdrcore.Terminal{}
	var probeClient *herdrcore.Client
	if sockErr == nil && sock != "" {
		ownedCopy := owned
		probeClient, err = herdrcore.NewClient(herdrcore.ClientOptions{
			Socket:    sock,
			Owned:     &ownedCopy,
			AutoStart: false,
		})
		if err == nil {
			pctx, pcancel := context.WithTimeout(context.Background(), 3*time.Second)
			listRes, lerr := probeClient.TerminalList(pctx, herdrcore.ListParams{
				All: true,
				Labels: map[string]string{
					"argo.owned":    "1",
					"argo.instance": instanceID,
				},
			})
			pcancel()
			if lerr == nil && listRes != nil {
				for _, ht := range listRes.Terminals {
					if ht.State == "finished" {
						rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Second)
						_, _ = probeClient.TerminalRm(rctx, ht.Address)
						rcancel()
						continue
					}
					if id := ht.Labels["argo.id"]; id != "" {
						byID[id] = ht
					}
				}
			}
		}
	}

	var dead []ManifestEntry
	readoptedCount := 0
	for _, entry := range prev.Terminals {
		ht, ok := byID[entry.ID]
		if ok && ht.State == "live" && ht.PID != nil && *ht.PID > 0 && procid.Start(*ht.PID) != "" {
			if rerr := s.readoptHCTerminal(b, entry, ht); rerr == nil {
				readoptedCount++
				continue
			} else {
				log.Printf("ptyd: readopt terminal %s failed: %v", entry.ID, rerr)
			}
		}
		dead = append(dead, entry)
	}

	if len(dead) > 0 {
		err = UpdateRestorable(restorePaths, func(pending []ManifestEntry) []ManifestEntry {
			seen := map[string]bool{}
			for _, e := range pending {
				seen[e.ID] = true
			}
			for _, e := range dead {
				if !seen[e.ID] {
					pending = append(pending, e)
				}
			}
			return pending
		})
		if err != nil {
			return 0, err
		}
	}

	if readoptedCount == 0 {
		if err := os.Remove(restorePaths.Manifest); err != nil && !errors.Is(err, os.ErrNotExist) {
			return len(dead), err
		}
	}
	return len(dead), nil
}

func (s *Server) readoptHCTerminal(b *hcBackend, entry ManifestEntry, ht herdrcore.Terminal) error {
	fc, _, _, err := b.ensureFramedClient()
	if err != nil {
		return err
	}
	cols, rows := clampSize(ht.Cols, ht.Rows)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := b.attachSession(ctx, fc, &ht, cols, rows, true)
	if err != nil {
		return err
	}
	// Clear any kernel TCOOFF/TIOCSTOP left behind if a prior ptyd was SIGKILLed while paused.
	setSlaveOutputPausedByPID(sess.pid, sess.startToken, false)

	agentMeta := entry.Agent
	endedAgent := entry.EndedAgent
	ownerPID := entry.AgentOwnerPID
	ownerStart := entry.AgentOwnerStart
	cmdArgv := append([]string(nil), entry.Command...)
	if len(cmdArgv) == 0 {
		cmdArgv = append([]string(nil), s.loginArgv...)
	}
	// If _agent finished and cleared argo.run on herdr-core while ptyd was down,
	// or an in-place owner process died while ptyd was down, demote Agent ->
	// EndedAgent so the readopted terminal returns cleanly to a plain shell.
	demoted := false
	ownerDead := ownerPID > 0 && (ownerStart == "" || procid.Start(ownerPID) != ownerStart)
	if len(agentMeta) > 0 && (ht.Labels["argo.run"] == "" || ownerDead) {
		endedAgent = agentMeta
		agentMeta = nil
		ownerPID = 0
		ownerStart = ""
		cmdArgv = append([]string(nil), s.loginArgv...)
		demoted = true
		if ownerDead && ht.Labels["argo.run"] != "" {
			sess.OnReleaseAgent()
		}
	}

	autoTitle := cleanTitle(filepath.Base(cmdArgv[0]))
	prevAutoTitle := ""
	if ownerPID > 0 {
		prevAutoTitle = autoTitle
	}
	title := entry.Title
	if title == "" || (demoted && !entry.Pinned && autoTitle != "") {
		title = autoTitle
	}
	created := entry.Created
	if created.IsZero() && ht.CreatedMs > 0 {
		created = time.UnixMilli(ht.CreatedMs).UTC()
	}

	wsName := strings.TrimSpace(entry.WSName)
	sess.SetWSName(wsName)

	t := &terminal{
		server: s,
		meta: Info{
			ID:         entry.ID,
			WS:         entry.WS,
			HCAddr:     ht.Address,
			CWD:        entry.CWD,
			CwdNow:     entry.CwdNow,
			Command:    cmdArgv,
			Cols:       cols,
			Rows:       rows,
			Alive:      true,
			Created:    created,
			PID:        sess.PID(),
			Agent:      agentMeta,
			EndedAgent: endedAgent,
			Title:      title,
			Pinned:     entry.Pinned,
			Context:    entry.Context,
			Creator:    entry.Creator,
		},
		wsName:          wsName,
		shellStart:      procid.Start(sess.PID()),
		autoTitle:       autoTitle,
		prevAutoTitle:   prevAutoTitle,
		agentOwnerPID:   ownerPID,
		agentOwnerStart: ownerStart,
		pinned:          entry.Pinned,
		oscCwd:          entry.CwdNow,
		sess:            sess,
		loginShell:      len(agentMeta) == 0 || ownerPID > 0,
		replay:          newRing(ReplaySize),
		vt:              newVT(),
		clients:         map[*client]struct{}{},
		exited:          make(chan struct{}),
		killDone:        make(chan struct{}),
		readDone:        make(chan struct{}),
		inq:             make(chan queuedInput, inputQueueLen),
	}
	t.vt.Resize(cols, rows)
	t.titleSig = titleSignature(t.meta.Title)
	t.cond = sync.NewCond(&t.mu)
	sess.BindTerminal(t)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = sess.Close()
		return errors.New("ptyd is shutting down")
	}
	s.terms[t.meta.ID] = t
	s.mu.Unlock()

	go t.readLoop()
	go t.waitLoop()
	go t.inputLoop()
	if ownerPID > 0 {
		t.startAgentOwnerWatcher(ownerPID, ownerStart)
	}
	return nil
}

const externalTermIDPrefix = "hc-"

// SyncExternal discovers live local unowned herdr-core terminals (started from
// Persona iOS, Herdr App, or `hc run` without argo.owned="1") without ever
// auto-starting herdr-core on an idle read, and attaches them as External: true
// terminals so Argo workspaces matching their CWD/CwdNow can display and drive
// them live while never auto-killing them on shutdown, workspace delete, or uninstall.
func (b *hcBackend) SyncExternal(s *Server, targetID string) {
	if s == nil {
		return
	}
	wantAddr := ""
	if targetID != "" {
		var ok bool
		wantAddr, ok = strings.CutPrefix(targetID, externalTermIDPrefix)
		if !ok || wantAddr == "" {
			return
		}
	}
	b.syncMu.Lock()
	defer b.syncMu.Unlock()

	if targetID == "" && !b.lastExternalSync.IsZero() && time.Since(b.lastExternalSync) < 200*time.Millisecond {
		return
	}

	b.mu.Lock()
	closed := b.closed
	fc := b.fc
	resolved := b.resolved
	sock := b.sockPath
	owned := b.owned
	b.mu.Unlock()
	if closed {
		return
	}
	s.mu.Lock()
	serverClosed := s.closed
	s.mu.Unlock()
	if serverClosed {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()

	var terminals []herdrcore.Terminal
	if fc != nil && fc.ReconnectGeneration() > 0 {
		res, err := fc.TerminalList(ctx, herdrcore.ListParams{All: false})
		if err != nil || res == nil {
			b.lastExternalSync = time.Now()
			return
		}
		terminals = res.Terminals
	} else {
		if !resolved {
			var err error
			sock, owned, err = herdrcore.ResolveSocketReadOnly()
			if err != nil || sock == "" {
				b.lastExternalSync = time.Now()
				return
			}
		} else if sock == "" {
			b.lastExternalSync = time.Now()
			return
		}
		probe := b.probeClient
		if probe == nil || b.probeSock != sock || b.probeOwned != owned {
			ownedCopy := owned
			var err error
			probe, err = herdrcore.NewClient(herdrcore.ClientOptions{
				Socket:       sock,
				Owned:        &ownedCopy,
				AutoStart:    false,
				DialTimeout:  500 * time.Millisecond,
				HelloTimeout: time.Second,
			})
			if err != nil {
				b.lastExternalSync = time.Now()
				return
			}
			b.probeClient, b.probeSock, b.probeOwned = probe, sock, owned
		}
		res, err := probe.TerminalList(ctx, herdrcore.ListParams{All: false})
		if err != nil || res == nil {
			b.lastExternalSync = time.Now()
			return
		}
		terminals = res.Terminals
	}
	b.lastExternalSync = time.Now()

	for _, ht := range terminals {
		if ht.Address == "" || strings.Contains(ht.Address, "/") || ht.State != "live" || ht.Labels["argo.owned"] != "" {
			continue
		}
		if wantAddr != "" && ht.Address != wantAddr {
			continue
		}
		if ht.PID == nil || *ht.PID <= 0 {
			continue
		}
		id := externalTermIDPrefix + ht.Address
		skip := false
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return
		}
		if existing := s.terms[id]; existing != nil {
			if existing.removing {
				skip = true
			} else {
				existing.mu.Lock()
				alive := existing.meta.Alive
				curPID := existing.meta.PID
				existing.mu.Unlock()
				if alive && curPID == *ht.PID {
					skip = true
				}
			}
		}
		s.mu.Unlock()
		if skip {
			continue
		}
		if procid.Start(*ht.PID) == "" {
			continue
		}
		var stale *terminal
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return
		}
		if existing := s.terms[id]; existing != nil {
			if existing.removing {
				skip = true
			} else {
				existing.mu.Lock()
				alive := existing.meta.Alive
				curPID := existing.meta.PID
				existing.mu.Unlock()
				if alive && curPID == *ht.PID {
					skip = true
				} else {
					stale = existing
					delete(s.terms, id)
				}
			}
		}
		s.mu.Unlock()
		if skip {
			continue
		}
		if stale != nil {
			stale.close()
		}
		_ = s.adoptExternalHCTerminal(b, ht)
	}
}

func (s *Server) adoptExternalHCTerminal(b *hcBackend, ht herdrcore.Terminal) error {
	fc, _, _, err := b.ensureFramedClient()
	if err != nil {
		return err
	}
	cols, rows := clampSize(ht.Cols, ht.Rows)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	sess, err := b.attachSession(ctx, fc, &ht, cols, rows, true)
	if err != nil {
		return err
	}
	sess.external = true

	cmdArgv := append([]string(nil), ht.Argv...)
	if len(cmdArgv) == 0 {
		cmdArgv = append([]string(nil), s.loginArgv...)
	}
	autoTitle := filepath.Base(cmdArgv[0])
	if ht.Name != nil {
		if name := cleanTitle(*ht.Name); name != "" {
			autoTitle = name
		}
	}
	title := cleanTitle(ht.Title)
	if title == "" {
		title = autoTitle
	}
	created := time.Now().UTC()
	if ht.CreatedMs > 0 {
		created = time.UnixMilli(ht.CreatedMs).UTC()
	}

	id := externalTermIDPrefix + ht.Address
	t := &terminal{
		server: s,
		meta: Info{
			ID:       id,
			HCAddr:   ht.Address,
			External: true,
			CWD:      ht.Cwd,
			CwdNow:   ht.Cwd,
			Command:  cmdArgv,
			Cols:     cols,
			Rows:     rows,
			Alive:    true,
			Created:  created,
			PID:      sess.PID(),
			Title:    title,
		},
		autoTitle:  autoTitle,
		oscCwd:     ht.Cwd,
		sess:       sess,
		loginShell: true,
		replay:     newRing(ReplaySize),
		vt:         newVT(),
		clients:    map[*client]struct{}{},
		exited:     make(chan struct{}),
		killDone:   make(chan struct{}),
		readDone:   make(chan struct{}),
		inq:        make(chan queuedInput, inputQueueLen),
	}
	t.vt.Resize(cols, rows)
	t.titleSig = titleSignature(t.meta.Title)
	t.cond = sync.NewCond(&t.mu)
	sess.BindTerminal(t)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = sess.Close()
		return errors.New("ptyd is shutting down")
	}
	if _, exists := s.terms[id]; exists {
		s.mu.Unlock()
		_ = sess.Close()
		return nil
	}
	s.terms[id] = t
	s.mu.Unlock()

	go t.readLoop()
	go t.waitLoop()
	go t.inputLoop()
	s.publish(Event{Type: "created", ID: t.meta.ID})
	return nil
}

func (b *hcBackend) SyncWorkspaceName(s *Server, ws, wsName string, folders []string) {
	wsName = strings.TrimSpace(wsName)
	folderSeen := map[string]bool{}
	var allFolders []string
	addFolder := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		clean := filepath.Clean(dir)
		if !folderSeen[clean] {
			folderSeen[clean] = true
			allFolders = append(allFolders, clean)
		}
	}
	for _, f := range folders {
		addFolder(f)
	}

	type liveTerm struct {
		addr  string
		title string
	}
	var liveTerms []liveTerm
	changed := false
	if s != nil && ws != "" {
		s.mu.Lock()
		terms := make([]*terminal, 0, len(s.terms))
		for _, t := range s.terms {
			if !t.removing && t.meta.WS == ws {
				terms = append(terms, t)
			}
		}
		s.mu.Unlock()
		for _, t := range terms {
			t.mu.Lock()
			if t.wsName != wsName {
				t.wsName = wsName
				changed = true
			}
			sess := t.session()
			addr := t.meta.HCAddr
			title := t.meta.Title
			cwd := t.meta.CWD
			alive := t.meta.Alive
			t.mu.Unlock()
			if sess != nil {
				sess.SetWSName(wsName)
			}
			if alive {
				addFolder(cwd)
				if addr != "" {
					liveTerms = append(liveTerms, liveTerm{addr: addr, title: title})
				}
			}
		}
		if changed {
			s.changed()
		}
	}

	if len(allFolders) == 0 && len(liveTerms) == 0 {
		return
	}

	b.mu.Lock()
	closed := b.closed
	fc := b.fc
	resolved := b.resolved
	sock := b.sockPath
	owned := b.owned
	b.mu.Unlock()
	if closed {
		return
	}

	var lc herdrcore.LayoutClient
	if fc != nil && fc.ReconnectGeneration() > 0 {
		lc = b.layoutClient(fc)
	} else {
		if !resolved {
			var err error
			sock, owned, err = herdrcore.ResolveSocketReadOnly()
			if err != nil || sock == "" {
				return
			}
		} else if sock == "" {
			return
		}
		ownedCopy := owned
		probe, err := herdrcore.NewClient(herdrcore.ClientOptions{
			Socket:       sock,
			Owned:        &ownedCopy,
			AutoStart:    false,
			DialTimeout:  500 * time.Millisecond,
			HelloTimeout: time.Second,
		})
		if err != nil {
			return
		}
		lc = b.layoutClient(probe)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// Sync matching space names in herdr-app (which also refreshes "where" for
	// all terminals inside those spaces).
	for _, folder := range allFolders {
		_ = herdrcore.SyncHerdrAppSpaceName(ctx, lc, folder, wsName)
	}
	// Also refresh "where" for live terminals in this workspace that may not
	// yet have a space entry in herdr-app (e.g. malformed doc fallback).
	if doc, err := lc.DocGet(ctx, herdrcore.HerdrAppDocName); err == nil && doc != nil {
		inDoc := herdrcore.ExtractHerdrAppTabTitles(doc.Value)
		for _, lt := range liveTerms {
			if inDoc != nil {
				if _, ok := inDoc[lt.addr]; ok {
					continue
				}
			}
			where := wsName
			if where != "" && lt.title != "" {
				where = where + " / " + lt.title
			} else if where == "" {
				where = lt.title
			}
			if where != "" {
				_, _ = lc.TerminalLabel(ctx, lt.addr, map[string]string{herdrcore.LabelWhere: where})
			}
		}
	}
}

func (b *hcBackend) CloseDetach() {
	b.closeOnce.Do(func() {
		b.mu.Lock()
		b.closed = true
		fc := b.fc
		b.fc = nil
		sock := b.sockPath
		retained := b.retained
		b.retained = false
		b.mu.Unlock()

		b.stopDocWatch()
		if fc != nil {
			_ = fc.Close()
		}
		if retained {
			releaseOwnedSocket(sock)
		}
	})
}

func (b *hcBackend) Close() {
	b.close(herdrcore.NewClient)
}

func (b *hcBackend) close(newClient func(herdrcore.ClientOptions) (*herdrcore.Client, error)) {
	b.closeOnce.Do(func() {
		b.mu.Lock()
		b.closed = true
		fc := b.fc
		b.fc = nil
		sock := b.sockPath
		owned := b.owned
		retained := b.retained
		b.retained = false
		instanceID := b.instanceID
		b.mu.Unlock()

		b.stopDocWatch()
		if fc != nil {
			_ = fc.Close()
		}

		lastOwnedRef := retained && releaseOwnedSocket(sock)
		if sock == "" {
			return
		}

		ownedCopy := owned
		cleanClient, err := newClient(herdrcore.ClientOptions{
			Socket:    sock,
			Owned:     &ownedCopy,
			AutoStart: false,
		})
		if err != nil {
			return
		}

		// Sweep any remaining argo.owned == "1" && argo.instance == instanceID terminals
		// and prune their tabs from herdr-app in one batched CAS update.
		cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
		if listRes, lerr := cleanClient.TerminalList(cctx, herdrcore.ListParams{
			All: true,
			Labels: map[string]string{
				"argo.owned":    "1",
				"argo.instance": instanceID,
			},
		}); lerr == nil && listRes != nil {
			addrs := make([]string, 0, len(listRes.Terminals))
			for _, ht := range listRes.Terminals {
				if ht.State == "live" {
					_, _ = cleanClient.TerminalKill(cctx, ht.Address)
				}
				_, _ = cleanClient.TerminalRm(cctx, ht.Address)
				if ht.Address != "" {
					addrs = append(addrs, ht.Address)
				}
			}
			if len(addrs) > 0 {
				_ = herdrcore.RemoveHerdrAppTerminals(cctx, cleanClient, addrs)
			}
		}
		ccancel()

		// Only backends for isolated hc instances retain a socket reference.
		// The last such backend stops the server once it has no live terminals.
		if lastOwnedRef {
			sctx, scancel := context.WithTimeout(context.Background(), 3*time.Second)
			if rem, lerr := cleanClient.TerminalList(sctx, herdrcore.ListParams{All: false}); lerr == nil && rem != nil && len(rem.Terminals) == 0 {
				_, _ = cleanClient.ServerStop(sctx)
			}
			scancel()
		}
	})
}

const hcMaxRetainedReadBufCap = 64 << 10

type hcSession struct {
	backend       *hcBackend
	fc            *herdrcore.FramedClient
	addr          string
	pid           int
	startToken    string
	external      bool
	wsName        string
	placementDone <-chan struct{}
	releaseGate   func()

	reattachMu sync.Mutex

	attMu sync.Mutex
	att   *herdrcore.Attachment
	cols  int
	rows  int
	term  *terminal

	ctx    context.Context
	cancel context.CancelFunc
	closed atomic.Bool

	// Read-loop owned state (never mutated outside Read()).
	readBuf       []byte
	readOff       int
	pendingCredit int
	fresh         bool
	firstFrame    bool
	sawOutput     bool
	eofReached    bool

	exitOnce sync.Once
	exitCode int
	exitDone chan struct{}

	rmOnce           sync.Once
	layoutRemoveOnce sync.Once
	flushWake        chan struct{}
	lastWriteNano    atomic.Int64
	readBytes        atomic.Int64

	pauseMu        sync.Mutex
	outputPaused   bool
	deferredCredit uint32

	agentLabelMu  sync.Mutex
	agentLabelGen atomic.Uint64
}

func (s *hcSession) BindTerminal(t *terminal) {
	s.attMu.Lock()
	s.term = t
	s.attMu.Unlock()
}

func (s *hcSession) ReleaseStartGate() {
	if s.releaseGate != nil {
		s.releaseGate()
	}
}

func (s *hcSession) HCAddr() string {
	return s.addr
}

func (s *hcSession) SetWSName(name string) {
	s.attMu.Lock()
	s.wsName = strings.TrimSpace(name)
	s.attMu.Unlock()
}

func (s *hcSession) getWSName() string {
	s.attMu.Lock()
	name := s.wsName
	s.attMu.Unlock()
	return name
}

func (s *hcSession) layoutClient() herdrcore.LayoutClient {
	if s.backend != nil {
		return s.backend.layoutClient(s.fc)
	}
	return s.fc
}

func (s *hcSession) removeFromHerdrAppLayout() {
	if s.external || s.fc == nil || s.addr == "" {
		return
	}
	s.layoutRemoveOnce.Do(func() {
		if s.placementDone != nil {
			select {
			case <-s.placementDone:
			case <-time.After(1500 * time.Millisecond):
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = herdrcore.RemoveHerdrAppTerminal(ctx, s.layoutClient(), s.addr)
	})
}

func (s *hcSession) currentAttachment() *herdrcore.Attachment {
	s.attMu.Lock()
	att := s.att
	s.attMu.Unlock()
	return att
}

func (s *hcSession) recordExitCode(code int) {
	s.exitOnce.Do(func() {
		s.exitCode = code
		close(s.exitDone)
		if !s.external && s.fc != nil && s.addr != "" {
			go s.removeFromHerdrAppLayout()
		}
	})
}

func (s *hcSession) recordCloseInfo(info *herdrcore.CloseInfo) {
	if code, ok := exitCodeFromCloseInfo(info); ok {
		s.recordExitCode(code)
		return
	}
	gctx, gcancel := context.WithTimeout(context.Background(), 2*time.Second)
	got, err := s.fc.TerminalGet(gctx, s.addr)
	gcancel()
	if err == nil && got != nil {
		s.recordExitCode(exitCodeFromHCTerminal(got))
		return
	}
	s.recordExitCode(0)
}

func (s *hcSession) fetchFinalScreenIfEmpty() {
	if s.sawOutput {
		return
	}
	rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer rcancel()
	var synth []byte
	if got, gerr := s.fc.TerminalGet(rctx, s.addr); gerr == nil && got != nil && got.Title != "" {
		synth = append(synth, ("\x1b]0;" + got.Title + "\x07")...)
	}
	if readRes, rerr := s.fc.TerminalRead(rctx, s.addr, hcAttachHistoryLines); rerr == nil && readRes != nil && readRes.Text != "" {
		text := strings.ReplaceAll(readRes.Text, "\n", "\r\n")
		if !strings.HasSuffix(text, "\r\n") {
			text += "\r\n"
		}
		synth = append(synth, text...)
	}
	if len(synth) > 0 {
		if s.readOff == len(s.readBuf) {
			s.readBuf = s.readBuf[:0]
			s.readOff = 0
		}
		s.readBuf = append(s.readBuf, synth...)
		s.sawOutput = true
	}
}

func (s *hcSession) reattachAfterDisconnect(failedAtt *herdrcore.Attachment) (bool, error) {
	s.reattachMu.Lock()
	defer s.reattachMu.Unlock()
	if s.closed.Load() {
		return false, os.ErrClosed
	}
	if cur := s.currentAttachment(); cur != failedAtt {
		return cur != nil, nil
	}

	rctx, rcancel := context.WithTimeout(s.ctx, 6*time.Second)
	defer rcancel()

	got, err := s.fc.TerminalGet(rctx, s.addr)
	if err != nil {
		if s.closed.Load() {
			return false, os.ErrClosed
		}
		if herdrcore.IsKind(err, "not_found") {
			s.recordExitCode(0)
			return false, nil
		}
		return false, err
	}
	if got.State == "finished" {
		s.recordExitCode(exitCodeFromHCTerminal(got))
		return false, nil
	}

	s.attMu.Lock()
	cols, rows := s.cols, s.rows
	s.attMu.Unlock()

	newAtt, err := s.fc.Attach(rctx, herdrcore.AttachParams{
		Terminal:            s.addr,
		Cols:                uint16(cols),
		Rows:                uint16(rows),
		History:             hcAttachHistoryLines,
		Observe:             false,
		ResizeNotifications: true,
		Resumed:             true,
		ManualCredit:        true,
	})
	if err != nil {
		if herdrcore.IsKind(err, "finished") || herdrcore.IsKind(err, "not_found") {
			if fin, gerr := s.fc.TerminalGet(rctx, s.addr); gerr == nil && fin != nil {
				s.recordExitCode(exitCodeFromHCTerminal(fin))
			} else {
				s.recordExitCode(0)
			}
			return false, nil
		}
		if s.closed.Load() {
			return false, os.ErrClosed
		}
		return false, err
	}

	s.attMu.Lock()
	if s.closed.Load() {
		s.attMu.Unlock()
		_ = newAtt.Close()
		return false, os.ErrClosed
	}
	oldAtt := s.att
	s.att = newAtt
	s.attMu.Unlock()
	s.pauseMu.Lock()
	s.deferredCredit = 0
	s.pauseMu.Unlock()
	if oldAtt != nil && oldAtt != newAtt {
		_ = oldAtt.Close()
	}
	return true, nil
}

func (s *hcSession) grantCredit(att *herdrcore.Attachment, n uint32) {
	s.addCredit(att, n, false)
}

func (s *hcSession) flushCredit(att *herdrcore.Attachment) {
	s.addCredit(att, 0, true)
}

func (s *hcSession) addCredit(att *herdrcore.Attachment, n uint32, forceFlush bool) {
	if att == nil {
		return
	}
	s.pauseMu.Lock()
	s.deferredCredit += n
	if (s.outputPaused && !s.external) || s.deferredCredit == 0 {
		s.pauseMu.Unlock()
		return
	}
	if !forceFlush && s.deferredCredit < hcCreditBatchBytes {
		s.pauseMu.Unlock()
		return
	}
	send := s.deferredCredit
	s.deferredCredit = 0
	s.pauseMu.Unlock()
	_ = att.Credit(send)
}

func isBlankInitialRedraw(b []byte) bool {
	if len(b) == 0 || b[0] != 0x18 {
		return false
	}
	// A blank 0x18 redraw has only reset/mode/tab/home control sequences and no
	// printable text after \x1b[H.
	idx := strings.LastIndex(string(b), "\x1b[1;1H\x1b[0m\x1b[?9001l")
	return idx >= 0 && idx+len("\x1b[1;1H\x1b[0m\x1b[?9001l") == len(b) && !strings.Contains(string(b), "\x1b]")
}

func (s *hcSession) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		if s.closed.Load() {
			return 0, os.ErrClosed
		}
		if s.readOff < len(s.readBuf) {
			n := copy(p, s.readBuf[s.readOff:])
			s.readOff += n
			if s.readOff == len(s.readBuf) {
				if cap(s.readBuf) > hcMaxRetainedReadBufCap {
					s.readBuf = nil
				} else {
					s.readBuf = s.readBuf[:0]
				}
				s.readOff = 0
			}
			credit := 0
			if s.pendingCredit > 0 {
				credit = min(n, s.pendingCredit)
				s.pendingCredit -= credit
			}
			if credit > 0 {
				s.grantCredit(s.currentAttachment(), uint32(credit))
			}
			return n, nil
		}
		if s.eofReached {
			return 0, io.EOF
		}

		att := s.currentAttachment()
		if att == nil {
			s.eofReached = true
			return 0, io.EOF
		}
		if !att.HasQueued() {
			s.flushCredit(att)
		}

		ev, err := att.NextWithManualCredit(s.ctx)
		if err != nil {
			if s.closed.Load() {
				return 0, os.ErrClosed
			}
			if errors.Is(err, io.EOF) {
				if cur := s.currentAttachment(); cur != att && !s.closed.Load() {
					continue
				}
				s.eofReached = true
				return 0, io.EOF
			}
			if errors.Is(err, herdrcore.ErrDisconnected) {
				reconnected, rerr := s.reattachAfterDisconnect(att)
				if rerr != nil {
					s.ensureExitAfterReadFailure()
					return 0, rerr
				}
				if !reconnected {
					s.fetchFinalScreenIfEmpty()
					s.eofReached = true
					continue
				}
				continue
			}
			s.ensureExitAfterReadFailure()
			return 0, err
		}

		switch ev.Kind {
		case herdrcore.FrameData:
			if len(ev.Data) == 0 {
				ev.Release()
				continue
			}
			isFirst := s.firstFrame
			s.firstFrame = false
			if isFirst && s.fresh && isBlankInitialRedraw(ev.Data) {
				creditLen := len(ev.Data)
				ev.Release()
				s.grantCredit(att, uint32(creditLen))
				continue
			}
			s.sawOutput = true
			n := copy(p, ev.Data)
			if n < len(ev.Data) {
				s.readBuf = append(s.readBuf[:0], ev.Data[n:]...)
				s.readOff = 0
				s.pendingCredit = len(ev.Data) - n
				ev.Release()
			} else {
				ev.Release()
				// Coalesce any already-buffered FrameData chunks into p under
				// a single Attachment lock so high-throughput bursts reach
				// flowHigh without 8ms coalesce delays.
				if n < len(p) {
					drained, overflow := att.DrainDataInto(p[n:], s.readBuf)
					n += drained
					if overflow != nil {
						s.readBuf = overflow
						s.readOff = 0
						s.pendingCredit = len(overflow)
					}
				}
			}
			if n > 0 {
				s.readBytes.Add(int64(n))
				s.grantCredit(att, uint32(n))
			}
			return n, nil

		case herdrcore.FrameResize:
			if ev.Cols >= 2 && ev.Rows >= 1 {
				s.attMu.Lock()
				s.cols, s.rows = int(ev.Cols), int(ev.Rows)
				t := s.term
				s.attMu.Unlock()
				if t != nil {
					t.applyExternalResize(int(ev.Cols), int(ev.Rows))
				}
			}

		case herdrcore.FrameClose:
			s.fetchFinalScreenIfEmpty()
			s.recordCloseInfo(ev.Close)
			s.eofReached = true
			if s.readOff < len(s.readBuf) {
				continue
			}
			return 0, io.EOF
		}
	}
}

func (s *hcSession) ensureExitAfterReadFailure() {
	go func() {
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-s.exitDone:
				return
			case <-s.ctx.Done():
				return
			default:
			}
			if s.pid <= 0 || s.startToken == "" || procid.Start(s.pid) != s.startToken {
				s.recordExitCode(128 + int(syscall.SIGHUP))
				return
			}
			select {
			case <-s.exitDone:
				return
			case <-s.ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (s *hcSession) writeChunkNoReconnect(data []byte, user bool) (*herdrcore.Attachment, error) {
	att := s.currentAttachment()
	if att == nil {
		return nil, errTerminalExited
	}
	err := att.WriteInput(data, user)
	if err == nil {
		s.lastWriteNano.Store(time.Now().UnixNano())
		return att, nil
	}
	return att, err
}

func (s *hcSession) WriteInput(t *terminal, data []byte, user bool, handoff uint64, check func() error) error {
	return s.WriteInputContext(context.Background(), t, data, user, handoff, t.interruptSeq.Load(), check)
}

func (s *hcSession) WriteInputContext(ctx context.Context, t *terminal, data []byte, user bool, handoff uint64, startIntSeq uint64, check func() error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.closed.Load() {
		return errTerminalExited
	}
	if err := t.writeMu.LockContext(ctx, t.exited); err != nil {
		return err
	}
	defer t.writeMu.Unlock()
	if s.closed.Load() {
		return errTerminalExited
	}

	var sctxDone <-chan struct{}
	if s.ctx != nil {
		sctxDone = s.ctx.Done()
	}
	ctxDone := ctx.Done()

	var at time.Time
	firstChunk := true
	reattachedForChunk := false
	var stallDeadline time.Time
	lastProgressUnread := -1
	backoff := hcInputWaitMin
	var waitTimer *time.Timer
	defer func() {
		if waitTimer != nil {
			waitTimer.Stop()
		}
	}()
	exitedErr := func() error {
		if firstChunk {
			return errTerminalExited
		}
		return os.ErrClosed
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		t.inputMu.Lock()
		t.mu.Lock()
		if s.closed.Load() {
			t.mu.Unlock()
			t.inputMu.Unlock()
			return exitedErr()
		}
		if handoff != t.inputHandoff {
			t.mu.Unlock()
			t.inputMu.Unlock()
			return errTerminalIdentityChanged
		}
		if !t.meta.Alive {
			t.mu.Unlock()
			t.inputMu.Unlock()
			return exitedErr()
		}
		if check != nil {
			if err := check(); err != nil {
				t.mu.Unlock()
				t.inputMu.Unlock()
				return err
			}
		}
		if len(data) == 0 {
			if user && !at.IsZero() {
				t.inputAt = at
			}
			t.mu.Unlock()
			t.inputMu.Unlock()
			return nil
		}

		isAgent := len(t.meta.Agent) > 0
		chunkLimit := hcPlainInputChunkBytes
		if isAgent {
			chunkLimit = hcInputChunkBytes
		}
		multiChunk := !firstChunk || len(data) > chunkLimit
		if multiChunk && t.interruptSeq.Load() != startIntSeq {
			t.mu.Unlock()
			t.inputMu.Unlock()
			return errInputInterrupted
		}

		// Pace multi-chunk writes on Agent terminals against the kernel slave
		// TTY input queue so unread paste bytes never pile up in herdr-core's
		// userspace queue where release-agent's TCFLSH could not discard them.
		// Non-Agent shells can never trigger release-agent handoff, so they
		// stream up to 64 KiB per chunk with zero /proc+ioctl probes or RPC fences.
		singleChunk := firstChunk && len(data) <= hcInputChunkBytes
		unread := 0
		if isAgent && !singleChunk {
			// Run /proc+open+ioctl outside t.mu (while holding t.inputMu, which
			// already serializes against releaseAgent) so readLoop/writeClient/info
			// never block behind slave TTY probes.
			t.mu.Unlock()
			unread = unreadSlaveInput(s.pid, s.startToken)
			limit := hcUnreadHighWater
			if firstChunk {
				limit = 3072
			}
			if unread >= limit {
				t.inputMu.Unlock()
				if err := ctx.Err(); err != nil {
					return err
				}
				intSeq, intCh := t.interruptSignal()
				if intSeq != startIntSeq {
					return errInputInterrupted
				}
				now := time.Now()
				if stallDeadline.IsZero() || unread < lastProgressUnread {
					stallDeadline = now.Add(hcInputStallTimeout)
					lastProgressUnread = unread
					backoff = hcInputWaitMin
				} else if unread > lastProgressUnread {
					lastProgressUnread = unread
				}
				rem := stallDeadline.Sub(now)
				if rem <= 0 {
					return errInputStalled
				}
				step := backoff
				if rem < step {
					step = rem
				}
				select {
				case <-s.flushWake:
					backoff = hcInputWaitMin
				case <-intCh:
					return errInputInterrupted
				case <-ctxDone:
					return ctx.Err()
				case <-s.exitDone:
					return exitedErr()
				case <-sctxDone:
					return exitedErr()
				case <-resetTimer(&waitTimer, step).C:
					if backoff < hcInputWaitMax {
						backoff *= 2
						if backoff > hcInputWaitMax {
							backoff = hcInputWaitMax
						}
					}
				}
				continue
			}
			t.mu.Lock()
			if err := ctx.Err(); err != nil {
				t.mu.Unlock()
				t.inputMu.Unlock()
				return err
			}
			if multiChunk && t.interruptSeq.Load() != startIntSeq {
				t.mu.Unlock()
				t.inputMu.Unlock()
				return errInputInterrupted
			}
			if s.closed.Load() {
				t.mu.Unlock()
				t.inputMu.Unlock()
				return exitedErr()
			}
			if handoff != t.inputHandoff {
				t.mu.Unlock()
				t.inputMu.Unlock()
				return errTerminalIdentityChanged
			}
			if !t.meta.Alive {
				t.mu.Unlock()
				t.inputMu.Unlock()
				return exitedErr()
			}
			if check != nil {
				if err := check(); err != nil {
					t.mu.Unlock()
					t.inputMu.Unlock()
					return err
				}
			}
		}

		if user {
			t.userInput.Store(true)
		}
		if at.IsZero() {
			at = time.Now()
		}
		prevUnread := unread
		readBefore := s.readBytes.Load()
		chunk := data[:min(len(data), chunkLimit)]
		// Release t.mu around the herdr-core socket write (which takes the
		// global fc.writeMu) while keeping t.inputMu held for handoff atomicity.
		t.mu.Unlock()
		att, err := s.writeChunkNoReconnect(chunk, user)
		if err != nil {
			t.inputMu.Unlock()
			if !reattachedForChunk && (errors.Is(err, herdrcore.ErrDisconnected) || errors.Is(err, net.ErrClosed)) && !s.closed.Load() {
				if cerr := ctx.Err(); cerr != nil {
					return cerr
				}
				if multiChunk && t.interruptSeq.Load() != startIntSeq {
					return errInputInterrupted
				}
				if ok, _ := s.reattachAfterDisconnect(att); ok {
					reattachedForChunk = true
					continue
				}
			}
			if errors.Is(err, errTerminalExited) {
				return exitedErr()
			}
			return err
		}
		reattachedForChunk = false
		firstChunk = false
		stallDeadline = time.Time{}
		lastProgressUnread = -1
		backoff = hcInputWaitMin
		data = data[len(chunk):]
		if len(data) == 0 {
			if user {
				t.mu.Lock()
				t.inputAt = at
				t.mu.Unlock()
			}
			t.inputMu.Unlock()
			return nil
		}
		t.inputMu.Unlock()

		if !isAgent {
			continue
		}

		// For multi-chunk Agent writes, fence on herdr-core and wait briefly for
		// the chunk to reach the kernel PTY slave queue (or be consumed) so we
		// keep at most one chunk in flight in userspace across release-agent handoffs.
		if s.fc != nil && !s.closed.Load() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if multiChunk && t.interruptSeq.Load() != startIntSeq {
				return errInputInterrupted
			}
			fctx, fcancel := context.WithTimeout(ctx, 500*time.Millisecond)
			var stopAfter func() bool
			if s.ctx != nil {
				stopAfter = context.AfterFunc(s.ctx, fcancel)
			}
			_, _ = s.fc.TerminalGet(fctx, s.addr)
			if stopAfter != nil {
				stopAfter()
			}
			fcancel()
		}
		settleDeadline := time.Now().Add(5 * time.Millisecond)
		settleStep := 500 * time.Microsecond
		for time.Now().Before(settleDeadline) {
			if err := ctx.Err(); err != nil {
				return err
			}
			intSeq, intCh := t.interruptSignal()
			if multiChunk && intSeq != startIntSeq {
				return errInputInterrupted
			}
			if s.closed.Load() || s.readBytes.Load() != readBefore {
				break
			}
			cur := unreadSlaveInput(s.pid, s.startToken)
			if cur >= hcUnreadHighWater || cur > prevUnread {
				break
			}
			select {
			case <-s.flushWake:
				settleDeadline = time.Time{}
			case <-intCh:
				return errInputInterrupted
			case <-ctxDone:
				return ctx.Err()
			case <-s.exitDone:
				return exitedErr()
			case <-sctxDone:
				return exitedErr()
			case <-resetTimer(&waitTimer, settleStep).C:
			}
			if settleStep < time.Millisecond {
				settleStep *= 2
				if settleStep > time.Millisecond {
					settleStep = time.Millisecond
				}
			}
		}
	}
}

func (s *hcSession) WriteStartup(t *terminal, stage int, data []byte, path, run string, outputEnd int64, cols, rows int) error {
	if !t.writeMu.TryLock() {
		return errInputAlreadyStart
	}
	defer t.writeMu.Unlock()
	if s.closed.Load() {
		return os.ErrClosed
	}

	t.inputMu.Lock()
	defer t.inputMu.Unlock()
	t.mu.Lock()
	defer t.mu.Unlock()

	if err := t.validateStartupLocked(stage, path, run, outputEnd, cols, rows); err != nil {
		return err
	}
	at := time.Now()
	// CRITICAL: user == false sends AUTOMATIC_INPUT (kind=6) so herdr-core
	// never triggers its 60s human draft_wait hold. Fail fast without blocking
	// reconnect while holding t.mu / t.inputMu / trust.mu.
	if _, err := s.writeChunkNoReconnect(data, false); err != nil {
		return err
	}
	t.recordStartupStageLocked(stage, at)
	log.Printf("ptyd: native trust stage %d terminal=%s bytes=%d", stage, t.meta.ID, len(data))
	return nil
}

func (s *hcSession) Resize(cols, rows int) error {
	if s.closed.Load() {
		return os.ErrClosed
	}
	s.attMu.Lock()
	s.cols, s.rows = cols, rows
	att := s.att
	s.attMu.Unlock()
	if att == nil {
		return nil
	}
	if err := att.Resize(uint16(cols), uint16(rows)); err != nil && errors.Is(err, herdrcore.ErrDisconnected) {
		if ok, _ := s.reattachAfterDisconnect(att); ok {
			if att2 := s.currentAttachment(); att2 != nil {
				return att2.Resize(uint16(cols), uint16(rows))
			}
		}
	}
	return nil
}

func (s *hcSession) PID() int {
	return s.pid
}

func (s *hcSession) ForegroundPGRP() int {
	if s.pid > 0 && s.startToken != "" {
		if st, ok := procid.StatMeta(s.pid); ok && st.Start == s.startToken && st.TPGID > 0 {
			return st.TPGID
		}
	}
	gctx, gcancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer gcancel()
	if got, err := s.fc.TerminalGet(gctx, s.addr); err == nil && got != nil && got.Foreground != nil && got.Foreground.PID > 0 {
		return got.Foreground.PID
	}
	return 0
}

func (s *hcSession) FlushInput() error {
	if s.closed.Load() {
		return os.ErrClosed
	}
	// Sample lastWriteNano before the TerminalGet fence so a slow fence under
	// load cannot push a just-sent write past the recent-write window and skip
	// draining the holder's in-transit PTY master write.
	last := s.lastWriteNano.Load()
	recentWrite := last > 0 && time.Since(time.Unix(0, last)) < 2*time.Second
	// Fence on the framed connection so herdr-core has read and forwarded all
	// prior input frames to the holder before flushing the kernel slave queue.
	bctx, bcancel := context.WithTimeout(context.Background(), time.Second)
	_, _ = s.fc.TerminalGet(bctx, s.addr)
	bcancel()

	err := flushSlaveInputByPID(s.pid, s.startToken)
	if err == nil && recentWrite {
		// Drain any chunk still in transit between herdr-core and the holder's
		// master PTY write until the slave input queue stays empty.
		maxDeadline := time.Now().Add(500 * time.Millisecond)
		quietUntil := time.Now().Add(75 * time.Millisecond)
		for time.Now().Before(maxDeadline) {
			if unreadSlaveInputByPID(s.pid, s.startToken) > 0 {
				if ferr := flushSlaveInputByPID(s.pid, s.startToken); ferr != nil {
					err = ferr
					break
				}
				quietUntil = time.Now().Add(50 * time.Millisecond)
				continue
			}
			if !time.Now().Before(quietUntil) {
				break
			}
			time.Sleep(1 * time.Millisecond)
		}
	}
	select {
	case s.flushWake <- struct{}{}:
	default:
	}
	return err
}

func (s *hcSession) SetOutputPaused(paused bool) {
	if s.external {
		return
	}
	s.pauseMu.Lock()
	if paused {
		if s.closed.Load() {
			s.pauseMu.Unlock()
			return
		}
		if !s.outputPaused {
			s.outputPaused = true
			setSlaveOutputPausedByPID(s.pid, s.startToken, true)
		}
		s.pauseMu.Unlock()
		return
	}
	wasPaused := s.outputPaused
	s.outputPaused = false
	credit := s.deferredCredit
	s.deferredCredit = 0
	if wasPaused {
		setSlaveOutputPausedByPID(s.pid, s.startToken, false)
	}
	s.pauseMu.Unlock()
	if credit > 0 {
		if att := s.currentAttachment(); att != nil {
			_ = att.Credit(credit)
		}
	}
}

func (s *hcSession) Wait() int {
	select {
	case <-s.exitDone:
		return s.exitCode
	case <-s.ctx.Done():
		return 0
	}
}

func (s *hcSession) removeFromHC(forceKill bool) {
	s.rmOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if forceKill {
			_, _ = s.fc.TerminalKill(ctx, s.addr)
		} else if got, err := s.fc.TerminalGet(ctx, s.addr); err == nil && got != nil && got.State == "live" {
			_, _ = s.fc.TerminalKill(ctx, s.addr)
		}
		_, _ = s.fc.TerminalRm(ctx, s.addr)
		s.removeFromHerdrAppLayout()
	})
}

func (s *hcSession) Hangup(pid int, exited <-chan struct{}, fgDone <-chan struct{}) <-chan struct{} {
	s.SetOutputPaused(false)
	done := make(chan struct{})
	if pid > 0 && (s.startToken == "" || procid.Start(pid) == s.startToken) {
		_ = syscall.Kill(-pid, syscall.SIGHUP)
	}
	go func() {
		defer close(done)
		forceKill := false
		select {
		case <-s.exitDone:
		case <-exited:
		case <-time.After(killGrace):
			forceKill = true
			if pid > 0 && (s.startToken == "" || procid.Start(pid) == s.startToken) {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		}
		if fgDone != nil {
			<-fgDone
		}
		s.removeFromHC(forceKill)
	}()
	return done
}

func (s *hcSession) OnRename(title string) {
	if s.closed.Load() || s.fc == nil || s.addr == "" {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 1500*time.Millisecond)
	defer cancel()
	if s.placementDone != nil {
		select {
		case <-s.placementDone:
		case <-ctx.Done():
		}
	}
	var lc herdrcore.LayoutClient = s.fc
	if s.backend != nil {
		s.backend.beginTitleSync(s.addr, strings.TrimSpace(title))
		defer s.backend.endTitleSync(s.addr)
		lc = s.backend.layoutClientForAddr(s.fc, s.addr)
	}
	_ = herdrcore.SyncHerdrAppTitle(ctx, lc, s.addr, s.getWSName(), title)
}

func (s *hcSession) OnAttachAgent(run, launch string) error {
	if s.closed.Load() || s.fc == nil || s.addr == "" {
		return os.ErrClosed
	}
	gen := s.agentLabelGen.Add(1)
	s.agentLabelMu.Lock()
	defer s.agentLabelMu.Unlock()
	if s.closed.Load() {
		return os.ErrClosed
	}
	if s.agentLabelGen.Load() != gen {
		return errTerminalIdentityChanged
	}
	base := s.ctx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, 1500*time.Millisecond)
	defer cancel()
	_, err := s.fc.TerminalLabel(ctx, s.addr, map[string]string{
		"argo.run":    run,
		"argo.launch": launch,
	})
	return err
}

func (s *hcSession) OnReleaseAgent() {
	if s.closed.Load() || s.fc == nil || s.addr == "" {
		return
	}
	gen := s.agentLabelGen.Add(1)
	go func() {
		s.agentLabelMu.Lock()
		defer s.agentLabelMu.Unlock()
		if s.agentLabelGen.Load() != gen || s.closed.Load() {
			return
		}
		base := s.ctx
		if base == nil {
			base = context.Background()
		}
		ctx, cancel := context.WithTimeout(base, 2*time.Second)
		defer cancel()
		_, _ = s.fc.TerminalLabel(ctx, s.addr, map[string]string{
			"argo.run":    "",
			"argo.launch": "",
		})
	}()
}

func (s *hcSession) Close() error {
	s.ReleaseStartGate()
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	s.pauseMu.Lock()
	wasPaused := s.outputPaused
	s.outputPaused = false
	s.deferredCredit = 0
	if wasPaused && !s.external {
		setSlaveOutputPausedByPID(s.pid, s.startToken, false)
	}
	s.pauseMu.Unlock()
	s.cancel()
	select {
	case s.flushWake <- struct{}{}:
	default:
	}
	s.attMu.Lock()
	att := s.att
	s.att = nil
	s.attMu.Unlock()
	if att != nil {
		_ = att.Close()
	}
	return nil
}

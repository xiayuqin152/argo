package ptyd

import (
	"bytes"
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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/charmbracelet/x/ansi"
	"golang.org/x/sys/unix"

	"loom/internal/agent/store"
	"loom/internal/herdrcore"
	"loom/internal/hostenv"
	"loom/internal/paths"
	"loom/internal/procid"
	"loom/internal/worktreesetup"
)

const (
	hcAttachHistoryLines   = 5000
	hcInputChunkBytes      = 2048
	hcPlainInputChunkBytes = 64 << 10
	hcCreditBatchBytes     = 16 << 10
	hcUnreadHighWater      = 1024
	hcInputWaitMin         = 2 * time.Millisecond
	hcInputWaitMax         = 50 * time.Millisecond
)

var (
	unreadSlaveInput    = unreadSlaveInputByPID
	hcInputStallTimeout = 8 * time.Second
)

type ownedSocket struct {
	refs     int
	stopping chan struct{}
}

var (
	ownedSocketRefsMu sync.Mutex
	ownedSocketRefs   = map[string]*ownedSocket{}
)

func retainOwnedSocket(sock string) {
	ownedSocketRefsMu.Lock()
	s := ownedSocketRefs[sock]
	// A new user invalidates an in-flight idle check, even if it detaches
	// before the check returns. Once stop has been sent, wait for its reply.
	if s == nil || (s.refs == 0 && s.stopping == nil) {
		s = &ownedSocket{}
		ownedSocketRefs[sock] = s
	}
	s.refs++
	stopping := s.stopping
	ownedSocketRefsMu.Unlock()
	if stopping != nil {
		<-stopping
	}
}

// Only the last backend may stop an idle core. Neither RPC holds the lock
type hcOwnedStopper interface {
	TerminalList(context.Context, herdrcore.ListParams) (*herdrcore.ListResult, error)
	ServerStop(context.Context) (*herdrcore.StopResult, error)
}

type hcActiveStopper struct {
	fc *herdrcore.FramedClient
}

func (s hcActiveStopper) TerminalList(ctx context.Context, params herdrcore.ListParams) (*herdrcore.ListResult, error) {
	return s.fc.ActiveTerminalList(ctx, params)
}

func (s hcActiveStopper) ServerStop(ctx context.Context) (*herdrcore.StopResult, error) {
	return s.fc.ActiveServerStop(ctx)
}

type hcFallbackStopper struct {
	primary     hcOwnedStopper
	fallback    hcOwnedStopper
	useFallback bool
}

func isUnreachableHCSocketErr(err error) bool {
	return errors.Is(err, herdrcore.ErrNoSocket) || errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ENOTSOCK)
}

func (s *hcFallbackStopper) TerminalList(ctx context.Context, params herdrcore.ListParams) (*herdrcore.ListResult, error) {
	if !s.useFallback {
		res, err := s.primary.TerminalList(ctx, params)
		if err == nil || !isUnreachableHCSocketErr(err) {
			return res, err
		}
		s.useFallback = true
	}
	return s.fallback.TerminalList(ctx, params)
}

func (s *hcFallbackStopper) ServerStop(ctx context.Context) (*herdrcore.StopResult, error) {
	if !s.useFallback {
		res, err := s.primary.ServerStop(ctx)
		if err == nil || !isUnreachableHCSocketErr(err) {
			return res, err
		}
		s.useFallback = true
	}
	return s.fallback.ServerStop(ctx)
}

// across sockets. A detach releases its reference without a cleanup client.
func releaseOwnedSocket(sock string, stopper hcOwnedStopper) {
	ownedSocketRefsMu.Lock()
	s := ownedSocketRefs[sock]
	s.refs--
	if s.refs == 0 && stopper != nil {
		ownedSocketRefsMu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		live, err := stopper.TerminalList(ctx, herdrcore.ListParams{})
		ownedSocketRefsMu.Lock()
		if ownedSocketRefs[sock] != s {
			ownedSocketRefsMu.Unlock()
			return
		}
		if err == nil && len(live.Terminals) == 0 {
			s.stopping = make(chan struct{})
			ownedSocketRefsMu.Unlock()
			_, _ = stopper.ServerStop(ctx)
			ownedSocketRefsMu.Lock()
			close(s.stopping)
			s.stopping = nil
		}
	}
	if s.refs == 0 {
		delete(ownedSocketRefs, sock)
	}
	ownedSocketRefsMu.Unlock()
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

	docMu        sync.Mutex
	lastDocTitle map[string]string
	titleSyncing map[string]*hcTitleSync

	docWatchOnce   sync.Once
	docWatchCancel context.CancelFunc
	docWatchWG     sync.WaitGroup

	syncMu           sync.Mutex
	lastExternalSync time.Time
	probeClient      *herdrcore.Client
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

func (b *hcBackend) resolvedSocketCanonical() string {
	b.mu.Lock()
	sock := b.sockPath
	resolved := b.resolved
	b.mu.Unlock()
	if !resolved || sock == "" {
		return ""
	}
	return paths.Canonical(sock)
}

type hcDocTitle struct {
	addr, title       string
	version           uint64
	present, seedOnly bool
}

// A snapshot can arrive before doc.set replies. Keep the last observation
// for this address until we know which version our edit committed.
type hcTitleSync struct {
	active     int
	minVersion uint64
	pending    *hcDocTitle
}

func (s *hcSession) beginTitleSync(title string) *scopedLayoutClient {
	c := s.layoutClient()
	c.title = strings.TrimSpace(title)
	b := s.backend
	if b == nil {
		return c
	}
	b.docMu.Lock()
	defer b.docMu.Unlock()
	if b.lastDocTitle == nil {
		b.lastDocTitle = map[string]string{}
	}
	if b.titleSyncing == nil {
		b.titleSyncing = map[string]*hcTitleSync{}
	}
	if b.titleSyncing[s.addr] == nil {
		b.titleSyncing[s.addr] = &hcTitleSync{}
	}
	b.titleSyncing[s.addr].active++
	return c
}

func (c *scopedLayoutClient) endTitleSync() {
	b, addr := c.session.backend, c.session.addr
	if b == nil {
		return
	}
	b.docMu.Lock()
	state := b.titleSyncing[addr]
	state.active--
	if state.active != 0 {
		b.docMu.Unlock()
		return
	}
	pending := state.pending
	state.pending = nil
	if state.minVersion == 0 {
		delete(b.titleSyncing, addr)
	}
	publish := pending != nil && b.updateDocTitleLocked(*pending)
	b.docMu.Unlock()
	if publish {
		b.publishDocTitle(*pending)
	}
}

type hcLayoutClient interface {
	herdrcore.LayoutClient
	TerminalGet(context.Context, string) (*herdrcore.Terminal, error)
}

type scopedLayoutClient struct {
	hcLayoutClient
	instanceID string
	session    *hcSession
	title      string
	version    uint64
	recorded   bool
}

func (c *scopedLayoutClient) DocGet(ctx context.Context, name string) (*herdrcore.DocGetResult, error) {
	doc, err := c.hcLayoutClient.DocGet(ctx, name)
	if err == nil {
		c.version = doc.Version
	}
	return doc, err
}

// Cache only a confirmed edit, never a failed attempt at a recycled address.
// A matching title needs no doc.set. Reads during label repair must not
// advance the version of the local title.
func (c *scopedLayoutClient) recordTitle(version uint64) {
	s := c.session
	if c.recorded || s == nil || s.backend == nil {
		return
	}
	c.recorded = true
	b := s.backend
	b.docMu.Lock()
	defer b.docMu.Unlock()
	if state := b.titleSyncing[s.addr]; state != nil && version >= state.minVersion {
		state.minVersion = version
		b.lastDocTitle[s.addr] = c.title
	}
}

func (s *hcSession) checkLayoutTerminal(ctx context.Context) error {
	got, err := s.fc.TerminalGet(ctx, s.addr)
	if err != nil {
		return err
	}
	if s.closed.Load() || got.State != "live" || !s.matchesTerminal(got) {
		return errTerminalIdentityChanged
	}
	return nil
}

// The document version does not cover terminal identity. Recheck it on
// every CAS attempt, including retries after another client's edit.
func (c *scopedLayoutClient) DocSet(ctx context.Context, name string, value any, version uint64) (*herdrcore.DocSetResult, error) {
	s := c.session
	if s != nil {
		if err := s.checkLayoutTerminal(ctx); err != nil {
			return nil, err
		}
	}
	res, err := c.hcLayoutClient.DocSet(ctx, name, value, version)
	if err == nil {
		c.recordTitle(res.Version)
	}
	return res, err
}

func (c *scopedLayoutClient) TerminalLabel(ctx context.Context, addr string, labels map[string]string) (*herdrcore.Terminal, error) {
	// Explicit renames can target a Persona terminal. Bulk changes and
	// split siblings are limited to live terminals in our own instance.
	if s := c.session; s != nil && s.addr == addr {
		if err := s.checkLayoutTerminal(ctx); err != nil {
			return nil, err
		}
		// An existing placement belongs to the peer that created it.
		if labels[herdrcore.LabelHerdrTab] == "" {
			c.recordTitle(c.version)
		}
	} else {
		got, err := c.TerminalGet(ctx, addr)
		if err != nil {
			return nil, err
		}
		if got.Address != addr || got.State != "live" || c.instanceID == "" || ownedHCID(got, c.instanceID) == "" {
			return got, nil
		}
	}
	return c.hcLayoutClient.TerminalLabel(ctx, addr, labels)
}

func (c scopedLayoutClient) removeTerminals(ctx context.Context, addrs []string) error {
	// A removed terminal must still be absent. Natural exits may leave
	// the original finished terminal listed.
	s := c.session
	c.session = nil
	return herdrcore.RemoveHerdrAppTerminalsIf(ctx, &c, addrs, func(addr string) (bool, error) {
		got, err := c.TerminalGet(ctx, addr)
		if herdrcore.IsKind(err, "not_found") {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		return s != nil && got.State == "finished" && s.matchesTerminal(got), nil
	})
}

func (b *hcBackend) layoutClient(cl hcLayoutClient) *scopedLayoutClient {
	b.mu.Lock()
	defer b.mu.Unlock()
	return &scopedLayoutClient{hcLayoutClient: cl, instanceID: b.instanceID}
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

func (b *hcBackend) wakeParkedReaders(s *Server, targetID string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if !s.closed {
		for id, t := range s.terms {
			if (targetID == "" || targetID == id) && !t.removing {
				if sess, ok := t.sess.(*hcSession); ok && sess != nil {
					sess.signalReadRetry()
				}
			}
		}
	}
	s.mu.Unlock()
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
		b.mu.Lock()
		s := b.server
		closed := b.closed
		b.mu.Unlock()
		if !closed {
			b.wakeParkedReaders(s, "")
		}
		b.applyHerdrAppDocTitles(ctx, fc, !seeded)
		seeded = true
		for {
			ev, err := sub.Next(ctx)
			if err != nil {
				_ = sub.Close()
				// A restarted core may reuse earlier document versions.
				b.docMu.Lock()
				for addr, state := range b.titleSyncing {
					state.minVersion, state.pending = 0, nil
					if state.active == 0 {
						delete(b.titleSyncing, addr)
					}
				}
				b.docMu.Unlock()
				break
			}
			switch ev.Type {
			case "doc":
				var d struct {
					Name string `json:"name"`
				}
				if json.Unmarshal(ev.Data, &d) == nil && d.Name == herdrcore.HerdrAppDocName {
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
	// One coalesced snapshot may contain both our edit and a peer's
	// changes to other tabs or panes. Compare titles per address.
	titles := herdrcore.ExtractHerdrAppTabTitles(doc.Value)
	if titles == nil {
		return
	}
	var changes []hcDocTitle
	b.docMu.Lock()
	if b.lastDocTitle == nil {
		b.lastDocTitle = map[string]string{}
	}
	for addr, title := range titles {
		ch := hcDocTitle{addr: addr, title: title, version: doc.Version, present: true, seedOnly: seedOnly}
		if b.updateDocTitleLocked(ch) {
			changes = append(changes, ch)
		}
	}
	for addr := range b.titleSyncing {
		if _, ok := titles[addr]; !ok {
			b.updateDocTitleLocked(hcDocTitle{addr: addr, version: doc.Version})
		}
	}
	for addr := range b.lastDocTitle {
		if _, ok := titles[addr]; !ok && b.titleSyncing[addr] == nil {
			delete(b.lastDocTitle, addr)
		}
	}
	b.docMu.Unlock()
	for _, ch := range changes {
		b.publishDocTitle(ch)
	}
}

func (b *hcBackend) updateDocTitleLocked(ch hcDocTitle) bool {
	if state := b.titleSyncing[ch.addr]; state != nil {
		if ch.version < state.minVersion {
			return false
		}
		if state.active != 0 {
			state.pending = &ch
			return false
		}
		delete(b.titleSyncing, ch.addr)
	}
	if !ch.present {
		delete(b.lastDocTitle, ch.addr)
		return false
	}
	prev, seen := b.lastDocTitle[ch.addr]
	b.lastDocTitle[ch.addr] = ch.title
	return (!seen || prev != ch.title) && (!ch.seedOnly || ch.title != "")
}

func (b *hcBackend) publishDocTitle(ch hcDocTitle) {
	b.mu.Lock()
	s := b.server
	b.mu.Unlock()
	if s == nil {
		return
	}

	// A Persona tab may be discovered before or after the first snapshot.
	// Owned terminals seed from the manifest.
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	target := s.terms[externalTermIDPrefix+ch.addr]
	if target == nil || !target.meta.External || target.removing {
		target = nil
		if !ch.seedOnly {
			for _, t := range s.terms {
				if !t.removing && t.meta.HCAddr == ch.addr {
					target = t
					break
				}
			}
		}
	}
	s.mu.Unlock()
	if target == nil {
		return
	}

	// Check the binding across address reuse, without holding local locks
	// over an RPC. A newer snapshot or rename can win while it is in flight.
	sess, ok := target.sess.(*hcSession)
	if !ok {
		return
	}
	// An in-place handoff can keep both the terminal and its HC address.
	target.mu.Lock()
	agent := bytes.Clone(target.meta.Agent)
	target.mu.Unlock()
	ctx, cancel := context.WithTimeout(sess.ctx, 2*time.Second)
	err := sess.checkLayoutTerminal(ctx)
	cancel()
	s.mu.Lock()
	current := !s.closed && !target.removing && s.terms[target.meta.ID] == target
	s.mu.Unlock()
	b.docMu.Lock()
	if latest, present := b.lastDocTitle[ch.addr]; !present || latest != ch.title || b.titleSyncing[ch.addr] != nil {
		b.docMu.Unlock()
		return
	}
	if err != nil || !current {
		delete(b.lastDocTitle, ch.addr) // retry on the next snapshot
		b.docMu.Unlock()
		return
	}
	title := cleanTitle(ch.title)
	emit := true
	target.mu.Lock()
	if !bytes.Equal(agent, target.meta.Agent) {
		emit = false
	} else if len(agent) == 0 {
		if (title == "" && !target.pinned) || (target.pinned && (ch.seedOnly || target.meta.Title == title)) {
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
	evAgent := agent
	if len(evAgent) == 0 {
		evAgent = json.RawMessage("{}")
	}
	ev := Event{Type: "title", ID: target.meta.ID, Title: title, Source: herdrcore.HerdrAppDocName, Agent: evAgent}
	target.mu.Unlock()
	b.docMu.Unlock()
	if emit {
		s.publishFrom(target, ev)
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

// A shared core can also list other instances and remote machines. A list
// filter alone is not authority to adopt, kill or remove a terminal.
func ownedHCID(ht *herdrcore.Terminal, instanceID string) string {
	if ht.Address == "" || ht.Remote() || ht.Labels["argo.owned"] != "1" || ht.Labels["argo.instance"] != instanceID {
		return ""
	}
	return ht.Labels["argo.id"]
}

// A list and the subsequent cleanup use separate connections. Verify that
// the address still names the same owned terminal before acting on it.
func removeListedHC(ctx context.Context, cl *herdrcore.Client, listed *herdrcore.Terminal, instanceID string) bool {
	id := ownedHCID(listed, instanceID)
	if id == "" {
		return false
	}
	got, err := cl.TerminalGet(ctx, listed.Address)
	if err != nil || got.Address != listed.Address || ownedHCID(got, instanceID) != id || got.CreatedMs != listed.CreatedMs {
		return false
	}
	switch got.State {
	case "live":
		if listed.State != "live" || listed.PID == nil || got.PID == nil || *got.PID != *listed.PID {
			return false
		}
		if _, err := cl.TerminalKill(ctx, got.Address); err != nil {
			return false
		}
	case "finished":
	default:
		return false
	}
	_, err = cl.TerminalRm(ctx, got.Address)
	return err == nil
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

func buildHCRunParams(instanceID string, spec sessionStartSpec, gate string) herdrcore.RunParams {
	env := buildHCChildEnv(spec.Env)
	env["PWD"] = spec.CWD

	// terminal.run overlays env on the core's environment. An omitted key
	// would inherit the core launcher's value (e.g. Persona's CODEX_HOME).
	// Keep explicit empty values. NO_COLOR is always removed, as it is in
	// providers.ColorEnvironment, even when it came from the shared core.
	var setup string
	if gate != "" {
		setup = `{ IFS= read -r _ < "$1"; } 2>/dev/null || true; shift; `
	}
	unset := []string{"NO_COLOR"}
	// A shared core may have started inside another pane or login.
	keys := append(hostenv.TerminalKeys(), hostenv.WorktreeKeys()...)
	keys = append(keys, "SHELL", "HOME", "PATH", "CODEX_HOME", "CLAUDE_CONFIG_DIR", "ARGO_CLI_COMMAND",
		"ENV", "BASH_ENV", "ZDOTDIR", "LOOM_USER_ZDOTDIR", "LOOM_DEVICE_ENV",
		"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR")
	for _, key := range keys {
		if _, ok := env[key]; !ok {
			unset = append(unset, key)
		}
	}
	argv := []string{"/bin/sh", "-c", setup + "unset " + strings.Join(unset, " ") + `; exec "$@"`, "sh"}
	if gate != "" {
		argv = append(argv, gate)
	}
	return herdrcore.RunParams{
		Argv:     append(argv, spec.Command...),
		Cwd:      spec.CWD,
		Env:      env,
		Labels:   buildHCLabels(instanceID, spec),
		NoParent: true,
		NoNotify: true,
		Display:  (*herdrcore.Display)(spec.Display),
		Size: &herdrcore.InitialSize{
			Cols: uint16(spec.Cols),
			Rows: uint16(spec.Rows),
		},
	}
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
	var gateDir, gatePath string
	var gateFile *os.File
	if d, gerr := os.MkdirTemp("", "ahc-gate-"); gerr == nil {
		f := filepath.Join(d, "go")
		if unix.Mkfifo(f, 0600) == nil {
			if gf, oerr := os.OpenFile(f, syscall.O_RDWR|syscall.O_NONBLOCK, 0); oerr == nil {
				gateDir = d
				gateFile = gf
				gatePath = f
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

	params := buildHCRunParams(instanceID, spec, gatePath)
	hcTerm, err := fc.TerminalRun(ctx, params)
	if err != nil {
		return nil, mapHCStartError(err, spec.CWD, spec.OrigArgv0)
	}
	if ownedHCID(hcTerm, instanceID) != spec.ID {
		return nil, errTerminalIdentityChanged
	}

	sess, err := b.attachSession(ctx, fc, hcTerm, spec.Cols, spec.Rows, hcFresh, params.Display)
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
	layout := sess.beginTitleSync(title)
	placementDone := make(chan struct{})
	sess.placementDone = placementDone
	go func() {
		defer close(placementDone)
		defer layout.endTitleSync()
		placeCtx, placeCancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer placeCancel()
		_ = herdrcore.SyncHerdrAppPlacement(placeCtx, layout, cwd, wsName, title, addr)
	}()

	return sess, nil
}

type hcAttachMode int

const (
	hcFresh hcAttachMode = iota
	hcResume
	hcObserve
)

func (b *hcBackend) attachSession(
	ctx context.Context,
	fc *herdrcore.FramedClient,
	hcTerm *herdrcore.Terminal,
	cols, rows int,
	mode hcAttachMode,
	display *herdrcore.Display,
) (*hcSession, error) {
	var pid int
	if hcTerm.PID != nil {
		pid = *hcTerm.PID
	}
	startToken := ""
	if pid > 0 {
		startToken = procid.Start(pid)
	}
	resumed := mode != hcFresh
	if resumed && (hcTerm.State != "live" || startToken == "") {
		return nil, errors.New("cannot confirm live PID")
	}
	sessCtx, sessCancel := context.WithCancel(context.Background())
	sess := &hcSession{
		backend:    b,
		fc:         fc,
		addr:       hcTerm.Address,
		createdMs:  hcTerm.CreatedMs,
		external:   resumed && hcTerm.Labels["argo.owned"] == "",
		instanceID: hcTerm.Labels["argo.instance"],
		terminalID: hcTerm.Labels["argo.id"],
		pid:        pid,
		startToken: startToken,
		cols:       cols,
		rows:       rows,
		display:    display,
		mode:       mode,
		firstFrame: true,
		ctx:        sessCtx,
		cancel:     sessCancel,
		exitDone:   make(chan struct{}),
		readRetry:  make(chan struct{}, 1),
		flushWake:  make(chan struct{}, 1),
	}

	att, err := fc.Attach(ctx, sess.attachParams(resumed))
	if err != nil {
		if resumed {
			sessCancel()
			return nil, err
		}
		if herdrcore.IsKind(err, "finished") || herdrcore.IsKind(err, "not_found") {
			// Fast-exit race: command finished before terminal.attach executed.
			got, gerr := fc.TerminalGet(ctx, hcTerm.Address)
			if gerr != nil {
				sessCancel()
				return nil, gerr
			}
			if !sess.matchesTerminal(got) {
				sessCancel()
				return nil, errTerminalIdentityChanged
			}
			if got.State != "finished" {
				sessCancel()
				return nil, err
			}
			if got.PID != nil && *got.PID > 0 && sess.pid == 0 {
				sess.pid = *got.PID
				sess.startToken = procid.Start(sess.pid)
			}
			sess.loadFinalScreen(ctx, got)
			sess.recordExitCode(exitCodeFromHCTerminal(got))
			return sess, nil
		}
		sessCancel()
		sess.removeFromHC()
		return nil, err
	}

	if !sess.matchesTerminal(&att.Result.Terminal) {
		sessCancel()
		_ = att.Close()
		return nil, errTerminalIdentityChanged
	}
	if resumed && att.Result.Terminal.State == "finished" {
		sessCancel()
		_ = att.Close()
		return nil, errTerminalExited
	}
	sess.att = att
	if att.Result.Terminal.PID != nil && *att.Result.Terminal.PID > 0 && sess.pid == 0 {
		sess.pid = *att.Result.Terminal.PID
		sess.startToken = procid.Start(sess.pid)
	}
	sess.finishAttach(att)
	return sess, nil
}

// A finished attach reply can follow the last DATA without a separate
// CLOSE. Detach preserves that data for Read and prevents further writes.
func (s *hcSession) finishAttach(att *herdrcore.Attachment) bool {
	if att.Result.Terminal.State != "finished" {
		return false
	}
	_ = att.Detach()
	s.recordExitCode(exitCodeFromHCTerminal(&att.Result.Terminal))
	return true
}

// pruneDeadLayout removes missing local addresses and our own finished tabs
// from herdr-app without starting a core.
func (b *hcBackend) pruneDeadLayout() {
	b.mu.Lock()
	resolved := b.resolved
	sock := b.sockPath
	owned := b.owned
	instanceID := b.instanceID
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
	probe, err := b.probeForSocket(sock, owned)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = herdrcore.PruneDeadHerdrAppTerminals(ctx, probe, func(ht herdrcore.Terminal) bool {
		return ht.State == "finished" && ownedHCID(&ht, instanceID) != ""
	})
}

// probeForSocket returns a client that never starts a core.
func (b *hcBackend) probeForSocket(sock string, owned bool) (*herdrcore.Client, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if c := b.probeClient; c != nil && c.Socket == sock && c.Owned == owned {
		return c, nil
	}
	probe, err := herdrcore.NewClient(herdrcore.ClientOptions{
		Socket:       sock,
		Owned:        &owned,
		AutoStart:    false,
		DialTimeout:  500 * time.Millisecond,
		HelloTimeout: time.Second,
	})
	if err != nil {
		return nil, err
	}
	b.probeClient = probe
	return probe, nil
}

func hcStartLockHeld(sock string) bool {
	return herdrcore.StartLockHeld(sock)
}

func (b *hcBackend) candidateSocketCanonicalReadOnly() (string, error) {
	b.mu.Lock()
	resolved := b.resolved
	curSock := b.sockPath
	b.mu.Unlock()
	if resolved && curSock != "" {
		return paths.Canonical(curSock), nil
	}
	if raw := strings.TrimSpace(os.Getenv("ARGO_HC_SOCKET")); raw != "" {
		return paths.Canonical(raw), nil
	}
	sock, _, err := herdrcore.ResolveSocketReadOnly()
	if err != nil {
		return "", err
	}
	return paths.Canonical(sock), nil
}

func listForReadoption(probe *herdrcore.Client, sock, instanceID string, hasEntries bool) ([]herdrcore.Terminal, error) {
	params := herdrcore.ListParams{
		All: true,
		Labels: map[string]string{
			"argo.owned":    "1",
			"argo.instance": instanceID,
		},
	}
	// Reserve time for a second probe within the startup budget. During a hot
	// restart even the socket can disappear while the holders stay alive; if
	// .argo-hc-start.lock is actively held by HotRestart, wait up to 6s so live
	// terminals are never falsely evicted to restore.
	sawLock := hasEntries && hcStartLockHeld(sock)
	budget := 3 * time.Second
	if sawLock {
		budget = 6 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	first, cancelFirst := context.WithTimeout(ctx, 1500*time.Millisecond)
	list, err := probe.TerminalList(first, params)
	cancelFirst()
	if err != nil {
		firstErr := err
		time.Sleep(400 * time.Millisecond) // Same handoff window as FramedClient.
		list, err = probe.TerminalList(ctx, params)
		for err != nil && errors.Is(err, herdrcore.ErrNoSocket) && hasEntries && hcStartLockHeld(sock) && ctx.Err() == nil {
			sawLock = true
			time.Sleep(200 * time.Millisecond)
			list, err = probe.TerminalList(ctx, params)
		}
		if err != nil && errors.Is(err, herdrcore.ErrNoSocket) && sawLock && ctx.Err() == nil {
			list, err = probe.TerminalList(ctx, params)
		}
		if errors.Is(firstErr, herdrcore.ErrNoSocket) && errors.Is(err, herdrcore.ErrNoSocket) {
			if hasEntries && hcStartLockHeld(sock) {
				return nil, fmt.Errorf("herdr-core is restarting on %s: %w", sock, err)
			}
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("list terminals for readoption: %w", err)
		}
	}
	return list.Terminals, nil
}

// ClaimOrReadopt inspects ptyd-v1-terminals.json on Server.Listen without
// auto-starting herdr-core: any entry still live in herdr-core with matching
// instance, id, and live OS PID is readopted in place; dead entries move to
// ptyd-v1-restore.json. Also sweeps dead local tabs from herdr-app
// even when ptyd-v1-terminals.json is absent.
func (b *hcBackend) ClaimOrReadopt(s *Server, socket string, restorePaths RestorePaths) (int, error) {
	prev, err := readManifest(restorePaths.Manifest)
	if errors.Is(err, os.ErrNotExist) {
		b.pruneDeadLayout()
		return 0, nil
	}
	if err != nil {
		_ = os.Rename(restorePaths.Manifest, restorePaths.Manifest+".bad")
		return 0, err
	}

	b.mu.Lock()
	customProbe := b.probeClient.HasCustomDial()
	b.mu.Unlock()
	if len(prev.Terminals) > 0 && prev.HCSocket != "" && !customProbe {
		candCanon, cerr := b.candidateSocketCanonicalReadOnly()
		if cerr != nil {
			return 0, cerr
		}
		if paths.Canonical(prev.HCSocket) != candCanon {
			return 0, fmt.Errorf("herdr-core socket mismatch across ptyd restart: manifest=%s resolved=%s", prev.HCSocket, candCanon)
		}
	}

	b.mu.Lock()
	sock, owned, err := b.resolveSocketLocked()
	instanceID := b.instanceID
	customProbe = b.probeClient.HasCustomDial()
	b.mu.Unlock()
	if err != nil {
		return 0, err
	}
	if len(prev.Terminals) > 0 && prev.HCSocket != "" && !customProbe && paths.Canonical(prev.HCSocket) != paths.Canonical(sock) {
		return 0, fmt.Errorf("herdr-core socket mismatch across ptyd restart: manifest=%s resolved=%s", prev.HCSocket, paths.Canonical(sock))
	}
	probeClient, err := b.probeForSocket(sock, owned)
	if err != nil {
		return 0, err
	}
	terminals, err := listForReadoption(probeClient, sock, instanceID, len(prev.Terminals) > 0)
	if err != nil {
		// An inconclusive probe must leave both lists intact for a later claim.
		return 0, err
	}

	byID := map[string][]herdrcore.Terminal{}
	for _, ht := range terminals {
		id := ownedHCID(&ht, instanceID)
		if id == "" {
			continue
		}
		if ht.State == "finished" {
			rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Second)
			removeListedHC(rctx, probeClient, &ht, instanceID)
			rcancel()
			continue
		}
		byID[id] = append(byID[id], ht)
	}

	var dead []ManifestEntry
	var claimErr error
	readoptedCount := 0
	prevSet := make(map[string]bool, len(prev.Terminals))
	type readoptItem struct {
		entry ManifestEntry
		ht    herdrcore.Terminal
	}
	var batch []readoptItem
	for _, entry := range prev.Terminals {
		if prevSet[entry.ID] {
			continue
		}
		prevSet[entry.ID] = true
		matches := byID[entry.ID]
		switch len(matches) {
		case 0:
			dead = append(dead, entry)
		case 1:
			batch = append(batch, readoptItem{entry: entry, ht: matches[0]})
		default:
			claimErr = errors.Join(claimErr, fmt.Errorf("readopt terminal %s: multiple matching HC terminals", entry.ID))
		}
	}
	// Fallback pass: adopt any live owned herdr-core terminal for this instance
	// that was created during a legacy v1.0.74 CloseDetach window before manifest
	// freeze, so no live owned terminal can ever be left orphaned.
	for id, matches := range byID {
		if prevSet[id] || len(matches) != 1 {
			continue
		}
		if synth, ok := synthesizeUnmanifestedEntry(id, matches[0]); ok {
			batch = append(batch, readoptItem{entry: synth, ht: matches[0]})
		}
	}

	if len(batch) == 1 || customProbe {
		for _, item := range batch {
			if rerr := s.readoptHCTerminal(b, item.entry, item.ht); rerr != nil {
				claimErr = errors.Join(claimErr, fmt.Errorf("readopt terminal %s: %w", item.entry.ID, rerr))
				continue
			}
			readoptedCount++
		}
	} else if len(batch) > 1 {
		errs := make([]error, len(batch))
		var next atomic.Int64
		workers := min(len(batch), 6)
		var wg sync.WaitGroup
		work := func() {
			for {
				idx := int(next.Add(1) - 1)
				if idx >= len(batch) {
					return
				}
				errs[idx] = s.readoptHCTerminal(b, batch[idx].entry, batch[idx].ht)
			}
		}
		wg.Add(workers - 1)
		for i := 1; i < workers; i++ {
			go func() {
				defer wg.Done()
				work()
			}()
		}
		work()
		wg.Wait()
		for i, rerr := range errs {
			if rerr != nil {
				claimErr = errors.Join(claimErr, fmt.Errorf("readopt terminal %s: %w", batch[i].entry.ID, rerr))
				continue
			}
			readoptedCount++
		}
	}

	if claimErr != nil {
		return 0, claimErr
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
	if readoptedCount >= 4 && !customProbe {
		go b.pruneDeadLayout()
	} else {
		b.pruneDeadLayout()
	}
	return len(dead), nil
}

func synthesizeUnmanifestedEntry(id string, ht herdrcore.Terminal) (ManifestEntry, bool) {
	if id == "" || ht.Cwd == "" {
		return ManifestEntry{}, false
	}
	entry := ManifestEntry{
		ID:      id,
		WS:      ht.Labels["argo.ws"],
		Context: ht.Labels["argo.context"],
		CWD:     ht.Cwd,
		CwdNow:  ht.Cwd,
		Title:   ht.Title,
	}
	if ht.CreatedMs > 0 {
		entry.Created = time.UnixMilli(ht.CreatedMs).UTC()
	} else {
		entry.Created = time.Now().UTC()
	}
	if run := strings.TrimSpace(ht.Labels["argo.run"]); run != "" {
		launch := strings.TrimSpace(ht.Labels["argo.launch"])
		meta := map[string]any{"run": run}
		if launch != "" {
			meta["launch"] = launch
		}
		if m, err := store.ManifestReadOnly(run); err == nil {
			if m.Profile.Name != "" {
				meta["profile"] = m.Profile.Name
			}
			if m.Profile.Engine != "" {
				meta["engine"] = string(m.Profile.Engine)
			}
			if launch == "" && m.LaunchID != "" {
				meta["launch"] = m.LaunchID
			}
		}
		if raw, err := json.Marshal(meta); err == nil {
			entry.Agent = raw
		}
	}
	return entry, true
}

func (b *hcBackend) tryRetryUnclaimed(s *Server, p *persister) bool {
	if b == nil || s == nil || p == nil {
		return false
	}
	b.mu.Lock()
	customProbe := b.probeClient.HasCustomDial()
	closed := b.closed
	instanceID := b.instanceID
	b.mu.Unlock()
	if closed || customProbe {
		return false
	}
	now := time.Now()
	p.unclaimedMu.Lock()
	if p.retryingUnclmd || len(p.unclaimed) == 0 || (!p.lastRetryAt.IsZero() && now.Sub(p.lastRetryAt) < 500*time.Millisecond) {
		p.unclaimedMu.Unlock()
		return false
	}
	savedHC := p.unclaimedHCSocket
	if savedHC == "" {
		savedHC = p.hcSocket
	}
	p.retryingUnclmd = true
	p.lastRetryAt = now
	entries := slices.Clone(p.unclaimed)
	p.unclaimedMu.Unlock()
	defer func() {
		p.unclaimedMu.Lock()
		p.retryingUnclmd = false
		p.unclaimedMu.Unlock()
	}()

	if savedHC != "" {
		candCanon, cerr := b.candidateSocketCanonicalReadOnly()
		if cerr != nil || paths.Canonical(savedHC) != candCanon {
			return false
		}
	}
	b.mu.Lock()
	sock, owned, err := b.resolveSocketLocked()
	b.mu.Unlock()
	if err != nil || sock == "" || (savedHC != "" && paths.Canonical(savedHC) != paths.Canonical(sock)) {
		return false
	}

	probe, err := b.probeForSocket(sock, owned)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	listRes, err := probe.TerminalList(ctx, herdrcore.ListParams{
		All: true,
		Labels: map[string]string{
			"argo.owned":    "1",
			"argo.instance": instanceID,
		},
	})
	cancel()
	var terminals []herdrcore.Terminal
	if err == nil && listRes != nil {
		p.unclaimedMu.Lock()
		p.noSocketSince = time.Time{}
		p.unclaimedMu.Unlock()
		terminals = listRes.Terminals
	} else if errors.Is(err, herdrcore.ErrNoSocket) && !hcStartLockHeld(sock) {
		p.unclaimedMu.Lock()
		if p.noSocketSince.IsZero() {
			p.noSocketSince = now
			p.unclaimedMu.Unlock()
			return false
		}
		elapsed := now.Sub(p.noSocketSince)
		p.unclaimedMu.Unlock()
		if elapsed < 500*time.Millisecond {
			return false
		}
		terminals = nil
	} else {
		p.unclaimedMu.Lock()
		p.noSocketSince = time.Time{}
		p.unclaimedMu.Unlock()
		return false
	}

	byID := map[string][]herdrcore.Terminal{}
	finishedByID := map[string][]herdrcore.Terminal{}
	for _, ht := range terminals {
		id := ownedHCID(&ht, instanceID)
		if id == "" {
			continue
		}
		if ht.State == "finished" {
			finishedByID[id] = append(finishedByID[id], ht)
		} else {
			byID[id] = append(byID[id], ht)
		}
	}
	settled := map[string]bool{}
	var dead []ManifestEntry
	for _, entry := range entries {
		matches := byID[entry.ID]
		switch len(matches) {
		case 1:
			if s.readoptHCTerminal(b, entry, matches[0]) == nil {
				settled[entry.ID] = true
				p.removeUnclaimedIDs(map[string]bool{entry.ID: true})
			}
		case 0:
			if !hcStartLockHeld(sock) {
				dead = append(dead, entry)
			}
		}
	}
	if len(dead) > 0 {
		s.mu.Lock()
		closing := s.closed
		s.mu.Unlock()
		if !closing {
			uerr := UpdateRestorable(p.paths, func(pending []ManifestEntry) []ManifestEntry {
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
			if uerr == nil {
				deadSet := map[string]bool{}
				for _, e := range dead {
					deadSet[e.ID] = true
					settled[e.ID] = true
					for _, fht := range finishedByID[e.ID] {
						rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Second)
						removeListedHC(rctx, probe, &fht, instanceID)
						rcancel()
					}
				}
				p.removeUnclaimedIDs(deadSet)
			}
		}
	}
	if len(settled) == 0 {
		return false
	}
	s.changed()
	return true
}

func (s *Server) readoptHCTerminal(b *hcBackend, entry ManifestEntry, ht herdrcore.Terminal) error {
	s.mu.Lock()
	exists := s.terms[entry.ID] != nil
	s.mu.Unlock()
	if exists {
		return errors.New("duplicate terminal ID")
	}
	fc, _, _, err := b.ensureFramedClient()
	if err != nil {
		return err
	}
	cols, rows := clampSize(ht.Cols, ht.Rows)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := b.attachSession(ctx, fc, &ht, cols, rows, hcResume, nil)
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
	runLabel := ht.Labels["argo.run"]
	if curAtt := sess.currentAttachment(); curAtt != nil {
		runLabel = curAtt.Result.Terminal.Labels["argo.run"]
	}
	// Self-heal downgrade-reupgrade cycles for in-place Agents and detect a
	// regular _agent wrapper that already exec'd a login shell mid-restart.
	wrapperReplacedByShell := false
	if len(agentMeta) > 0 && runLabel != "" && ownerPID == 0 {
		var am struct {
			Run string `json:"run"`
		}
		if json.Unmarshal(agentMeta, &am) == nil && am.Run != "" {
			if m, merr := store.ManifestReadOnly(am.Run); merr == nil && m.InPlace {
				if rt, rerr := store.ReadLaunchRuntime(m); rerr == nil && rt.PID > 0 && rt.ProcessStart != "" {
					ownerPID = rt.PID
					ownerStart = rt.ProcessStart
				}
			}
		}
		if ownerPID == 0 && sess.pid > 0 && sess.pid != os.Getpid() {
			if args := procid.Args(sess.pid); len(args) > 0 && !slices.Contains(args, "_agent") {
				wrapperReplacedByShell = true
			}
		}
	}
	demoted := false
	ownerDead := ownerPID > 0 && (ownerStart == "" || procid.Start(ownerPID) != ownerStart)
	if len(agentMeta) > 0 && (runLabel == "" || ownerDead || wrapperReplacedByShell) {
		endedAgent = agentMeta
		agentMeta = nil
		ownerPID = 0
		ownerStart = ""
		cmdArgv = append([]string(nil), s.loginArgv...)
		demoted = true
		if (ownerDead || wrapperReplacedByShell) && runLabel != "" {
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
		shellEnv:        restoreReadoptShellEnv(entry.ShellEnv, entry.CWD, len(agentMeta) > 0),
		shellStart:      sess.startToken,
		streamEpoch:     newStreamEpoch(),
		readopted:       true,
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
	t.refreshAgentMetaCacheLocked()
	t.cond = sync.NewCond(&t.mu)
	sess.BindTerminal(t)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = sess.Close()
		return errors.New("ptyd is shutting down")
	}
	if s.terms[t.meta.ID] != nil {
		s.mu.Unlock()
		_ = sess.Close()
		return errors.New("duplicate terminal ID")
	}
	s.terms[t.meta.ID] = t
	s.mu.Unlock()

	go t.readLoop()
	go t.waitLoop()
	go t.inputLoop()
	if ownerPID > 0 {
		t.startAgentOwnerWatcher(ownerPID, ownerStart)
	}
	b.mu.Lock()
	customProbe := b.probeClient.HasCustomDial()
	b.mu.Unlock()
	if !customProbe {
		// Wait briefly for herdr-core's initial hcResume redraw frame to land in
		// t.replay so immediate browser reconnect snapshots are never blank.
		for deadline := time.Now().Add(80 * time.Millisecond); time.Now().Before(deadline); time.Sleep(4 * time.Millisecond) {
			t.mu.Lock()
			ready := t.replay.End() > 0 || t.outputDone || t.outputError != ""
			t.mu.Unlock()
			if ready {
				break
			}
		}
	}
	return nil
}

func restoreReadoptShellEnv(saved []string, cwd string, isAgent bool) []string {
	if len(saved) > 0 {
		return slices.Clone(saved)
	}
	if !isAgent || cwd == "" {
		return nil
	}
	return sanitizeManifestShellEnv(worktreesetup.EnvForDir(cwd))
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

	// A targeted lookup only discovers one address. Only a full scan can
	// satisfy another list, including callers waiting for a long scan.
	if targetID == "" {
		if time.Since(b.lastExternalSync) < 200*time.Millisecond {
			return
		}
		defer func() { b.lastExternalSync = time.Now() }()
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
			return
		}
		terminals = res.Terminals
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
		probe, err := b.probeForSocket(sock, owned)
		if err != nil {
			return
		}
		res, err := probe.TerminalList(ctx, herdrcore.ListParams{All: false})
		if err != nil || res == nil {
			return
		}
		terminals = res.Terminals
	}
	// A successful list can wake readers parked during a core restart.
	// Include missing addresses: a terminal closed while offline will be
	// absent from the live list, but terminal.get can confirm its exit.
	b.wakeParkedReaders(s, targetID)
	for _, ht := range terminals {
		if ht.Address == "" || ht.Remote() || ht.State != "live" || ht.Labels["argo.owned"] != "" {
			continue
		}
		if wantAddr != "" && ht.Address != wantAddr {
			continue
		}
		if ht.PID == nil || *ht.PID <= 0 {
			continue
		}
		id := externalTermIDPrefix + ht.Address
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return
		}
		existing := s.terms[id]
		if existing != nil && (existing.removing || !existing.meta.External) {
			s.mu.Unlock()
			continue
		}
		s.mu.Unlock()
		if existing != nil {
			existing.mu.Lock()
			attached := existing.meta.Alive && existing.outputError == ""
			old, ok := existing.sess.(*hcSession)
			existing.mu.Unlock()
			if attached && ok && old.matchesTerminal(&ht) {
				continue
			}
		}
		_ = s.adoptExternalHCTerminal(b, ht, existing)
	}
}

func (s *Server) adoptExternalHCTerminal(b *hcBackend, ht herdrcore.Terminal, stale *terminal) error {
	fc, _, _, err := b.ensureFramedClient()
	if err != nil {
		return err
	}
	cols, rows := clampSize(ht.Cols, ht.Rows)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	sess, err := b.attachSession(ctx, fc, &ht, cols, rows, hcObserve, nil)
	if err != nil {
		return err
	}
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
		autoTitle:   autoTitle,
		streamEpoch: newStreamEpoch(),
		sess:        sess,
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
	t.cond = sync.NewCond(&t.mu)
	sess.BindTerminal(t)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = sess.Close()
		return errors.New("ptyd is shutting down")
	}
	// The old session remains usable if the replacement attach failed.
	if s.terms[id] != stale || (stale != nil && stale.removing) {
		s.mu.Unlock()
		_ = sess.Close()
		return nil
	}
	// The document watcher can also win the race with discovery. Never
	// transfer a local override to another process reusing the address.
	if stale == nil {
		b.docMu.Lock()
		name := b.lastDocTitle[ht.Address]
		b.docMu.Unlock()
		if title := cleanTitle(name); title != "" {
			t.meta.Title, t.pinned = title, true
		}
	} else if old, ok := stale.sess.(*hcSession); ok &&
		old.pid == sess.pid && old.startToken == sess.startToken && old.createdMs == sess.createdMs {
		stale.mu.Lock()
		if stale.pinned {
			t.meta.Title, t.pinned = stale.meta.Title, true
		}
		stale.mu.Unlock()
	}
	t.titleSig = titleSignature(t.meta.Title)
	s.terms[id] = t
	s.publishLocked(Event{Type: "created", ID: id})
	s.mu.Unlock()
	if stale != nil {
		stale.detaching.Store(true)
		stale.close()
	}

	go t.readLoop()
	go t.waitLoop()
	go t.inputLoop()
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
		probe, err := b.probeForSocket(sock, owned)
		if err != nil {
			return
		}
		lc = b.layoutClient(probe)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// Sync matching space names in herdr-app (which also refreshes "where" for
	// our terminals inside those spaces).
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
	b.close(nil)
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
		srv := b.server
		b.mu.Unlock()

		b.stopDocWatch()
		if fc != nil {
			fc.DisableReconnect()
			defer func() { _ = fc.Close() }()
		}

		var stopper hcOwnedStopper
		if retained {
			defer func() { releaseOwnedSocket(sock, stopper) }()
		}
		if newClient == nil || sock == "" {
			return
		}

		cleanClient, err := newClient(herdrcore.ClientOptions{
			Socket:    sock,
			Owned:     &owned,
			AutoStart: false,
		})
		if err != nil {
			if owned && fc != nil {
				stopper = hcActiveStopper{fc: fc}
			}
			return
		}
		if owned && fc != nil {
			stopper = &hcFallbackStopper{primary: cleanClient, fallback: hcActiveStopper{fc: fc}}
		} else {
			stopper = cleanClient
		}

		// Sweep any remaining argo.owned == "1" && argo.instance == instanceID terminals
		// and prune their tabs from herdr-app in one batched CAS update.
		cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer ccancel()
		var unclaimed map[string]bool
		if srv != nil {
			unclaimed = srv.unclaimedIDs()
		}
		if listRes, lerr := cleanClient.TerminalList(cctx, herdrcore.ListParams{
			All: true,
			Labels: map[string]string{
				"argo.owned":    "1",
				"argo.instance": instanceID,
			},
		}); lerr == nil {
			addrs := make([]string, 0, len(listRes.Terminals))
			for _, ht := range listRes.Terminals {
				if id := ownedHCID(&ht, instanceID); id != "" && unclaimed[id] {
					continue
				}
				if removeListedHC(cctx, cleanClient, &ht, instanceID) {
					addrs = append(addrs, ht.Address)
				}
			}
			if len(addrs) > 0 {
				_ = b.layoutClient(cleanClient).removeTerminals(cctx, addrs)
			}
		}
	})
}

const hcMaxRetainedReadBufCap = 64 << 10

type hcQueuedEvent struct {
	att *herdrcore.Attachment
	ev  herdrcore.AttachEvent
}

var hcCanceledCtx = func() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}()

func drainLeadingResizes(att *herdrcore.Attachment) (resizes [][2]int, peeked herdrcore.AttachEvent, hasPeeked bool) {
	for att.HasQueued() {
		ev, err := att.NextWithManualCredit(hcCanceledCtx)
		if err != nil {
			return resizes, herdrcore.AttachEvent{}, false
		}
		if ev.Kind == herdrcore.FrameResize {
			if ev.Cols >= 2 && ev.Rows >= 1 {
				resizes = append(resizes, [2]int{int(ev.Cols), int(ev.Rows)})
			}
			continue
		}
		return resizes, ev, true
	}
	return resizes, herdrcore.AttachEvent{}, false
}

type hcSession struct {
	backend       *hcBackend
	fc            *herdrcore.FramedClient
	addr          string
	createdMs     int64
	instanceID    string
	terminalID    string
	pid           int
	startToken    string
	external      bool
	mode          hcAttachMode // initial attach and background reconnect policy
	wsName        string
	placementDone <-chan struct{}
	releaseGate   func()

	reattachMu writeLock
	display    *herdrcore.Display // guarded by reattachMu after the initial attach

	// extResizeMu serializes external FrameResize application (s.extResizeGen +
	// t.applyExternalResize) against hcSession.Resize generation sampling and
	// post-write commit. Lock order: reattachMu -> extResizeMu -> pauseMu -> attMu;
	// extResizeMu -> tr.mu -> t.mu (never held across network I/O).
	extResizeMu sync.Mutex

	attMu        sync.Mutex
	att          *herdrcore.Attachment
	draining     []*herdrcore.Attachment // frames received on previous channels, in order
	peeked       []hcQueuedEvent         // first non-resize event popped while draining leading resizes
	cols         int
	rows         int
	extResizeGen uint64
	term         *terminal

	ctx    context.Context
	cancel context.CancelFunc
	closed atomic.Bool

	// Read-loop owned state (never mutated outside Read()).
	readBuf    []byte
	readOff    int
	readBufAtt *herdrcore.Attachment // credit for a split data frame belongs to its original channel
	firstFrame bool
	sawOutput  bool
	eofReached bool

	exitOnce sync.Once
	exitCode int
	exitDone chan struct{}

	rmOnce           sync.Once
	layoutRemoveOnce sync.Once
	readRetry        chan struct{} // a client attached or a writer replaced the HC channel
	flushWake        chan struct{}
	lastWriteNano    atomic.Int64
	readBytes        atomic.Int64

	pauseMu        sync.Mutex
	outputPaused   bool
	deferredCredit uint32

	agentLabelMu  sync.Mutex
	agentLabelGen atomic.Uint64
}

// The address alone can be reused between a list/get and terminal.attach,
// or across a restart. Check the returned identity before using the channel.
func (s *hcSession) matchesTerminal(ht *herdrcore.Terminal) bool {
	if ht.Address != s.addr || (s.createdMs != 0 && ht.CreatedMs != s.createdMs) {
		return false
	}
	if s.external {
		if ht.Labels["argo.owned"] != "" {
			return false
		}
	} else if ownedHCID(ht, s.instanceID) != s.terminalID {
		return false
	}
	switch ht.State {
	case "finished":
		return ht.PID == nil || *ht.PID == 0 || s.pid == 0 || *ht.PID == s.pid
	case "live":
		if s.pid == 0 {
			return true // A fresh terminal.run can lack the PID until attach.
		}
		if ht.PID == nil || *ht.PID != s.pid {
			return false
		}
		// The process can exit between the HC reply and this check.
		current := procid.Start(s.pid)
		return current == "" || s.startToken == "" || current == s.startToken
	}
	return false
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

func (s *hcSession) layoutClient() *scopedLayoutClient {
	if s.backend == nil {
		return &scopedLayoutClient{hcLayoutClient: s.fc, instanceID: s.instanceID, session: s}
	}
	c := s.backend.layoutClient(s.fc)
	c.session = s
	return c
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
		_ = s.layoutClient().removeTerminals(ctx, []string{s.addr})
	})
}

func (s *hcSession) currentAttachment() *herdrcore.Attachment {
	s.attMu.Lock()
	att := s.att
	s.attMu.Unlock()
	return att
}

func (s *hcSession) hasPeekedLocked(att *herdrcore.Attachment) bool {
	for i := range s.peeked {
		if s.peeked[i].att == att {
			return true
		}
	}
	return false
}

func (s *hcSession) hasQueuedLocked(att *herdrcore.Attachment) bool {
	return s.hasPeekedLocked(att) || att.HasQueued()
}

func (s *hcSession) takePeeked(att *herdrcore.Attachment) (herdrcore.AttachEvent, bool) {
	s.attMu.Lock()
	defer s.attMu.Unlock()
	for i := range s.peeked {
		if s.peeked[i].att == att {
			ev := s.peeked[i].ev
			copy(s.peeked[i:], s.peeked[i+1:])
			s.peeked[len(s.peeked)-1] = hcQueuedEvent{}
			s.peeked = s.peeked[:len(s.peeked)-1]
			return ev, true
		}
	}
	return herdrcore.AttachEvent{}, false
}

// A writer can switch channels before Read has drained the previous one.
// Detached channels receive no more frames, so retire them once empty.
func (s *hcSession) readAttachment() *herdrcore.Attachment {
	s.attMu.Lock()
	defer s.attMu.Unlock()
	for len(s.draining) != 0 {
		att := s.draining[0]
		if s.hasQueuedLocked(att) {
			return att
		}
		s.draining[0] = nil
		s.draining = s.draining[1:]
	}
	return s.att
}

func (s *hcSession) recordExitCode(code int) {
	s.exitOnce.Do(func() {
		s.exitCode = code
		close(s.exitDone)
	})
}

func (s *hcSession) fetchFinalScreenIfEmpty() {
	if s.sawOutput {
		return
	}
	rctx, rcancel := context.WithTimeout(s.ctx, 2*time.Second)
	defer rcancel()
	got, err := s.fc.TerminalGet(rctx, s.addr)
	if err != nil || !s.matchesTerminal(got) || (s.external && got.State != "finished") {
		return
	}
	s.loadFinalScreen(rctx, got)
}

func (s *hcSession) loadFinalScreen(ctx context.Context, got *herdrcore.Terminal) {
	var synth []byte
	if got.Title != "" {
		synth = append(synth, ("\x1b]0;" + got.Title + "\x07")...)
	}
	if readRes, rerr := s.fc.TerminalRead(ctx, s.addr, hcAttachHistoryLines); rerr == nil && readRes.Text != "" {
		// terminal.read carries no identity. The address may have been
		// reused since the get that supplied the exit status.
		if current, err := s.fc.TerminalGet(ctx, s.addr); err == nil && s.matchesTerminal(current) {
			text := strings.ReplaceAll(readRes.Text, "\n", "\r\n")
			if !strings.HasSuffix(text, "\r\n") {
				text += "\r\n"
			}
			synth = append(synth, text...)
		}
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

func (s *hcSession) attachParams(resumed bool) herdrcore.AttachParams {
	s.attMu.Lock()
	defer s.attMu.Unlock()
	p := herdrcore.AttachParams{
		Terminal:            s.addr,
		Cols:                uint16(s.cols),
		Rows:                uint16(s.rows),
		History:             hcAttachHistoryLines,
		ResizeNotifications: true,
		Resumed:             resumed,
		ManualCredit:        true,
		Display:             s.display,
	}
	if s.mode == hcObserve {
		p.Observe, p.History, p.Display = true, 0, nil
	}
	return p
}

// Background reconnects return discovered terminals to observation. Only an
// explicit interaction can switch a live observer to an interactive channel.
func (s *hcSession) reattach(ctx context.Context, failedAtt *herdrcore.Attachment, activate bool) (*herdrcore.Attachment, error) {
	if err := s.reattachMu.LockContext(ctx, s.ctx.Done()); err != nil {
		return nil, err
	}
	defer s.reattachMu.Unlock()
	if s.closed.Load() {
		return nil, os.ErrClosed
	}
	cur := s.currentAttachment()
	if cur == nil || (cur != failedAtt && (!activate || !cur.Observing())) {
		return cur, nil
	}
	select {
	case <-s.exitDone:
		return nil, nil
	default:
	}

	rctx, rcancel := context.WithTimeout(ctx, 6*time.Second)
	defer rcancel()
	stop := context.AfterFunc(s.ctx, rcancel)
	defer stop()

	got, err := s.fc.TerminalGet(rctx, s.addr)
	if err != nil {
		return nil, err
	}
	if !s.matchesTerminal(got) {
		return nil, errTerminalIdentityChanged
	}
	if got.State == "finished" {
		s.recordExitCode(exitCodeFromHCTerminal(got))
		return nil, nil
	}

	params := s.attachParams(true)
	if activate && params.Observe {
		params.Observe, params.Display = false, s.display
		cols, rows := clampSize(got.Cols, got.Rows)
		params.Cols, params.Rows = uint16(cols), uint16(rows)
	}
	newAtt, err := s.fc.Attach(rctx, params)
	if err != nil {
		if herdrcore.IsKind(err, "finished") || herdrcore.IsKind(err, "not_found") {
			if fin, gerr := s.fc.TerminalGet(rctx, s.addr); gerr == nil && s.matchesTerminal(fin) && fin.State == "finished" {
				s.recordExitCode(exitCodeFromHCTerminal(fin))
				return nil, nil
			}
		}
		return nil, err
	}
	if !s.matchesTerminal(&newAtt.Result.Terminal) {
		_ = newAtt.Close()
		return nil, errTerminalIdentityChanged
	}
	finished := s.finishAttach(newAtt)
	leadingResizes, peekedEv, hasPeeked := drainLeadingResizes(newAtt)

	// Stop new delivery before testing the queue. An idle reader wakes
	// on EOF and, under reattachMu, picks up the new channel.
	_ = cur.Detach()
	s.extResizeMu.Lock()
	s.pauseMu.Lock()
	s.attMu.Lock()
	if s.closed.Load() {
		s.attMu.Unlock()
		s.pauseMu.Unlock()
		s.extResizeMu.Unlock()
		if hasPeeked {
			peekedEv.Release()
		}
		_ = newAtt.Close()
		return nil, os.ErrClosed
	}
	if s.hasQueuedLocked(cur) {
		s.draining = append(s.draining, cur)
	}
	if hasPeeked {
		s.peeked = append(s.peeked, hcQueuedEvent{att: newAtt, ev: peekedEv})
	}
	s.att = newAtt
	s.deferredCredit = 0
	var applyTerm *terminal
	if len(leadingResizes) > 0 {
		last := leadingResizes[len(leadingResizes)-1]
		s.cols, s.rows = last[0], last[1]
		s.extResizeGen += uint64(len(leadingResizes))
		applyTerm = s.term
	}
	s.signalReadRetry()
	s.attMu.Unlock()
	s.pauseMu.Unlock()
	if applyTerm != nil {
		for _, sz := range leadingResizes {
			applyTerm.applyExternalResize(sz[0], sz[1])
		}
	}
	s.extResizeMu.Unlock()
	if finished {
		return nil, nil
	}
	return newAtt, nil
}

func retryableHCReattach(err error) bool {
	return herdrcore.IsKind(err, "unavailable") || errors.Is(err, herdrcore.ErrDisconnected) ||
		errors.Is(err, herdrcore.ErrBusy) || errors.Is(err, herdrcore.ErrNoSocket) ||
		errors.Is(err, context.DeadlineExceeded)
}

func (s *hcSession) signalReadRetry() {
	select {
	case s.readRetry <- struct{}{}:
	default:
	}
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
	if s.currentAttachment() != att {
		s.pauseMu.Unlock()
		return
	}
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
	// Returning the cursor home does not imply the screen was empty.
	paint := string(b[1:])
	return strings.HasSuffix(paint, "\x1b[1;1H\x1b[0m\x1b[?9001l") &&
		!strings.Contains(paint, "\x1b]") && ansi.Strip(paint) == ""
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
			if s.readBufAtt != nil {
				s.readBytes.Add(int64(n))
				s.grantCredit(s.readBufAtt, uint32(n))
				if len(s.readBuf) == 0 {
					s.readBufAtt = nil
				}
			}
			return n, nil
		}
		if s.eofReached {
			return 0, io.EOF
		}

		att := s.readAttachment()
		if att == nil {
			s.eofReached = true
			return 0, io.EOF
		}
		var ev herdrcore.AttachEvent
		var err error
		if peeked, ok := s.takePeeked(att); ok {
			ev = peeked
		} else {
			if !att.HasQueued() {
				s.flushCredit(att)
			}
			ev, err = att.NextWithManualCredit(s.ctx)
		}
		if err == nil && ev.Kind == herdrcore.FrameClose {
			if code, ok := exitCodeFromCloseInfo(ev.Close); ok {
				// Serialize with the switch: the old observer can confirm the
				// exit while the new channel still has output to drain.
				s.reattachMu.Lock()
				s.eofReached = att == s.currentAttachment()
				s.recordExitCode(code)
				s.reattachMu.Unlock()
				if s.eofReached {
					s.fetchFinalScreenIfEmpty()
				}
				continue
			}
			// Only the channel closed. Check the terminal before declaring
			// process exit (which would also hang up its process group).
			err = herdrcore.ErrDisconnected
		}
		if err != nil {
			if s.closed.Load() {
				return 0, os.ErrClosed
			}
			if errors.Is(err, herdrcore.ErrDisconnected) || errors.Is(err, io.EOF) {
				// This attempt covers earlier events. Keep any that arrive
				// during the RPC, including a refresh racing its last reply.
				select {
				case <-s.readRetry:
				default:
				}
				var next *herdrcore.Attachment
				next, err = s.reattach(s.ctx, att, false)
				if err == nil {
					if next == nil && att == s.currentAttachment() {
						s.fetchFinalScreenIfEmpty()
						s.eofReached = true
					}
					continue
				}
				if retryableHCReattach(err) {
					if s.waitAfterReadFailure(s.readRetry) {
						continue
					}
					return 0, err
				}
			}
			go s.waitAfterReadFailure(nil)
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
			if isFirst && s.mode == hcFresh && isBlankInitialRedraw(ev.Data) {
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
				s.readBufAtt = att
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
						s.readBufAtt = att
					}
				}
			}
			if n > 0 {
				s.readBytes.Add(int64(n))
				s.grantCredit(att, uint32(n))
			}
			return n, nil

		case herdrcore.FrameResize:
			s.applyExternalResize(att, int(ev.Cols), int(ev.Rows))
		}
	}
}

// Watch the original PID, never poll HC. For a transient failure the single
// reader can resume on demand or collect a confirmed exit from a writer.
// A permanent read error leaves only the exit watch running (retry == nil).
func (s *hcSession) waitAfterReadFailure(retry <-chan struct{}) bool {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-s.exitDone:
			return true
		case <-s.ctx.Done():
			return false
		case <-retry:
			return true
		case <-ticker.C:
			if s.pid <= 0 || s.startToken == "" || procid.Start(s.pid) != s.startToken {
				s.recordExitCode(128 + int(syscall.SIGHUP))
				return false
			}
		}
	}
}

func (s *hcSession) writeChunkNoReconnect(ctx context.Context, data []byte, user bool) (*herdrcore.Attachment, error) {
	att := s.currentAttachment()
	if att == nil {
		return nil, errTerminalExited
	}
	err := att.WriteInputContext(ctx, data, user)
	if err == nil {
		s.lastWriteNano.Store(time.Now().UnixNano())
		return att, nil
	}
	return att, err
}

func (s *hcSession) WriteInput(t *terminal, data []byte, user bool, handoff uint64, check func() error) error {
	return s.WriteInputContext(context.Background(), t, queuedInput{data: data, user: user, handoff: handoff, intSeq: t.interruptSeq.Load()}, check)
}

func (s *hcSession) WriteInputContext(ctx context.Context, t *terminal, in queuedInput, check func() error) error {
	data, user, handoff, startIntSeq := in.data, in.user, in.handoff, in.intSeq
	activate := user || in.delivery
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
		// shared write slot) while keeping t.inputMu held for handoff atomicity.
		t.mu.Unlock()
		att, err := s.writeChunkNoReconnect(ctx, chunk, user)
		if err != nil {
			t.inputMu.Unlock()
			retry := errors.Is(err, herdrcore.ErrDisconnected) || errors.Is(err, net.ErrClosed) || (activate && errors.Is(err, herdrcore.ErrReadOnly))
			if !reattachedForChunk && retry && !s.closed.Load() {
				if cerr := ctx.Err(); cerr != nil {
					return cerr
				}
				if multiChunk && t.interruptSeq.Load() != startIntSeq {
					return errInputInterrupted
				}
				next, rerr := s.reattach(ctx, att, activate)
				if rerr != nil {
					return rerr
				}
				if next == nil {
					return exitedErr()
				}
				reattachedForChunk = true
				continue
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
	if _, err := s.writeChunkNoReconnect(s.ctx, data, false); err != nil {
		return err
	}
	t.recordStartupStageLocked(stage, at)
	log.Printf("ptyd: native trust stage %d terminal=%s bytes=%d", stage, t.meta.ID, len(data))
	return nil
}

func (s *hcSession) setDisplay(d Display) error {
	// Serialize only with this terminal's other reports and reattaches. A
	// concurrent reconnect either includes this update or gets it on its new
	// channel. No terminal state lock is held during the framed write.
	s.reattachMu.Lock()
	att := s.currentAttachment()
	if s.closed.Load() || att == nil {
		s.reattachMu.Unlock()
		return os.ErrClosed
	}
	facts := herdrcore.Display(d)
	// Send only the reported fields. A replacement viewer needs the cell
	// that HC would retain on this channel when an update omits it.
	latest := facts
	if latest.Cell == nil && s.display != nil {
		latest.Cell = s.display.Cell
	}
	s.display = &latest
	if att.Observing() {
		// Keep the viewer's facts for activation without taking ownership.
		s.reattachMu.Unlock()
		return nil
	}
	err := att.Facts(facts)
	s.reattachMu.Unlock()
	if errors.Is(err, herdrcore.ErrDisconnected) {
		// The resumed attach carries the latest facts. Never replay the frame.
		_, err = s.reattach(s.ctx, att, false)
	}
	return err
}

func (s *hcSession) applyExternalResize(att *herdrcore.Attachment, cols, rows int) {
	if cols < 2 || rows < 1 {
		return
	}
	s.extResizeMu.Lock()
	defer s.extResizeMu.Unlock()
	s.attMu.Lock()
	if att != s.att {
		s.attMu.Unlock()
		return
	}
	s.cols, s.rows = cols, rows
	s.extResizeGen++
	t := s.term
	s.attMu.Unlock()
	if t != nil {
		t.applyExternalResize(cols, rows)
	}
}

func (s *hcSession) sampleResizeGen() (*herdrcore.Attachment, uint64) {
	s.extResizeMu.Lock()
	defer s.extResizeMu.Unlock()
	s.attMu.Lock()
	att := s.att
	gen := s.extResizeGen
	term := s.term
	s.attMu.Unlock()
	if term != nil {
		term.markResizeSend()
	}
	return att, gen
}

func (s *hcSession) Resize(cols, rows int) error {
	att, gen := s.sampleResizeGen()
	if s.closed.Load() || att == nil {
		return os.ErrClosed
	}
	err := att.Resize(uint16(cols), uint16(rows))
	if errors.Is(err, herdrcore.ErrDisconnected) || errors.Is(err, herdrcore.ErrReadOnly) {
		att, err = s.reattach(s.ctx, att, true)
		if err != nil {
			return err
		}
		if att == nil {
			return errTerminalExited
		}
		att, gen = s.sampleResizeGen()
		if s.closed.Load() || att == nil {
			return os.ErrClosed
		}
		err = att.Resize(uint16(cols), uint16(rows))
	}
	if err != nil {
		return err
	}
	s.extResizeMu.Lock()
	s.attMu.Lock()
	if s.att == att && s.extResizeGen == gen {
		s.cols, s.rows = cols, rows
	}
	s.attMu.Unlock()
	s.extResizeMu.Unlock()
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
	if got, err := s.fc.TerminalGet(gctx, s.addr); err == nil && s.matchesTerminal(got) && got.Foreground != nil && got.Foreground.PID > 0 {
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
	att := s.currentAttachment()
	s.pauseMu.Unlock()
	if credit > 0 && att != nil {
		_ = att.Credit(credit)
	}
}

func (s *hcSession) Wait() int {
	select {
	case <-s.exitDone:
		// Wait starts after Start has installed placementDone, including
		// for commands that finished before the original attach.
		if !s.external {
			go s.removeFromHerdrAppLayout()
		}
		return s.exitCode
	case <-s.ctx.Done():
		return 0
	}
}

func (s *hcSession) removeFromHC() {
	s.rmOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		got, err := s.fc.TerminalGet(ctx, s.addr)
		if err != nil || !s.matchesTerminal(got) {
			return
		}
		if got.State == "live" {
			if _, err := s.fc.TerminalKill(ctx, s.addr); err != nil {
				return
			}
		}
		if _, err := s.fc.TerminalRm(ctx, s.addr); err == nil {
			s.removeFromHerdrAppLayout()
		}
	})
}

func (s *hcSession) Hangup(pid int, exited <-chan struct{}, fgDone <-chan struct{}) <-chan struct{} {
	s.SetOutputPaused(false)
	done := make(chan struct{})
	if pid > 0 && s.startToken != "" && procid.Start(pid) == s.startToken {
		_ = syscall.Kill(-pid, syscall.SIGHUP)
	}
	go func() {
		defer close(done)
		select {
		case <-s.exitDone:
		case <-exited:
		case <-time.After(killGrace):
			if pid > 0 && s.startToken != "" && procid.Start(pid) == s.startToken {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		}
		if fgDone != nil {
			<-fgDone
		}
		s.removeFromHC()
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
			return
		}
	}
	layout := s.beginTitleSync(title)
	defer layout.endTitleSync()
	_ = herdrcore.SyncHerdrAppTitle(ctx, layout, s.addr, s.getWSName(), title)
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
	draining := s.draining
	s.draining = nil
	peeked := s.peeked
	s.peeked = nil
	s.attMu.Unlock()
	for i := range peeked {
		peeked[i].ev.Release()
	}
	for _, old := range draining {
		_ = old.Close()
	}
	if att != nil {
		_ = att.Close()
	}
	return nil
}

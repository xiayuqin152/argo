package extmgr

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/automation"
	"loom/internal/control"
	"loom/internal/gitx"
	"loom/internal/notify"
	"loom/internal/review"
	"loom/internal/worktrees"
)

// Register mounts extension HTTP reverse-proxy prefixes, static web assets,
// generic domain cleanup routes (/api/cleanup/mac*), and generic MR badge lookup.
func (m *Manager) Register(mux *http.ServeMux) {
	if m == nil {
		return
	}
	mounted := map[string]bool{}
	for _, ext := range m.Extensions() {
		e := ext
		if e.web != nil {
			mux.HandleFunc(e.web.prefix, e.web.serveHTTP)
		}
		prefixes := []string{"/api/ext/" + e.Manifest.ID + "/"}
		if e.Manifest.Contributes.API != nil {
			prefixes = append(prefixes, e.Manifest.Contributes.API.Prefixes...)
		}
		for _, pfx := range prefixes {
			if !strings.HasPrefix(pfx, "/") || !strings.HasSuffix(pfx, "/") || mounted[pfx] {
				continue
			}
			mounted[pfx] = true
			mux.HandleFunc(pfx, func(w http.ResponseWriter, r *http.Request) {
				e.mu.Lock()
				proxy := e.proxy
				e.mu.Unlock()
				if proxy == nil {
					http.Error(w, `{"error":"extension unavailable"}`, http.StatusServiceUnavailable)
					return
				}
				proxy.ServeHTTP(w, r)
			})
		}
	}
	mux.HandleFunc("GET /api/cleanup/mac", m.httpDomainCleanupState)
	mux.HandleFunc("POST /api/cleanup/mac/ack", m.httpDomainCleanupAck)
	mux.HandleFunc("GET /api/cleanup/events", m.httpDomainCleanupEvents)
	mux.HandleFunc("GET /api/ext/mr/badge", m.httpMRBadge)
}

// MediaSSEPaths returns exact, manifest-declared SSE endpoints (such as
// domain_cleanup.events_path and api.sse_paths) that sit strictly under each
// extension's own mounted /api/.../ prefixes. Non-SSE JSON endpoints and core
// /api/ routes are never included.
func (m *Manager) MediaSSEPaths() []string {
	if m == nil {
		return nil
	}
	mounted := map[string]bool{}
	seen := map[string]bool{}
	var out []string
	for _, ext := range m.Extensions() {
		ownPrefix := "/api/ext/" + ext.Manifest.ID + "/"
		rawPrefixes := []string{ownPrefix}
		if ext.Manifest.Contributes.API != nil {
			rawPrefixes = append(rawPrefixes, ext.Manifest.Contributes.API.Prefixes...)
		}
		var owned []string
		for _, pfx := range rawPrefixes {
			if !strings.HasPrefix(pfx, "/") || !strings.HasSuffix(pfx, "/") || mounted[pfx] {
				continue
			}
			mounted[pfx] = true
			if validExtSSEPrefix(pfx, ownPrefix) {
				owned = append(owned, pfx)
			}
		}
		var candidates []string
		if dc := ext.Manifest.Contributes.DomainCleanup; dc != nil && dc.EventsPath != "" {
			candidates = append(candidates, dc.EventsPath)
		}
		if api := ext.Manifest.Contributes.API; api != nil {
			candidates = append(candidates, api.SSEPaths...)
		}
		for _, p := range candidates {
			if seen[p] || !validExtSSEPath(p, owned) {
				continue
			}
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func validExtSSEPrefix(pfx, ownExtPrefix string) bool {
	if !strings.HasPrefix(pfx, "/api/") || !strings.HasSuffix(pfx, "/") || strings.ContainsAny(pfx, "\\\x00?#") {
		return false
	}
	trimmed := strings.TrimSuffix(pfx, "/")
	if trimmed == "/api" || path.Clean(trimmed) != trimmed {
		return false
	}
	if trimmed == "/api/hosts" || strings.HasPrefix(trimmed, "/api/hosts/") {
		return false
	}
	if trimmed == "/api/auth" || strings.HasPrefix(trimmed, "/api/auth/") {
		return false
	}
	if trimmed == "/api/ext" || (strings.HasPrefix(pfx, "/api/ext/") && !strings.HasPrefix(pfx, ownExtPrefix)) {
		return false
	}
	return true
}

func validExtSSEPath(p string, ownedPrefixes []string) bool {
	if p == "" || !strings.HasPrefix(p, "/api/") || path.Clean(p) != p || strings.ContainsAny(p, "\\\x00?#") {
		return false
	}
	if p == "/api/hosts" || strings.HasPrefix(p, "/api/hosts/") {
		return false
	}
	if p == "/api/auth" || strings.HasPrefix(p, "/api/auth/") {
		return false
	}
	for _, pfx := range ownedPrefixes {
		if strings.HasPrefix(p, pfx) {
			return true
		}
	}
	return false
}

func (m *Manager) httpMRBadge(w http.ResponseWriter, r *http.Request) {
	for _, ext := range m.Extensions() {
		p := ext.Manifest.Contributes.MRBadgePath
		if p == "" {
			continue
		}
		ext.mu.Lock()
		proxy := ext.proxy
		ext.mu.Unlock()
		if proxy == nil {
			continue
		}
		req := r.Clone(r.Context())
		req.URL.Path = p
		proxy.ServeHTTP(w, req)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(`{"error":"no MR badge extension"}`))
}

func (m *Manager) cleanupExtension() (*Extension, *DomainCleanupSpec) {
	for _, ext := range m.Extensions() {
		if dc := ext.Manifest.Contributes.DomainCleanup; dc != nil && dc.StatePath != "" {
			return ext, dc
		}
	}
	return nil, nil
}

func (m *Manager) httpDomainCleanupState(w http.ResponseWriter, r *http.Request) {
	ext, dc := m.cleanupExtension()
	if ext == nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{"pending":[],"receipts":[]}`))
		return
	}
	ext.mu.Lock()
	proxy := ext.proxy
	ext.mu.Unlock()
	if proxy == nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{"pending":[],"receipts":[]}`))
		return
	}
	req := r.Clone(r.Context())
	req.URL.Path = dc.StatePath
	proxy.ServeHTTP(w, req)
}

func (m *Manager) httpDomainCleanupAck(w http.ResponseWriter, r *http.Request) {
	ext, dc := m.cleanupExtension()
	if ext == nil || dc.AckPath == "" {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"no cleanup extension"}`))
		return
	}
	ext.mu.Lock()
	proxy := ext.proxy
	ext.mu.Unlock()
	if proxy == nil {
		http.Error(w, `{"error":"extension unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	req := r.Clone(r.Context())
	req.URL.Path = dc.AckPath
	proxy.ServeHTTP(w, req)
}

func (m *Manager) httpDomainCleanupEvents(w http.ResponseWriter, r *http.Request) {
	ext, dc := m.cleanupExtension()
	if ext == nil || dc.EventsPath == "" {
		flusher, ok := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		if ok {
			flusher.Flush()
		}
		<-r.Context().Done()
		return
	}
	ext.mu.Lock()
	proxy := ext.proxy
	ext.mu.Unlock()
	if proxy == nil {
		http.Error(w, `{"error":"extension unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	req := r.Clone(r.Context())
	req.URL.Path = dc.EventsPath
	proxy.ServeHTTP(w, req)
}

var (
	capCacheTTL      = 5 * time.Second
	capCacheErrorTTL = 2 * time.Second
	capCallTimeout   = 1500 * time.Millisecond
)

func (m *Manager) invalidateCapabilities() {
	if m == nil {
		return
	}
	m.capMu.Lock()
	m.capGen++
	m.capExpires = time.Time{}
	m.capCached = nil
	m.capMu.Unlock()
}

// Capabilities queries every running extension's capabilities endpoint,
// caching the merged result briefly and deduplicating concurrent refreshes.
func (m *Manager) Capabilities() []string {
	if m == nil {
		return nil
	}
	var targets []*Extension
	for _, ext := range m.Extensions() {
		if ext.Manifest.Contributes.CapabilitiesEndpoint != "" {
			targets = append(targets, ext)
		}
	}
	if len(targets) == 0 {
		return nil
	}

	for {
		now := time.Now()
		m.capMu.Lock()
		if !m.capExpires.IsZero() && now.Before(m.capExpires) {
			out := slices.Clone(m.capCached)
			m.capMu.Unlock()
			return out
		}
		if wait := m.capInFlight; wait != nil {
			waitGen := m.capGen
			m.capMu.Unlock()
			<-wait
			m.capMu.Lock()
			if m.capGen == waitGen && !m.capExpires.IsZero() && time.Now().Before(m.capExpires) {
				out := slices.Clone(m.capCached)
				m.capMu.Unlock()
				return out
			}
			m.capMu.Unlock()
			continue
		}
		inFlight := make(chan struct{})
		m.capInFlight = inFlight
		gen := m.capGen
		m.capMu.Unlock()

		return m.refreshCapabilities(targets, inFlight, gen)
	}
}

func (m *Manager) refreshCapabilities(targets []*Extension, inFlight chan struct{}, gen uint64) []string {
	var (
		caps   []string
		hadErr bool
		done   bool
	)
	defer func() {
		m.capMu.Lock()
		if done && m.capGen == gen {
			ttl := capCacheTTL
			if hadErr {
				ttl = capCacheErrorTTL
			}
			m.capCached = slices.Clone(caps)
			m.capExpires = time.Now().Add(ttl)
		}
		if m.capInFlight == inFlight {
			m.capInFlight = nil
		}
		close(inFlight)
		m.capMu.Unlock()
	}()
	caps, hadErr = queryCapabilities(targets)
	done = true
	return slices.Clone(caps)
}

func queryCapabilities(targets []*Extension) ([]string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), capCallTimeout)
	defer cancel()
	if len(targets) == 1 {
		var resp struct {
			Capabilities []string `json:"capabilities"`
		}
		if err := targets[0].callJSON(ctx, http.MethodGet, targets[0].Manifest.Contributes.CapabilitiesEndpoint, nil, &resp); err != nil {
			return nil, true
		}
		return resp.Capabilities, false
	}
	results := make([][]string, len(targets))
	errs := make([]bool, len(targets))
	var wg sync.WaitGroup
	wg.Add(len(targets))
	for i, ext := range targets {
		go func(i int, ext *Extension) {
			defer wg.Done()
			var resp struct {
				Capabilities []string `json:"capabilities"`
			}
			if err := ext.callJSON(ctx, http.MethodGet, ext.Manifest.Contributes.CapabilitiesEndpoint, nil, &resp); err != nil {
				errs[i] = true
				return
			}
			results[i] = resp.Capabilities
		}(i, ext)
	}
	wg.Wait()
	var (
		out    []string
		hadErr bool
	)
	for i, caps := range results {
		if errs[i] {
			hadErr = true
		}
		out = append(out, caps...)
	}
	return out, hadErr
}

// DoctorTools returns external CLI names contributed by enabled extensions.
func (m *Manager) DoctorTools() []string {
	var out []string
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	for _, ext := range m.Extensions() {
		ep := ext.Manifest.Contributes.DoctorToolsEndpoint
		if ep == "" {
			continue
		}
		var resp struct {
			Tools []string `json:"tools"`
		}
		if err := ext.callJSON(ctx, http.MethodGet, ep, nil, &resp); err == nil {
			out = append(out, resp.Tools...)
		}
	}
	return out
}

// CredentialCheckResult reports the result of an extension credential probe.
type CredentialCheckResult struct {
	OK          bool   `json:"ok"`
	CLI         string `json:"cli"`
	MissingCLI  bool   `json:"missing_cli"`
	NotLoggedIn bool   `json:"not_logged_in"`
	Error       string `json:"error"`
}

// CredentialChecks returns all credential check definitions declared by extensions.
func (m *Manager) CredentialChecks() []CredentialCheck {
	var out []CredentialCheck
	for _, ext := range m.Extensions() {
		out = append(out, ext.Manifest.Contributes.CredentialChecks...)
	}
	return out
}

// CheckCredential invokes the extension's credential probe for the given CLI name.
func (m *Manager) CheckCredential(ctx context.Context, cli string) (CredentialCheckResult, bool) {
	for _, ext := range m.Extensions() {
		for _, cc := range ext.Manifest.Contributes.CredentialChecks {
			if cc.CLI != cli {
				continue
			}
			var res CredentialCheckResult
			if err := ext.callJSON(ctx, http.MethodGet, cc.Endpoint, nil, &res); err != nil {
				return CredentialCheckResult{OK: false, Error: err.Error()}, true
			}
			return res, true
		}
	}
	return CredentialCheckResult{}, false
}

// ConfigSwitchDefs returns all config switches declared by extensions.
func (m *Manager) ConfigSwitchDefs() []ConfigSwitchDef {
	var out []ConfigSwitchDef
	for _, ext := range m.Extensions() {
		out = append(out, ext.Manifest.Contributes.ConfigSwitches...)
	}
	return out
}

// SetConfigSwitch forwards a config switch update to the owning extension.
func (m *Manager) SetConfigSwitch(key string, value bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, ext := range m.Extensions() {
		for _, sw := range ext.Manifest.Contributes.ConfigSwitches {
			if sw.Key == key {
				err := ext.callJSON(ctx, http.MethodPost, "/_ext/config/switch", map[string]any{"key": key, "value": value}, nil)
				m.invalidateCapabilities()
				return err
			}
		}
	}
	return fmt.Errorf("unknown extension switch %q", key)
}

// ScrubTitle delegates title scrubbing to extensions declaring title_scrubber.
func (m *Manager) ScrubTitle(s string) string {
	if s == "" || m == nil {
		return s
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_ = m.WaitReady(ctx)
	for _, ext := range m.Extensions() {
		if !ext.Manifest.Contributes.TitleScrubber {
			continue
		}
		var resp struct {
			Text string `json:"text"`
		}
		if err := ext.callJSON(ctx, http.MethodPost, "/_ext/scrub-title", map[string]string{"text": s}, &resp); err == nil {
			s = resp.Text
		}
	}
	return s
}

// WorktreeProtection implements server's worktreeProtector interface across all
// extensions declaring worktree_protection. It fails closed: if any declaring
// extension is not ready/running, fails IPC, returns HTTP >=400, or omits a
// requested path, a non-empty Error is recorded on every affected path.
func (m *Manager) WorktreeProtection(ctx context.Context, paths []string) map[string]worktrees.Protection {
	out := make(map[string]worktrees.Protection, len(paths))
	unique := make([]string, 0, len(paths))
	for _, p := range paths {
		if _, seen := out[p]; !seen {
			out[p] = worktrees.Protection{}
			unique = append(unique, p)
		}
	}
	if m == nil || len(unique) == 0 {
		return out
	}
	var targets []*Extension
	for _, ext := range m.Extensions() {
		if ext.Manifest.Contributes.WorktreeProtection {
			targets = append(targets, ext)
		}
	}
	if len(targets) == 0 {
		return out
	}
	if ctx == nil {
		ctx = context.Background()
	}
	needWait := false
	for _, ext := range targets {
		if _, ok := ext.runningClient(); !ok {
			needWait = true
			break
		}
	}
	var waitErr error
	if needWait {
		waitErr = m.WaitReady(ctx)
	}
	appendErr := func(p, msg string) {
		msg = model.OneLine(msg)
		if msg == "" {
			return
		}
		cur := out[p]
		if cur.Error != "" {
			cur.Error += "；"
		}
		cur.Error += msg
		out[p] = cur
	}
	for _, ext := range targets {
		if waitErr != nil {
			if _, ok := ext.runningClient(); !ok {
				msg := fmt.Sprintf("无法从扩展 %s 读取工作树保护状态：%v", ext.Manifest.ID, waitErr)
				for _, p := range unique {
					appendErr(p, msg)
				}
				continue
			}
		}
		var resp struct {
			Worktrees map[string]worktrees.Protection `json:"worktrees"`
		}
		if err := ext.callJSON(ctx, http.MethodPost, "/_ext/worktree/protection", map[string]any{"paths": unique}, &resp); err != nil {
			msg := fmt.Sprintf("无法从扩展 %s 读取工作树保护状态：%v", ext.Manifest.ID, err)
			for _, p := range unique {
				appendErr(p, msg)
			}
			continue
		}
		for _, p := range unique {
			got, ok := resp.Worktrees[p]
			if !ok {
				appendErr(p, fmt.Sprintf("扩展 %s 未返回工作树保护状态", ext.Manifest.ID))
				continue
			}
			cur := out[p]
			cur.Reasons = append(cur.Reasons, got.Reasons...)
			out[p] = cur
			if got.Error != "" {
				appendErr(p, got.Error)
			}
		}
	}
	return out
}

// TaskReadonlyMethods returns control methods extensions allow read-only
// background tasks to call.
func (m *Manager) TaskReadonlyMethods() []string {
	var out []string
	for _, ext := range m.Extensions() {
		if c := ext.Manifest.Contributes.Control; c != nil {
			out = append(out, c.TaskReadonlyMethods...)
		}
	}
	return out
}

// RegisterControl wires extension-declared control methods on the host's control server.
func (m *Manager) RegisterControl(c *control.Server) {
	if m == nil || c == nil {
		return
	}
	for _, ext := range m.Extensions() {
		ctrl := ext.Manifest.Contributes.Control
		if ctrl == nil {
			continue
		}
		e := ext
		// Register explicit readonly methods and a prefix handler on control.Server.
		for _, method := range ctrl.TaskReadonlyMethods {
			meth := method
			c.Handle(meth, func(ctx context.Context, req control.Request) (any, error) {
				_ = m.WaitReady(ctx)
				return e.forwardControl(ctx, req)
			})
		}
		for _, pfx := range ctrl.Prefixes {
			c.HandlePrefix(pfx, func(ctx context.Context, req control.Request) (any, error) {
				_ = m.WaitReady(ctx)
				return e.forwardControl(ctx, req)
			})
		}
	}
}

func (e *Extension) forwardControl(ctx context.Context, req control.Request) (any, error) {
	var resp struct {
		Result any    `json:"result"`
		Error  string `json:"error"`
		Code   int    `json:"code"`
	}
	if err := e.callJSON(ctx, http.MethodPost, "/_ext/control", req, &resp); err != nil {
		return nil, err
	}
	if resp.Error != "" {
		code := resp.Code
		if code == 0 {
			code = control.CodeFailed
		}
		return nil, &control.Error{Msg: resp.Error, Code: code}
	}
	return resp.Result, nil
}

// LeadPromptExtra concatenates non-empty agent lead prompt appendices from installed extensions.
func (m *Manager) LeadPromptExtra() string {
	var parts []string
	for _, ext := range m.Extensions() {
		ap := ext.Manifest.Contributes.AgentPrompts
		if ap == nil || ap.LeadAppendFile == "" {
			continue
		}
		if p, err := safeSubpath(ext.Dir, ap.LeadAppendFile); err == nil {
			if b, err := os.ReadFile(p); err == nil {
				if s := strings.TrimSpace(string(b)); s != "" {
					parts = append(parts, s)
				}
			}
		}
	}
	return strings.Join(parts, "\n\n")
}

// AgentBuildRun is one agent run's submitted remote builds forwarded to build-tracking extensions.
type AgentBuildRun struct {
	WS     string           `json:"ws"`
	Run    string           `json:"run"`
	Agent  string           `json:"agent"`
	Cwd    string           `json:"cwd"`
	Builds []model.SCMBuild `json:"builds"`
}

// DiscoverAgentBuilds sends an agent's submitted builds to extensions that track builds.
func (m *Manager) DiscoverAgentBuilds(run AgentBuildRun) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, ext := range m.Extensions() {
		if !ext.Manifest.Contributes.NotifyBuilds && !slices.Contains(ext.Manifest.Contributes.AutomationFailures, string(automation.SCM)) {
			continue
		}
		_ = ext.callJSON(ctx, http.MethodPost, "/_ext/agent/builds", run, nil)
	}
}

// BuildSource implements notify.BuildSource by streaming build snapshots from
// extensions declaring notify_builds.
func (m *Manager) BuildSource(ctx context.Context) <-chan []notify.BuildRecord {
	out := make(chan []notify.BuildRecord)
	go func() {
		defer close(out)
		var ext *Extension
		for _, candidate := range m.Extensions() {
			if candidate.Manifest.Contributes.NotifyBuilds {
				ext = candidate
				break
			}
		}
		if ext == nil {
			<-ctx.Done()
			return
		}
		_ = m.WaitReady(ctx)
		for {
			if ctx.Err() != nil {
				return
			}
			_ = ext.streamSSE(ctx, "/_ext/events/builds", func(data []byte) {
				var list []notify.BuildRecord
				if json.Unmarshal(data, &list) == nil {
					select {
					case out <- list:
					case <-ctx.Done():
					}
				}
			})
			if !waitRetry(ctx, 2*time.Second) {
				return
			}
		}
	}()
	return out
}

var sseDataPrefix = []byte("data:")

// streamSSE streams Server-Sent Events from endpoint.
// The data slice passed to onData aliases the scanner's internal buffer and
// must not be retained after onData returns.
func (e *Extension) streamSSE(ctx context.Context, endpoint string, onData func([]byte)) error {
	client, ok := e.runningClient()
	if !ok {
		return errors.New("extension not running")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://ext.local"+endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return fmt.Errorf("SSE HTTP %d", resp.StatusCode)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		if payload, ok := bytes.CutPrefix(sc.Bytes(), sseDataPrefix); ok {
			onData(bytes.TrimSpace(payload))
		}
	}
	return sc.Err()
}

// ---------- Automation FailureSource bridges ----------

// AutomationHost provides workspace/branch resolution callbacks for extension failure sources.
type AutomationHost struct {
	BranchAt func(ctx context.Context, wsID, cwd, want string) (automation.Branch, error)
	LiveCWDs func(ctx context.Context) ([]AgentCWD, error)
}

type AgentCWD struct {
	WorkspaceID string
	CWD         string
}

// FailureSources builds automation.FailureSource adapters for MR checks and
// remote builds backed by installed extensions (no-op streams if no extension declares them).
func (m *Manager) FailureSources(host AutomationHost) []automation.FailureSource {
	return []automation.FailureSource{
		extMRCheckFailures{m: m, host: host},
		extBuildFailures{m: m, host: host},
	}
}

type extMRCheckFailures struct {
	m    *Manager
	host AutomationHost
}

func (extMRCheckFailures) Kind() automation.FailureKind { return automation.MRCheck }

func (s extMRCheckFailures) SubscribeFailures(ctx context.Context) (<-chan automation.Failure, error) {
	out := make(chan automation.Failure)
	go func() {
		defer close(out)
		var ext *Extension
		for _, cand := range s.m.Extensions() {
			if slices.Contains(cand.Manifest.Contributes.AutomationFailures, string(automation.MRCheck)) {
				ext = cand
				break
			}
		}
		if ext == nil {
			<-ctx.Done()
			return
		}
		_ = s.m.WaitReady(ctx)
		for {
			if ctx.Err() != nil {
				return
			}
			_ = ext.streamSSE(ctx, "/_ext/events/check-failures", func(data []byte) {
				var ev struct {
					Host  string `json:"host"`
					Repo  string `json:"repo"`
					MR    int    `json:"mr"`
					Check struct {
						ID         string `json:"id"`
						Name       string `json:"name"`
						Conclusion string `json:"conclusion"`
					} `json:"check"`
				}
				if json.Unmarshal(data, &ev) != nil {
					return
				}
				f, err := s.buildFailure(ctx, ext, ev.Host, ev.Repo, ev.MR, ev.Check.ID, ev.Check.Name, ev.Check.Conclusion)
				f.Error = err
				select {
				case out <- f:
				case <-ctx.Done():
				}
			})
			if !waitRetry(ctx, 2*time.Second) {
				return
			}
		}
	}()
	return out, nil
}

func (s extMRCheckFailures) buildFailure(ctx context.Context, ext *Extension, host, repo string, mrNum int, checkID, checkName, conclusion string) (automation.Failure, error) {
	f := automation.Failure{Kind: automation.MRCheck, ID: checkID}
	ref := review.MRRef{Host: host, Repo: repo, Number: mrNum}
	_, mr, err := s.m.MRBackend().Get(ctx, ref)
	if err != nil {
		return f, err
	}
	if !gitx.ValidBranch(mr.SourceBranch) {
		return f, errors.New("MR 没有有效的源分支")
	}
	branch, err := s.branchForMR(ctx, ext, repo, mr.SourceBranch)
	if err != nil {
		return f, err
	}
	var logResp struct {
		Result struct {
			Step       string   `json:"step"`
			Conclusion string   `json:"conclusion"`
			Lines      []string `json:"lines"`
		} `json:"result"`
		Error string `json:"error"`
	}
	if err := ext.callJSON(ctx, http.MethodPost, "/_ext/check-log", map[string]any{
		"repo": repo, "mr": mrNum, "checkId": checkID, "maxLines": 200,
	}, &logResp); err != nil {
		return f, err
	}
	if logResp.Error != "" {
		return f, errors.New(logResp.Error)
	}
	log := logResp.Result
	if log.Conclusion != "" && log.Conclusion != "failed" && log.Conclusion != "failure" && log.Conclusion != "timed_out" {
		return f, fmt.Errorf("check run %s 的日志结论已变成 %s", checkID, log.Conclusion)
	}
	if checkName == "" {
		return f, fmt.Errorf("check run %s 缺少稳定名称", checkID)
	}
	f.Branch = branch
	f.Signature = fmt.Sprintf("%s!%d\x00%s\x00%s", repo, mrNum, checkName, conclusion)
	f.Title = fmt.Sprintf("%s!%d / %s（%s，步骤 %s）", repo, mrNum, checkName, conclusion, log.Step)
	f.Ref = fmt.Sprintf("mr:%s!%d", repo, mrNum)
	f.Snippet = strings.Join(log.Lines, "\n")
	if strings.TrimSpace(f.Snippet) == "" {
		return f, fmt.Errorf("check run %s 没有失败日志片段", checkID)
	}
	return f, nil
}

func (s extMRCheckFailures) branchForMR(ctx context.Context, ext *Extension, repo, branch string) (automation.Branch, error) {
	cwds, err := s.host.LiveCWDs(ctx)
	if err != nil {
		return automation.Branch{}, err
	}
	var found automation.Branch
	for _, v := range cwds {
		var info struct {
			Repo   string `json:"repo"`
			Branch string `json:"branch"`
			Top    string `json:"top"`
			Error  string `json:"error"`
		}
		if err := ext.callJSON(ctx, http.MethodPost, "/_ext/repo-of", map[string]string{"dir": v.CWD}, &info); err != nil || info.Error != "" {
			continue
		}
		if info.Repo != repo || info.Branch != branch {
			continue
		}
		b, err := s.host.BranchAt(ctx, v.WorkspaceID, info.Top, branch)
		if err != nil {
			return found, err
		}
		if found.WS != "" && found != b {
			return found, fmt.Errorf("MR 源分支 %s 有多个本地检出，无法确定负责人", branch)
		}
		found = b
	}
	if found.WS == "" {
		return found, fmt.Errorf("MR 源分支 %s / %s 没有在线的本地负责 Agent", repo, branch)
	}
	return found, nil
}

type extBuildFailures struct {
	m    *Manager
	host AutomationHost
}

func (extBuildFailures) Kind() automation.FailureKind { return automation.SCM }

func (s extBuildFailures) SubscribeFailures(ctx context.Context) (<-chan automation.Failure, error) {
	out := make(chan automation.Failure)
	go func() {
		defer close(out)
		var ext *Extension
		for _, cand := range s.m.Extensions() {
			if slices.Contains(cand.Manifest.Contributes.AutomationFailures, string(automation.SCM)) {
				ext = cand
				break
			}
		}
		if ext == nil {
			<-ctx.Done()
			return
		}
		_ = s.m.WaitReady(ctx)
		seen := map[string]bool{}
		for {
			if ctx.Err() != nil {
				return
			}
			_ = ext.streamSSE(ctx, "/_ext/events/builds", func(data []byte) {
				var builds []struct {
					ID       string   `json:"id"`
					WS       string   `json:"ws"`
					Root     string   `json:"root"`
					Repo     string   `json:"repo"`
					Branch   string   `json:"branch"`
					Type     string   `json:"type"`
					Version  string   `json:"version"`
					State    string   `json:"state"`
					Status   string   `json:"status"`
					Error    string   `json:"error"`
					LogError string   `json:"logError"`
					LogLines []string `json:"logLines"`
				}
				if json.Unmarshal(data, &builds) != nil {
					return
				}
				for _, b := range builds {
					if seen[b.ID] || (b.State != "failed" && b.State != "timeout") {
						continue
					}
					seen[b.ID] = true
					f := automation.Failure{Kind: automation.SCM, ID: b.ID}
					var err error
					switch {
					case b.State != "failed" || b.Version == "" || b.Status != "build_failed":
						err = fmt.Errorf("编译跟踪 %s：%s", b.ID, b.Error)
					case b.LogError != "":
						err = fmt.Errorf("编译日志 %s / %s：%s", b.ID, b.Version, b.LogError)
					default:
						var br automation.Branch
						br, err = s.host.BranchAt(ctx, b.WS, b.Root, b.Branch)
						if err == nil {
							f.Branch = br
							f.Signature = b.Repo + "\x00" + b.Type + "\x00" + b.Status
							f.Title = fmt.Sprintf("远程编译 %s / %s（版本 %s，%s）", b.Repo, b.Type, b.Version, b.Status)
							f.Snippet = strings.Join(b.LogLines, "\n")
							if strings.TrimSpace(f.Snippet) == "" {
								err = fmt.Errorf("远程编译 %s / %s：%s；没有失败日志片段", b.ID, b.Version, b.Error)
							}
						}
					}
					f.Error = err
					select {
					case out <- f:
					case <-ctx.Done():
						return
					}
				}
			})
			if !waitRetry(ctx, 2*time.Second) {
				return
			}
		}
	}()
	return out, nil
}

func waitRetry(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// ---------- review.MRBackend bridge ----------

// MRBackend returns a review.MRBackend (also implementing review.MRReadCache
// and review.MRIdentity) backed by the first extension declaring mr_backend.
func (m *Manager) MRBackend() review.MRBackend {
	return &extMRBackend{m: m}
}

type extMRBackend struct{ m *Manager }

func (b *extMRBackend) ext() *Extension {
	for _, ext := range b.m.Extensions() {
		if ext.Manifest.Contributes.MRBackend {
			return ext
		}
	}
	return nil
}

func mapMRError(kind, msg string) error {
	switch kind {
	case "no_mr":
		return review.ErrNoMR
	case "invalid":
		if msg == "" {
			return review.ErrInvalid
		}
		return fmt.Errorf("%w: %s", review.ErrInvalid, msg)
	case "unavailable":
		if msg == "" {
			return review.ErrBackendUnavailable
		}
		return fmt.Errorf("%w: %s", review.ErrBackendUnavailable, msg)
	case "not_logged_in":
		return review.ErrNotLoggedIn
	case "identity_changed":
		return review.ErrIdentityChanged
	case "failed":
		if msg == "" {
			return review.ErrBackendFailed
		}
		return fmt.Errorf("%w: %s", review.ErrBackendFailed, msg)
	default:
		if msg != "" {
			return errors.New(msg)
		}
		if kind != "" {
			return fmt.Errorf("%w: %s", review.ErrBackendFailed, kind)
		}
		return review.ErrBackendFailed
	}
}

type mrEnvelope struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
	Kind  string `json:"kind"`
}

func (e *mrEnvelope) mrStatus() (bool, string, string) {
	return e.OK, e.Kind, e.Error
}

type mrResponse interface {
	mrStatus() (ok bool, kind, msg string)
}

func (b *extMRBackend) rpc(ctx context.Context, payload any, out mrResponse) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ext := b.ext()
	if ext == nil {
		return review.ErrNoMR
	}
	client, ok := ext.runningClient()
	if !ok {
		if err := b.m.WaitReady(ctx); err != nil {
			return fmt.Errorf("%w: %v", review.ErrBackendUnavailable, err)
		}
		client, ok = ext.runningClient()
		if !ok {
			return fmt.Errorf("%w: extension %s is not running", review.ErrBackendUnavailable, ext.Manifest.ID)
		}
	}
	rawReq, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://ext.local/_ext/mr", bytes.NewReader(rawReq))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", review.ErrBackendUnavailable, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if out == nil {
		var env mrEnvelope
		out = &env
	}
	unmarshalErr := json.Unmarshal(raw, out)
	respOK, kind, msg := out.mrStatus()
	if msg != "" || kind != "" {
		return mapMRError(kind, msg)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		sentinel := review.ErrBackendFailed
		switch resp.StatusCode {
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			sentinel = review.ErrBackendUnavailable
		}
		if snippet := model.OneLineBounded(string(raw), 200); snippet != "" {
			return fmt.Errorf("%w: extension HTTP %d: %s", sentinel, resp.StatusCode, snippet)
		}
		return fmt.Errorf("%w: extension HTTP %d", sentinel, resp.StatusCode)
	}
	if unmarshalErr != nil {
		return unmarshalErr
	}
	if !respOK {
		return fmt.Errorf("%w: extension MR RPC returned ok=false", review.ErrBackendFailed)
	}
	return nil
}

func (b *extMRBackend) rpcRaw(ctx context.Context, payload any) (json.RawMessage, error) {
	var res struct {
		mrEnvelope
		Raw json.RawMessage `json:"raw"`
	}
	if err := b.rpc(ctx, payload, &res); err != nil {
		return nil, err
	}
	return res.Raw, nil
}

func (b *extMRBackend) Enabled() bool {
	if b.ext() == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	var res struct {
		mrEnvelope
		Enabled bool `json:"enabled"`
	}
	if err := b.rpc(ctx, map[string]any{"op": "enabled"}, &res); err != nil {
		return false
	}
	return res.Enabled
}

func (b *extMRBackend) ParseMR(s string) (review.MRRef, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var res struct {
		mrEnvelope
		Ref review.MRRef `json:"ref"`
	}
	if err := b.rpc(ctx, map[string]any{"op": "parse", "input": s}, &res); err != nil {
		return review.MRRef{}, err
	}
	return res.Ref, nil
}

func (b *extMRBackend) ReadMR(ctx context.Context, r review.MRRef, kind review.MRReadKind, refresh bool) (review.MRReadResult, error) {
	var res struct {
		mrEnvelope
		Raw      json.RawMessage `json:"raw"`
		Info     review.MRInfo   `json:"info"`
		Identity string          `json:"identity"`
	}
	if err := b.rpc(ctx, map[string]any{"op": "read", "ref": r, "kind": kind, "refresh": refresh}, &res); err != nil {
		return review.MRReadResult{}, err
	}
	return review.MRReadResult{Raw: res.Raw, Info: res.Info, Identity: res.Identity}, nil
}

func (b *extMRBackend) Identity(ctx context.Context) (string, error) {
	var res struct {
		mrEnvelope
		Identity string `json:"identity"`
	}
	if err := b.rpc(ctx, map[string]any{"op": "identity"}, &res); err != nil {
		return "", err
	}
	return res.Identity, nil
}

func (b *extMRBackend) Get(ctx context.Context, r review.MRRef) (json.RawMessage, review.MRInfo, error) {
	var res struct {
		mrEnvelope
		Raw  json.RawMessage `json:"raw"`
		Info review.MRInfo   `json:"info"`
	}
	if err := b.rpc(ctx, map[string]any{"op": "get", "ref": r}, &res); err != nil {
		return nil, review.MRInfo{}, err
	}
	return res.Raw, res.Info, nil
}

func (b *extMRBackend) Files(ctx context.Context, r review.MRRef) (json.RawMessage, error) {
	return b.rpcRaw(ctx, map[string]any{"op": "files", "ref": r})
}

func (b *extMRBackend) Comments(ctx context.Context, r review.MRRef) (json.RawMessage, error) {
	return b.rpcRaw(ctx, map[string]any{"op": "comments", "ref": r})
}

func (b *extMRBackend) Draft(ctx context.Context, r review.MRRef, body string, pos review.Position) (string, error) {
	var res struct {
		mrEnvelope
		ID string `json:"id"`
	}
	if err := b.rpc(ctx, map[string]any{"op": "draft", "ref": r, "body": body, "pos": pos}, &res); err != nil {
		return "", err
	}
	return res.ID, nil
}

func (b *extMRBackend) List(ctx context.Context, r review.MRRef) (review.MRListing, error) {
	var res struct {
		mrEnvelope
		Listing review.MRListing `json:"listing"`
	}
	if err := b.rpc(ctx, map[string]any{"op": "list", "ref": r}, &res); err != nil {
		return review.MRListing{}, err
	}
	return res.Listing, nil
}

func (b *extMRBackend) SentBody(body string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var res struct {
		mrEnvelope
		Body string `json:"body"`
	}
	if err := b.rpc(ctx, map[string]any{"op": "sent_body", "body": body}, &res); err != nil {
		return body
	}
	return res.Body
}

func (b *extMRBackend) DeleteDraft(ctx context.Context, r review.MRRef, id string) error {
	return b.rpc(ctx, map[string]any{"op": "delete_draft", "ref": r, "draftId": id}, nil)
}

func (b *extMRBackend) Publish(ctx context.Context, r review.MRRef, body string) error {
	return b.rpc(ctx, map[string]any{"op": "publish", "ref": r, "body": body}, nil)
}

func (b *extMRBackend) Reply(ctx context.Context, r review.MRRef, thread, body string) (json.RawMessage, error) {
	return b.rpcRaw(ctx, map[string]any{"op": "reply", "ref": r, "thread": thread, "body": body})
}

func (b *extMRBackend) Resolve(ctx context.Context, r review.MRRef, thread string, resolve bool) (json.RawMessage, error) {
	return b.rpcRaw(ctx, map[string]any{"op": "resolve", "ref": r, "thread": thread, "resolve": resolve})
}

func (b *extMRBackend) FileReview(ctx context.Context, r review.MRRef) (json.RawMessage, error) {
	return b.rpcRaw(ctx, map[string]any{"op": "file_review", "ref": r})
}

func (b *extMRBackend) SetFileReview(ctx context.Context, r review.MRRef, files []string, viewed bool) (json.RawMessage, error) {
	return b.rpcRaw(ctx, map[string]any{"op": "set_file_review", "ref": r, "files": files, "viewed": viewed})
}

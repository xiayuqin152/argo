package main

import (
	"loom/internal/nametags"

	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"time"

	"loom/internal/adbtools"
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	agentstore "loom/internal/agent/store"
	"loom/internal/agent/telemetry"
	"loom/internal/artifact"
	"loom/internal/automation"
	"loom/internal/browser"
	"loom/internal/channel"
	"loom/internal/checkpoints"
	"loom/internal/control"
	"loom/internal/digest"
	"loom/internal/drift"
	"loom/internal/extmgr"
	"loom/internal/fetch"
	"loom/internal/gateway"
	"loom/internal/heal"
	"loom/internal/health"
	"loom/internal/hostres"
	"loom/internal/ide"
	"loom/internal/install"
	"loom/internal/loginenv"
	"loom/internal/mac"
	"loom/internal/notify"
	"loom/internal/paths"
	"loom/internal/phone"
	"loom/internal/ptyd"
	"loom/internal/restore"
	"loom/internal/review"
	"loom/internal/schedule"
	"loom/internal/server"
	"loom/internal/simulator"
	"loom/internal/slots"
	"loom/internal/statefile"
	"loom/internal/supervise"
	"loom/internal/tailtransport"
	"loom/internal/tpsmeter"
	"loom/internal/uibus"
	"loom/internal/uimcp"
	"loom/internal/usagestats"
	"loom/internal/usertz"
	"loom/internal/vscode"
	"loom/internal/watch"
	"loom/internal/workspace"
	"loom/internal/worktrees/protection"
	"loom/internal/wsdata"
)

// features are the packages mounted next to the core API: they get their
// routes through server.Registrar and their agent CLI methods through the
// control socket. srv is filled in once server.New returns; the routes are
// only built on the first Handler() call, after that.
type features struct {
	srv      atomic.Pointer[server.Server]
	control  *control.Server
	vscode   *vscode.Manager
	ide      *ide.Manager
	ui       *uibus.Bus
	browser  *browser.Hub
	review   *review.Service
	mac      *mac.Hub
	channels *channel.Manager
	phone    *phone.Service
	ext      *extmgr.Manager
	// supervise (v1.22 #9) keeps the supervisor's reports for GET /api/supervise.
	supervise *supervise.Service
	restore   *restore.Service // v1.22 #8
	scmAgents func()           // stops Agent remote-build discovery
	heal      *heal.Service
	images    *artifact.Service
	otel      *telemetry.Receiver
	hostres   *hostres.Module
	auto      *automation.Service
	// checkpoints (v1.31) stores per-workspace working-tree snapshots in the
	// repositories' private refs/argo/checkpoints namespace.
	checkpoints *checkpoints.Service
	sched       *schedule.Service
	// notify (v1.39) pushes Agent, task and scheduled-task events to chat
	// bots or generic webhooks.
	notify *notify.Service
	// usage aggregates the native transcript token accounting for the
	// status bar and the usage panel. Its first scan runs in the background.
	usage *usagestats.Service
	// tps (U162) tails the recently written transcripts for the live output
	// rate while a page subscribes; idle otherwise.
	tps *tpsmeter.Service
	// digest (v1.46) builds the daily review and owns its internal schedule.
	digest *digest.Service
	// zone is the user's timezone (US-07): usage days, the review's 「今天」
	// and the scheduled send all read it.
	zone *usertz.Zone
	// health (FT16-01) is the status bar's ⚠ list: startup recoveries and
	// the runtime failures the features above report.
	health *health.Board
	// gateway (v1.14) is set by startGateway, after the channels already
	// listen; they reach it through gatewayReverse.
	gateway    atomic.Pointer[gateway.Gateway]
	updating   atomic.Bool // held through handover, including in local mode
	apiAddress atomic.Pointer[string]
	tailcat    *tailtransport.Manager
	// drift (UD-03) is the component version board; serve sets it before
	// the routes are built.
	drift *drift.Board
}

func newFeatures(store *workspace.Store, token, exe string, sv *supervise.Service) (feats *features, retErr error) {
	rv, err := review.New(store, exe)
	if err != nil {
		return nil, err
	}
	ext, err := extmgr.New()
	if err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil && ext != nil {
			ext.Close()
		}
	}()
	ext.StartAsync(context.Background())
	activeExtMgr.Store(ext)
	f := &features{control: control.NewServer(), ui: uibus.New(store), review: rv, heal: heal.New(), ext: ext, health: health.New()}
	f.ui.Snapshot = f.health.Snapshot
	f.health.OnPush(func(frame []byte) { f.ui.Broadcast(frame) })
	handleTextRewritten(f.control)
	// WF-08: an Agent's answer to a review note is noted once on its pane
	// head; the page finds the pane by run, in whichever workspace shows it.
	rv.OnAgentReply = func(run string, n review.Note) {
		f.ui.Post(uibus.Event{Op: "review.replied", Run: run, Repo: n.Repo, Path: filepath.Join(n.Repo, filepath.FromSlash(n.Path)), Line: n.StartLine, Note: n.ID})
	}
	f.browser, err = browser.New(browser.Options{
		Workspace:   func(ws string) error { _, e := store.Get(ws); return e },
		Token:       func() string { return token },
		SessionGone: server.BrowserSessionGone,
		Resolve: func(ctx context.Context, c control.Caller, ws string) (string, error) {
			s := f.srv.Load()
			if s == nil {
				return "", errServerStarting
			}
			return s.CallerWorkspace(ctx, c, ws)
		},
		Describe: func(c browser.Caller) string {
			if s := f.srv.Load(); s != nil {
				return s.BrowserAgentLabel(c)
			}
			return ""
		},
		WorkspaceName: func(ws string) string {
			if w, err := store.Get(ws); err == nil {
				return w.Name
			}
			return ""
		},
		Upload: func(ctx context.Context, c browser.Caller, paths []string) ([]browser.UploadFile, error) {
			s := f.srv.Load()
			if s == nil {
				return nil, errServerStarting
			}
			return s.BrowserUpload(ctx, c, paths)
		},
		CheckScreenshotSavePath: func(ctx context.Context, c browser.Caller, path string) (string, error) {
			s := f.srv.Load()
			if s == nil {
				return "", errServerStarting
			}
			return s.BrowserCheckScreenshotSavePath(ctx, c, path)
		},
		SaveScreenshot: func(ctx context.Context, c browser.Caller, path string, png []byte) (string, error) {
			s := f.srv.Load()
			if s == nil {
				return "", errServerStarting
			}
			return s.BrowserSaveScreenshot(ctx, c, path, png)
		},
		Copy: func(ctx context.Context, png []byte) error {
			if f.mac == nil {
				return errors.New("Mac 剪贴板未连接")
			}
			return f.mac.Request(ctx, "browser.screenshot.copy", map[string]any{"png": base64.StdEncoding.EncodeToString(png), "bytes": len(png)})
		},
	})
	if err != nil {
		return nil, err
	}
	// `loomd ui url` brings a page the caller already has open to the front
	// and records the caller as owner of the tab it opens.
	f.ui.Tabs = f.browser
	f.auto, err = newAutomation(f, store, exe)
	if err != nil {
		return nil, err
	}
	f.checkpoints, err = checkpoints.New(checkpoints.Options{
		Store: store,
		Busy: func() ([]checkpoints.BusyAgent, error) {
			s := f.srv.Load()
			if s == nil {
				return nil, errors.New("Argo 尚未就绪")
			}
			list, err := s.WorkingAgents()
			if err != nil {
				return nil, err
			}
			out := make([]checkpoints.BusyAgent, len(list))
			for i, a := range list {
				out[i] = checkpoints.BusyAgent{WorkspaceID: a.WorkspaceID, WorkspaceName: a.WorkspaceName, Run: a.Run, Title: a.Title, Cwd: a.Cwd}
			}
			return out, nil
		},
		AgentInfo: func(run string) (checkpoints.AgentInfo, bool) {
			s := f.srv.Load()
			if s == nil {
				return checkpoints.AgentInfo{}, false
			}
			title, cli, turns, prompt, ok := s.AgentSummary(run)
			return checkpoints.AgentInfo{Title: title, CLI: cli, Turn: turns, Prompt: prompt}, ok
		},
		HealthChanged: f.health.Changed,
	})
	if err != nil {
		return nil, err
	}
	f.sched, err = newSchedules(f, store, exe)
	if err != nil {
		return nil, err
	}
	f.notify, err = newNotify(f, token)
	if err != nil {
		return nil, err
	}
	// External extensions back MR review, domain cleanup, and optional routes;
	// absent or disabled extensions leave every optional route returning 404.
	// Daemons boot in parallel via ext.StartAsync above and are awaited before
	// srv.Serve(ln) and by early host bridges.
	rv.MR = f.ext.MRBackend()
	f.ext.RegisterControl(f.control)
	server.AddCapabilities(f.ext.Capabilities)
	server.RegisterTaskMethods(f.ext.TaskReadonlyMethods()...)
	f.review.RegisterControl(f.control)
	// `loomd ui` from a terminal without an agent run goes to that
	// terminal's workspace (BG3-01).
	f.ui.TerminalWS = func(id string) (string, error) {
		s := f.srv.Load()
		if s == nil || s.PTY == nil {
			return "", errors.New("Argo 正在启动，终端信息尚不可用")
		}
		t, err := s.PTY.Get(id)
		return t.WS, err
	}
	f.ui.RegisterControl(f.control)
	f.images = &artifact.Service{Store: store, PTY: func() *ptyd.Client { return f.srv.Load().PTY }, Target: f.ui.Target, Preview: f.ui.Preview}
	f.images.RegisterControl(f.control)
	f.browser.RegisterControl(f.control)
	// loom-bridge's review requests reach internal/review in process
	// (v1.9/v1.11/v1.12), with ws bound to the VS Code window.
	reviewMux := http.NewServeMux()
	f.review.Register(reviewMux)
	// FT85-01: which run wrote a previewed report (read only).
	reviewMux.HandleFunc("GET /api/files/writer", func(w http.ResponseWriter, r *http.Request) {
		s := f.srv.Load()
		if s == nil {
			http.Error(w, `{"error":"argo 正在启动"}`, http.StatusServiceUnavailable)
			return
		}
		s.FileWriter(w, r)
	})
	// The IDE manager (v1.22) answers Claude Code's WebSocket MCP; its tool
	// calls go through the VS Code bridge, whose selection events come back
	// into the IDE sessions.
	ideSrv, err := ide.New(ide.Options{
		AuthorizeContext: func(ws, context, window string, folders []string, path string) error {
			if f.vscode == nil {
				return errors.New("编辑器尚未就绪")
			}
			return f.vscode.AuthorizeContext(ws, context, window, folders, path)
		},
		Bridge:   lazyBridge{f},
		Live:     f.liveAgents,
		Followed: func(run string) bool { return f.srv.Load() != nil && f.srv.Load().AgentFollowed(run) },
	})
	if err != nil {
		return nil, err
	}
	f.ide = ideSrv
	if runtime.GOOS != "darwin" {
		vs, err := vscode.New(vscode.Options{Roots: f.vscodeRoots, Index: lazyIndex{f}, Review: reviewMux, ExtCall: f.ext.VSCodeCall, ImagePath: f.images.CheckImage, ExtraEnv: f.ext.VSCodeEnv, OnSelection: f.onSelection,
			// WF-06: the review view refreshes from the server's one watch
			// hub, and editor saves tell the Agent attribution what the user
			// wrote.
			Watch: func(roots []string) (*watch.Sub, error) {
				s := f.srv.Load()
				if s == nil {
					return nil, errServerStarting
				}
				return s.WatchFiles(roots)
			},
			OnSaved: review.EditorSaved,
			// RV-05: thread changes (an Agent's answer) reach the extension.
			NoteEvents: func() (<-chan vscode.NoteEvent, func()) {
				events, cancel := f.review.SubscribeNotes()
				out := make(chan vscode.NoteEvent, 32)
				done := make(chan struct{})
				go func() {
					for {
						select {
						case <-done:
							return
						case ev := <-events:
							if ev.Type != "notes" && ev.Type != "resync" {
								continue
							}
							change := ev.Change
							if ev.Type == "resync" {
								change = "resync"
							}
							select {
							case out <- vscode.NoteEvent{WS: ev.WS, Repo: ev.Repo, ID: ev.ID, Change: change}:
							case <-done:
								return
							}
						}
					}
				}()
				return out, func() { cancel(); close(done) }
			}})
		if err != nil {
			ideSrv.Close()
			return nil, err
		}
		f.vscode = vs
	}
	f.mac = mac.New(mac.Options{Token: func() string { return token }, RevokeChannels: func(phoneOnly bool) {
		if f.channels != nil {
			f.channels.Revoke(phoneOnly)
		}
	},
		HostChanged: func(connected bool) {
			if f.channels != nil {
				f.channels.HostChanged(connected)
			}
		}, ChannelStats: func(stats []channel.Stats) {
			if f.channels != nil {
				f.channels.UpdateStats(stats)
			}
		}, Channels: func() []channel.Info { return f.channels.List() }})
	f.mac.RegisterControl(f.control)
	ch, err := channel.New(channel.Options{Reverse: gatewayReverse{f}, Mac: f.mac, ADBVersion: func() (int, error) {
		// No adb on the dev machine is not a failure: phone tools speak the
		// protocol over the channel themselves. Only report a version when a
		// client exists, so phone enable can still compare it with the Mac's.
		if adbtools.Find() == "" {
			return 0, nil
		}
		return adbtools.LocalVersion()
	}, Connected: f.mac.Connected, Listeners: func() []channel.Listener {
		var out []channel.Listener
		if address := f.apiAddress.Load(); address != nil {
			out = append(out, channel.Listener{Name: "argo API", Address: *address, Kind: "http"})
		}
		if g := f.gateway.Load(); g != nil {
			out = append(out, channel.Listener{Name: "配对 TLS 网关", Address: g.Addr().String(), Kind: "tls"})
		}
		if path, err := control.SocketPath(); err == nil {
			if _, err := os.Stat(path); err == nil {
				out = append(out, channel.Listener{Name: "本地控制接口", Address: path, Kind: "unix"})
			}
		}
		return out
	}, Probe: func(ctx context.Context) (map[string]json.RawMessage, error) {
		rep, err := f.mac.Do(ctx, mac.Caller{}, "device.status", nil)
		if err != nil {
			return nil, err
		}
		var result map[string]json.RawMessage
		err = json.Unmarshal(rep.Result, &result)
		return result, err
	}})
	if err != nil {
		return nil, err
	}
	f.channels = ch
	f.channels.RegisterControl(f.control)
	stateDir, err := paths.StateDir()
	if err != nil {
		return nil, err
	}
	f.phone = &phone.Service{Channels: ch, StateDir: stateDir, Control: f.mac.SetPhoneControl, OnWaitingChange: func() {
		if s := f.srv.Load(); s != nil {
			s.WakeAgents()
		}
	}, Activity: func(c control.Caller, a phone.Activity) func(bool) {
		return f.mac.BeginActivity(c.Run, c.Terminal, a.Op, a.Target,
			mac.ActivityCoords{X: a.X, Y: a.Y, X1: a.X1, Y1: a.Y1, X2: a.X2, Y2: a.Y2})
	}}
	f.phone.RegisterControl(f.control)
	f.supervise = sv
	f.supervise.RegisterControl(f.control)
	socket, err := ptyd.SocketPath()
	if err != nil {
		return nil, err
	}
	f.restore = restore.New(restore.Options{
		PTY: func() *ptyd.Client { return f.srv.Load().PTY }, WS: store,
		Launch: func(m model.Manifest, cli, ws, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
			return f.srv.Load().LaunchAgent(m, cli, ws, cwd, context, cols, rows, viewer...)
		},
		WithManifest: func(run string, fn func() error) error { return f.srv.Load().WithManifest(run, fn) },
		Env:          func() []string { return f.channels.ManagedTerminalEnv() }, Paths: ptyd.PathsFor(socket),
		Usage: func(run string, by time.Time) (model.Usage, bool) { return f.srv.Load().RunUsage(run, by) },
	})
	// v1.26 host resource bar: ptyd and VS Code pids are looked up at
	// request time, so a daemon restart or a VS Code start/stop needs no
	// state kept here.
	// FT25-01: the history persists under stateDir (resolved above for the
	// phone takeovers, which need it).
	f.hostres = hostres.New(hostres.Options{
		PTYD: func() int {
			s := f.srv.Load()
			if s == nil || s.PTY == nil {
				return 0
			}
			pid, err := s.PTY.Ping()
			if err != nil {
				return 0
			}
			return pid
		},
		VSCode: func() int {
			if f.vscode == nil {
				return 0
			}
			return vscode.SupervisorPID(f.vscode.Layout())
		},
		// FT25-01: minute points persist under the state directory.
		StateDir: stateDir,
		// FT47-01: the disks Argo and its Agents write to: the state
		// directory, the temporary directory and every project root.
		DiskUses: func() []hostres.DiskUse {
			var uses []hostres.DiskUse
			if dir, err := paths.StateDir(); err == nil {
				uses = append(uses, hostres.DiskUse{Path: dir, Role: "状态目录"})
			}
			uses = append(uses, hostres.DiskUse{Path: os.TempDir(), Role: "临时目录"})
			if projects, err := store.Projects(); err == nil {
				for _, p := range projects {
					for _, r := range p.Roots {
						uses = append(uses, hostres.DiskUse{Path: r.Path, Role: "仓库"})
					}
				}
			}
			return uses
		},
		// FT25-02: the monitor's 偏高 lines are the dispatch limits, read
		// from the tasks config on every request (an edit applies at once).
		Limits: func() (float64, float64, float64, error) {
			l, err := providers.LoadTaskLimits()
			return l.MaxCPU, l.MaxMem, l.MaxLoad, err
		},
		// U166 「资源」 tab: who started which process.
		Owners: func() (hostres.ProcOwners, error) {
			s := f.srv.Load()
			if s == nil {
				return hostres.ProcOwners{}, errors.New("Argo 尚未就绪")
			}
			return s.ProcOwners()
		},
		Index: func() hostres.IndexStats {
			s := f.srv.Load()
			if s == nil {
				return hostres.IndexStats{}
			}
			st := s.Index().Stats()
			return hostres.IndexStats{
				Roots:          st.Roots,
				Files:          st.Files,
				Symbols:        st.Symbols,
				EstimatedBytes: st.EstimatedBytes,
			}
		},
	})
	if f.zone, err = usertz.Open(""); err != nil {
		return nil, err
	}
	f.usage, err = usagestats.New(usagestats.Options{
		Location:  f.zone.Location(),
		Timezone:  f.zone.Name(),
		ObserveTZ: f.zone.Observe,
		Runs:      func() ([]usagestats.Run, error) { return usageRuns(store) },
		AgentTitle: func(run string) string {
			if s := f.srv.Load(); s != nil {
				return s.AgentTitle(run)
			}
			return ""
		},
		ScrubTitle: f.ext.ScrubTitle,
		Projects: func() ([]usagestats.Project, error) {
			projects, err := store.Projects()
			if err != nil {
				return nil, err
			}
			out := make([]usagestats.Project, 0, len(projects))
			for _, p := range projects {
				roots := make([]string, 0, len(p.Roots))
				for _, root := range p.Roots {
					roots = append(roots, root.Path)
				}
				out = append(out, usagestats.Project{Name: p.Name, Roots: roots})
			}
			return out, nil
		},
	})
	if err != nil {
		return nil, err
	}
	// The optional gateway calibration (U163 S6) reads a Prometheus /metrics
	// endpoint, which needs no credential; only its URL is stored.
	gw, err := tpsmeter.LoadGatewaySettings()
	if err != nil {
		log.Printf("tps: 网关校准设置无效，已关闭：%v", err)
	}
	tpsGateway := tpsmeter.NewGateway(gw, nil, nil)
	tpsGateway.HealthChanged = f.health.Changed
	f.tps = tpsmeter.New(tpsmeter.Options{Watch: f.watchTranscripts, Gateway: tpsGateway, Agents: f.tpsAgents})
	f.digest, err = newDigest(f)
	if err != nil {
		return nil, err
	}
	f.health.Add("notify", f.notify)
	f.health.Add("checkpoints", f.checkpoints)
	f.health.Add("digest", f.digest)
	f.health.Add("tps", tpsGateway)
	f.zone.OnChange(func(name string, loc *time.Location) {
		f.usage.SetLocation(name, loc)
		f.digest.Relocate()
	})
	return f, nil
}

// usageRuns lists the Argo runs with the native sessions they used, so the
// usage statistics attribute those transcripts to the run's CLI and Agent
// (US-04/US-08). ws names each run's worktree (Place, FT143-03); nil leaves
// it empty for callers that only need names (tpsAgents).
func usageRuns(ws *workspace.Store) ([]usagestats.Run, error) {
	manifests, err := agentstore.List()
	if err != nil {
		return nil, err
	}
	roots := map[string][]string{} // workspace → its directories, for Place
	rootsOf := func(id string) []string {
		if r, ok := roots[id]; ok {
			return r
		}
		var r []string
		if ws == nil {
			return nil
		}
		if w, err := ws.Get(id); err == nil {
			r = w.Paths()
		}
		roots[id] = r
		return r
	}
	out := make([]usagestats.Run, 0, len(manifests))
	for _, m := range manifests {
		if m.Demo || m.Profile.Engine == "" {
			continue
		}
		binding := providers.BindExplicit(m)
		// A rejected Codex path leaves no current binding. We can still
		// count the launch session, keeping its transcript with its ID.
		if binding.SessionID == "" || (binding.SessionID == m.RootSessionID && binding.Transcript == "") {
			binding = providers.Binding{SessionID: m.RootSessionID, Transcript: m.Transcript}
		}
		var sessions []string
		if binding.SessionID != "" {
			sessions = []string{binding.SessionID}
		}
		// A move can preserve the session ID. Keep both recorded paths.
		// Use the launch home only when the session has no recorded path.
		moved := m.Transcript != "" && m.Transcript != binding.Transcript
		if m.RootSessionID != "" && (m.RootSessionID != binding.SessionID || moved) {
			sessions = append(sessions, m.RootSessionID)
		}
		home := m.NativeHome
		if home == "" {
			home = m.Profile.NativeHome
		}
		out = append(out, usagestats.Run{ID: m.ID, Workspace: m.WorkspaceID, CLI: m.Profile.Name, Engine: m.Profile.Engine, Sessions: sessions,
			Title: model.OneLine(m.Title), Transcript: binding.Transcript, RootTranscript: m.Transcript, NativeHome: home,
			Place: nametags.Place(rootsOf(m.WorkspaceID), m.CWD), Started: m.Created})
	}
	return out, nil
}

var activeExtMgr atomic.Pointer[extmgr.Manager]

func (f *features) registrars() []server.Registrar {
	out := []server.Registrar{f.drift, f.ide, f.ui, f.browser, f.phone, f.review, f.mac, f.channels, f.ext, f.supervise, f.restore, f.heal, f.images, f.hostres, f.auto, f.checkpoints, f.sched, f.notify, f.usage, f.tps, f.digest, f.zone, f.health, doctorFeature{f}, diagBundleFeature{f}, gatewayFeature{f}, slots.API{}}
	if f.vscode != nil {
		out = append([]server.Registrar{f.vscode}, out...)
	}
	return out
}

func extWebStyles(in []extmgr.WebStyle) []server.ExtWebStyle {
	out := make([]server.ExtWebStyle, len(in))
	for i, s := range in {
		out[i] = server.ExtWebStyle{Href: s.Href, Cap: s.Cap}
	}
	return out
}

func extBootEntries(in []extmgr.WebBootEntry) []server.ExtBootEntry {
	out := make([]server.ExtBootEntry, len(in))
	for i, e := range in {
		out[i] = server.ExtBootEntry{ID: e.ID, Entry: e.Entry}
	}
	return out
}

// start wires the server and restores the channels left open.
func (f *features) start(s *server.Server) error {
	f.srv.Store(s)
	if err := s.SetExtensionWeb(f.ext.ImportMapEntries(), extWebStyles(f.ext.WebStyles()), extBootEntries(f.ext.WebBootEntries())); err != nil {
		log.Printf("extmgr: web assets: %v", err)
	}
	for _, sw := range f.ext.ConfigSwitchDefs() {
		key := sw.Key
		s.ExtConfigKeys = append(s.ExtConfigKeys, server.ExtConfigKey{
			Key:   sw.Key,
			Label: sw.Label,
			Set:   func(v bool) error { return f.ext.SetConfigSwitch(key, v) },
		})
	}
	s.Simulator = &simulator.Service{Connected: f.mac.Connected, Request: f.mac.RequestResult}
	review.SetSnapshots(s.ReviewSnapshot)
	warnings := []*statefile.Warning{f.browser.StartupWarning(), f.browser.AuditWarning(), f.checkpoints.StartupWarning(), takeStackRestartFailure()}
	if f.vscode != nil {
		warnings = append(warnings, f.vscode.StartupWarning())
	}
	for _, w := range warnings {
		if w != nil {
			s.StartupWarnings = append(s.StartupWarnings, *w)
		}
	}
	if f.vscode != nil {
		f.vscode.Start() // N13 prewarm (only where the editor was used recently), E-01 pruning
	}
	s.LiveWarnings = func() []statefile.Warning {
		if w := stackRestartWarning(); w != nil {
			return []statefile.Warning{*w}
		}
		return nil
	}
	f.health.SetBase(s.BaseWarnings)
	s.Health = f.health
	if exe, err := paths.Executable(); err == nil {
		snap := &loginenv.Snapshot{Shell: ptyd.LoginShell(), Exe: install.StablePath(exe)}
		// The same snapshot gives serve's own process the login shell's PATH
		// (loginpath.go): what it runs itself — CLI detection, checks, the
		// children it starts — sees the rc directories without a restart. A
		// snapshot an Agent launch or fetch.ShellEnv takes anyway updates the
		// process PATH too, so the watcher only stats the rc files. Before
		// auto/sched/usage start and before LoginEnv/ShellEnv are published:
		// cached login PATH seeds synchronously and every capture applies.
		startLoginPath(snap)
		s.LoginEnv, s.LoginEnvLast = snap.Get, snap.Last
		s.LoginEnvPeek = snap.Peek
		// 「跟随开发机环境」 reads the login shell's proxies (FT158-02); the
		// first snapshot is taken now instead of at the first Agent launch.
		fetch.ShellEnv = snap.Last
	}
	f.auto.Start()
	s.Sched = f.sched
	s.TPS = f.tps
	s.UserZone = f.zone.Location
	// Subscribe notifications before the scheduler starts: its restart
	// reconciliation publishes the notices for interrupted rounds, and a
	// subscriber added afterwards would lose them.
	startNotificationThenScheduler(func() {
		if f.notify == nil {
			return
		}
		f.notify.Start(s, f.sched)
		if f.ui != nil {
			f.ui.OnPresent = f.notify.Present
			f.ui.OnLeave = f.notify.Leave
		}
	}, f.sched.Start)
	f.usage.Start(context.Background())
	if f.digest != nil {
		f.digest.Start()
	}
	// U164: one machine-monitor point a minute, kept in memory.
	f.hostres.Start()
	s.PathPrefix = func() string {
		if adb := adbtools.Find(); adb != "" {
			return filepath.Dir(adb)
		}
		return ""
	}
	s.TerminalEnv = func() []string {
		env := f.channels.ManagedTerminalEnv()
		env = append(env, "LOOM_DEVICE_ENV="+f.channels.EnvironmentFile())
		if p := s.PathPrefix(); p != "" {
			env = append(env, "PATH="+p+":"+os.Getenv("PATH"))
		}
		// FT158-01: the custom proxy for new terminals and Agents when the
		// user turned it on (the page shows a broken config.json itself).
		if st, err := fetch.LoadNetworkSettings(); err == nil {
			env = append(env, st.TerminalProxyEnv(s.GatewayHosts())...)
		}
		return env
	}
	s.WorkspaceData = []wsdata.Owner{f.checkpoints, f.browser, f.browser.Demos()}
	s.CheckpointKeep = func() int { return f.checkpoints.Settings().Keep }
	s.SweepDownloads = f.browser.SweepDownloads
	// A closed Agent terminal ends its run: the browser hub closes the tabs it
	// owned, and every phone activity gets its done event even if no call returns.
	s.OnAgentTerminalClosed = func(ws, run string) {
		f.browser.AgentTerminalClosed(ws, run)
		f.mac.EndRunActivity(run)
	}
	s.OnTerminalClosed = f.browser.TerminalClosed
	// FT13-02 「重启」 relaunches a run through the restore path.
	s.ReopenAgent, s.AgentResumable = f.restore.Reopen, restore.Resumable
	s.ReopenAgentWithContext = f.restore.ReopenWithContext
	s.ReopenAgentModel = f.restore.ReopenWithContextSession
	s.ReopenAgentFreshModel = f.restore.ReopenFreshModel
	// B-01: an Agent waiting in browser ask-user is shown as waiting for the
	// user; the hub wakes the Agent poll when such a request starts,
	// reaches its reminder or ends.
	s.BrowserAsks = f.browser.AgentAsks
	s.BrowserAudit = f.browser.AuditEvents
	f.browser.OnAsk(s.WakeAgents)
	f.phone.LoadTakeovers()
	s.PhoneWaits = f.phone.AgentWaits
	// v1.45: forward automatic-continuation stops/failures to the existing
	// notification service, then start the plan-continuation engine itself.
	s.ContinueNotice = func(ws, run, status, body string) {
		if f.notify != nil {
			f.notify.AutoContinue(ws, run, status, body)
		}
	}
	// Budget guard: the live token counters are priced by the usage service's
	// configured table; a crossing also reaches the off-machine targets.
	s.BudgetCost = f.usage.CostByModel
	providers.SetUpstreamGate(func() (providers.UpstreamGate, error) {
		gate, err := f.usage.Gate()
		return gate.UpstreamGate, err
	})
	s.UpstreamAttention = f.usage.Attention
	s.UpstreamAudit = func(from, to time.Time) ([]usagestats.UpstreamGateEvent, error) {
		return f.usage.UpstreamTimeline(from, to), nil
	}
	s.UsageProfilesChanged = func() {
		if err := f.usage.ProfilesChanged(); err != nil {
			log.Printf("usage: 刷新模型归属失败：%v", err)
		}
	}
	s.OnAgentBudget = func(ws, run, text string) {
		if f.notify != nil {
			f.notify.AgentBudget(ws, run, text)
		}
	}
	s.StartAutoContinue()
	// 对抗审阅's token budget counts both sides' native transcripts.
	s.SessionUsage = f.usage.UsageOfFiles
	s.StartDebates()
	s.StartLinkedWorktrees() // D65: repositories show their linked worktrees
	s.StartRaceWatch()       // FT56-03: the shell's one 「都做完了」 per race
	s.RaceUsage = func(t providers.TaskMeta) (*providers.RaceUsage, error) { return raceMemberUsage(f.usage, t) }
	// Automatic checkpoints ride the hub's existing Agent state events; the
	// subscription only exists while the setting is on.
	f.checkpoints.Attach(s.OnAgentState)
	// FT108-01: a build an Agent submitted itself is followed read-only;
	// each state event offers the run's builds and Discover keeps the new.
	f.scmAgents = s.OnAgentState(func(_, run, st string, _ time.Time) {
		if st == "" {
			return
		}
		if r, ok := s.AgentSCMBuilds(run); ok {
			f.ext.DiscoverAgentBuilds(extmgr.AgentBuildRun{
				WS: r.WS, Run: r.Run, Agent: r.Title, Cwd: r.Cwd, Builds: r.Builds,
			})
		}
	})
	// C-04: refs a workspace deletion could not remove (repository offline,
	// git refusing) are retried in the background, never on the start path;
	// ids with a deletion backup or one in progress are left to it (FT15-01).
	go f.checkpoints.SweepDeletedWorkspaces(s.HoldDeletedWorkspace)
	// BG281-01: layout snapshots of workspaces deleted while a removal failed.
	go func() {
		if err := s.SweepLayouts(); err != nil {
			log.Printf("layout snapshots of deleted workspaces: %v", err)
		}
		// BG485-01: session exports of deleted workspaces, and expired ones.
		if err := s.SweepExports(); err != nil {
			log.Printf("session exports: %v", err)
		}
	}()
	// BG9-01: loomd, not the client's environment, decides who is calling.
	f.control.SetGate(s.ControlGate)
	// M4: task and race removals in this process read the same non-Git keep
	// state as the worktree manager; CLI processes ask over the control
	// socket instead (cmd/loomd/worktree_protection.go).
	providers.WorktreeProtection = func(ctx context.Context, paths []string) (map[string]protection.Protection, error) {
		return s.ProtectWorktrees(ctx, paths), nil
	}
	s.RegisterWorktreeControl(f.control)     // worktree.protection (M4)
	s.RegisterForkControl(f.control)         // agent.fork (v1.20)
	s.RegisterContinueControl(f.control)     // agent.continue (v1.45)
	s.RegisterTaskStuckControl(f.control)    // task.stuck (FT129-02)
	s.RegisterIndexControl(f.control)        // index.def, index.symbols (FT161-01)
	s.RegisterTerminalReadControl(f.control) // terminal.list/read/wait (FT107-01)
	s.RegisterAutoManageControl(f.control)   // terminal.promote / terminal.promote.check
	s.RegisterCLIControl(f.control)          // version-matched argo-cli JSON commands
	go func() {
		if err := ptyd.RefreshAutoAliases(); err != nil {
			log.Printf("auto-manage: refresh shell aliases: %v", err)
		}
	}()
	s.TerminalSplit = f.ui.SplitTerminal
	s.TerminalNew = f.ui.NewTerminal
	f.ui.TerminalApproval = s.ApproveUITerminal
	s.AgentIDE = f.agentIDE
	s.ConfigSwitches = f.configSwitches()
	if f.notify != nil {
		s.ConfigNotify = f.notify
		// feat/notify-outbox: the activity timeline reads the same persisted
		// delivery records the settings history shows.
		s.NotifyHistory = f.notify.HistoryInWindow
	}
	// Agents outlive loomd (ptyd); reopen their IDE endpoints before
	// Claude Code's reconnect attempts run out.
	if live, err := s.LiveAgents(); err != nil {
		log.Printf("ide: 无法列出 Agent，不恢复 IDE 会话：%v", err)
	} else {
		f.ide.Restore(live)
	}
	var err error
	if f.otel, err = telemetry.Listen(); err != nil {
		return err
	}
	s.AgentEnv = f.otel.Environment
	s.OnAgentLaunch = func(run, cwd string) { review.RecordAgentStart(context.Background(), run, cwd) }
	s.AgentStartedAt = review.AgentStartedAt
	review.SetOverlaps(func(run string, changed map[string]time.Time) map[string][]review.OtherAgent {
		out := map[string][]review.OtherAgent{}
		for p, list := range s.FileOverlaps(run, changed) {
			for _, a := range list {
				out[p] = append(out[p], review.OtherAgent(a))
			}
		}
		return out
	})
	return f.channels.Start()
}

// startNotificationThenScheduler encodes the one ordering that keeps the
// scheduler's restart-reconciliation notices: subscribe first, then let the
// scheduler publish. The regression test drives this function directly.
func startNotificationThenScheduler(startNotify, startScheduler func()) {
	if startNotify != nil {
		startNotify()
	}
	if startScheduler != nil {
		startScheduler()
	}
}

func (f *features) startGateway(port int, token string) (*gateway.Gateway, error) {
	g, err := startGateway(f.control, port, token)
	if err != nil {
		return nil, err
	}
	if err := f.startTailcat(g); err != nil {
		g.Close()
		return nil, err
	}
	f.gateway.Store(g)
	return g, nil
}

// gatewayFeature serves the settings page's refused-connection list and
// unban (UD-11); before the gateway runs, and in local mode, it reports the
// gateway as off.
type gatewayFeature struct{ f *features }

func (g gatewayFeature) Register(mux *http.ServeMux) {
	g.registerHosts(mux)
	gateway.RegisterHTTP(mux, g.f.gateway.Load)
}

// gatewayReverse is channel.Reverse over the gateway's reverse streams; before
// the gateway runs (or after it closed) there is no Mac to reach.
type gatewayReverse struct{ f *features }

func (r gatewayReverse) OpenReverse(ctx context.Context, name string) (io.ReadWriteCloser, error) {
	g := r.f.gateway.Load()
	if g == nil {
		return nil, control.Disconnected("反向通道")
	}
	return g.OpenReverse(ctx, name)
}

func (f *features) close() {
	if f.tailcat != nil {
		f.tailcat.Close()
	}
	f.otel.Close()
	f.auto.Close()
	if f.digest != nil {
		f.digest.Close()
	}
	f.sched.Close()
	f.checkpoints.Close()
	if f.notify != nil {
		f.notify.Close()
	}
	f.usage.Close()
	f.tps.Close()
	f.hostres.Close()
	f.control.Close()
	if f.scmAgents != nil {
		f.scmAgents()
	}
	f.ext.Close()
	activeExtMgr.CompareAndSwap(f.ext, nil)
	f.channels.Shutdown()
	f.mac.Close()
	f.browser.Close()
	if f.vscode != nil {
		f.vscode.Close()
	}
	f.ide.Close()
}

func (f *features) vscodeRoots(ws string) ([]vscode.Root, error) {
	s := f.srv.Load()
	if s == nil {
		return nil, errServerStarting
	}
	roots, err := s.WorkspaceRoots(ws)
	if errors.Is(err, workspace.ErrNotFound) {
		return nil, errors.Join(vscode.ErrWorkspaceNotFound, err)
	}
	if err != nil {
		return nil, err
	}
	out := make([]vscode.Root, len(roots))
	for i, r := range roots {
		out[i] = vscode.Root{Path: r.Path, Name: r.Name, Repo: r.Repo, Kind: r.Kind, Worktree: r.Worktree}
	}
	return out, nil
}

// lazyBridge lets the IDE manager exist before the VS Code manager does.
type lazyBridge struct{ f *features }

func (l lazyBridge) IDEOpen(ctx context.Context, ws, context, path string, preview, preserveFocus bool, line, column int) error {
	if l.f.vscode == nil {
		return errors.New("本地模式不提供 VS Code 编辑器")
	}
	return l.f.vscode.IDEOpen(ctx, ws, context, path, preview, preserveFocus, line, column)
}

func (l lazyBridge) IDEDiff(ctx context.Context, ws, context, path, oldContent, newContent, title string, preview, preserveFocus bool) error {
	if l.f.vscode == nil {
		return errors.New("本地模式不提供 VS Code 编辑器")
	}
	return l.f.vscode.IDEDiff(ctx, ws, context, path, oldContent, newContent, title, preview, preserveFocus)
}

func (l lazyBridge) IDEDiagnostics(ctx context.Context, ws, context, path string) ([]byte, error) {
	if l.f.vscode == nil {
		return nil, errors.New("本地模式不提供 VS Code 编辑器")
	}
	return l.f.vscode.IDEDiagnostics(ctx, ws, context, path)
}

func (l lazyBridge) IDECloseTab(ctx context.Context, ws, context, name string) error {
	if l.f.vscode == nil {
		return errors.New("本地模式不提供 VS Code 编辑器")
	}
	return l.f.vscode.IDECloseTab(ctx, ws, context, name)
}

func (f *features) liveAgents() (map[string]bool, error) {
	if f.srv.Load() == nil {
		return nil, errors.New("Argo 尚未就绪")
	}
	return f.srv.Load().LiveAgents()
}

// agentIDE starts the per-agent Claude Code IDE session (v1.22).
func (f *features) agentIDE(run, engine, ws, context, cwd string) ([]string, error) {
	if engine != "claude" || f.ide == nil {
		return nil, nil
	}
	var roots []ide.Root
	if f.srv.Load() != nil {
		if list, err := f.srv.Load().WorkspaceRoots(ws); err == nil {
			roots = make([]ide.Root, len(list))
			for i, r := range list {
				roots[i] = ide.Root{Path: r.Path}
			}
		}
	}
	return f.ide.StartSession(run, ide.SessionInfo{WorkspaceID: ws, Context: context, CWD: cwd, Roots: roots})
}

// onSelection feeds loom-bridge selections into Claude's selection_changed.
func (f *features) onSelection(sel vscode.Selection) {
	if f.ide != nil {
		f.ide.Selection(ide.Selection{
			Workspaces: sel.Workspaces, Path: sel.Path,
			StartLine: sel.StartLine, EndLine: sel.EndLine, StartChar: sel.StartChar, EndChar: sel.EndChar,
			Text: sel.Text,
		})
	}
}

// watchTranscripts puts the live output rate's transcript roots on the
// server's one watch hub (the host allows few inotify instances) and returns
// once their watches are in place.
func (f *features) watchTranscripts(roots []string, changed func(paths []string)) (func(), error) {
	s := f.srv.Load()
	if s == nil {
		return nil, errServerStarting
	}
	sub, err := s.WatchPaths(roots, func(_ string, paths []string) { changed(paths) })
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := sub.Ready(ctx); err != nil {
		sub.Close()
		return nil, err
	}
	return sub.Close, nil
}

// configSwitches are the feature-owned on/off settings 「导出配置…」 carries
// (FT28-01), each through its owner's own read and write.
func (f *features) configSwitches() []server.ConfigSwitch {
	state, _ := paths.StateDir()
	browserLayout, _ := browser.DefaultLayout()
	phoneLayout, _ := phone.DefaultLayout()
	uiFile, _ := uimcp.SettingsFile()
	configPath, _ := providers.ConfigPath()
	return []server.ConfigSwitch{
		{ID: "checkpointAuto", Label: "自动创建检查点", File: filepath.Join(state, "checkpoints", "settings.json"),
			Get: func() (bool, error) { return f.checkpoints.Settings().Auto, nil },
			Set: func(v bool) error { _, err := f.checkpoints.UpdateSettings(&v, nil, false); return err }},
		{ID: "browserAgentTools", Label: "为 Agent 自动注册浏览器工具", File: filepath.Join(browserLayout.State, "settings.json"),
			Get: func() (bool, error) { st, err := browserLayout.Settings(); return st.AgentTools, err },
			Set: func(v bool) error {
				st, err := browserLayout.Settings()
				if err != nil {
					return err
				}
				st.AgentTools = v
				return browserLayout.SaveSettings(st)
			}},
		{ID: "phoneAgentTools", Label: "为 Agent 自动注册手机工具", File: filepath.Join(phoneLayout.State, "settings.json"),
			Get: func() (bool, error) { st, err := phoneLayout.Settings(); return st.AgentTools, err },
			Set: func(v bool) error { return phoneLayout.SaveSettings(phone.Settings{AgentTools: v}) }},
		{ID: "uiAgentTools", Label: "为 Agent 自动注册界面工具", File: uiFile, Get: uimcp.AgentTools, Set: uimcp.SaveAgentTools},
		{ID: "autoManageCLI", Label: "终端内自动托管手敲的 Agent CLI", File: configPath, Get: providers.AutoManageEnabled, Set: providers.SetAutoManageEnabled},
	}
}

// tpsAgents names the Token speed's per Agent lines like the usage
// statistics' 按 Agent rows (FT162-02): the same runs and title cache.
func (f *features) tpsAgents(files map[string]usagestats.Home) (map[string]tpsmeter.AgentRef, error) {
	if len(files) == 0 {
		return nil, nil
	}
	runs, err := usageRuns(nil)
	if err != nil {
		return nil, err
	}
	out := map[string]tpsmeter.AgentRef{}
	byID := map[string]tpsmeter.AgentRef{}
	for path, r := range usagestats.RunsForTranscripts(runs, files) {
		ref, ok := byID[r.ID]
		if !ok {
			ref = tpsmeter.AgentRef{Name: f.usage.AgentName(r), Run: r.ID}
			byID[r.ID] = ref
		}
		out[path] = ref
	}
	return out, nil
}

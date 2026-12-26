package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/paths"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/supervise"
	"loom/internal/userscope"
	"loom/internal/workspace"
)

// The control socket only checks that its peer is the same user, and the
// caller fields of a request are environment variables the client sends. A
// background worker can set LOOM_RUN_ID to its lead's run and fork a bypass
// Agent or drive the user's browser as that lead (BG9-01). ControlGate makes
// loomd decide who is calling from the connecting process itself:
//
//   - LOOM_RUN_ID counts only when that run's live wrapper is the peer or one
//     of its ancestors, and LOOM_TERMINAL_ID only when that terminal's live
//     process is. A claim that does not check out refuses the request; it is
//     never quietly turned into an anonymous (user) call.
//   - A peer inside a running background task below full autonomy (found by
//     process ancestry or LOOM_TASK_ID, the same rule task start uses) may
//     only call taskMethods: showing things in the UI and read-only queries
//     (review, extension read-only methods, the code index).
//     Forking Agents, the browser, the Mac, phones, channels, the gateway,
//     new terminals and review/MR writes act beyond its task and are refused.

// taskMethods are what a background task below full autonomy may call.
var (
	taskMethodsMu sync.RWMutex
	taskMethods   = map[string]bool{
		"ui.open": true, "ui.diff": true, "ui.changed": true, "ui.notify": true, "ui.status": true, "ui.preview": true,
		"review.list": true, "review.open": true, "task.stuck": true, "task.wake-queue": true, "task.upstream-gate": true, "index.def": true, "index.symbols": true,
		// M4: read-only; a task below full autonomy may learn what a removal
		// would lose, but the removal itself is not a control method.
		"worktree.protection": true,
	}
)

// RegisterTaskMethods adds extension-contributed read-only control methods to
// the background-task allowlist.
func RegisterTaskMethods(methods ...string) {
	taskMethodsMu.Lock()
	defer taskMethodsMu.Unlock()
	for _, m := range methods {
		if m != "" {
			taskMethods[m] = true
		}
	}
}

func isTaskMethodAllowed(method string) bool {
	taskMethodsMu.RLock()
	defer taskMethodsMu.RUnlock()
	return taskMethods[method]
}

// isTaskRequestAllowed reports whether req is permitted for a restricted
// (below full autonomy) background task or interactive Agent. review.open is
// allowed only in read-only mode (fetch: false / omitted, or empty params
// which review/ctl.go rejects with CodeUsage before openMR); fetch: true or
// unparseable non-empty params fail closed so restricted callers cannot run
// unsandboxed git fetch through serve.
func isTaskRequestAllowed(req *control.Request) bool {
	if req == nil || !isTaskMethodAllowed(req.Method) {
		return false
	}
	if req.Method == "review.open" && len(req.Params) > 0 {
		var p struct {
			Fetch bool `json:"fetch"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.Fetch {
			return false
		}
	}
	return true
}

// maxGateAncestors bounds the parent walk; real chains are a few levels deep.
const maxGateAncestors = 64

var scopeMembers = userscope.Members

// inheritedDaemonScope records this serve process's own systemd user scope at
// startup. When an isolated or test `argo serve` is launched from inside an
// outer Argo terminal or runner scope, peers sharing that inherited outer
// scope are not inside a scope created by this daemon and fall through to
// cliPeerTerminal and agentRunFromPeer.
var (
	inheritedDaemonScopeMu sync.RWMutex
	inheritedDaemonScope   = func() string {
		unit, _, err := userscope.Members(os.Getpid())
		if err != nil {
			return ""
		}
		return unit
	}()
	extraInheritedDaemonScopes map[string]bool
)

// IgnoreOuterScopeUnitForTest ignores an explicit inherited test-runner
// argo-term-*/loom-term-* scope unit in -tags=argo_test_bin subprocesses.
func IgnoreOuterScopeUnitForTest(unit string) {
	if !userscope.IsTerminalScopeUnit(unit) {
		return
	}
	inheritedDaemonScopeMu.Lock()
	if extraInheritedDaemonScopes == nil {
		extraInheritedDaemonScopes = map[string]bool{}
	}
	extraInheritedDaemonScopes[unit] = true
	inheritedDaemonScopeMu.Unlock()
}

func isInheritedDaemonScope(unit string) bool {
	if unit == "" {
		return false
	}
	inheritedDaemonScopeMu.RLock()
	matched := unit == inheritedDaemonScope || extraInheritedDaemonScopes[unit]
	inheritedDaemonScopeMu.RUnlock()
	return matched
}

// supervisorParentPID is the parent PID of this serve process; a variable so
// tests can stand in a verified supervisor peer without spawning a parent.
var supervisorParentPID = os.Getppid

// isVerifiedSupervisorPeer verifies that peer is the live supervisor process
// that spawned this serve (same parent PID, matching supervise.Service PID,
// held flock on supervisor.pid, and matching kernel start token).
// Pre-identity-file legacy supervisors remain accepted only when both
// supervisor.start and supervisor.exec are absent and peer still holds the
// supervisor.pid flock.
func (s *Server) isVerifiedSupervisorPeer(peer int) bool {
	if peer <= 1 || peer != supervisorParentPID() {
		return false
	}
	supervised := false
	for _, extra := range s.extras {
		if sv, ok := extra.(*supervise.Service); ok {
			supervised = sv.Supervisor() == peer
			break
		}
	}
	if !supervised {
		return false
	}
	stateDir, err := paths.StateDir()
	if err != nil {
		return false
	}
	sdir := filepath.Join(stateDir, "supervise")
	pid, err := supervise.RunningPID(sdir)
	if err != nil || pid != peer {
		return false
	}
	wantStart, startErr := supervise.Start(sdir)
	if startErr != nil && !errors.Is(startErr, os.ErrNotExist) {
		return false
	}
	_, execErr := supervise.Exec(sdir)
	if startErr != nil {
		if !errors.Is(execErr, os.ErrNotExist) {
			return false
		}
		wantStart = procid.Start(peer)
		if wantStart == "" {
			return false
		}
	} else if execErr != nil {
		return false
	}
	return paths.LockOwnedBy(supervise.PIDFile(sdir), peer, wantStart)
}

// isVerifiedSupervisor verifies that peer is the live supervisor process that
// spawned this serve and that params reports the matching Supervisor PID.
func (s *Server) isVerifiedSupervisor(peer int, params json.RawMessage) bool {
	var st supervise.Status
	if json.Unmarshal(params, &st) != nil || st.Supervisor != peer {
		return false
	}
	return s.isVerifiedSupervisorPeer(peer)
}

type cliScopeIdentity struct {
	run, terminal string
	agent, user   bool
	unresolved    bool
}

// ptydNoSpawnClient returns a read-only, non-spawning ptyd.Client for
// ControlGate lookups so gate checks never acquire s.PTY's spawnMu/observation
// locks or auto-spawn ptyd (which would AB-BA deadlock when a freshly spawned
// `argo ptyd` calls `cli.operator` while serve holds spawnMu).
func (s *Server) ptydNoSpawnClient() *ptyd.Client {
	if s.PTY == nil {
		return nil
	}
	if s.PTY.Spawn == nil {
		return s.PTY
	}
	if s.PTY.Socket != "" {
		return &ptyd.Client{Socket: s.PTY.Socket}
	}
	return nil
}

func (s *Server) terminalHasAgentCLI(term ptyd.Info, scopeMemberPIDs []int) bool {
	if !term.Alive || term.PID <= 0 {
		return false
	}
	tree := procid.TakeTreeSnapshot()
	if _, ok := providers.AnyAgentProcessInTreeSnapshot(term.PID, tree); ok {
		return true
	}
	if _, ok := providers.AnyAgentProcessInPIDs(scopeMemberPIDs); ok {
		return true
	}
	// Reuse the same /proc snapshot for the foreground job instead of taking
	// a second full process-table pass.
	u, _ := s.unmanagedReadWithCache(context.Background(), term, providers.ForegroundProcessesInTree(term.PID, tree), unmanagedReadOpts{wantUsage: true}, nil)
	return u != nil
}

// cliScopeIdentity identifies an Agent even after its process is reparented.
// A scope with missing/stale metadata is not evidence of a user terminal:
// fail closed as an unresolved Agent scope. A live plain-terminal record is a
// user only while it has neither active nor released (EndedAgent) managed Agent
// metadata and no unmanaged Agent CLI in its process tree, scope members, or
// peer ancestry.
func (s *Server) cliScopeIdentity(peer int) (cliScopeIdentity, error) {
	unit, memberPIDs, err := scopeMembers(peer)
	if err != nil {
		return cliScopeIdentity{}, err
	}
	if isInheritedDaemonScope(unit) {
		return cliScopeIdentity{}, nil
	}
	if strings.HasPrefix(unit, "argo-runner-") || strings.HasPrefix(unit, "loom-runner-") {
		return cliScopeIdentity{agent: true, unresolved: true}, nil
	}
	if !strings.HasPrefix(unit, "argo-term-") && !strings.HasPrefix(unit, "loom-term-") {
		return cliScopeIdentity{}, nil
	}
	client := s.ptydNoSpawnClient()
	if client == nil {
		return cliScopeIdentity{agent: true, unresolved: true}, nil
	}
	terms, err := client.List()
	if err != nil {
		return cliScopeIdentity{agent: true, unresolved: true}, nil
	}
	for _, term := range terms {
		if !userscope.IsTerminalUnit(unit, term.ID) {
			continue
		}
		if term.Alive && len(term.Agent) == 0 && len(term.EndedAgent) == 0 && !s.terminalHasAgentCLI(term, memberPIDs) {
			if _, ok := providers.PeerDescendsFromAgentCLI(peer); !ok {
				return cliScopeIdentity{terminal: term.ID, user: true}, nil
			}
			return cliScopeIdentity{terminal: term.ID, agent: true}, nil
		}
		run := AgentRunOf(term)
		if run == "" && len(term.EndedAgent) != 0 {
			if ended := endedAgentOf(term); ended != nil {
				run = ended.Run
			}
		}
		if !term.Alive {
			return cliScopeIdentity{run: run, agent: true, unresolved: run == ""}, nil
		}
		if len(term.Agent) != 0 || len(term.EndedAgent) != 0 {
			if run == "" {
				return cliScopeIdentity{agent: true, unresolved: true}, nil
			}
			return cliScopeIdentity{run: run, terminal: term.ID, agent: true}, nil
		}
		return cliScopeIdentity{terminal: term.ID, agent: true}, nil
	}
	return cliScopeIdentity{agent: true, unresolved: true}, nil
}

// cliPeerTerminal is the same process-ancestry proof used for terminal claims
// and browser callers, for hosts without cgroups. Process-tree CLI recognition
// catches foreground, stopped, and backgrounded Agents in a plain terminal as
// well as released Agent terminals (EndedAgent). Caller environment variables
// cannot turn an Agent terminal into a user.
func (s *Server) cliPeerTerminal(peer int) (cliScopeIdentity, error) {
	client := s.ptydNoSpawnClient()
	if client == nil {
		return cliScopeIdentity{}, nil
	}
	terms, err := client.List()
	if err != nil {
		if errors.Is(err, ptyd.ErrUnavailable) {
			return cliScopeIdentity{}, nil
		}
		return cliScopeIdentity{}, err
	}
	ancestors := processAncestorDistances(peer)
	nearest := maxGateAncestors + 1
	identity := cliScopeIdentity{}
	for _, term := range terms {
		distance, own := ancestors[term.PID]
		if !term.Alive || !own || distance >= nearest {
			continue
		}
		nearest = distance
		run := AgentRunOf(term)
		if run == "" && len(term.EndedAgent) != 0 {
			if ended := endedAgentOf(term); ended != nil {
				run = ended.Run
			}
		}
		if len(term.Agent) != 0 || len(term.EndedAgent) != 0 {
			if run == "" {
				identity = cliScopeIdentity{agent: true, unresolved: true}
			} else {
				identity = cliScopeIdentity{run: run, terminal: term.ID, agent: true}
			}
			continue
		}
		agent := s.terminalHasAgentCLI(term, nil)
		if !agent {
			_, agent = providers.PeerDescendsFromAgentCLI(peer)
		}
		identity = cliScopeIdentity{terminal: term.ID, agent: agent, user: !agent}
	}
	return identity, nil
}

// ControlGate is the control.Gate of serve's socket.
func (s *Server) ControlGate(peer int, req *control.Request) error {
	if req.Method == supervise.MethodReport {
		if s.isVerifiedSupervisor(peer, req.Params) {
			req.Run, req.Terminal, req.Task = "", "", ""
			return nil
		}
		return &control.Error{Msg: "supervise.report 仅允许当前 serve 的看护进程调用", Code: control.CodeFailed}
	}
	if req.Method == "ui.notify" && s.isVerifiedSupervisorPeer(peer) {
		req.Run, req.Terminal, req.Task = "", "", ""
		return nil
	}
	if req.Method == "cli.operator" || req.Method == "supervise.update" {
		return s.controlGateOperator(peer, req)
	}
	if req.Method == "task.wake-queue" && req.Run == "" && req.Terminal == "" && req.Task == "" && providers.IsTrustedTaskRunnerPeer(peer) && s.externalPeer(peer) == nil {
		req.TaskUnowned = true
		return nil
	}
	scope := cliScopeIdentity{}
	cli := req.Method == "cli.request" || req.Method == "cli.context"
	uiCall := strings.HasPrefix(req.Method, "ui.")
	terminalCreate := req.Method == "ui.terminal.new" || req.Method == "ui.terminal.split"
	promote := req.Method == "terminal.promote" || req.Method == "terminal.promote.check"
	promoteAttach := req.Method == "terminal.promote.attach"
	reviewCall := strings.HasPrefix(req.Method, "review.")
	indexCall := req.Method == "index.def" || req.Method == "index.symbols"
	browserCall := req.Method == "browser"
	agentContinue := req.Method == "agent.continue"
	taskStuckCall := req.Method == "task.stuck"
	taskWakeQueueCall := req.Method == "task.wake-queue"
	taskUpstreamGateCall := req.Method == "task.upstream-gate"
	worktreeProtectCall := req.Method == "worktree.protection"
	recoverPeer := cli || uiCall || promote || reviewCall || indexCall || browserCall || agentContinue || taskStuckCall || taskWakeQueueCall || taskUpstreamGateCall || worktreeProtectCall
	claimedTask := req.Task
	ownedTask := false
	var target struct{ Method, Path string }
	reportRead := req.Method == "cli.request" && json.Unmarshal(req.Params, &target) == nil && isTaskReportComparison(target.Method, target.Path)
	readOnlyCap := reportRead || isTaskRequestAllowed(req) || req.Method == "ui.terminal.diagnostics" || taskStuckCall || taskWakeQueueCall || taskUpstreamGateCall || worktreeProtectCall
	needCaller := cli || uiCall || reviewCall || indexCall || browserCall || agentContinue || taskStuckCall || taskWakeQueueCall || taskUpstreamGateCall || worktreeProtectCall || strings.HasPrefix(req.Method, "terminal.")
	var peerTask providers.TaskPeerCap
	if needCaller {
		peerTask = providers.ResolveTaskPeer(peer, claimedTask, readOnlyCap)
		if peerTask.CallerErr != nil {
			return peerTask.CallerErr
		}
		if peerTask.HasCaller {
			req.Task, req.TaskRun, req.Agent = peerTask.CallerID, peerTask.CallerRun, true
			ownedTask = true
		}
	}
	if recoverPeer {
		scope, _ = s.cliScopeIdentity(peer)
		if !scope.agent && !scope.user {
			var err error
			scope, err = s.cliPeerTerminal(peer)
			if err != nil {
				return err
			}
		}
	}
	if req.Run != "" || req.Terminal != "" {
		ancestors := processAncestors(peer)
		if req.Run != "" && !s.runOwns(req.Run, ancestors) && scope.run != req.Run {
			return &control.Error{Msg: fmt.Sprintf("LOOM_RUN_ID=%s 不属于发起调用的进程（它不在这个 Agent 的进程树或 scope 里）；请从该 Agent 的终端或它的 scope 中调用", req.Run), Code: control.CodeUsage}
		}
		if req.Terminal != "" && !s.terminalOwns(req.Terminal, ancestors) && scope.terminal != req.Terminal {
			return &control.Error{Msg: fmt.Sprintf("LOOM_TERMINAL_ID=%s 不属于发起调用的进程（它不在这个终端的进程树或 scope 里）；不在该终端里运行时去掉 LOOM_TERMINAL_ID", req.Terminal), Code: control.CodeUsage}
		}
	}
	// Preserve any verified interactive run before ownedTask clears req.Run so
	// interactive Autonomy limits apply even across nested tasks or unset env.
	interactiveRun := req.Run
	peerRunChecked := false
	if ownedTask && !reportRead {
		// Task ownership wins over an enclosing interactive run, including
		// verified explicit claims. Report reads retain their explicit-run contract.
		req.Run, req.Terminal = "", ""
	}
	if recoverPeer {
		// A task uses its recorded team without synthesizing the enclosing
		// interactive lead's run/terminal.
		if req.Run == "" && !ownedTask {
			req.Run = scope.run
		}
		if req.Terminal == "" && !ownedTask {
			req.Terminal = scope.terminal
		}
		if scope.agent {
			req.Agent = true
		}
		if req.Run == "" && !ownedTask && !scope.user && (req.Task == "" || reviewCall || indexCall || uiCall || browserCall || agentContinue || taskStuckCall || taskWakeQueueCall || taskUpstreamGateCall || worktreeProtectCall) {
			// An Agent can unset LOOM_RUN_ID. Recover the live wrapper from the
			// connecting process as a fallback when no scope is available.
			peerRunChecked = true
			identify := agentRunFromPeer
			if readOnlyCap {
				identify = providers.AgentRunFromPeerReadOnly
			}
			run, err := identify(peer)
			if err != nil {
				return err
			}
			req.Run = run
		}
		if interactiveRun == "" {
			if req.Run != "" {
				interactiveRun = req.Run
			} else if scope.run != "" {
				interactiveRun = scope.run
			}
		}
	}
	if browserCall && req.Run == "" && req.Terminal == "" {
		key, err := browserSessionKey(peer)
		if err != nil {
			return err
		}
		req.Session = key
		if !ownedTask && req.Task == "" && !req.Agent && s.externalPeer(peer) != nil {
			req.Agent = true
		}
	}
	var level, from string
	var err error
	if needCaller {
		level, from, err = peerTask.CapLevel, peerTask.CapFrom, peerTask.CapErr
	} else if !isTaskRequestAllowed(req) {
		peerTask = providers.ResolveTaskPeer(peer, claimedTask, readOnlyCap)
		level, from, err = peerTask.CapLevel, peerTask.CapFrom, peerTask.CapErr
		if err == nil && peerTask.CallerErr != nil {
			err = peerTask.CallerErr
		}
	} else if readOnlyCap {
		level, from, err = providers.TaskCapOfReadOnly(peer, claimedTask)
	} else {
		level, from, err = providers.TaskCapOf(peer, claimedTask)
	}
	if err != nil {
		return err
	}
	if cli && !ownedTask && claimedTask != "" && level == "" {
		return &control.Error{Msg: fmt.Sprintf("LOOM_TASK_ID=%q 未指向有效的后台任务，请核对任务执行 ID", claimedTask), Code: control.CodeUsage}
	}
	if level != "" || req.Task != "" {
		// Full autonomy is still an Agent caller, never an anonymous user.
		req.Agent = true
	}
	if level != "" && req.Method == "cli.request" {
		var request struct {
			Method string `json:"method"`
			Path   string `json:"path"`
		}
		if json.Unmarshal(req.Params, &request) == nil {
			u, _ := url.ParseRequestURI(request.Path)
			if u != nil && request.Method == "POST" && u.Path == "/api/repositories/clone" {
				return &control.Error{Msg: "仓库克隆属于 write-global，后台任务不能调用", Code: control.CodeFailed}
			}
		}
	}
	interactiveCap := false
	verifiedFullRun := false
	if !isTaskRequestAllowed(req) {
		if interactiveRun == "" {
			if !recoverPeer {
				scope, _ = s.cliScopeIdentity(peer)
				if !scope.agent && !scope.user {
					var scopeErr error
					scope, scopeErr = s.cliPeerTerminal(peer)
					if scopeErr != nil {
						return scopeErr
					}
				}
				if scope.agent {
					req.Agent = true
				}
				if scope.run != "" {
					interactiveRun = scope.run
				}
			}
			if interactiveRun == "" && !peerRunChecked && !scope.user && peer > 1 {
				identify := agentRunFromPeer
				if readOnlyCap {
					identify = providers.AgentRunFromPeerReadOnly
				}
				run, runErr := identify(peer)
				if runErr != nil {
					return runErr
				}
				interactiveRun = run
			}
		}
		applyRunAutonomy := func(runID string, ignoreMissing bool) error {
			loadManifest := store.Manifest
			if readOnlyCap {
				loadManifest = store.ManifestReadOnly
			}
			m, mErr := loadManifest(runID)
			if mErr != nil {
				if ignoreMissing && errors.Is(mErr, os.ErrNotExist) {
					return nil
				}
				return mErr
			}
			if m.Autonomy != "" && m.Autonomy != providers.AutonomyFull {
				req.Agent = true
				if level == "" {
					level, from, interactiveCap = m.Autonomy, runID, true
				} else {
					combined := providers.StricterAutonomy(level, m.Autonomy)
					if level == providers.AutonomyFull {
						level, from, interactiveCap = combined, runID, true
					} else {
						level = combined
					}
				}
			} else if runID == interactiveRun {
				verifiedFullRun = true
			}
			return nil
		}
		if interactiveRun != "" {
			if err := applyRunAutonomy(interactiveRun, false); err != nil {
				return err
			}
		} else if taskRun := firstNonEmpty(req.TaskRun, peerTask.CallerRun); taskRun != "" {
			if err := applyRunAutonomy(taskRun, true); err != nil {
				return err
			}
		}
	}
	if level != "" && level != providers.AutonomyFull && !isTaskRequestAllowed(req) && !(promoteAttach && interactiveCap && !ownedTask && req.Task == "") {
		if interactiveCap {
			return &control.Error{Msg: fmt.Sprintf("Agent %s（自主级别 %s）不能调用 %s：受限自主级别只能用 argo ui 显示内容、做只读的 review/扩展/index 查询", from, level, req.Method), Code: control.CodeFailed}
		}
		return &control.Error{Msg: fmt.Sprintf("后台任务 %s（自主级别 %s）不能调用 %s：后台任务只能用 argo ui 显示内容、做只读的 review/扩展/index 查询", from, level, req.Method), Code: control.CodeFailed}
	}
	if isGatewayOperatorMethod(req) {
		return s.controlGateOperator(peer, req)
	}
	var extPeer *hostedCaller
	extChecked := false
	getExtPeer := func() *hostedCaller {
		if !extChecked {
			extPeer = s.externalPeer(peer)
			extChecked = true
		}
		return extPeer
	}
	if terminalCreate {
		if req.Task != "" || level != "" {
			return &control.Error{Msg: "后台任务不能自动新建终端标签。执行命令请用原生 shell 工具；验收用已有 task check，读取任务输出用 argo task read <id>", Code: control.CodeFailed}
		}
		// Main Agents reach the bus's creation-approval adapter, never its
		// ordinary user dispatch. A task was refused above even with outer claims.
		if req.Run != "" || getExtPeer() != nil {
			req.Agent = true
		} else if !req.Agent {
			if _, ok := providers.PeerDescendsFromAgentCLI(peer); ok {
				req.Agent = true
			}
		}
	}
	if uiCall && req.Method != "ui.notify" && req.Method != "ui.terminal.diagnostics" && req.Run == "" && req.Terminal == "" && req.TaskRun == "" && req.Task == "" && !ownedTask && !scope.agent && !scope.user {
		if ext := getExtPeer(); ext != nil {
			if ext.Workspace == "" {
				return &control.Error{Msg: "Agent 调用方没有可信的工作区绑定", Code: control.CodeFailed}
			}
			req.Agent = true
			if req.Method == "ui.url" {
				if key, err := browserSessionKey(peer); err == nil {
					req.Session = key
				}
			}
		} else if !terminalCreate {
			if _, ok := providers.PeerDescendsFromAgentCLI(peer); ok {
				req.Agent = true
				return &control.Error{Msg: "Agent 调用方没有可信的工作区绑定", Code: control.CodeFailed}
			}
		}
	}
	if uiCall && scope.agent && req.Run == "" && req.Terminal == "" && req.TaskRun == "" && req.Method != "ui.notify" {
		return &control.Error{Msg: "Agent 调用方没有可信的工作区绑定", Code: control.CodeFailed}
	}
	if scope.unresolved && !isTaskRequestAllowed(req) && !verifiedFullRun {
		req.Agent = true
		return &control.Error{Msg: fmt.Sprintf("Agent 调用方（未核实 scope）没有可信的身份与自主级别，不能调用 %s", req.Method), Code: control.CodeFailed}
	}
	if cli && !req.Agent && !ownedTask && req.Run == "" && req.Terminal == "" && !scope.user {
		if _, ok := providers.PeerDescendsFromAgentCLI(peer); ok {
			req.Agent = true
		}
	}
	if promote {
		if !scope.user || scope.agent || ownedTask || req.Agent || req.Run != "" || req.Task != "" || req.Terminal == "" || level != "" {
			return &control.Error{Msg: "仅允许在普通终端的用户交互 shell 中执行自动托管", Code: control.CodeFailed}
		}
		if run, err := agentRunFromPeer(peer); err != nil {
			return err
		} else if run != "" {
			return &control.Error{Msg: "仅允许在普通终端的用户交互 shell 中执行自动托管", Code: control.CodeFailed}
		}
		if getExtPeer() != nil {
			return &control.Error{Msg: "仅允许在普通终端的用户交互 shell 中执行自动托管", Code: control.CodeFailed}
		}
		if _, ok := providers.PeerDescendsFromAgentCLI(peer); ok {
			return &control.Error{Msg: "仅允许在普通终端的用户交互 shell 中执行自动托管", Code: control.CodeFailed}
		}
	}
	// Only a successful caller and capability check can authorize skipping
	// the terminal creation check. A broken record can hide the owner.
	req.TaskUnowned = needCaller && !ownedTask && req.Task == ""
	if (taskStuckCall || taskWakeQueueCall || taskUpstreamGateCall || worktreeProtectCall || reviewCall || indexCall) && !ownedTask {
		// Only a peer proven to belong to a task may scope task.stuck,
		// task.wake-queue, task.upstream-gate, worktree.protection, review.*,
		// or index.* via req.Task; an unverified LOOM_TASK_ID env var must
		// never grant that task's workspace or team scope.
		req.Task = ""
	}
	return nil
}

// isGatewayOperatorMethod reports whether req invokes an operator-only gateway
// control method. gateway.devices and gateway.tailcat.info remain read-only;
// gateway.tailcat is exempt only for an exact JSON {"action":"status"} request
// matching tailtransport.Manager.Register.
func isGatewayOperatorMethod(req *control.Request) bool {
	switch req.Method {
	case "gateway.pair", "gateway.revoke":
		return true
	case "gateway.tailcat":
		var p struct {
			Action string `json:"action"`
		}
		return !(len(req.Params) > 0 && json.Unmarshal(req.Params, &p) == nil && p.Action == "status")
	default:
		return false
	}
}

// controlGateOperator verifies that peer is an unaffiliated human operator
// (not a background task, managed interactive Agent, reparented runner/term
// Agent scope, unmanaged Agent CLI in a plain terminal, or external hosted
// session). All disk reads are strictly read-only and ignore unrelated corrupt
// task records (BG55-02) while failing closed on caller-owned corrupt records.
func (s *Server) controlGateOperator(peer int, req *control.Request) error {
	peerID, err := providers.PeerIdentityReadOnly(peer, req.Task, req.Run)
	if err != nil {
		return err
	}
	scope, _ := s.cliScopeIdentity(peer)
	if !scope.agent && !scope.user {
		scope, err = s.cliPeerTerminal(peer)
		if err != nil {
			return err
		}
	}
	if req.Run != "" || req.Terminal != "" {
		ancestors := processAncestors(peer)
		if req.Run != "" && !s.runOwns(req.Run, ancestors) && scope.run != req.Run {
			return &control.Error{Msg: fmt.Sprintf("LOOM_RUN_ID=%s 不属于发起调用的进程（它不在这个 Agent 的进程树或 scope 里）；请从该 Agent 的终端或它的 scope 中调用", req.Run), Code: control.CodeUsage}
		}
		if req.Terminal != "" && !s.terminalOwns(req.Terminal, ancestors) && scope.terminal != req.Terminal {
			return &control.Error{Msg: fmt.Sprintf("LOOM_TERMINAL_ID=%s 不属于发起调用的进程（它不在这个终端的进程树或 scope 里）；不在该终端里运行时去掉 LOOM_TERMINAL_ID", req.Terminal), Code: control.CodeUsage}
		}
	}
	if req.Task != "" && peerID.TaskID == "" {
		return &control.Error{Msg: fmt.Sprintf("LOOM_TASK_ID=%q 未指向有效的后台任务，请核对任务执行 ID", req.Task), Code: control.CodeUsage}
	}
	level, from, fromAgent := peerID.Limit, peerID.From, peerID.FromAgent
	if scope.run != "" {
		m, err := store.ManifestReadOnly(scope.run)
		if err != nil {
			return err
		}
		if m.Autonomy != "" && m.Autonomy != providers.AutonomyFull {
			if !providers.ValidAutonomy(m.Autonomy) {
				return fmt.Errorf("Agent %s 自主级别无效：%q", scope.run, m.Autonomy)
			}
			if level == "" {
				level, from, fromAgent = m.Autonomy, scope.run, true
			} else if combined := providers.StricterAutonomy(level, m.Autonomy); combined != level {
				level, from, fromAgent = combined, scope.run, true
			}
		}
	}
	action := req.Method
	if req.Method == "cli.operator" {
		var p struct {
			Action string `json:"action"`
		}
		if len(req.Params) > 0 && json.Unmarshal(req.Params, &p) == nil && strings.TrimSpace(p.Action) != "" {
			action = strings.TrimSpace(p.Action)
		}
	}
	if level != "" && level != providers.AutonomyFull {
		req.Agent = true
		if fromAgent {
			return &control.Error{Msg: fmt.Sprintf("Agent %s（自主级别 %s）无权执行 %s", from, level, action), Code: control.CodeFailed}
		}
		return &control.Error{Msg: fmt.Sprintf("后台任务 %s（自主级别 %s）无权执行 %s", from, level, action), Code: control.CodeFailed}
	}
	if peerID.TaskID != "" {
		req.Task, req.Agent = peerID.TaskID, true
		return &control.Error{Msg: fmt.Sprintf("后台任务 %s 不能直接执行 %s", peerID.TaskID, action), Code: control.CodeFailed}
	}
	if run := firstNonEmpty(req.Run, firstNonEmpty(scope.run, peerID.RunID)); run != "" {
		req.Run, req.Agent = run, true
		return &control.Error{Msg: fmt.Sprintf("Agent %s 不能直接执行 %s", run, action), Code: control.CodeFailed}
	}
	if scope.agent {
		req.Agent = true
		return &control.Error{Msg: fmt.Sprintf("Agent 终端不能直接执行 %s", action), Code: control.CodeFailed}
	}
	if ext := s.externalPeer(peer); ext != nil {
		req.Agent = true
		return &control.Error{Msg: fmt.Sprintf("外部托管 Agent 会话（%s）不能直接执行 %s", ext.Session, action), Code: control.CodeFailed}
	}
	if engine, ok := providers.PeerDescendsFromAgentCLI(peer); ok {
		req.Agent = true
		return &control.Error{Msg: fmt.Sprintf("Agent 进程（%s）不能直接执行 %s", engine, action), Code: control.CodeFailed}
	}
	if scope.terminal != "" && req.Terminal == "" {
		req.Terminal = scope.terminal
	}
	return nil
}

func (s *Server) standaloneReviewWorkspaces(taskID string) ([]string, bool, error) {
	callerMeta, err := providers.ReadTaskReadOnly(taskID)
	if err != nil {
		return nil, true, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
	}
	if callerMeta.Run != "" {
		wsID, err := s.reportCallerWorkspace("", "", callerMeta.Run)
		if err != nil {
			return nil, true, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
		}
		if wsID == "" || s.WS == nil {
			return nil, true, &control.Error{Msg: "Agent 调用方没有可信的工作区绑定", Code: control.CodeFailed}
		}
		return []string{wsID}, true, nil
	}
	if callerMeta.WorkspaceID != "" {
		if s.WS == nil {
			return nil, true, &control.Error{Msg: "Agent 调用方没有可信的工作区绑定", Code: control.CodeFailed}
		}
		return []string{callerMeta.WorkspaceID}, true, nil
	}
	if s.WS != nil {
		list, _, err := s.WS.ListReadOnlyWithRevision()
		if err != nil {
			return nil, true, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
		}
		var wsIDs []string
		for _, w := range list {
			loc, err := s.workspaceTaskLocations(w.ID)
			if err != nil {
				if errors.Is(err, workspace.ErrNotFound) {
					continue
				}
				return nil, true, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
			}
			if loc.includes(&callerMeta) {
				wsIDs = append(wsIDs, w.ID)
			}
		}
		if len(wsIDs) > 0 {
			return wsIDs, true, nil
		}
	}
	return nil, true, &control.Error{Msg: "Agent 调用方没有可信的工作区绑定", Code: control.CodeFailed}
}

// ReviewCallerWorkspaces resolves the verified workspace scope for a review.*
// control call. Plain human user callers return (nil, false, nil); any Agent
// caller (interactive run, background task, unmanaged Agent terminal, external
// hosted Agent, or unresolved Agent scope) returns its allowed workspace IDs
// with bound=true, or fails closed.
func (s *Server) ReviewCallerWorkspaces(_ context.Context, req control.Request) ([]string, bool, error) {
	isAgent := req.Agent || req.Run != "" || req.TaskRun != "" || req.Task != ""
	var wsID string
	if isAgent {
		switch {
		case req.TaskRun != "" || req.Run != "" || req.Terminal != "":
			ws, err := s.reportCallerWorkspace(req.Run, req.Terminal, req.TaskRun)
			if err != nil {
				return nil, true, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
			}
			wsID = ws
		case req.Task != "":
			return s.standaloneReviewWorkspaces(req.Task)
		default:
			return nil, true, &control.Error{Msg: "Agent 调用方没有可信的工作区绑定", Code: control.CodeFailed}
		}
	} else if req.Terminal == "" && req.Task == "" && s.WS != nil && req.Peer > 0 {
		if ext := s.externalPeer(req.Peer); ext != nil {
			isAgent = true
			wsID = ext.Workspace
		} else if _, ok := providers.PeerDescendsFromAgentCLI(req.Peer); ok {
			isAgent = true
		}
	}
	if !isAgent {
		return nil, false, nil
	}
	if wsID == "" || s.WS == nil {
		return nil, true, &control.Error{Msg: "Agent 调用方没有可信的工作区绑定", Code: control.CodeFailed}
	}
	return []string{wsID}, true, nil
}

// processAncestors is pid and its parents, nearest first (empty for 0).
func processAncestors(pid int) map[int]bool {
	_, set := processAncestorChain(pid)
	return set
}

func processAncestorChain(pid int) ([]int, map[int]bool) {
	chain := make([]int, 0, 8)
	set := map[int]bool{}
	for n := 0; pid > 1 && n < maxGateAncestors; n++ {
		if set[pid] {
			break
		}
		chain = append(chain, pid)
		set[pid] = true
		info, ok := procid.StatMeta(pid)
		if !ok || info.PPID == pid {
			break
		}
		pid = info.PPID
	}
	return chain, set
}

func processAncestorDistances(pid int) map[int]int {
	out := map[int]int{}
	for n := 0; pid > 1 && n < maxGateAncestors; n++ {
		out[pid] = n
		info, ok := procid.StatMeta(pid)
		if !ok || info.PPID == pid {
			break
		}
		pid = info.PPID
	}
	return out
}

// agentRunFromPeer finds the nearest live managed wrapper in the peer's
// ancestry. Missing runtime records belong to old runs; any other read failure
// fails closed instead of dropping Agent identity.
func agentRunFromPeer(peer int) (string, error) {
	return providers.AgentRunFromPeer(peer)
}

// runOwns reports whether run's live wrapper is among ancestors.
func (s *Server) runOwns(run string, ancestors map[int]bool) bool {
	rt, err := store.ReadWrapperProcess(run) // rejects a malformed id
	if err != nil || rt.Exited != nil || rt.PID <= 0 || rt.ProcessStart == "" {
		return false
	}
	return ancestors[rt.PID] && providers.ProcessStart(rt.PID) == rt.ProcessStart
}

// terminalOwns reports whether terminal's live process is among ancestors.
func (s *Server) terminalOwns(terminal string, ancestors map[int]bool) bool {
	client := s.ptydNoSpawnClient()
	if client == nil {
		return false
	}
	info, err := client.Get(terminal)
	return err == nil && info.Alive && info.PID > 0 && ancestors[info.PID]
}

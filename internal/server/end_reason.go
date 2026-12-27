package server

// Why an Agent ended (UD-02). ptyd is never changed for this (it stays
// resident across upgrades, ledger D56): every cause is decided on the loomd
// side and written to the run's runtime.json as end_reason.
//
//   - The _agent wrapper records what it sees itself: the CLI exited (exit),
//     died of a signal (signal:N; a SIGKILL while the host's memory pressure
//     is high is oom, FT47-04), or its terminal hung up. A hangup whose PTY
//     master closed, or that left the wrapper reparented, is ptyd going away
//     (ptyd_restart); any other hangup is ptyd's own kill (hangup).
//   - serve knows the causes behind a hangup: DELETE /api/terminals/{id} of a
//     live Agent is the user closing it (user_close), POST
//     /api/agents/{run}/restart the user restarting it (user_restart); a new ptyd PID in the
//     Agent hub's listing ends every Agent that was alive in the old one
//     (ptyd_restart); the restore list names the Agents a ptyd that died
//     while serve was down left open (ptyd_restart). Which binary the new
//     ptyd runs says nothing about why the old one went: ptyd outlives loomd
//     upgrades (D56), so a crashed ptyd is restarted by the newer serve.
//   - A wrapper still running under another ptyd (an upgrade to another ptyd
//     protocol starts a new ptyd and leaves the old one with its terminals)
//     is lost to this loomd: serve notes it in end_note.json, which the
//     wrapper never writes, and readers show ptyd_lost (model.Runtime.End).
//
// A fork whose CLI ended within earlyEndWindow of its start, before any
// reply of its own, never started (UD-09): its card says so (earlyEnd), so
// the page shows why and offers a retry with the same context instead of a
// bare 「正常退出」.
//
// serve writes its verdict only after that launch's wrapper is gone, into the
// same launch's record (launch id in both manifest and runtime), and only when
// it is more specific than what is there (model.EndRefines). A relaunch of the
// run takes the same per-run lock first, so the verdict cannot land on the
// next launch's runtime.json.

import (
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/binname"
	"loom/internal/hostres"
	"loom/internal/procid"
	"loom/internal/ptyd"
)

// endVerdictTTL bounds how long a verdict waits for its wrapper to finish
// (the wrapper kills its agent 3 s after a hangup; ptyd kills the group after
// its own grace). A wrapper still alive after this outlived the cause (an
// agent that survived ptyd's SIGTERM) and keeps its own record.
const endVerdictTTL = time.Minute

// endApplyEvery is the default retry interval, captured when a recorder is
// created so its background loops never read mutable package state.
var endApplyEvery = 250 * time.Millisecond

type endVerdict struct {
	launch   string
	reason   string
	at       time.Time
	deadline time.Time
}

type endRecorder struct {
	s          *Server
	applyEvery time.Duration

	mu        sync.Mutex
	ptydPID   int
	alive     map[string]string // run → launch id alive in ptydPID's last listing
	pending   map[string]endVerdict
	applying  bool
	scannedAt int // ptyd PID whose restore list and lost wrappers are read
	scanDone  int // the same, once that read finished
	// lost: run → workspace of the launches found lost at the last scan
	// (FT74-01): their terminals are in another ptyd, so the attention
	// snapshot lists them from here.
	lost map[string]string

	runLocks keyedLocks

	// parent reports a wrapper's parent and whether it is a loomd ptyd;
	// tests replace it.
	parent func(pid int) (ppid int, ptyd bool)
}

func newEndRecorder(s *Server) *endRecorder {
	return &endRecorder{s: s, applyEvery: endApplyEvery, pending: map[string]endVerdict{}, parent: ptydParent}
}

// ptydParent is the parent of pid and whether that parent is `loomd ptyd`.
func ptydParent(pid int) (int, bool) {
	st, ok := procid.Stat(pid)
	if !ok || st.PPID <= 1 {
		return 0, false
	}
	exe, args := procid.Executable(st.PPID), procid.Args(st.PPID)
	return st.PPID, binname.IsPath(exe) && len(args) > 1 && args[1] == "ptyd"
}

// lockRun serializes a verdict's write with a relaunch of the same run.
func (r *endRecorder) lockRun(run string) func() {
	return r.runLocks.lock(run)
}

// observePTYD is called with every successful hub listing: the ptyd PID that
// answered and the launches alive in it. A new PID ends the launches the
// previous one had alive.
func (r *endRecorder) observePTYD(pid int, alive map[string]string, now time.Time) {
	r.mu.Lock()
	prevPID, prevAlive := r.ptydPID, r.alive
	r.ptydPID, r.alive = pid, alive
	scan := r.scannedAt != pid
	r.scannedAt = pid
	if prevPID != 0 && pid != prevPID {
		for run, launch := range prevAlive {
			if alive[run] == launch {
				continue // readopted live across lossless ptyd restart
			}
			r.addLocked(run, launch, model.EndPTYDRestart, now)
		}
	}
	r.mu.Unlock()
	if scan {
		// At serve's start and after a new ptyd claimed what the previous one
		// left open: those runs ended with it, whatever serve saw. Wrappers
		// running under another ptyd are lost.
		r.scanRestorable(alive, now)
		lost := r.markLost(pid, alive, now)
		r.mu.Lock()
		r.lost, r.scanDone = lost, pid
		r.mu.Unlock()
		// The Mac shell reads lost runs from /api/attention; any event makes
		// it read again (FT74-01).
		for run, ws := range lost {
			r.s.agents.publish(agentEvent{Run: run, WS: ws})
		}
	}
	r.kick()
}

// scanned reports whether the lost wrappers of ptyd pid were looked for.
func (r *endRecorder) scanned(pid int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.scanDone == pid
}

// lostRuns is a copy of the runs found lost (run → workspace).
func (r *endRecorder) lostRuns() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]string, len(r.lost))
	for run, ws := range r.lost {
		out[run] = ws
	}
	return out
}

// userClosed records that the user closed a live Agent's terminal.
func (r *endRecorder) userClosed(run string, now time.Time) {
	m, err := store.Manifest(run)
	if err != nil || m.LaunchID == "" {
		return
	}
	r.mu.Lock()
	r.addLocked(run, m.LaunchID, model.EndUserClose, now)
	r.mu.Unlock()
	r.kick()
}

// restarted records that the user restarted run's launch (FT13-02). Once
// the launch's wrapper is gone it is written at once, not by the apply loop:
// the relaunch that follows gives the run a new launch id, after which this
// verdict could no longer land.
func (r *endRecorder) restarted(run, launch string, now time.Time) {
	r.mu.Lock()
	r.addLocked(run, launch, model.EndUserRestart, now)
	r.mu.Unlock()
	if !r.settle(run) {
		r.kick()
	}
}

// settle writes run's pending verdict now if its wrapper is gone; false
// while it waits.
func (r *endRecorder) settle(run string) bool {
	r.mu.Lock()
	v, ok := r.pending[run]
	r.mu.Unlock()
	if !ok {
		return true
	}
	if !r.apply(run, v) {
		return false
	}
	r.mu.Lock()
	if cur, ok := r.pending[run]; ok && cur == v {
		delete(r.pending, run)
	}
	r.mu.Unlock()
	return true
}

func (r *endRecorder) scanRestorable(alive map[string]string, now time.Time) {
	if r.s.PTY == nil || r.s.PTY.Socket == "" {
		return
	}
	entries, err := ptyd.Restorable(ptyd.PathsFor(r.s.PTY.Socket))
	if err != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range entries {
		meta := agentOf(ptyd.Info{Agent: e.Agent})
		if meta == nil {
			continue
		}
		m, err := store.Manifest(meta.Run)
		if err != nil || m.LaunchID == "" {
			continue
		}
		if (meta.Launch != "" && meta.Launch != m.LaunchID) || alive[meta.Run] == m.LaunchID {
			continue
		}
		r.addLocked(meta.Run, m.LaunchID, model.EndPTYDRestart, now)
	}
}

// markLost notes the launches whose wrapper runs under a ptyd other than pid
// and returns them (run → workspace).
func (r *endRecorder) markLost(pid int, alive map[string]string, now time.Time) map[string]string {
	lost := map[string]string{}
	runs, err := store.List()
	if err != nil {
		log.Printf("end reasons: list runs: %v", err)
		return lost
	}
	for i, rt := range store.ReadLaunchRuntimes(runs) {
		m := runs[i]
		if rt.Exited != nil || rt.PID <= 0 || alive[m.ID] != "" || !providers.RunProcessAlive(m.ID) {
			continue
		}
		if ppid, onPTYD := r.parent(rt.PID); !onPTYD || ppid == pid {
			continue
		}
		at := now.UTC()
		err := store.UpdateEndNote(m.ID, m.LaunchID, func(n *model.EndNote) {
			if n.LostAt == nil {
				n.LostAt = &at
			}
		})
		if err != nil {
			log.Printf("agent %s: note lost launch: %v", m.ID, err)
			continue
		}
		lost[m.ID] = m.WorkspaceID
	}
	return lost
}

// addLocked keeps the more specific of two verdicts for one launch.
func (r *endRecorder) addLocked(run, launch, reason string, now time.Time) {
	if launch == "" {
		return
	}
	if cur, ok := r.pending[run]; ok && cur.launch == launch && !model.EndRefines(cur.reason, reason) {
		return
	}
	r.pending[run] = endVerdict{launch: launch, reason: reason, at: now.UTC(), deadline: now.Add(endVerdictTTL)}
}

// kick starts the apply loop unless it runs already.
func (r *endRecorder) kick() {
	r.mu.Lock()
	if r.applying || len(r.pending) == 0 {
		r.mu.Unlock()
		return
	}
	r.applying = true
	r.mu.Unlock()
	if !r.s.goBG(r.applyLoop) {
		r.mu.Lock()
		r.applying = false
		r.mu.Unlock()
	}
}

func (r *endRecorder) applyLoop() {
	for {
		r.mu.Lock()
		work := make(map[string]endVerdict, len(r.pending))
		for run, v := range r.pending {
			work[run] = v
		}
		r.mu.Unlock()
		now := time.Now()
		for run, v := range work {
			done := r.apply(run, v) || now.After(v.deadline)
			if done {
				r.mu.Lock()
				if cur, ok := r.pending[run]; ok && cur == v {
					delete(r.pending, run)
				}
				r.mu.Unlock()
			}
		}
		r.mu.Lock()
		if len(r.pending) == 0 {
			r.applying = false
			r.mu.Unlock()
			return
		}
		r.mu.Unlock()
		if !r.s.sleep(r.applyEvery) {
			r.mu.Lock()
			r.applying = false
			r.mu.Unlock()
			return
		}
	}
}

// apply writes one verdict; it reports true when the verdict is settled
// (written, or no longer about the current record).
func (r *endRecorder) apply(run string, v endVerdict) bool {
	unlock := r.lockRun(run)
	defer unlock()
	m, err := store.Manifest(run)
	if err != nil || m.LaunchID != v.launch {
		return true // relaunched or gone: the verdict was about another launch
	}
	var rt model.Runtime
	if err := store.Read(run, "runtime.json", &rt); err != nil {
		return !errors.Is(err, os.ErrNotExist) // not written yet: wait for it
	}
	if rt.LaunchID != v.launch {
		return true
	}
	if providers.RunProcessAlive(run) {
		return false // the wrapper has not written its exit yet
	}
	if !model.EndRefines(rt.EndReason, v.reason) {
		return true
	}
	rt.EndReason = v.reason
	if rt.Exited == nil {
		at := v.at
		rt.EndedAt = &at
	}
	if err := store.Write(run, "runtime.json", rt); err != nil {
		log.Printf("agent %s: record end reason %s: %v", run, v.reason, err)
		return false
	}
	return true
}

// earlyEndWindow is how soon after its start a fork that ended without a
// reply counts as never started (UD-09).
const earlyEndWindow = 30 * time.Second

// earlyEndView marks a fork that never started: how long its CLI ran.
type earlyEndView struct {
	Seconds int `json:"seconds"`
}

// earlyEnd is the fork launch's early end, nil for anything else. Replies
// from before the launch (a native fork copies the source's transcript)
// do not count.
func earlyEnd(m model.Manifest, snap model.Snapshot) *earlyEndView {
	if m.ForkRunID == "" || snap.Launched.IsZero() || snap.Ended.IsZero() {
		return nil
	}
	ran := snap.Ended.Sub(snap.Launched)
	if ran < 0 || ran >= earlyEndWindow {
		return nil
	}
	if len(snap.Agents) > 0 {
		for _, e := range snap.Agents[0].Entries {
			if e.Role == "assistant" && !e.Time.Before(snap.Launched) {
				return nil
			}
		}
	}
	return &earlyEndView{Seconds: int(ran.Round(time.Second) / time.Second)}
}

// signalNames name the signals the end sentence spells out.
var signalNames = map[int]string{1: "SIGHUP", 2: "SIGINT", 3: "SIGQUIT", 4: "SIGILL", 6: "SIGABRT", 7: "SIGBUS", 8: "SIGFPE", 9: "SIGKILL", 11: "SIGSEGV", 13: "SIGPIPE", 15: "SIGTERM"}

// endText is the sentence that says why a launch ended, exactly as the page
// writes it (web/js/end-reason-model.js endReason().long; both are checked
// against mac/Tests/LoomKitTests/Fixtures/end-texts.json). The Mac shell
// quotes it in the 「意外退出了」 notice (FT74-01). "" for no reason.
func endText(reason string, code *int, mem *hostres.MemoryView) string {
	reading := func() string {
		if m := memoryText(mem); m != "" {
			return "；当时" + m
		}
		return ""
	}
	if n, ok := strings.CutPrefix(reason, "signal:"); ok {
		num, err := strconv.Atoi(n)
		if err == nil {
			name := ""
			if signalNames[num] != "" {
				name = "（" + signalNames[num] + "）"
			}
			return fmt.Sprintf("Agent 进程被信号 %d%s结束%s", num, name, reading())
		}
	}
	switch reason {
	case model.EndOOM:
		return "内存不足，被系统结束（信号 9）" + reading()
	case model.EndUserClose:
		return "你关闭了这个 Agent 的终端"
	case model.EndPTYDRestart:
		return "终端守护进程 ptyd 重启，Agent 随之结束"
	case model.EndPTYDLost:
		return "升级换了终端守护进程协议，这个 Agent 还在旧的 ptyd 里运行，Argo 接不回来"
	case model.EndHangup:
		return "终端被挂断，Argo 没有记录原因"
	case model.EndExit:
		exit := 0
		if code != nil {
			exit = *code
		}
		return fmt.Sprintf("Agent 自己退出（退出码 %d）", exit)
	}
	return ""
}

// memoryText is a reading as the page writes it (end-reason-model.js).
func memoryText(m *hostres.MemoryView) string {
	if m == nil {
		return ""
	}
	pct := func(v float64) string {
		if v < 10 {
			v = math.Round(v*10) / 10
		} else {
			v = math.Round(v)
		}
		return strconv.FormatFloat(v, 'f', -1, 64) + "%"
	}
	var parts []string
	if m.FullAvg60 != nil {
		parts = append(parts, "内存压力 "+pct(*m.FullAvg60)+"（近 60 秒 full avg60）")
	}
	if m.AvailablePercent != nil {
		parts = append(parts, "可用内存 "+pct(*m.AvailablePercent))
	}
	return strings.Join(parts, "，")
}

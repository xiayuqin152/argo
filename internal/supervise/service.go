package supervise

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"

	"loom/internal/binname"
	"loom/internal/control"
	"loom/internal/paths"
	"loom/internal/procid"
)

// Control methods between the supervisor and serve.
const (
	MethodReport = "supervise.report" // the supervisor's Status → serve
)

// PIDFile is held (flock) by the supervisor for its whole life and names
// its pid.
func PIDFile(stateDir string) string { return filepath.Join(stateDir, "supervisor.pid") }

// startFile records the supervisor's kernel start token next to its pid. A
// stop must not signal a pid that was reused after the pid file went stale.
func startFile(stateDir string) string { return filepath.Join(stateDir, "supervisor.start") }

// Start returns the recorded supervisor start token.
func Start(stateDir string) (string, error) {
	return paths.ReadIdentityText(startFile(stateDir))
}

// Exec returns the recorded kernel executable path of the supervisor.
func Exec(stateDir string) (string, error) {
	return paths.ReadIdentityText(execFile(stateDir))
}

func execFile(stateDir string) string { return filepath.Join(stateDir, "supervisor.exec") }

// LockIdle reserves the supervisor's exclusive lock for publication.
// A stale PID must not identify the new owner.
func LockIdle(stateDir string) (*os.File, error) {
	f, err := paths.LockFile(PIDFile(stateDir), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, fmt.Errorf("Argo 看护进程锁正被占用（%s）", stateDir)
	}
	if err != nil {
		return nil, err
	}
	if err := f.Truncate(0); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Lock takes the supervisor lock and publishes this supervisor's identity.
func Lock(stateDir string) (*os.File, error) {
	f, err := LockIdle(stateDir)
	if err != nil {
		return nil, err
	}
	// Publish the PID last, so stop never pairs it with old identity files.
	pid := os.Getpid()
	start, exe := procid.Start(pid), procid.Executable(pid)
	if start == "" || exe == "" {
		f.Close()
		return nil, errors.New("无法读取看护进程身份")
	}
	if err = paths.WriteIdentity(startFile(stateDir), []byte(start+"\n")); err == nil {
		err = paths.WriteIdentity(execFile(stateDir), []byte(exe+"\n"))
	}
	if err == nil {
		_, err = fmt.Fprintln(f, pid)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// RunningPID distinguishes an idle supervisor from one still publishing.
// Stop must not fall through to signalling serve in the latter case.
func RunningPID(stateDir string) (int, error) {
	fields, err := paths.LockedFields(PIDFile(stateDir))
	if err != nil || fields == nil {
		return 0, err
	}
	if len(fields) == 1 {
		if n, err := strconv.Atoi(fields[0]); err == nil && n > 0 {
			return n, nil
		}
	}
	return 0, errors.New("看护进程 PID 记录无效")
}

// View is GET /api/supervise.
type View struct {
	// Supervised: this serve runs under a supervisor (serve --daemon).
	Supervised bool `json:"supervised"`
	// Status is the supervisor's last report; nil until the first one.
	Status *Status `json:"status,omitempty"`
	// Events are the recorded events when there is no report (oldest
	// first).
	Events []Event `json:"events,omitempty"`
}

// Service is serve's side: it keeps the supervisor's reports and answers
// GET /api/supervise. Reports arrive over the control socket and are restricted
// to this serve's verified supervisor process (enforced fail-closed by
// server.ControlGate and checked again here against both req.Peer and
// Status.Supervisor).
type Service struct {
	stateDir   string
	supervisor int // pid from LOOM_SUPERVISED, 0 when not supervised

	mu   sync.Mutex
	last *Status
}

// NewService is the serve-side service; supervisor is the pid serve got in
// EnvSupervised (0 when run directly).
func NewService(stateDir string, supervisor int) *Service {
	return &Service{stateDir: stateDir, supervisor: supervisor}
}

// Supervisor returns the PID of this serve's supervisor, or 0 when unsupervised.
func (s *Service) Supervisor() int { return s.supervisor }

// RegisterControl adds supervise.report.
func (s *Service) RegisterControl(c *control.Server) {
	c.Handle(MethodReport, s.report)
}

func (s *Service) report(_ context.Context, req control.Request) (any, error) {
	var st Status
	if err := json.Unmarshal(req.Params, &st); err != nil {
		return nil, &control.Error{Msg: "supervise.report：" + err.Error(), Code: control.CodeUsage}
	}
	if s.supervisor == 0 || st.Supervisor != s.supervisor || (req.Peer != 0 && req.Peer != s.supervisor) {
		caller := st.Supervisor
		if req.Peer != 0 && req.Peer != s.supervisor {
			caller = req.Peer
		}
		return nil, &control.Error{Msg: fmt.Sprintf("supervise.report 来自 pid %d，不是这个 serve 的看护进程", caller), Code: control.CodeFailed}
	}
	if len(st.Events) > MaxEvents {
		st.Events = st.Events[len(st.Events)-MaxEvents:]
	}
	s.mu.Lock()
	s.last = &st
	s.mu.Unlock()
	return map[string]bool{"ok": true}, nil
}

// Register adds GET /api/supervise.
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/supervise", s.serveView)
}

// View is the current view.
func (s *Service) View() View {
	v := View{Supervised: s.supervisor != 0}
	s.mu.Lock()
	if s.last != nil {
		st := *s.last
		st.Events = append([]Event(nil), s.last.Events...)
		v.Status = &st
	}
	s.mu.Unlock()
	if v.Status == nil {
		v.Events, _ = ReadEvents(s.stateDir, MaxEvents)
	}
	return v
}

func (s *Service) serveView(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(s.View())
}

// Notify shows an alert event on the Mac through serve's ui.notify without
// attaching ambient LOOM_* caller claims that the supervisor may have inherited
// from the launching shell; the event id dedupes it, so a retry after a lost
// reply shows it once.
func Notify(ctx context.Context, e Event) error {
	title := map[string]string{
		KindCrash:    "argo serve 已自动重启",
		KindRollback: "Argo 升级失败，已回滚",
		KindPTYDExit: "远程终端服务 ptyd 已退出",
		KindLogError: "Argo 日志写入失败",
	}[e.Kind]
	if title == "" {
		title = binname.Name
	}
	body := e.Message
	if r := []rune(body); len(r) > 300 { // ui.notify takes ≤2000 bytes
		body = string(r[:300]) + "…"
	}
	return control.CallWithoutClaims(ctx, "ui.notify", map[string]string{"title": title, "body": body, "id": e.ID}, nil)
}

// Report sends the status to serve without attaching ambient LOOM_* caller
// claims that the supervisor may have inherited from the launching shell.
func Report(ctx context.Context, st Status) error {
	return control.CallWithoutClaims(ctx, MethodReport, st, nil)
}

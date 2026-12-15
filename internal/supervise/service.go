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
	"strings"
	"sync"
	"syscall"

	"loom/internal/binname"
	"loom/internal/control"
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
func Start(stateDir string) string {
	return readIdentity(startFile(stateDir))
}

// Exec returns the recorded kernel executable path of the supervisor.
func Exec(stateDir string) string { return readIdentity(execFile(stateDir)) }

func execFile(stateDir string) string { return filepath.Join(stateDir, "supervisor.exec") }

func readIdentity(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// LockIdle takes the supervisor lock without waiting or publishing an
// identity. A held lock matters even before its owner has written its PID.
func LockIdle(stateDir string) (*os.File, error) {
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(PIDFile(stateDir), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, err
		}
		return nil, fmt.Errorf("Argo 看护进程已在运行（pid %d）", readPID(stateDir))
	}
	return f, nil
}

// Lock takes the supervisor lock and publishes this supervisor's identity.
func Lock(stateDir string) (*os.File, error) {
	f, err := LockIdle(stateDir)
	if err != nil {
		return nil, err
	}
	// the pid must land in the file, or stop/status could not find us
	if err := f.Truncate(0); err != nil {
		f.Close()
		return nil, err
	}
	if _, err := f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0); err != nil {
		f.Close()
		return nil, err
	}
	if start, exec := procid.Start(os.Getpid()), procid.Executable(os.Getpid()); start != "" && exec != "" {
		_ = os.WriteFile(startFile(stateDir), []byte(start+"\n"), 0600)
		_ = os.WriteFile(execFile(stateDir), []byte(exec+"\n"), 0600)
	}
	return f, nil
}

func readPID(stateDir string) int {
	b, err := os.ReadFile(PIDFile(stateDir))
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

// Running returns the pid of the running supervisor, 0 when none holds the
// lock.
func Running(stateDir string) int {
	f, err := os.Open(PIDFile(stateDir))
	if err != nil {
		return 0
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return readPID(stateDir)
	}
	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return 0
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
// GET /api/supervise. The report arrives over the control socket, which
// only processes of the same uid reach (the same boundary as every agent
// CLI); a report is display data only and changes nothing in serve.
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

// RegisterControl adds supervise.report.
func (s *Service) RegisterControl(c *control.Server) {
	c.Handle(MethodReport, s.report)
}

func (s *Service) report(_ context.Context, req control.Request) (any, error) {
	var st Status
	if err := json.Unmarshal(req.Params, &st); err != nil {
		return nil, &control.Error{Msg: "supervise.report：" + err.Error(), Code: control.CodeUsage}
	}
	if s.supervisor == 0 || st.Supervisor != s.supervisor {
		return nil, &control.Error{Msg: fmt.Sprintf("supervise.report 来自 pid %d，不是这个 serve 的看护进程", st.Supervisor), Code: control.CodeFailed}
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

// Notify shows an alert event on the Mac through serve's ui.notify; the
// event id dedupes it, so a retry after a lost reply shows it once.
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
	return control.Call(ctx, "ui.notify", map[string]string{"title": title, "body": body, "id": e.ID}, nil)
}

// Report sends the status to serve.
func Report(ctx context.Context, st Status) error {
	return control.Call(ctx, MethodReport, st, nil)
}

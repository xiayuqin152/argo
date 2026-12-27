package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"runtime"
	"time"

	"loom/internal/diskspace"
	"loom/internal/rgdist"
)

// DependencyInstallation describes optional tools; it never gates HTTP or PTY readiness.
type DependencyInstallation struct {
	State   string `json:"state"` // idle, downloading, installing, ready, failed
	Done    int64  `json:"done"`
	Total   int64  `json:"total"` // zero until the download size is known
	Error   string `json:"error,omitempty"`
	Managed bool   `json:"managed"` // Only Linux installs rg in the background.
}

// StartDependencies is called once by serve, after its listeners are ready.
// Installations belong to the daemon, so closing a page or Mac cannot cancel them.
func (s *Server) StartDependencies() {
	s.dependencyOnce.Do(func() {
		if runtime.GOOS == "linux" {
			s.startRGInstall()
		}
	})
}

// The last installation result can still say "ready" after a binary has
// disappeared. Return the live probe separately for the health flags.
func (s *Server) rgStatus() (DependencyInstallation, bool) {
	s.dependencyMu.Lock()
	status := s.rgInstall
	s.dependencyMu.Unlock()
	status.Managed = runtime.GOOS == "linux"
	if status.State == "" {
		status.State = "idle"
	}
	ready := s.RG() != ""
	if ready {
		status.State, status.Error = "ready", ""
	}
	return status, ready
}

func (s *Server) startRGInstall() error {
	if runtime.GOOS != "linux" {
		return errors.New("请在服务所在的机器上安装 ripgrep，将 rg 放入 PATH 或 ~/.local/bin 后重新检测")
	}
	s.dependencyMu.Lock()
	defer s.dependencyMu.Unlock()
	status := s.rgInstall
	if status.State == "downloading" || status.State == "installing" {
		return nil
	}
	if s.RG() != "" {
		s.rgInstall = DependencyInstallation{State: "ready"}
		return nil
	}
	s.rgInstall = DependencyInstallation{State: "downloading"}
	if !s.goBG(s.installRG) {
		s.rgInstall = DependencyInstallation{State: "failed", Error: "服务正在关闭"}
		return errors.New("服务正在关闭")
	}
	return nil
}

func (s *Server) installRG() {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Minute)
	defer cancel()
	progress := func(done, total int64) {
		state := "downloading"
		if total > 0 && done >= total {
			state = "installing"
		}
		s.dependencyMu.Lock()
		s.rgInstall = DependencyInstallation{State: state, Done: done, Total: total}
		s.dependencyMu.Unlock()
	}
	_, err := rgdist.Install(ctx, rgdist.Options{Progress: progress})
	s.dependencyMu.Lock()
	defer s.dependencyMu.Unlock()
	status := s.rgInstall
	if err != nil {
		status.State = "failed"
		status.Error = dependencyError(err)
		log.Printf("argo: rg 安装失败：%s", status.Error)
	} else {
		status.State, status.Error = "ready", ""
	}
	s.rgInstall = status
}

func (s *Server) retryRGInstall(w http.ResponseWriter, r *http.Request) {
	// There is no client-supplied URL, hash, command or argument surface.
	body, err := io.ReadAll(io.LimitReader(r.Body, 1))
	if err != nil || len(body) != 0 || r.URL.RawQuery != "" {
		writeError(w, http.StatusBadRequest, errors.New("依赖重试不接受请求参数"))
		return
	}
	if err := s.startRGInstall(); err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	status, _ := s.rgStatus()
	writeJSON(w, http.StatusAccepted, status)
}

// dependencyError keeps the download failure and points at the current proxy
// entry points. The removed top-level config.json "proxy" is not read, so
// suggesting it would send the user to a setting that does nothing.
// A full disk is not a network problem: it names the directory and the free
// space instead (IN-07).
func dependencyError(err error) string {
	if msg := diskspace.Message(err, ""); msg != "" {
		return msg
	}
	return fmt.Sprintf("%v。请在「设置 → 网络」里配置代理，或运行 argo setup --proxy <url> 后重试", err)
}

func (s *Server) rgUnavailable(w http.ResponseWriter) {
	status, _ := s.rgStatus()
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{
		"error": "所需工具尚未就绪，正在读取安装状态", "dependency": "rg",
		"installation": status,
	})
}

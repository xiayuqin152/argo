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
	"loom/internal/vscode"
)

// DependencyInstallation describes optional tools; it never gates HTTP or PTY readiness.
type DependencyInstallation struct {
	State   string `json:"state"` // idle, downloading, installing, ready, failed
	Done    int64  `json:"done"`
	Total   int64  `json:"total"` // zero until the download size is known
	Error   string `json:"error,omitempty"`
	Managed bool   `json:"managed"` // Darwin uses the App's bundled editor
}

// StartDependencies is called once by serve, after its listeners are ready.
// Installations belong to the daemon, so closing a page or Mac cannot cancel them.
func (s *Server) StartDependencies() {
	s.dependencyOnce.Do(func() {
		if runtime.GOOS == "linux" {
			for _, name := range []string{"vscode", "rg"} {
				s.startDependency(name)
			}
		}
	})
}

func (s *Server) dependencyReady(name string) bool {
	if name == "rg" {
		return s.RG() != ""
	}
	l, err := vscode.DefaultLayout()
	return err == nil && l.Ready()
}

func (s *Server) dependencyStatus(name string) DependencyInstallation {
	s.dependencyMu.Lock()
	status := s.dependencies[name]
	s.dependencyMu.Unlock()
	status.Managed = runtime.GOOS == "linux"
	if status.State == "" {
		status.State = "idle"
	}
	if s.dependencyReady(name) {
		status.State, status.Error = "ready", ""
	}
	return status
}

func (s *Server) dependencyStatuses() map[string]DependencyInstallation {
	out := map[string]DependencyInstallation{"rg": s.dependencyStatus("rg")}
	if runtime.GOOS != "darwin" {
		out["vscode"] = s.dependencyStatus("vscode")
	}
	return out
}

func (s *Server) startDependency(name string) error {
	if runtime.GOOS != "linux" {
		return errors.New("本地依赖由 Argo 安装包自动导入")
	}
	if name != "vscode" && name != "rg" {
		return errors.New("只允许重试 VS Code 或 rg")
	}
	s.dependencyMu.Lock()
	defer s.dependencyMu.Unlock()
	status := s.dependencies[name]
	if status.State == "downloading" || status.State == "installing" {
		return nil
	}
	if s.dependencyReady(name) {
		s.dependencies[name] = DependencyInstallation{State: "ready"}
		return nil
	}
	s.dependencies[name] = DependencyInstallation{State: "downloading"}
	if !s.goBG(func() { s.installDependency(name) }) {
		s.dependencies[name] = DependencyInstallation{State: "failed", Error: "服务正在关闭"}
		return errors.New("服务正在关闭")
	}
	return nil
}

func (s *Server) installDependency(name string) {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Minute)
	defer cancel()
	progress := func(done, total int64) {
		state := "downloading"
		if total > 0 && done >= total {
			state = "installing"
		}
		s.dependencyMu.Lock()
		s.dependencies[name] = DependencyInstallation{State: state, Done: done, Total: total}
		s.dependencyMu.Unlock()
	}
	var err error
	if name == "rg" {
		_, err = rgdist.Install(ctx, rgdist.Options{Progress: progress})
	} else {
		var l vscode.Layout
		l, err = vscode.DefaultLayout()
		if err == nil {
			_, err = vscode.InstallRelease(ctx, l, "", progress)
		}
	}
	s.dependencyMu.Lock()
	defer s.dependencyMu.Unlock()
	status := s.dependencies[name]
	if err != nil {
		status.State = "failed"
		status.Error = dependencyError(err)
		log.Printf("argo: %s 安装失败：%s", name, status.Error)
	} else {
		status.State, status.Error = "ready", ""
	}
	s.dependencies[name] = status
}

func (s *Server) retryDependency(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name != "vscode" && name != "rg" {
		writeError(w, http.StatusNotFound, errors.New("只允许重试 VS Code 或 rg"))
		return
	}
	// There is no client-supplied URL, hash, command or argument surface.
	body, err := io.ReadAll(io.LimitReader(r.Body, 1))
	if err != nil || len(body) != 0 || r.URL.RawQuery != "" {
		writeError(w, http.StatusBadRequest, errors.New("依赖重试不接受请求参数"))
		return
	}
	if err := s.startDependency(name); err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	writeJSON(w, http.StatusAccepted, s.dependencyStatus(name))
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

func (s *Server) dependencyUnavailable(w http.ResponseWriter, name string) {
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{
		"error": "所需工具尚未就绪，正在读取安装状态", "dependency": name,
		"installation": s.dependencyStatus(name),
	})
}

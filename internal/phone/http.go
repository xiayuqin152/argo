package phone

import (
	"context"
	"encoding/json"
	"fmt"
	"loom/internal/control"
	"loom/internal/toolsettings"
	"net/http"
	"time"
)

// Activity reports Agent device operations to the Mac menu and activity feed.
type Activity struct {
	Op       string `json:"op"`
	Target   string `json:"target,omitempty"`
	Serial   string `json:"serial,omitempty"`
	Run      string `json:"run,omitempty"`
	Terminal string `json:"terminal,omitempty"`
	Done     bool   `json:"done,omitempty"`
	OK       bool   `json:"ok,omitempty"`
	X        *int   `json:"x,omitempty"`
	Y        *int   `json:"y,omitempty"`
	X1       *int   `json:"x1,omitempty"`
	Y1       *int   `json:"y1,omitempty"`
	X2       *int   `json:"x2,omitempty"`
	Y2       *int   `json:"y2,omitempty"`
}

func macConnectTimeoutError(window time.Duration) error {
	return &control.Error{
		Msg:  fmt.Sprintf("连接 Mac 超时（%s）：检查 Mac 上的 Argo 是否在线、网络是否正常", waitText(window)),
		Code: control.CodeDisconnected,
	}
}

func waitText(d time.Duration) string {
	d = d.Round(time.Second)
	if d >= time.Minute && d%time.Minute == 0 {
		return fmt.Sprintf("%d 分钟", int(d/time.Minute))
	}
	return fmt.Sprintf("%d 秒", int(d/time.Second))
}

func (s *Service) handleAction(w http.ResponseWriter, r *http.Request) {
	var p Request
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(&p); err != nil {
		actionError(w, http.StatusBadRequest, usage("参数不是合法的 JSON"))
		return
	}
	// This HTTP input surface only accepts these four operations. phone_shell/install/logcat stay on the MCP/control path.
	switch p.Op {
	case "tap", "swipe", "text", "key":
	default:
		actionError(w, http.StatusBadRequest, usage("手机输入只支持 tap、swipe、text、key"))
		return
	}
	// The user's input takes the phone over from the Agent (PM-04); a request
	// that is not valid input takes nothing.
	if err := validate(p); err != nil {
		actionError(w, actionStatus(err), err)
		return
	}
	s.userInputOwner(p.Serial, pageControlOwner(r))
	// do() runs validate() before it opens any channel; a bad argument therefore
	// never pops a Mac authorization card here either.
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	v, err := s.do(ctx, p)
	if err != nil {
		actionError(w, actionStatus(err), err)
		return
	}
	toolsettings.JSON(w, v)
}

func (s *Service) handleDevices(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	v, err := s.do(ctx, Request{Op: "devices"})
	if err != nil {
		actionError(w, actionStatus(err), err)
		return
	}
	toolsettings.JSON(w, v)
}

func actionStatus(err error) int {
	switch control.ExitCode(err) {
	case control.CodeUsage:
		return http.StatusBadRequest
	case control.CodeDisconnected:
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

func actionError(w http.ResponseWriter, status int, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"error": err.Error(), "exitCode": control.ExitCode(err)})
}

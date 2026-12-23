package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"loom/internal/apierr"
	"loom/internal/corerelease"
	"loom/internal/fetch"
	"loom/internal/install"
	"loom/internal/preflight"
	"loom/internal/server"
	"loom/internal/supervise"
)

type runtimeArgoStatus struct {
	Supported         bool                   `json:"supported"`
	Supervised        bool                   `json:"supervised"`
	CanUpdate         bool                   `json:"canUpdate"`
	Updating          bool                   `json:"updating"`
	Reason            string                 `json:"reason,omitempty"`
	Current           updateVersion          `json:"current"`
	Link              string                 `json:"link,omitempty"`
	Checked           bool                   `json:"checked"`
	Status            string                 `json:"status,omitempty"`
	Available         bool                   `json:"available"`
	Latest            *updateVersion         `json:"latest,omitempty"`
	LatestSHA256      string                 `json:"latestSha256,omitempty"`
	BlockedByRollback bool                   `json:"blockedByRollback"`
	RollbackReason    string                 `json:"rollbackReason,omitempty"`
	RolledBack        []supervise.RolledBack `json:"rolledBack"`
	CheckError        string                 `json:"checkError,omitempty"`
}

type runtimeArgoUpdateResponse struct {
	Status    string        `json:"status"`
	Current   updateVersion `json:"current"`
	Target    updateVersion `json:"target"`
	SHA256    string        `json:"sha256"`
	Link      string        `json:"link"`
	Path      string        `json:"path,omitempty"`
	Restarted bool          `json:"restarted"`
}

type argoUpdateFeature struct{ f *features }

func (u argoUpdateFeature) Register(mux *http.ServeMux) {
	if u.f == nil || u.f.argoUpdate == nil {
		return
	}
	u.f.argoUpdate.Register(mux)
}

type argoUpdateHandler struct {
	parent   supervisorInfo
	sdir     string
	updating *atomic.Bool
	upgraded chan<- struct{}
	settle   time.Duration

	goos        string
	selfPID     func() int
	parentPID   func() int
	current     func() updateVersion
	sameFile    func(a, b string) bool
	serveImage  func(pid int) string
	isAgent     func(context.Context) bool
	inspect     func(check bool) (updateInstance, error)
	compare     func(ctx context.Context, i updateInstance, next updateVersion) (updateVersion, error)
	fetchLatest func(ctx context.Context) (corerelease.Release, updateVersion, string, error)
	download    func(ctx context.Context, layout install.Layout, release corerelease.Release, expected updateVersion) (string, func(), preflight.Target, error)
	install     func(ctx context.Context, req updateRequest) (string, error)
}

func newArgoUpdateHandler(parent supervisorInfo, sdir string, updating *atomic.Bool, upgraded chan<- struct{}) *argoUpdateHandler {
	if updating == nil {
		updating = new(atomic.Bool)
	}
	return &argoUpdateHandler{
		parent:     parent,
		sdir:       sdir,
		updating:   updating,
		upgraded:   upgraded,
		settle:     restartStackSettle,
		goos:       runtime.GOOS,
		selfPID:    os.Getpid,
		parentPID:  os.Getppid,
		current:    func() updateVersion { return versionOf(localTarget()) },
		sameFile:   sameFile,
		serveImage: serveImage,
		isAgent:    server.IsCLIAgent,
		inspect: func(check bool) (updateInstance, error) {
			return readUpdateInstance(check, "")
		},
		compare: func(ctx context.Context, i updateInstance, next updateVersion) (updateVersion, error) {
			return i.compare(ctx, next)
		},
		fetchLatest: fetchLatestRelease,
		download:    downloadVerifiedRelease,
		install: func(ctx context.Context, req updateRequest) (string, error) {
			return req.install(ctx, nil)
		},
	}
}

func (h *argoUpdateHandler) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/runtime/argo", h.handleStatus)
	mux.HandleFunc("POST /api/runtime/argo/update", h.handleUpdate)
}

func (h *argoUpdateHandler) handleStatus(w http.ResponseWriter, r *http.Request) {
	if h.isAgent(r.Context()) {
		apierr.Write(w, http.StatusForbidden, errors.New("Agent 不能调用 Argo 服务更新接口"))
		return
	}

	view := runtimeArgoStatus{
		Supported:  h.goos == "linux",
		Updating:   h.updating.Load(),
		Current:    h.current(),
		RolledBack: []supervise.RolledBack{},
	}

	var rolledBack []supervise.RolledBack
	var rbErr error
	if h.sdir != "" {
		rolledBack, rbErr = supervise.LoadRolledBack(h.sdir)
		if rbErr != nil {
			view.CheckError = rbErr.Error()
			view.Reason = "无法读取回滚记录：" + rbErr.Error()
		} else if len(rolledBack) > 0 {
			view.RolledBack = rolledBack
		}
	}

	if !view.Supported {
		view.CanUpdate = false
		if view.Reason == "" {
			view.Reason = "argo update 仅支持 Linux"
		}
		writeArgoUpdateJSON(w, http.StatusOK, view)
		return
	}

	i, inspectErr := h.inspect(true)
	if inspectErr != nil {
		view.Supervised = false
		view.CanUpdate = false
		if view.Reason == "" {
			view.Reason = inspectErr.Error()
		}
	} else {
		view.Link = i.Layout.Link
		pid, ppid := h.selfPID(), h.parentPID()
		supervised := h.parent.pid != 0 && h.parent.pid == ppid && i.PID == pid && i.Supervisor == h.parent.pid
		view.Supervised = supervised
		switch {
		case !supervised:
			view.CanUpdate = false
			if view.Reason == "" {
				if h.parent.pid == 0 {
					view.Reason = "argo serve 未受看护，无法在线升级"
				} else {
					view.Reason = "无法核验当前受看护的 Argo 实例身份"
				}
			}
		case !h.sameFile(i.Exe, h.serveImage(i.PID)):
			view.CanUpdate = false
			if view.Reason == "" {
				view.Reason = "运行中的 Argo 可执行文件已被替换，无法安全回滚"
			}
		case rbErr != nil:
			view.CanUpdate = false
		default:
			view.CanUpdate = true
		}
	}

	checkParam := r.URL.Query().Get("check")
	if checkParam == "1" || strings.EqualFold(checkParam, "true") {
		view.Checked = true
		if rbErr != nil {
			view.CanUpdate = false
			view.Available = false
			writeArgoUpdateJSON(w, http.StatusOK, view)
			return
		}
		_, targetVer, sha, fetchErr := h.fetchLatest(r.Context())
		if fetchErr != nil {
			if r.Context().Err() != nil {
				return
			}
			view.CheckError = fetchErr.Error()
			writeArgoUpdateJSON(w, http.StatusOK, view)
			return
		}
		latest := targetVer
		view.Latest = &latest
		view.LatestSHA256 = sha

		for _, failed := range rolledBack {
			if strings.EqualFold(failed.SHA256, sha) {
				view.BlockedByRollback = true
				view.RollbackReason = failed.Reason
				view.Status = "rolled_back"
				view.Available = false
				view.CanUpdate = false
				if view.Reason == "" {
					view.Reason = fmt.Sprintf("Argo（sha256 %s）上次启动失败，已回滚：%s。请用 argo logs --component supervise 查看记录。确认问题解决后，执行 argo rollbacks clear 再重试", sha, failed.Reason)
				}
				break
			}
		}

		if !view.BlockedByRollback {
			if _, dirErr := install.DirName(targetVer.Version, sha); dirErr != nil {
				view.CheckError = dirErr.Error()
				view.Available = false
			} else if inspectErr == nil && i.PID != 0 {
				cmpCur, cmpErr := h.compare(r.Context(), i, targetVer)
				if cmpErr != nil {
					if r.Context().Err() != nil {
						return
					}
					view.CheckError = cmpErr.Error()
					view.Available = false
				} else {
					view.Current = cmpCur
					if targetVer.Build == cmpCur.Build {
						view.Status = "current"
						view.Available = false
					} else {
						view.Status = "available"
						view.Available = true
					}
				}
			} else if cmpErr := view.Current.allow(targetVer); cmpErr != nil {
				view.CheckError = cmpErr.Error()
				view.Available = false
			} else if targetVer.Build == view.Current.Build {
				view.Status = "current"
				view.Available = false
			} else {
				view.Status = "available"
				view.Available = true
			}
		}
	}

	writeArgoUpdateJSON(w, http.StatusOK, view)
}

func (h *argoUpdateHandler) handleUpdate(w http.ResponseWriter, r *http.Request) {
	if h.isAgent(r.Context()) {
		apierr.Write(w, http.StatusForbidden, errors.New("Agent 不能调用 Argo 服务更新接口"))
		return
	}

	if err := decodeEmptyJSONBody(w, r); err != nil {
		apierr.Write(w, http.StatusBadRequest, err)
		return
	}

	if h.goos != "linux" {
		apierr.Write(w, http.StatusConflict, errors.New("argo update 仅支持 Linux"))
		return
	}
	if h.parent.pid == 0 || h.parent.pid != h.parentPID() {
		apierr.Write(w, http.StatusConflict, errors.New("argo serve 未受看护，拒绝切换版本；请在服务停止后重试"))
		return
	}

	if !h.updating.CompareAndSwap(false, true) {
		apierr.Write(w, http.StatusConflict, errors.New("另一个升级正在进行"))
		return
	}
	handingOver := false
	defer func() {
		if !handingOver {
			h.updating.Store(false)
		}
	}()

	i, err := h.inspect(false)
	if err != nil {
		apierr.Write(w, argoUpdateErrorStatus(err), err)
		return
	}
	if i.PID != h.selfPID() || i.Supervisor != h.parent.pid || h.parent.pid != h.parentPID() {
		apierr.Write(w, http.StatusConflict, errors.New("更新请求与当前受看护的 Argo 实例不符"))
		return
	}

	rel, targetVer, sha, err := h.fetchLatest(r.Context())
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		apierr.Write(w, http.StatusBadGateway, err)
		return
	}
	if err := i.rejectRolledBack(sha); err != nil {
		apierr.Write(w, argoUpdateErrorStatus(err), err)
		return
	}
	if _, err := install.DirName(targetVer.Version, sha); err != nil {
		apierr.Write(w, http.StatusBadGateway, err)
		return
	}
	cur, err := h.compare(r.Context(), i, targetVer)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		apierr.Write(w, argoUpdateErrorStatus(err), err)
		return
	}
	if targetVer.Build == cur.Build {
		writeArgoUpdateJSON(w, http.StatusOK, runtimeArgoUpdateResponse{
			Status:    "current",
			Current:   cur,
			Target:    targetVer,
			SHA256:    sha,
			Link:      i.Layout.Link,
			Restarted: false,
		})
		return
	}

	binary, cleanup, target, err := h.download(r.Context(), i.Layout, rel, targetVer)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		apierr.Write(w, argoUpdateErrorStatus(err), err)
		return
	}
	cleaned := false
	cleanDownload := func() {
		if !cleaned && cleanup != nil {
			cleaned = true
			cleanup()
		}
	}
	defer cleanDownload()
	targetVer = versionOf(target)

	exe, err := h.install(r.Context(), updateRequest{
		Instance:     i,
		Binary:       binary,
		Target:       targetVer,
		SHA256:       sha,
		stageUpdates: h.parent.stageUpdates,
	})
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		apierr.Write(w, argoUpdateErrorStatus(err), err)
		return
	}

	// Post-commit invariant: upgrade.json (and the link when not staging) is
	// now durable. Keep updating=true and always signal handover after settle,
	// even if writing the HTTP 200 response fails.
	handingOver = true
	cleanDownload()
	defer func() {
		settle := h.settle
		upgraded := h.upgraded
		go func() {
			if settle > 0 {
				time.Sleep(settle)
			}
			if upgraded == nil {
				return
			}
			select {
			case upgraded <- struct{}{}:
			default:
			}
		}()
	}()

	payload, err := json.Marshal(runtimeArgoUpdateResponse{
		Status:    "restarted",
		Current:   cur,
		Target:    targetVer,
		SHA256:    sha,
		Link:      i.Layout.Link,
		Path:      exe,
		Restarted: true,
	})
	if err != nil {
		return
	}
	payload = append(payload, '\n')
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
	_ = http.NewResponseController(w).Flush()
}

func decodeEmptyJSONBody(w http.ResponseWriter, r *http.Request) error {
	if r.Body == nil {
		return nil
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8192))
	if err != nil {
		return errors.New("请求正文无效或超过 8 KiB：" + err.Error())
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return errors.New("请求正文必须为空或空 JSON 对象 {}")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var body struct{}
	if err := dec.Decode(&body); err != nil {
		return errors.New("请求正文必须为空或空 JSON 对象 {}：" + err.Error())
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("请求正文只能包含一个空 JSON 对象 {}")
	}
	return nil
}

func argoUpdateErrorStatus(err error) int {
	var pe *preflight.Error
	if errors.As(err, &pe) || errors.Is(err, errSupervisorUnrecorded) {
		return http.StatusConflict
	}
	if errors.Is(err, fetch.ErrChecksum) {
		return http.StatusBadGateway
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "rolledback.json"):
		return http.StatusInternalServerError
	case strings.Contains(msg, "上次启动失败，已回滚"),
		strings.Contains(msg, "拒绝降级"),
		strings.Contains(msg, "拒绝替换同一 build"),
		strings.Contains(msg, "未受看护"),
		strings.Contains(msg, "仅支持 Linux"),
		strings.Contains(msg, "实例已改变"),
		strings.Contains(msg, "实例不符"),
		strings.Contains(msg, "无法核验 argo serve 与看护进程的身份"),
		strings.Contains(msg, "正在启动或重启服务"),
		strings.Contains(msg, "已被替换，无法安全回滚"),
		strings.Contains(msg, "版本已改变"),
		strings.Contains(msg, "安装文件与预检的 Argo 版本、build 或 commit 不符"),
		strings.Contains(msg, "另一个升级正在进行"):
		return http.StatusConflict
	case strings.Contains(msg, "fetch Argo Linux release manifest"),
		strings.Contains(msg, "read Argo Linux release manifest"),
		strings.Contains(msg, "decode Argo Linux release manifest"),
		strings.Contains(msg, "Argo Linux release"),
		strings.Contains(msg, "下载 "),
		strings.Contains(msg, "清单不符"),
		strings.Contains(msg, "不是可运行的 Argo"),
		strings.Contains(msg, "更新目标必须声明有效的 ptyd"):
		return http.StatusBadGateway
	default:
		return http.StatusInternalServerError
	}
}

func writeArgoUpdateJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		apierr.Write(w, http.StatusInternalServerError, fmt.Errorf("响应无法编码为 JSON：%w", err))
		return
	}
	b = append(b, '\n')
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

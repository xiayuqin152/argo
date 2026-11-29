package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"loom/internal/fetch"
	"loom/internal/herdrcore"
)

var hcRuntimeUpdateMu sync.Mutex

type runtimeHerdrCoreStatus struct {
	Running       bool                   `json:"running"`
	Busy          bool                   `json:"busy,omitempty"`
	Version       string                 `json:"version,omitempty"`
	PID           uint32                 `json:"pid,omitempty"`
	UptimeMs      uint64                 `json:"uptimeMs,omitempty"`
	Live          uint                   `json:"live,omitempty"`
	Finished      uint                   `json:"finished,omitempty"`
	Socket        string                 `json:"socket"`
	Owned         bool                   `json:"owned"`
	Holders       []herdrcore.HolderInfo `json:"holders"`
	BinaryPath    string                 `json:"binaryPath"`
	BinaryVersion string                 `json:"binaryVersion,omitempty"`
	BundledSeed   bool                   `json:"bundledSeed,omitempty"`
	SeedVersion   string                 `json:"seedVersion"`
	Error         string                 `json:"error,omitempty"`
}

type runtimeHerdrCoreUpdateRequest struct {
	Version string `json:"version"`
	Force   bool   `json:"force"`
}

type runtimeHerdrCoreUpdateResponse struct {
	PreviousVersion string                 `json:"previousVersion,omitempty"`
	Version         string                 `json:"version"`
	Generation      int                    `json:"generation"`
	Path            string                 `json:"path"`
	Restarted       bool                   `json:"restarted"`
	Running         bool                   `json:"running"`
	PID             uint32                 `json:"pid,omitempty"`
	Live            uint                   `json:"live,omitempty"`
	Socket          string                 `json:"socket"`
	Owned           bool                   `json:"owned"`
	Holders         []herdrcore.HolderInfo `json:"holders"`
	BinaryPath      string                 `json:"binaryPath"`
	SeedVersion     string                 `json:"seedVersion"`
}

func collectRuntimeHerdrCoreStatus(parent context.Context) runtimeHerdrCoreStatus {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()

	view := runtimeHerdrCoreStatus{
		Holders:     []herdrcore.HolderInfo{},
		SeedVersion: herdrcore.PinnedVersion,
	}

	if sock, owned, serr := herdrcore.ResolveSocketReadOnly(); serr == nil {
		view.Socket = sock
		view.Owned = owned
		ownedCopy := owned
		if cl, cerr := herdrcore.NewClient(herdrcore.ClientOptions{
			Socket:       sock,
			Owned:        &ownedCopy,
			AutoStart:    false,
			DialTimeout:  1500 * time.Millisecond,
			HelloTimeout: 2 * time.Second,
		}); cerr == nil {
			if st, err := cl.ServerStatus(ctx); err == nil && st != nil {
				view.Running = true
				view.Version = st.Version
				view.PID = st.PID
				view.UptimeMs = st.UptimeMs
				view.Live = st.Live
				view.Finished = st.Finished
				if len(st.Holders) > 0 {
					view.Holders = append([]herdrcore.HolderInfo(nil), st.Holders...)
				}
			} else if errors.Is(err, herdrcore.ErrBusy) {
				view.Busy = true
				view.Error = err.Error()
			} else if err != nil && !errors.Is(err, herdrcore.ErrNoSocket) {
				view.Error = err.Error()
			}
		}
	} else {
		view.Error = serr.Error()
	}

	if binInfo, bundled, berr := herdrcore.ResolveInfoReadOnly(); berr == nil {
		view.BinaryPath = binInfo.Path
		view.BinaryVersion = binInfo.Version
		view.BundledSeed = bundled
	} else if view.Error == "" {
		view.Error = berr.Error()
	}

	return view
}

func (s *Server) handleRuntimeHerdrCore(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, collectRuntimeHerdrCoreStatus(r.Context()))
}

func (s *Server) handleRuntimeHerdrCoreUpdate(w http.ResponseWriter, r *http.Request) {
	var body runtimeHerdrCoreUpdateRequest
	if r.Body != nil {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, err)
			return
		} else if err == nil {
			var trailing any
			if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
				writeError(w, http.StatusBadRequest, errors.New("请求体只能包含一个 JSON 对象"))
				return
			}
		}
	}

	hcRuntimeUpdateMu.Lock()
	defer hcRuntimeUpdateMu.Unlock()

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()

	res, err := herdrcore.Update(ctx, herdrcore.UpdateOptions{
		Version: strings.TrimSpace(body.Version),
		Force:   body.Force,
	})
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		writeError(w, runtimeHerdrCoreUpdateStatus(err), err)
		return
	}

	st := collectRuntimeHerdrCoreStatus(ctx)
	binaryPath := st.BinaryPath
	if binaryPath == "" {
		binaryPath = res.Path
	}
	writeJSON(w, http.StatusOK, runtimeHerdrCoreUpdateResponse{
		PreviousVersion: res.PreviousVersion,
		Version:         res.Version,
		Generation:      res.Generation,
		Path:            res.Path,
		Restarted:       res.Restarted,
		Running:         st.Running,
		PID:             st.PID,
		Live:            st.Live,
		Socket:          st.Socket,
		Owned:           st.Owned,
		Holders:         st.Holders,
		BinaryPath:      binaryPath,
		SeedVersion:     st.SeedVersion,
	})
}

func runtimeHerdrCoreUpdateStatus(err error) int {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "invalid herdr-core version"), strings.Contains(msg, "invalid semver"):
		return http.StatusBadRequest
	case strings.Contains(msg, "is older than current"), strings.Contains(msg, "speaks protocol generation"):
		return http.StatusConflict
	case errors.Is(err, fetch.ErrChecksum),
		strings.Contains(msg, "fetch herdr-core manifest"),
		strings.Contains(msg, "download "):
		return http.StatusBadGateway
	default:
		return http.StatusInternalServerError
	}
}

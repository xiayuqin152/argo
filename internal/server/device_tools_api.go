package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"time"

	"loom/internal/adbtools"
	"loom/internal/devicetools"
	"loom/internal/fetch"
	"loom/internal/iosscreenshottools"
)

const manifestURLEnv = "LOOM_DEVICE_TOOLS_MANIFEST_URL"

type deviceToolStatus struct {
	ID              string `json:"id"`
	Platform        string `json:"platform"`
	Version         string `json:"version"`
	Path            string `json:"path"`
	Source          string `json:"source"`
	Enabled         bool   `json:"enabled"`
	ConfiguredPath  string `json:"configuredPath"`
	LatestVersion   string `json:"latestVersion,omitempty"`
	UpdateAvailable bool   `json:"updateAvailable"`
	Protocol        int    `json:"protocol,omitempty"`
	Detail          string `json:"detail,omitempty"`
}

func deviceToolsClient() (*http.Client, error) {
	proxy, _, err := fetch.ProxyFunc()
	if err != nil {
		return nil, err
	}
	return fetch.Client(proxy), nil
}

func latestDeviceTool(ctx context.Context, client *http.Client, current devicetools.Spec) (devicetools.Spec, error) {
	if client == nil {
		var err error
		client, err = deviceToolsClient()
		if err != nil {
			return current, err
		}
		defer client.CloseIdleConnections()
	}
	if url := os.Getenv(manifestURLEnv); url != "" {
		manifest, err := devicetools.FetchManifest(ctx, client, url)
		if err != nil {
			return current, err
		}
		selection := current
		selection.Version = "0" // select the advertised artifact even for a same-version repair
		update, err := manifest.CheckUpdate(selection, Version)
		if err != nil {
			return current, err
		}
		if update == nil {
			return current, fmt.Errorf("更新清单没有 %s 的可安装版本", current.PublicIDString())
		}
		current.Version = update.Version
		current.Platforms = map[devicetools.Platform]devicetools.Artifact{devicetools.CurrentPlatform(): {URL: update.Arc.URL, SHA256: update.Arc.SHA256, Size: update.Arc.Size}}
		return current, nil
	}
	return adbtools.Latest(ctx, client, devicetools.CurrentPlatform())
}

func (s *Server) handleDeviceTools(w http.ResponseWriter, r *http.Request) {
	settings, err := devicetools.ReadSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	active, adbConfig, err := adbtools.Spec().Active()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	adb := deviceToolStatus{ID: "adb", Platform: "android", Version: active.Version, Enabled: !adbConfig.Disabled, ConfiguredPath: adbConfig.Path, Protocol: adbtools.ProtocolVersion, Source: "missing"}
	if adbConfig.Path != "" {
		adb.Path, adb.Source = adbConfig.Path, "configured"
	} else if path := active.InstalledBinary("adb"); path != "" {
		adb.Path, adb.Source = path, "managed"
	} else if adbConfig.Version != "" {
		adb.Source = "missing"
	} else if path := os.Getenv("LOOM_BUNDLED_ADB"); path != "" {
		if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
			adb.Path, adb.Source = path, "bundled"
		}
	} else if path, err := exec.LookPath("adb"); err == nil {
		adb.Path, adb.Source = path, "path"
	}
	var checkError string
	checked := r.URL.Query().Get("check") == "1"
	if checked {
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		latest, err := latestDeviceTool(ctx, nil, active)
		if err != nil {
			checkError = err.Error()
		} else {
			adb.LatestVersion = latest.Version
			adb.UpdateAvailable = devicetools.CompareVersion(latest.Version, active.Version) > 0
		}
	}
	mux := deviceToolStatus{ID: "usbmux", Platform: "ios", Version: Version, Source: "builtin", Enabled: !settings["usbmux"].Disabled}
	shotActive, shotConfig, err := iosscreenshottools.Spec().Active()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	shot := deviceToolStatus{ID: iosscreenshottools.ID, Platform: "ios", Version: iosscreenshottools.Version, Enabled: !shotConfig.Disabled, ConfiguredPath: shotConfig.Path, Source: "missing"}
	if shotConfig.Path != "" {
		shot.Path, shot.Source = shotConfig.Path, "configured"
	} else if path := shotActive.InstalledBinary("bin/python3"); path != "" {
		shot.Path, shot.Source = path, "managed"
	}
	if _, err := iosscreenshottools.Resolve(); err != nil {
		shot.Detail = err.Error()
	}
	writeJSON(w, http.StatusOK, map[string]any{"tools": []deviceToolStatus{adb, mux, shot}, "checked": checked, "checkError": checkError})
}

func (s *Server) handleDeviceToolsConfig(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID      string `json:"id"`
		Enabled bool   `json:"enabled"`
		Path    string `json:"path"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&body); err != nil {
		writeError(w, 400, err)
		return
	}
	if body.ID != "adb" && body.ID != "usbmux" && body.ID != iosscreenshottools.ID {
		writeError(w, 400, fmt.Errorf("未知设备插件"))
		return
	}
	if body.ID == "usbmux" && body.Path != "" {
		writeError(w, 400, fmt.Errorf("iOS 使用内置协议，无需设置可执行文件"))
		return
	}
	if body.ID == iosscreenshottools.ID && body.Enabled && body.Path != "" {
		if err := iosscreenshottools.Validate(r.Context(), body.Path); err != nil {
			writeError(w, 400, err)
			return
		}
	}
	if err := devicetools.Configure(body.ID, body.Enabled, body.Path); err != nil {
		writeError(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]any{"id": body.ID, "enabled": body.Enabled})
}

func (s *Server) handleDeviceToolsUpdate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if r.Body != nil {
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&body)
		if err != nil && err != io.EOF {
			writeError(w, 400, err)
			return
		}
	}
	toolID := body.ID
	if toolID == "" {
		toolID = "adb"
	}
	if toolID == iosscreenshottools.ID {
		if err := r.Context().Err(); err != nil {
			writeError(w, http.StatusRequestTimeout, err)
			return
		}
		lock, err := devicetools.TryAcquireLock(iosscreenshottools.ID)
		if err != nil {
			if errors.Is(err, devicetools.ErrToolBusy) {
				writeError(w, http.StatusConflict, fmt.Errorf("iOS 截图工具正在安装中，请等待当前安装完成后再试"))
				return
			}
			writeError(w, 500, err)
			return
		}
		defer lock.Release()
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
		defer cancel()
		client, err := deviceToolsClient()
		if err != nil {
			writeError(w, 500, err)
			return
		}
		defer client.CloseIdleConnections()
		path, err := iosscreenshottools.InstallLocked(ctx, client, lock)
		if err != nil {
			writeError(w, 502, err)
			return
		}
		writeJSON(w, 200, map[string]any{"id": iosscreenshottools.ID, "version": iosscreenshottools.Version, "path": path, "changed": true})
		return
	}
	if toolID != "adb" {
		writeError(w, 400, fmt.Errorf("未知设备插件"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	lock, err := devicetools.AcquireLock(ctx, "adb")
	if err != nil {
		if ctx.Err() != nil {
			writeError(w, http.StatusRequestTimeout, fmt.Errorf("等待设备工具更新锁已取消：%w", err))
			return
		}
		writeError(w, 500, err)
		return
	}
	defer lock.Release()
	active, _, err := adbtools.Spec().Active()
	if err != nil {
		writeError(w, 500, err)
		return
	}
	client, err := deviceToolsClient()
	if err != nil {
		writeError(w, 500, err)
		return
	}
	defer client.CloseIdleConnections()
	candidate, err := latestDeviceTool(ctx, client, active)
	if err != nil {
		writeError(w, 502, err)
		return
	}
	if devicetools.CompareVersion(candidate.Version, active.Version) < 0 {
		writeError(w, 409, fmt.Errorf("更新清单版本 %s 低于当前 %s，未降级", candidate.Version, active.Version))
		return
	}
	artifact, err := candidate.ArtifactFor(devicetools.CurrentPlatform())
	if err != nil {
		writeError(w, 400, err)
		return
	}
	dir, err := adbtools.DataDir()
	if err != nil {
		writeError(w, 500, err)
		return
	}
	archive, err := devicetools.Download(ctx, client, artifact, dir)
	if err != nil {
		writeError(w, 502, err)
		return
	}
	defer os.Remove(archive)
	if _, err := lock.InstallArtifact(candidate, archive, artifact); err != nil {
		writeError(w, 500, err)
		return
	}
	if err := candidate.Activate(); err != nil {
		writeError(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]any{"id": "adb", "version": candidate.Version, "path": candidate.InstalledBinary("adb"), "changed": true})
}

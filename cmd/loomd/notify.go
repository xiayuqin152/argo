package main

import (
	"context"
	"path/filepath"

	"loom/internal/gateway"
	"loom/internal/notify"
	"loom/internal/paths"
	"loom/internal/server"
)

// newNotify wires off-machine notifications (v1.39). The service reuses the
// existing Agent state stream, the scheduled-task notice stream and the
// background task records; it does not add another scanner.
func newNotify(f *features, token string) (*notify.Service, error) {
	configDir, err := paths.ConfigDir()
	if err != nil {
		return nil, err
	}
	apns, err := notify.LoadAPNS(filepath.Join(configDir, "apns.json"))
	if err != nil {
		return nil, err
	}
	deviceDir, err := gateway.Dir()
	if err != nil {
		return nil, err
	}
	devices := gateway.OpenDevices(deviceDir)
	return notify.New(notify.Options{
		APNS:         apns,
		VerifyDevice: func(id, token string) (bool, error) { _, ok, err := devices.Verify(id, token); return ok, err },
		DeviceActive: func(id string) (bool, error) {
			list, err := devices.List()
			if err != nil {
				return false, err
			}
			for _, d := range list {
				if d.ID == id {
					return true, nil
				}
			}
			return false, nil
		},
		InstallationKey: token,
		Builds:          f.ext.BuildSource,
		AgentInfo: func(run string) (notify.AgentInfo, bool) {
			s := f.srv.Load()
			if s == nil {
				return notify.AgentInfo{}, false
			}
			a, ok := s.AgentNotice(run)
			if !ok {
				return notify.AgentInfo{}, false
			}
			return noticeInfo(a), true
		},
		External: func(ctx context.Context) ([]notify.ExternalSession, error) {
			s := f.srv.Load()
			if s == nil {
				return nil, nil
			}
			return s.ObserveExternalSessions(ctx)
		},
		WorkspaceName: func(id string) string {
			if s := f.srv.Load(); s != nil {
				return s.WorkspaceName(id)
			}
			return ""
		},
		WorkspaceOf: func(path string) (string, string) {
			s := f.srv.Load()
			if s == nil {
				return "", ""
			}
			return s.WorkspaceOf(path)
		},
		HealthChanged: f.health.Changed,
	})
}

func noticeInfo(a server.AgentNoticeInfo) notify.AgentInfo {
	return notify.AgentInfo{
		WS: a.WS, WSName: a.WSName, Run: a.Run, Title: a.Title,
		Terminal: a.Terminal, Question: a.Question, Text: a.Text, Error: a.Error, Browser: a.Browser, Async: a.Async,
		Notify: a.Notify, Reply: a.Reply, Stuck: a.Stuck, Interrupted: a.Interrupted, Reset: a.Reset,
	}
}

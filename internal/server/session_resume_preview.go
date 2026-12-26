package server

import (
	"context"
	"strings"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/hostenv"
	"loom/internal/sessions"
	"loom/internal/workspace"
)

// prepareSessionPreview reads one published session snapshot and, if needed,
// one existing CLI catalog. None of these readers may warm or refresh caches.
func (s *Server) prepareSessionPreview(ctx context.Context, body sessionAction, id string) (*sessionPlan, *sessionRefusal) {
	rows, status := s.sessions.Snapshot()
	if status.Updated.IsZero() || status.Scanning || status.Error != "" {
		return nil, &sessionRefusal{err: invalid("无法确认恢复配置：缺少完整的会话索引快照；只读预览不会扫描或刷新缓存")}
	}
	var profiles []model.Profile
	var profileErr error
	loaded := false
	loadProfiles := func() ([]model.Profile, error) {
		if !loaded {
			loaded = true
			var catalog []providers.ProfileInfo
			catalog, profileErr = providers.CachedCatalog()
			profiles = providers.ProfilesFromCatalog(catalog)
			if profileErr != nil {
				profileErr = invalid("无法确认 CLI 配置：%s", profileErr)
			} else if len(profiles) == 0 {
				profileErr = invalid("无法确认 CLI 配置：缺少已有 CLI 快照或完整 profile 配置；只读预览不会探测 CLI")
			}
		}
		return profiles, profileErr
	}
	find := func(name string) (model.Profile, error) {
		profiles, err := loadProfiles()
		if err != nil {
			return model.Profile{}, err
		}
		return findProfileIn(profiles, name)
	}
	login := s.loginEnvSnapshot()
	homes := s.sessions.SetProfileHomes(sessionHomeProfiles(), login)
	lookup := func(_ context.Context, engine, id, profile, source string) (sessions.Session, bool, error) {
		return lookupSessionSource(engine, profile, source, func(selection sessions.Selection) (sessions.Session, bool, error) {
			return homes.Select(rows, engine, id, selection)
		}, find, login)
	}
	var runs []model.Manifest
	var runErr error
	runsLoaded := false
	loadRuns := func() ([]model.Manifest, error) {
		if !runsLoaded {
			runsLoaded = true
			var broken []*store.CorruptError
			runs, broken, runErr = store.ListReadOnly()
			if runErr == nil && len(broken) > 0 {
				runErr = invalid("无法确认恢复配置：已有 run 记录不可读：%s", broken[0])
			}
		}
		return runs, runErr
	}
	return s.prepareSessionWith(ctx, body, id, false, sessionPreparation{
		lookup: lookup, profiles: loadProfiles, env: login,
		autonomy: func(p model.Profile, cwd, level string) (string, error) {
			return s.previewAutonomy(p, cwd, level, login)
		},
		checkSource: func(sess sessions.Session) error { return checkNativeSessionSourceIn(rows, sess) },
		workspace: func(id string) (workspace.Workspace, error) {
			if id == "" {
				return workspace.Workspace{}, invalid("缺少 ws 参数")
			}
			return s.WS.GetReadOnly(id)
		},
		resume: func(m model.Manifest) (string, model.Manifest, error) {
			runs, err := loadRuns()
			if err != nil {
				return "", model.Manifest{}, err
			}
			return providers.ResolveResumeFrom(m, runs)
		},
		runs: func() (map[string]model.Manifest, error) {
			runs, err := loadRuns()
			if err != nil {
				return nil, err
			}
			return newestRunsBySessionFrom(runs), nil
		},
	})
}

func (s *Server) previewAutonomy(p model.Profile, cwd, level string, login []string) (string, error) {
	var env []string
	if level != "" && level != providers.AutonomyFull {
		if login == nil {
			return "", invalid("无法确认恢复权限：缺少登录环境快照；只读预览不会启动 shell")
		}
		// Wrapper permission checks consume PATH only. agentEnv's login PATH
		// wins over terminal overrides, with the same tool prefix. Do not call
		// TerminalEnv: production gateway discovery can refresh both caches.
		path, hasPath := "", false
		for _, entry := range login {
			if value, ok := strings.CutPrefix(entry, "PATH="); ok {
				path, hasPath = value, true
			}
		}
		if !hasPath {
			return "", invalid("无法确认恢复权限：登录环境快照缺少 PATH")
		}
		if prefix := s.pathPrefix(); prefix != "" {
			path = prefix + ":" + path
		}
		env = hostenv.ToolPathEnv([]string{"PATH=" + path})
	}
	return providers.LaunchAutonomy(p, cwd, level, env)
}

type sessionResumePreview struct {
	ProfileName                string   `json:"profileName"`
	Engine                     string   `json:"engine"`
	ProfileOrigin              string   `json:"profileOrigin"`
	TrustedRunID               string   `json:"trustedRunId,omitempty"`
	OriginalConfigurationKnown bool     `json:"originalConfigurationKnown"`
	LaunchModel                string   `json:"launchModel"`
	ModelStatus                string   `json:"modelStatus"`
	Leader                     bool     `json:"leader"`
	Autonomy                   string   `json:"autonomy"`
	Workspace                  string   `json:"workspace"`
	Context                    string   `json:"context"`
	CWD                        string   `json:"cwd"`
	NativeHome                 string   `json:"nativeHome"`
	Transcript                 string   `json:"transcript"`
	NativeOrigin               string   `json:"nativeOrigin"`
	NativeKind                 string   `json:"nativeKind"`
	Source                     string   `json:"source"`
	SourceResolution           string   `json:"sourceResolution"`
	Notes                      []string `json:"notes"`
}

func (p *sessionPlan) resumePreview() sessionResumePreview {
	preview := sessionResumePreview{
		ProfileName: p.m.Profile.Name, Engine: p.m.Profile.Engine,
		ProfileOrigin: p.profileOrigin, TrustedRunID: p.trustedRunID,
		OriginalConfigurationKnown: p.trustedRunID != "",
		LaunchModel:                providers.ProfileModel(p.m.Profile), ModelStatus: "explicit-launch",
		Leader: p.m.Leader, Autonomy: p.m.Autonomy,
		Workspace: p.m.WorkspaceID, Context: p.context, CWD: p.m.CWD,
		NativeHome: p.sess.Home, Transcript: p.sess.Transcript,
		NativeOrigin: p.sess.Origin, NativeKind: p.sess.Kind,
		Source: sessions.SessionSource(p.sess), SourceResolution: "resolved-source",
		Notes: []string{
			"只读预览：不自动启动、不换模型、不保存设置；预览不冻结后续配置或来源。",
			"仅使用已有会话、CLI 和登录环境快照，不触发后台刷新；当前可运行状态未知，实际恢复时重新校验。",
			"profileOrigin 只表示 profile 的来源，不表示 LD 或自主级别来自当前设置。",
			"显式启动模型来自本次解析的 profile；未记录时由 CLI 决定，不猜测模型。原生会话内 /model 变化不回写启动快照。",
			"wrapper 与 native profile 的当前内容不被冻结。",
			"source 标识本次选中的物理记录；同 ID 多来源未能唯一解析时拒绝。显式 source 与实际 resume 共用准备校验，仍受同 home 重复 ID 限制；实际恢复应传同一 source 并重新校验。",
		},
	}
	if p.explicitSource {
		preview.SourceResolution = "explicit-source"
	}
	if preview.LaunchModel == "" {
		preview.ModelStatus = "not-recorded-cli-decides"
	}
	if preview.Autonomy == "" {
		preview.Autonomy = providers.AutonomyFull
	}
	if p.trustedRunID == "" {
		preview.Notes = append(preview.Notes, "没有可信原 run：原配置未知；使用当前 profile，本次 LD/自主级别是准备结果，不推断原 LD/权限。")
	}
	return preview
}

package server

import (
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/ptyd"
)

// managedChatModelInfo resolves a managed run's explicit launch selection and
// statically resolved default model for its launch profile. It never performs
// PATH lookups, so it is safe under agentHub locks.
func managedChatModelInfo(m model.Manifest, cwd string) chatModelInfo {
	selection := cleanChatModelValue(providers.ProfileModel(m.Profile))
	def := ""
	if m.Profile.Engine == "claude" || m.Profile.Engine == "codex" {
		p := m.Profile
		if p.NativeHome == "" {
			if home := providers.RunSessionHome(m); home != "" {
				p.NativeHome = home
			}
		}
		if cwd == "" {
			cwd = m.CWD
		}
		def = cleanChatModelValue(providers.ResolveDefaultModelAt(p, cwd, p.Path).Model)
	}
	return chatModelInfo{DefaultModel: def, ModelSelection: selection}
}

// unmanagedChatModelInfo resolves an unmanaged CLI's explicit launch model
// from its foreground argv and its static default model from argv, wrapper
// script and home settings.
func unmanagedChatModelInfo(engine string, procs []providers.ForegroundProcess, cwd, nativeHome string) chatModelInfo {
	if engine != "claude" && engine != "codex" {
		return chatModelInfo{}
	}
	proc, name, ok := unmanagedEngineProcess(engine, procs)
	if !ok {
		return chatModelInfo{}
	}
	if proc.CWD != "" {
		cwd = proc.CWD
	}
	p := model.Profile{
		Name:       name,
		Engine:     engine,
		Command:    name,
		Path:       unmanagedExecutablePath(engine, name, procs),
		Args:       append([]string(nil), proc.Argv...),
		NativeHome: nativeHome,
	}
	selection := cleanChatModelValue(providers.ProfileModel(p))
	def := cleanChatModelValue(providers.ResolveDefaultModelAt(p, cwd, p.Path).Model)
	return chatModelInfo{DefaultModel: def, ModelSelection: selection}
}

// unmanagedTerminalChatModelInfo resolves model defaults for a live unmanaged
// CLI using the terminal's current foreground processes. A bound transcript
// derives its native home the same way chat_models_api does.
func (s *Server) unmanagedTerminalChatModelInfo(info ptyd.Info, engine, transcript string) chatModelInfo {
	procs := s.terminalObservations.foreground(info, chatForegroundProcesses)
	cwd := info.CwdNow
	if cwd == "" {
		cwd = info.CWD
	}
	nativeHome := providers.RunSessionHomeFor(
		model.Manifest{Profile: model.Profile{Engine: engine}},
		providers.Binding{Transcript: transcript},
	)
	return unmanagedChatModelInfo(engine, procs, cwd, nativeHome)
}

func applyChatModelInfo(resp map[string]any, mi chatModelInfo) {
	if mi.DefaultModel != "" {
		resp["defaultModel"] = mi.DefaultModel
	}
	if mi.ModelSelection != "" {
		resp["modelSelection"] = mi.ModelSelection
	}
}

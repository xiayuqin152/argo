package providers

import (
	"errors"
	"fmt"
	"os"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// CheckNativeHome refuses target when the native records of home live
// elsewhere: a resume or native fork started with target would look under its
// own home and would not find (or would silently restore a same-id copy of)
// the conversation. A declared native_home wins; otherwise the target uses its
// engine default. Only an engine without a default is rejected before comparison.
func CheckNativeHome(home string, target model.Profile, environ ...[]string) error {
	want, source := EffectiveHome(target, environ...)
	if source == HomeSourceUnknown {
		return EffectiveHomeError(target, environ...)
	}
	if home == "" {
		return nil // no recorded home: the index has nothing to compare
	}
	if SessionDir(home) != want {
		return fmt.Errorf("%s 的会话目录（%s）和这个会话的（%s）不同，恢复或分叉后找不到原会话；请改用同一个会话目录的 CLI", target.Name, want, home)
	}
	return nil
}

// CheckForkHome refuses a same-engine native fork into a CLI whose records
// live elsewhere than the source's (CheckNativeHome); the online Agent fork
// and the history library's resume/fork share the rule.
func CheckForkHome(source model.Manifest, target model.Profile, environ ...[]string) error {
	if source.Profile.Engine == "codex" {
		return CheckNativeHome(codexHome(source), target, environ...)
	}
	return checkProfileHome(source.Profile, RunSessionHome(source), target, environ...)
}

func checkProfileHome(from model.Profile, home string, target model.Profile, environ ...[]string) error {
	// Only the original native command can be pinned to the recorded
	// home without a declaration. An alias may have the same name.
	if IsNativeCommand(target) && target.NativeHome == "" && target.Name == from.Name &&
		target.Command == from.Command && IsNativeCommand(from) {
		home = ""
	}
	return CheckNativeHome(home, target, environ...)
}

func codexForkSource(m model.Manifest) (Binding, error) {
	b := Binding{SessionID: m.RootSessionID, Transcript: m.Transcript}
	active := false
	if m.ID != "" {
		// Only an absent binding permits the launch record to stand in.
		if observed, err := ReadBinding(m.ID); err == nil {
			b = observed
		} else if !errors.Is(err, os.ErrNotExist) {
			return Binding{}, err
		}
		rt, err := store.ReadWrapperProcess(m.ID)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return Binding{}, err
		}
		if err == nil && rt.LaunchID != m.LaunchID {
			return Binding{}, errors.New("源 Codex 正在重启，请稍后重试分叉")
		}
		active = err == nil && rt.EndTime().IsZero()
	}
	if active {
		if live, confirmed := liveCodexThread(m, b); confirmed {
			return live, nil
		}
		return Binding{}, errors.New("暂时无法确定 Codex 当前的根会话，请稍后重试分叉")
	}

	if root := CodexRootBinding(m.NativeHome, "", b); root.SessionID != "" {
		return root, nil
	}
	return Binding{}, errors.New("无法核实源 Codex 会话记录，请在历史会话中确认分叉来源")
}

// ForkManifest prepares a distinct native chat. Its transcript is deliberately
// unbound until the new native CLI reports/opens its own session.
func ForkManifest(source model.Manifest) (model.Manifest, error) {
	owner := source.WorkspaceID
	if owner == "" {
		owner = source.ID
	}
	m := model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now().UTC(), CWD: source.CWD, Profile: source.Profile, NativeHome: source.NativeHome, WorkspaceID: owner, ForkRunID: source.ID, Demo: source.Demo, Leader: source.Leader, Notify: source.Notify, LeadPromptHash: source.LeadPromptHash}
	m.LeadPrompt = source.LeadPrompt
	if source.Demo {
		return m, nil
	}
	var b Binding
	switch source.Profile.Engine {
	case "claude":
		b = BindExplicit(source)
		path := b.Transcript
		if path == "" {
			path = ClaudeTranscriptPath(claudeHome(source), source.CWD, b.SessionID)
		}
		file, err := os.Open(path)
		if err != nil {
			return m, errors.New("源 Agent 还没有保存原生上下文：先让它完成一条消息再分叉")
		}
		info, err := file.Stat()
		file.Close()
		if err != nil || info.Size() == 0 {
			return m, errors.New("源 Agent 还没有可复制的原生记录：先让它完成一条消息再分叉")
		}
	case "codex":
		source.NativeHome = codexHome(source)
		m.NativeHome = source.NativeHome
		var err error
		if b, err = codexForkSource(source); err != nil {
			return m, err
		}
	default:
		return m, errors.New("此入口暂不支持原生上下文分叉")
	}
	if b.SessionID == "" {
		return m, errors.New("源 Agent 还没有保存原生上下文：先让它完成一条消息再分叉")
	}
	m.ForkSourceID = b.SessionID
	if source.Profile.Engine == "claude" {
		m.NativeHome = SessionDir(RunSessionHomeFor(source, b))
		m.RootSessionID = store.UUID()
	}
	return m, nil
}

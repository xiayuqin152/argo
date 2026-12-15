package providers

import (
	"fmt"
	"path/filepath"

	"loom/internal/agent/model"
	"loom/internal/paths"
)

// RunSessionHomeFor is RunSessionHome using an already-read Binding.
func RunSessionHomeFor(m model.Manifest, b Binding) string {
	if transcript := b.Transcript; transcript != "" {
		switch m.Profile.Engine {
		case "claude": // <home>/projects/<project>/<session>.jsonl
			if projects := filepath.Dir(filepath.Dir(transcript)); filepath.Base(projects) == "projects" {
				return filepath.Dir(projects)
			}
		case "codex":
			if home := manualCodexHome(transcript); home != "" {
				return home
			}
		}
	}
	return NativeHome(m)
}

// RunSessionHome is the CLI home that holds run m's native session: where its
// observed transcript lies (a wrapper with its own CLAUDE_CONFIG_DIR or
// CODEX_HOME writes there whatever loomd's environment says), else the home
// the manifest names.
func RunSessionHome(m model.Manifest) string {
	return RunSessionHomeFor(m, BindExplicit(m))
}

// CheckSwitchProfile refuses restarting run m on profile target when that
// would not continue its conversation: another engine, a CLI whose session
// home is not the one the run's session lies in (or is not declared, so the
// answer would be a guess; taskHome), or a launch whose permission differs
// from the one the run has now (launchPermissionText): a restart must not
// raise or lower what the Agent may do without asking. Restarting ends the
// old CLI first, so every refusal has to come before that. A target that is
// the run's own profile is a plain restart.
func CheckSwitchProfile(m model.Manifest, target model.Profile) error {
	if target.Name == m.Profile.Name {
		return nil
	}
	if target.Engine != m.Profile.Engine {
		return fmt.Errorf("%s 是 %s 引擎的 CLI，这个 Agent 是 %s 引擎：只能换成同一引擎的 CLI", target.Name, target.Engine, m.Profile.Engine)
	}
	want, source := EffectiveHome(target)
	if source == HomeSourceUnknown {
		return EffectiveHomeError(target)
	}
	if have := RunSessionHome(m); !paths.SameDir(have, want) {
		return fmt.Errorf("%s 的会话目录（%s）和这个 Agent 的（%s）不同，换过去找不到原会话；请改用同一个会话目录的 CLI", target.Name, want, have)
	}
	before, err := launchPermissionText(m)
	if err != nil {
		return fmt.Errorf("读不出这个 Agent 现在的权限，不能确认换到 %s 后权限不变：%w", target.Name, err)
	}
	switched := m
	switched.Profile = target
	after, err := launchPermissionText(switched)
	if err != nil {
		if m.Autonomy != "" {
			return fmt.Errorf("这个 Agent 用的不是完全自主，%s 保持不了它的权限档：%w", target.Name, err)
		}
		return fmt.Errorf("读不出 %s 启动后的权限，不能确认换过去权限不变：%w", target.Name, err)
	}
	if before != after {
		return fmt.Errorf("换到 %s 后权限会从「%s」变成「%s」；请改用权限一致的 CLI", target.Name, before, after)
	}
	return nil
}

// launchPermissionText names the permission a launch of m gets, in the
// words the session view shows (permissionText in agent-kit-model.js): two
// launches with the same words have the same permission. Argo's default and
// a profile's own full switch are both 「完全自主」; a lower level is the one
// picked at launch or the profile's own deciding switch (inline --settings
// JSON is never echoed, see profilePermissionIntent).
func launchPermissionText(m model.Manifest) (string, error) {
	_, _, perm, err := launchPermissionArgs(m)
	if err != nil {
		return "", err
	}
	switch perm.Source {
	case model.PermissionArgo, model.PermissionProfileFull:
		return "完全自主", nil
	case model.PermissionPicked:
		return "启动时选的权限档 " + perm.Level, nil
	case model.PermissionProfileLow:
		return "profile 自带 " + perm.Args, nil
	}
	return "", fmt.Errorf("unknown permission source %q", perm.Source)
}

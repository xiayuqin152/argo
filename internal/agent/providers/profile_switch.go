package providers

import (
	"fmt"
	"path/filepath"

	"loom/internal/agent/model"
)

// TranscriptHome returns the home identified by a native record path. An
// unknown layout supplies no evidence about the observing process's HOME.
func TranscriptHome(engine, transcript string) string {
	if transcript = cleanCLIPath(transcript); transcript == "" {
		return ""
	}
	switch engine {
	case "claude": // <home>/projects/<project>/<session>.jsonl
		if projects := filepath.Dir(filepath.Dir(transcript)); filepath.Base(projects) == "projects" {
			return filepath.Dir(projects)
		}
	case "codex":
		return manualCodexHome(transcript)
	}
	return ""
}

// RunSessionHomeFor is RunSessionHome using an already-read Binding.
func RunSessionHomeFor(m model.Manifest, b Binding) string {
	if home := TranscriptHome(m.Profile.Engine, b.Transcript); home != "" {
		return home
	}
	if m.NativeHome != "" {
		return cleanCLIPath(m.NativeHome)
	}
	home, _ := EffectiveHome(m.Profile)
	return home
}

// RunSessionHome is the CLI home that holds run m's native session: where its
// observed transcript lies (a wrapper with its own CLAUDE_CONFIG_DIR or
// CODEX_HOME writes there whatever loomd's environment says), else the home
// the manifest names.
func RunSessionHome(m model.Manifest) string {
	return RunSessionHomeFor(m, BindExplicit(m))
}

// SessionLaunchCWD returns the original directory recorded by the bound
// session. A later cd in a Claude tool only changes the tail cwd.
func SessionLaunchCWD(engine string, b Binding) string {
	if !filepath.IsAbs(b.Transcript) {
		return ""
	}
	switch engine {
	case "codex":
		if meta, ok := readCodexRoot(b.Transcript); ok && meta.ID == b.SessionID {
			return meta.CWD
		}
	case "claude":
		if id, head, _, ok := claudeTranscriptCWDs(b.Transcript); ok && id == b.SessionID {
			return head
		}
	}
	return ""
}

// CheckSwitchProfile refuses restarting run m on profile target when that
// would not continue its conversation: another engine, a CLI whose session
// home differs from the session's, or a launch whose permission differs
// from the one the run has now (launchPermissionText): a restart must not
// raise or lower what the Agent may do without asking. Restarting ends the
// old CLI first, so every refusal has to come before that.
func CheckSwitchProfile(m model.Manifest, target model.Profile, environ ...[]string) error {
	if target.Engine != m.Profile.Engine {
		return fmt.Errorf("%s 是 %s 引擎的 CLI，这个 Agent 是 %s 引擎：只能换成同一引擎的 CLI", target.Name, target.Engine, m.Profile.Engine)
	}
	// A restart follows the current binding, including a cleared session.
	// A native Codex fork independently verifies the original rollout.
	home := RunSessionHome(m)
	if err := checkProfileHome(m.Profile, home, target, environ...); err != nil {
		return err
	}
	if err := CheckInPlaceResume(m, environ...); err != nil {
		return err
	}
	before, err := launchPermissionText(m, environ...)
	if err != nil {
		return fmt.Errorf("读不出这个 Agent 现在的权限，不能确认换到 %s 后权限不变：%w", target.Name, err)
	}
	switched := m
	switched.Profile = target
	switched.NativeHome = home
	after, err := launchPermissionText(switched, environ...)
	if err != nil {
		if m.Autonomy != "" {
			return fmt.Errorf("这个 Agent 用的不是完全自主，%s 保持不了它的权限档：%w", target.Name, err)
		}
		return fmt.Errorf("读不出 %s 启动后的权限，不能确认换过去权限不变：%w", target.Name, err)
	}
	// A shared first switch (e.g. -a never) can hide a different sandbox
	// or tool list. Compare both launches without reusing the run's cache.
	if before == after && m.Autonomy == "" && len(m.Profile.Args) > 0 {
		before = launchPermission(m, environ...).Level
		after = launchPermission(switched, environ...).Level
	}
	if before != after {
		return fmt.Errorf("换到 %s 后权限会从「%s」变成「%s」；请改用权限一致的 CLI", target.Name, before, after)
	}
	return nil
}

// CheckResumePermission covers restrictions recorded outside Autonomy. The
// kit's first deciding switch can omit later tool or sandbox arguments.
func CheckResumePermission(source, next model.Manifest, environ ...[]string) error {
	if err := CheckInPlaceResume(source, environ...); err != nil {
		return err
	}
	if source.Autonomy != "" || len(source.Profile.Args) == 0 {
		return nil
	}
	intent, sw, err := profilePermission(source.Profile, source.CWD)
	if err != nil {
		return fmt.Errorf("读不出原会话的权限：%w", err)
	}
	if intent == permissionExplicitLow && lowerPermission(source, sw).Level == PermissionReadonly &&
		launchPermission(next, environ...).Level != PermissionReadonly {
		return fmt.Errorf("%s 不能保留原会话的只读权限", next.Profile.Name)
	}
	return nil
}

// launchPermissionText names the permission a launch of m gets, in the
// words the session view shows (permissionText in agent-kit-model.js).
// Argo's default and a profile's own full switch are both 「完全自主」.
// A lower level is the one
// picked at launch or the profile's own deciding switch (inline --settings
// JSON is never echoed, see profilePermissionIntent).
func launchPermissionText(m model.Manifest, environ ...[]string) (string, error) {
	_, _, perm, err := launchPermissionArgs(m, environ...)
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

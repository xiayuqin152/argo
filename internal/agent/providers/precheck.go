package providers

import "loom/internal/agent/model"

// CheckTaskProfile exposes the task launcher's read-only profile and autonomy
// validation to environment prechecks. It does not start a CLI or a task.
func CheckTaskProfile(profile model.Profile, cwd, autonomy string) error {
	return checkTaskProfile(profile, cwd, autonomy)
}

// TaskProfileEnvironment applies a profile's declared native home to a
// read-only status probe, matching the home its task would use. No wrapper
// script is inspected and no credentials are returned.
func TaskProfileEnvironment(env []string, profile model.Profile) []string {
	if profile.NativeHome == "" {
		return env
	}
	return taskHomeEnvironment(env, profile.Engine, profile.NativeHome)
}

package model

import "slices"

// Autonomy levels: the one list every launcher validates against (FT43-03).
// Team roles, background tasks, races and scheduled tasks all accept the
// same four; the page names them in web/js/autonomy.js.
const (
	AutonomyFull      = "full"      // edit, run commands, commit
	AutonomyWorkspace = "workspace" // edit files, no arbitrary commands
	// AutonomyShell edits files and runs any shell command (tests, builds)
	// but cannot start sub-agents (UT-05).
	AutonomyShell    = "workspace-shell"
	AutonomyReadonly = "readonly" // read only; anything needing approval is denied
)

// AutonomyLevels lists the levels from the least to the most capable (they
// are not a chain: workspace and workspace-shell grant different things).
var AutonomyLevels = []string{AutonomyReadonly, AutonomyWorkspace, AutonomyShell, AutonomyFull}

// ValidAutonomy reports whether level is one of AutonomyLevels.
func ValidAutonomy(level string) bool { return slices.Contains(AutonomyLevels, level) }

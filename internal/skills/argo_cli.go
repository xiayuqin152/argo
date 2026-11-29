package skills

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

// ArgoCLITarget is one physical global skills directory used by one or more
// detected CLI profiles. Missing reports whether Current found argo-cli there;
// installation remains an explicit, reviewed operation.
type ArgoCLITarget struct {
	Target   Target   `json:"target"`
	Profiles []string `json:"profiles"`
	Missing  bool     `json:"missing"`
}

// ArgoCLIProblem is one profile or target that could not be inspected. Other
// targets remain usable, so callers can show the reason without hiding them.
type ArgoCLIProblem struct {
	Profile string `json:"profile"`
	Reason  string `json:"reason"`
}

// ArgoCLITargets resolves detected Claude/Codex/Gemini homes through the same
// EffectiveHome rule as session ownership. Wrappers sharing a home share one
// install target. Codex and Gemini additionally use the shared .agents target.
// It reads directories but never creates or installs anything. A broken profile
// or target becomes a problem instead of suppressing the remaining results.
func ArgoCLITargets(profiles []model.Profile) ([]ArgoCLITarget, []ArgoCLIProblem) {
	candidates := []ArgoCLITarget{}
	problems := []ArgoCLIProblem{}
	agents := []string{}
	for _, p := range profiles {
		if p.Hidden || p.Engine != "claude" && p.Engine != "codex" && p.Engine != "gemini" {
			continue
		}
		name := p.Name
		if name == "" {
			name = p.Command
		}
		home, source := providers.EffectiveHome(p)
		if source == providers.HomeSourceUnknown {
			problems = append(problems, ArgoCLIProblem{Profile: name, Reason: providers.EffectiveHomeError(p).Error()})
			continue
		}
		target, err := ResolveTarget(Target{Scope: "global", CLI: p.Engine, Root: filepath.Join(home, "skills"), Profile: name})
		if err != nil {
			problems = append(problems, ArgoCLIProblem{Profile: name, Reason: fmt.Sprintf("解析技能目录：%v", err)})
			continue
		}
		candidates = append(candidates, ArgoCLITarget{Target: target, Profiles: []string{name}})
		if p.Engine == "codex" || p.Engine == "gemini" {
			agents = append(agents, name)
		}
	}
	if len(agents) != 0 {
		home, err := os.UserHomeDir()
		if err != nil {
			problems = append(problems, ArgoCLIProblem{Profile: "共享 .agents", Reason: err.Error()})
		} else {
			target, err := ResolveTarget(Target{Scope: "global", CLI: "agents", Root: filepath.Join(home, ".agents", "skills")})
			if err != nil {
				problems = append(problems, ArgoCLIProblem{Profile: "共享 .agents", Reason: fmt.Sprintf("解析共享 CLI 技能目录：%v", err)})
			} else {
				candidates = append(candidates, ArgoCLITarget{Target: target, Profiles: agents})
			}
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i].Target, candidates[j].Target
		if a.Root != b.Root {
			return a.Root < b.Root
		}
		if a.CLI != b.CLI {
			return a.CLI < b.CLI
		}
		return a.Profile < b.Profile
	})
	merged := make([]ArgoCLITarget, 0, len(candidates))
	for _, candidate := range candidates {
		if len(merged) != 0 && merged[len(merged)-1].Target.Root == candidate.Target.Root {
			merged[len(merged)-1].Profiles = append(merged[len(merged)-1].Profiles, candidate.Profiles...)
			continue
		}
		merged = append(merged, candidate)
	}
	out := merged[:0]
	for _, candidate := range merged {
		sort.Strings(candidate.Profiles)
		current, err := Current(candidate.Target, "argo-cli")
		if err != nil {
			problems = append(problems, ArgoCLIProblem{Profile: strings.Join(candidate.Profiles, "、"), Reason: fmt.Sprintf("检查 %s：%v", filepath.Join(candidate.Target.Root, "argo-cli"), err)})
			continue
		}
		candidate.Missing = current.Version == ""
		out = append(out, candidate)
	}
	sort.Slice(problems, func(i, j int) bool {
		if problems[i].Profile != problems[j].Profile {
			return problems[i].Profile < problems[j].Profile
		}
		return problems[i].Reason < problems[j].Reason
	})
	return out, problems
}

package main

import (
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/usagestats"
)

// raceMemberUsage is a race member's 「本次用量」 (FT56-04): its own native
// session, in the CLI home it ran with and the directory it ran in, read by
// the usage statistics. nil without a session or a transcript yet.
func raceMemberUsage(usage *usagestats.Service, t providers.TaskMeta) (*providers.RaceUsage, error) {
	if usage == nil || t.SessionID == "" {
		return nil, nil
	}
	home := providers.NativeHome(model.Manifest{Profile: model.Profile{Engine: t.Engine}, NativeHome: t.NativeHome})
	cwd := t.Workdir
	if t.Worktree != nil && t.Worktree.Path != "" {
		cwd = t.Worktree.Path
	}
	u, err := usage.SessionUsage(t.Engine, home, cwd, t.SessionID)
	if !u.Found {
		return nil, err
	}
	return &providers.RaceUsage{
		Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite,
		Requests: u.Requests, Total: u.Total, Cost: u.Cost, CostPartial: u.CostPartial,
		Currency: u.Currency, Unpriced: u.Unpriced,
	}, err
}

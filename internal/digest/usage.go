package digest

import "loom/internal/usagestats"

// UsageFromSummary adapts the v1.34 accounting to the digest's compact
// buckets. It keeps the same missing-data rule: no configured price means no
// amount at all, so the renderer prints "—" instead of inventing one. scope
// says what sum covers (UsageMachine or UsageWorkspace).
func UsageFromSummary(sum usagestats.Summary, scope string) Usage {
	u := Usage{
		Scope:       scope,
		Input:       sum.Totals.Input,
		Output:      sum.Totals.Output,
		CacheRead:   sum.Totals.CacheRead,
		CacheWrite:  sum.Totals.CacheWrite,
		Requests:    sum.Totals.Requests,
		Total:       sum.Totals.Total,
		HasData:     sum.Totals.Total > 0 || sum.Totals.Requests > 0,
		Cost:        sum.Totals.Cost,
		CostPartial: sum.Totals.CostPartial,
		Currency:    sum.Pricing.Currency,
	}
	for _, row := range sum.ByCLI {
		u.ByCLI = append(u.ByCLI, usageRow(row))
	}
	for _, row := range sum.ByModel {
		u.ByModel = append(u.ByModel, usageRow(row))
	}
	// byAgent is largest first: the runs keep that order, and so do the cwds
	// of 「其他」 (FT24-03).
	for _, row := range sum.ByAgent {
		line := usageRow(usagestats.Rank{Name: row.Name, Bucket: row.Bucket})
		if row.Kind != "agent" {
			if u.Other == nil {
				u.Other = &OtherUsage{UsageRow: UsageRow{Name: "其他"}, Dirs: []UsageRow{}}
			}
			u.Other.add(line)
			if len(u.Other.Dirs) < 5 {
				u.Other.Dirs = append(u.Other.Dirs, line)
			}
			continue
		}
		u.runs = append(u.runs, AgentUsage{ID: row.Run, WorkspaceID: row.Workspace, CLI: row.CLI, Engine: row.Engine, Session: row.Session, NameTag: row.NameTag, UsageRow: line})
	}
	return normalizeUsage(u)
}

// add sums one cwd into 其他. An amount is kept when any part is priced;
// an unpriced or partial part then makes it partial.
func (o *OtherUsage) add(r UsageRow) {
	o.Input += r.Input
	o.Output += r.Output
	o.CacheRead += r.CacheRead
	o.CacheWrite += r.CacheWrite
	o.Requests += r.Requests
	o.Total += r.Total
	if r.Cost == nil {
		o.unpriced = true
	} else {
		if o.Cost == nil {
			o.Cost = new(float64)
		}
		*o.Cost += *r.Cost
	}
	o.CostPartial = o.CostPartial || r.CostPartial || o.Cost != nil && o.unpriced
}

func usageRow(row usagestats.Rank) UsageRow {
	return UsageRow{
		Name: row.Name, Input: row.Input, Output: row.Output,
		CacheRead: row.CacheRead, CacheWrite: row.CacheWrite,
		Requests: row.Requests, Total: row.Total,
		Cost: row.Cost, CostPartial: row.CostPartial,
	}
}

// UsageRoots is the cwd scope of a review filtered to workspace ws: its
// roots plus every directory its window's Agents, tasks and race members ran
// in, so a task worktree removed since (or living outside the roots) still
// counts here (BG61-03). Order is kept, duplicates dropped.
func UsageRoots(in Input, ws string, roots []string) []string {
	out := []string{}
	seen := map[string]bool{}
	add := func(dirs ...string) {
		for _, d := range dirs {
			if d != "" && !seen[d] {
				seen[d] = true
				out = append(out, d)
			}
		}
	}
	add(roots...)
	for _, list := range [][]Agent{in.Agents, in.Tasks} {
		for _, a := range list {
			if a.WorkspaceID == ws {
				add(a.Dirs...)
			}
		}
	}
	for _, r := range in.Races {
		if r.WorkspaceID == ws {
			add(r.Dirs...)
		}
	}
	return out
}

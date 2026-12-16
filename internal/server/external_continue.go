package server

import (
	"log"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/ptyd"
	"loom/internal/sessions"
)

// Runs only while the existing upstream-error toggle is on, independently
// of page subscriptions. It owns an incremental process observer; the UI
// source keeps its existing expanded-only lifecycle.
func (c *continueEngine) observeHostedErrors(now time.Time) {
	st, err := c.settingsSnapshot()
	if err != nil || !st.Errors {
		return
	}
	c.hostedMu.Lock()
	defer c.hostedMu.Unlock()
	if c.s.ctx.Err() != nil {
		return
	}
	if !c.hostedAt.IsZero() && now.Sub(c.hostedAt) < c.s.timing.ExternalEvery {
		return
	}
	c.hostedAt = now
	var rep sessions.ExternalReport
	if c.hostedExternal != nil {
		rep, err = c.hostedExternal(c.s.ctx, now)
	} else {
		if c.hostedLive == nil {
			c.hostedLive = sessions.NewLiveInHomes(c.s.sessions)
		}
		c.s.addProfileHomes()
		rep, err = c.hostedLive.External(c.s.ctx, nil, now)
	}
	if err != nil {
		log.Printf("external auto-continue: %v", err)
		return
	}
	workspaces, err := c.s.WS.List()
	if err != nil {
		log.Printf("external auto-continue workspaces: %v", err)
		return
	}
	for _, row := range rep.Sessions {
		if !row.Live || !strings.HasPrefix(row.Host, "tmux:") {
			continue
		}
		lead, err := c.s.external.turns.Snapshot(c.s.ctx, providers.ManualSession{Engine: row.Engine, ID: row.ID, Transcript: row.Transcript})
		if err != nil {
			log.Printf("external auto-continue %s: %v", row.ID, err)
			continue
		}
		// Check the same receipt and native evidence as the writer before
		// resolving a host. An earlier discarded retry must not keep either
		// this row or a quiet copy of its ID polling tmux after settlement.
		key := externalRun(row.Engine, row.ID)
		if !terminalRetryable(&lead) && !c.s.wakes.hasHistory(key) {
			continue
		}
		record, bound := row.RecordCandidate()
		if !bound {
			continue
		}
		expected := hostedRowExpectation(row)
		if expected == nil {
			continue
		}
		selection := sessions.Selection{Source: sessions.SessionSource(record)}
		st := externalTurnState(lead, row.Status, row.StatusAt, now)
		u := &terminalUnmanaged{identity: expected.Origin, Engine: row.Engine, State: string(st.State)}
		native := &unmanagedNative{Snap: &model.Snapshot{Agents: []model.Agent{lead}}}
		info := ptyd.Info{ID: key, Alive: true}
		observed := deliveryDestination{Kind: "tmux", SessionSource: selection.Source, Native: expected.Native}
		need, err := c.s.wakes.needsContinueObserve(info, u, native, observed)
		if err != nil {
			log.Printf("external auto-continue receipts: %v", err)
			return
		}
		if !need {
			continue
		}
		for _, ws := range workspaces {
			if newSessionScope(ws).context(row.CWD) == "" {
				continue
			}
			_, origin, destination, err := c.s.hostedSession(ws.ID, row.Engine, row.ID, selection)
			if err != nil {
				break
			}
			if !expected.matches(origin, destination) {
				log.Printf("external auto-continue %s: 会话身份或原生来源已变化，没有安排自动续跑", row.ID)
				break
			}
			info.WS = ws.ID
			if err := c.recordObservedRetry(info, u, native, now, destination); err != nil {
				log.Printf("external auto-continue %s: %v", row.ID, err)
			}
			break
		}
	}
}

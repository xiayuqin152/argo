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
	items, err := c.s.wakes.snapshot()
	if err != nil {
		log.Printf("external auto-continue receipts: %v", err)
		return
	}
	previous := map[string]bool{}
	for _, it := range items {
		if it.Destination.Kind == "tmux" && it.Source == terminalContinueSource && !it.Retry.Settled {
			previous[it.Terminal] = true
		}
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
		if !previous[externalRun(row.Engine, row.ID)] && (lead.Status != model.Failed || !lead.Upstream || lead.Quota) {
			continue
		}
		for _, ws := range workspaces {
			if newSessionScope(ws).context(row.CWD) == "" {
				continue
			}
			var selection sessions.Selection
			if row.Transcript != "" {
				home := row.Home
				if home == "" {
					home = providers.RunSessionHome(model.Manifest{Profile: model.Profile{Engine: row.Engine}, Transcript: row.Transcript})
				}
				if home != "" {
					selection.Source = sessions.SessionSource(sessions.Session{Engine: row.Engine, ID: row.ID, Home: home, Transcript: row.Transcript})
				}
			}
			_, origin, destination, err := c.s.hostedSession(ws.ID, row.Engine, row.ID, selection)
			if err != nil {
				break
			}
			expected := hostedRowExpectation(row)
			if expected == nil || !expected.matches(origin, destination) {
				log.Printf("external auto-continue %s: 会话身份或原生来源已变化，没有安排自动续跑", row.ID)
				break
			}
			st := externalTurnState(lead, row.Status, row.StatusAt, now)
			u := &terminalUnmanaged{identity: origin, Engine: row.Engine, State: string(st.State)}
			native := &unmanagedNative{Snap: &model.Snapshot{Agents: []model.Agent{lead}}}
			info := ptyd.Info{ID: externalRun(row.Engine, row.ID), Alive: true, WS: ws.ID}
			c.errorClaims.RLock()
			curSettings, serr := c.settingsSnapshot()
			if serr == nil && curSettings.Errors {
				if err := c.s.wakes.observeContinueAt(info, u, native, now, destination); err != nil {
					log.Printf("external auto-continue %s: %v", row.ID, err)
				}
			}
			c.errorClaims.RUnlock()
			break
		}
	}
}

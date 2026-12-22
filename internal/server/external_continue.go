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
type hostedHCRoundSnap struct {
	matcher externalWorkspaceMatcher
	ptyDone bool
	ptyList []ptyd.Info
}

func (c *continueEngine) closeHostedLiveLocked() {
	if c.hostedLive != nil {
		c.hostedLive.Close()
		c.hostedLive = nil
	}
	c.hostedLiveBound = nil
	c.hostedAt = time.Time{}
}

func (c *continueEngine) closeHostedLive() {
	c.hostedMu.Lock()
	c.closeHostedLiveLocked()
	c.hostedMu.Unlock()
}

// tryCloseHostedLive releases hostedLive immediately when no hosted scan holds
// hostedMu. If a scan is in flight, the scan's own defer and runHostedErrors's
// hostedWake wakeup close hostedLive once the scan returns without blocking
// updateSettings.
func (c *continueEngine) tryCloseHostedLive() {
	if !c.hostedMu.TryLock() {
		return
	}
	defer c.hostedMu.Unlock()
	if st, err := c.settingsSnapshot(); err == nil && !st.Errors {
		c.closeHostedLiveLocked()
	}
}

func (c *continueEngine) ensureHostedLiveLocked() *sessions.Live {
	if c.hostedLive == nil {
		c.hostedLive = sessions.NewLiveInHomes(c.s.sessions)
	}
	if c.hostedLiveBound != c.hostedLive {
		live := c.hostedLive
		live.SetArgoHCTerminal(func(hcID, cwd string, shellPID int) bool {
			c.hostedHCRoundMu.Lock()
			round := c.hostedHCRound
			c.hostedHCRoundMu.Unlock()
			var matcher externalWorkspaceMatcher
			if round != nil {
				matcher = round.matcher
			} else {
				matcher = c.s.newExternalWorkspaceMatcher()
			}
			if cwd != "" {
				if wsID, _ := matcher.matchDir(cwd, ""); wsID != "" {
					return true
				}
			}
			if c.s.PTY != nil {
				var list []ptyd.Info
				var ok bool
				if round != nil {
					c.hostedHCRoundMu.Lock()
					if !round.ptyDone {
						if l, err := c.s.PTY.List(); err == nil {
							round.ptyList = l
						}
						round.ptyDone = true
					}
					list, ok = round.ptyList, round.ptyList != nil
					c.hostedHCRoundMu.Unlock()
				} else if l, err := c.s.PTY.List(); err == nil {
					list, ok = l, true
				}
				if ok {
					for _, t := range list {
						if !t.Alive {
							continue
						}
						t = matcher.resolve(t, "")
						if t.WS == "" {
							continue
						}
						if (hcID != "" && (t.HCAddr == hcID || t.ID == "hc-"+hcID)) || (shellPID > 0 && t.PID == shellPID) {
							return true
						}
					}
				}
			}
			return false
		})
		c.hostedLiveBound = live
	}
	return c.hostedLive
}

func (c *continueEngine) observeHostedErrors(now time.Time) {
	st, err := c.settingsSnapshot()
	if err != nil || !st.Errors {
		c.closeHostedLive()
		return
	}
	c.hostedMu.Lock()
	defer func() {
		if cur, curErr := c.settingsSnapshot(); curErr != nil || !cur.Errors {
			c.closeHostedLiveLocked()
		}
		c.hostedMu.Unlock()
	}()
	if st, err = c.settingsSnapshot(); err != nil || !st.Errors {
		c.closeHostedLiveLocked()
		return
	}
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
		c.s.addProfileHomes()
		owned, ownErr := providers.ArgoSessions()
		if ownErr != nil {
			log.Printf("external auto-continue owned sessions: %v", ownErr)
			return
		}
		live := c.ensureHostedLiveLocked()
		round := &hostedHCRoundSnap{matcher: c.s.newExternalWorkspaceMatcher()}
		c.hostedHCRoundMu.Lock()
		c.hostedHCRound = round
		c.hostedHCRoundMu.Unlock()
		rep, err = live.External(c.s.ctx, owned, now)
		c.hostedHCRoundMu.Lock()
		if c.hostedHCRound == round {
			c.hostedHCRound = nil
		}
		c.hostedHCRoundMu.Unlock()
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

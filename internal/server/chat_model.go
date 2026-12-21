package server

import (
	"errors"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/restore"
)

const modelSwitchHold = "正在切换模型并恢复原会话，请稍后重试发送"

// holdModelSwitch keeps queued delivery out of the native restart boundary.
// It refuses unsent input instead of changing the model of an existing queue.
// A state mark, not a mutex across callbacks: restore/launch must be able to
// initialize the same queue's independent viewer-start hold.
func (s *Server) holdModelSwitch(m model.Manifest, expected *terminalAgentIdentity) (func(), error) {
	release, _, err := s.holdModelSwitchWith(m, expected, false)
	return release, err
}

func (s *Server) holdModelSwitchWith(m model.Manifest, expected *terminalAgentIdentity, fresh bool) (func(), restore.SessionKey, error) {
	run := m.ID
	if !fresh {
		if expected == nil || expected.Run != run || !expected.Valid() {
			return nil, restore.SessionKey{}, invalid("切换模型需要当前聊天会话标识，请重新打开模型选择")
		}
	} else if expected != nil {
		if (expected.Run != "" && expected.Run != run) || (expected.Engine != "" && expected.Engine != m.Profile.Engine) {
			return nil, restore.SessionKey{}, invalid("切换模型需要当前聊天会话标识，请重新打开模型选择")
		}
		if expected.Session != "" {
			return nil, restore.SessionKey{}, errHeld{"原聊天会话已变化，请重新打开模型选择"}
		}
	}
	q, err := s.queue.get(run)
	if err != nil {
		return nil, restore.SessionKey{}, err
	}
	q.mu.Lock()
	if pendingCount(q.doc.Items)+len(q.later) > 0 || q.nativeUnknownHold() != "" || q.interrupting || q.starting || q.switchingModel {
		q.mu.Unlock()
		s.queue.release(run, q)
		return nil, restore.SessionKey{}, errHeld{"有待发或刚送出的消息，请等它们处理完或撤回后再切换模型"}
	}
	q.switchingModel = true
	q.mu.Unlock()
	release := func() {
		q.mu.Lock()
		q.switchingModel = false
		q.mu.Unlock()
		s.queue.release(run, q)
		s.queue.kick(run)
	}
	// Agent state reads take the agent mutex. Never nest those under q.mu:
	// automatic resume uses the established agent -> queue lock order.
	var session restore.SessionKey
	check := func() error {
		if !fresh {
			origin, binding := managedBinding(m)
			if !expected.Matches(origin) {
				return errHeld{"原聊天会话已变化，请重新打开模型选择"}
			}
			session = restore.BoundSession(m, binding)
		} else {
			if s.AgentResumable(m) || providers.BindExplicit(m).SessionID != "" || providers.LiveCodexThread(m) != "" {
				return errHeld{"原聊天会话已变化，请重新打开模型选择"}
			}
		}
		terms, err := s.agentTerminals()
		if err != nil {
			return err
		}
		t, err := s.queue.targetOf(run, terms)
		// Only a failed user_restart with the same persisted launch and no
		// live process may retry without a terminal. Identity remains required.
		retry := (errors.Is(err, errNoAgent) || err == nil && !t.info.Alive) && s.canRetryRestart(m)
		if err != nil && !retry {
			return err
		}
		if !retry {
			if !fresh {
				if err := s.verifyChatTarget(t.info.ID, *expected); err != nil {
					if errors.Is(err, errWakeOrigin) {
						return errHeld{"原聊天会话已变化，请重新打开模型选择"}
					}
					return err
				}
			} else {
				info, gerr := s.PTY.Get(t.info.ID)
				if gerr != nil || !info.Alive || agentOf(info) == nil || agentOf(info).Run != run {
					return errHeld{"原聊天会话已变化，请重新打开模型选择"}
				}
			}
			if t.hold != "" {
				return errHeld{t.hold}
			}
		}
		if t.view.State == state.Working || t.view.State == state.Waiting {
			return errBusy{"Agent 正在运行或等待回答，请等这一轮结束后再切换模型"}
		}
		q.mu.Lock()
		submitted := justSubmitted(q.doc, t, time.Now())
		q.mu.Unlock()
		if submitted {
			return errHeld{"有待发或刚送出的消息，请等它们处理完或撤回后再切换模型"}
		}
		if !retry {
			if why := s.queue.draftHold(t); why != "" {
				return errHeld{why + "；请处理后再切换模型"}
			}
			if s.queue.permissionShown(t) || s.dialogOnScreen(t.info.ID, t.engine) {
				return errHeld{"终端正在等待确认或回答，请处理后再切换模型"}
			}
		}
		return nil
	}
	if err := check(); err != nil {
		release()
		return nil, restore.SessionKey{}, err
	}
	return release, session, nil
}

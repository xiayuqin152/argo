package notify

import (
	"context"
	"strings"
	"time"
)

// BuildRecord is one tracked remote build; extensions stream these through
// BuildSource so notify stays independent of any build system.
type BuildRecord struct {
	ID, WS, Repo, Branch, Version, State, Error string
	// Source is "" for a build the user clicked; an Agent's own build
	// ("agent") is notified under the Agent rules instead.
	Source string
	// Started is when the build was registered.
	Started time.Time
}

// BuildSource streams tracked builds: the current list at once, then the whole
// list after every change.
type BuildSource func(ctx context.Context) <-chan []BuildRecord

// SCMBuild and SCMSource remain as aliases for callers/tests using the older names.
type SCMBuild = BuildRecord
type SCMSource = BuildSource

func scmActive(state string) bool { return state == "triggering" || state == "building" }

// HandleBuilds processes one snapshot of tracked builds.
func (s *Service) HandleBuilds(list []BuildRecord) {
	s.noticeMu.Lock()
	primed := s.scmStates != nil
	prev := s.scmStates
	if !primed {
		s.scmSince = s.now()
	}
	s.scmStates = make(map[string]string, len(list))
	var ended []BuildRecord
	for _, b := range list {
		s.scmStates[b.ID] = b.State
		before, known := prev[b.ID]
		over := !scmActive(b.State)
		if primed && b.Source == "" && over && (scmActive(before) || !known && !b.Started.Before(s.scmSince)) {
			ended = append(ended, b)
		}
	}
	s.noticeMu.Unlock()
	for _, b := range ended {
		event, suffix := EventSCMResult, "编译失败"
		switch b.State {
		case "ok":
			event, suffix = EventSCMPassed, "编译通过"
		case "timeout":
			suffix = "编译超时"
		case "failed":
		default:
			continue
		}
		s.dispatch(scmMessage(event, b, suffix, s.now().UTC()))
	}
}

func scmMessage(event string, b BuildRecord, suffix string, at time.Time) Message {
	where := b.Repo + " · " + b.Branch
	version := strings.TrimSpace(b.Version)
	first, _, _ := strings.Cut(strings.TrimSpace(b.Error), "\n")
	first = strings.TrimSpace(first)
	body := version
	if version != "" && first != "" {
		body = version + "：" + first
	} else if first != "" {
		body = first
	}
	// summary masks before cutting: a token cut in half slips past the rules.
	return Message{
		ID:    eventIdentity(event, b.ID, b.State),
		Event: event,
		Title: composeTitle("", "SCM "+where, suffix),
		Body:  summary(body),
		WS:    b.WS,
		At:    at,
	}
}

// HandleSCMBuilds delegates to HandleBuilds.
func (s *Service) HandleSCMBuilds(list []SCMBuild) { s.HandleBuilds(list) }

func (s *Service) followSCM(ch <-chan []BuildRecord) {
	for {
		select {
		case <-s.ctx.Done():
			return
		case list, ok := <-ch:
			if !ok {
				return
			}
			s.HandleBuilds(list)
		}
	}
}

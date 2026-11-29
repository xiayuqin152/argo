package server

import (
	"context"
	"errors"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/paths"
	"loom/internal/sessions"
	"loom/internal/workspace"
)

var errNativeSessionAmbiguous = errors.New("同一原生会话目录内有多份相同 ID 的记录；原生 CLI 仅按目录和 ID 寻址，无法准确恢复或原生分叉。可以继续只读查看、导出或使用交接模式")

// Native CLIs cannot address an individual transcript within one home/ID.
// Exact source selection remains valid for reads and transcript handoffs.
func (s *Server) checkNativeSessionSource(sess sessions.Session) error {
	list, _ := s.sessions.Snapshot()
	return checkNativeSessionSourceIn(list, sess)
}

func checkNativeSessionSourceIn(list []sessions.Session, sess sessions.Session) error {
	for _, other := range list {
		if other.Engine == sess.Engine && other.ID == sess.ID && paths.SameDir(other.Home, sess.Home) && sessions.SessionSource(other) != sessions.SessionSource(sess) {
			return errNativeSessionAmbiguous
		}
	}
	return nil
}

// sessionSourceOf projects a proven binding, never a display label or cwd.
// Resolve the home from this same binding so /clear and /resume cannot mix
// an earlier launch ID with the current transcript. Unknown bindings keep
// the legacy source-less closed-record behavior.
func sessionSourceOf(engine string, binding providers.Binding) string {
	if binding.SessionID == "" || binding.Transcript == "" || engine != "claude" && engine != "codex" {
		return ""
	}
	home := providers.RunSessionHome(model.Manifest{Profile: model.Profile{Engine: engine}, Transcript: binding.Transcript})
	if home == "" {
		return ""
	}
	return sessions.SessionSource(sessions.Session{Engine: engine, ID: binding.SessionID, Home: paths.Canonical(home), Transcript: paths.Canonical(binding.Transcript)})
}

// lookupSession keeps unique-source reads independent of profile validity.
// Only an ambiguous ID needs a profile's engine/home to select its source;
// launch callers still validate the target CLI after this lookup.
func (s *Server) lookupSession(ctx context.Context, engine, id, profile, source string) (sessions.Session, bool, error) {
	s.addProfileHomes()
	return lookupSessionSource(engine, profile, source, func(selection sessions.Selection) (sessions.Session, bool, error) {
		return s.sessions.Lookup(ctx, engine, id, selection)
	}, findProfile)
}

// Detail reads select only published records; Lookup would refresh the
// persistent index. Adding configured homes changes process-local inputs only.
func (s *Server) lookupSessionReadOnly(_ context.Context, engine, id, profile, source string) (sessions.Session, bool, error) {
	s.addProfileHomes()
	list, _ := s.sessions.Snapshot()
	return lookupSessionSource(engine, profile, source, func(selection sessions.Selection) (sessions.Session, bool, error) {
		return sessions.Select(list, engine, id, selection)
	}, findSnapshotProfile)
}

// lookupExternalSessionReadOnly resolves an external session from the live
// observer's in-memory snapshot without scanning disk or mutating cache state.
func (s *Server) lookupExternalSessionReadOnly(engine, id, profile, source string) (sessions.Session, bool, error) {
	if s.external == nil {
		return sessions.Session{}, false, nil
	}
	rep, ok, _ := s.external.snapshot()
	if !ok || len(rep.Sessions) == 0 {
		return sessions.Session{}, false, nil
	}
	list := make([]sessions.Session, 0, len(rep.Sessions))
	for _, row := range rep.Sessions {
		if row.Transcript == "" {
			continue
		}
		list = append(list, sessions.Session{
			Engine:     row.Engine,
			ID:         row.ID,
			CWD:        row.CWD,
			Home:       row.Home,
			Transcript: row.Transcript,
			Created:    row.Created,
			Updated:    row.Updated,
		})
	}
	return lookupSessionSource(engine, profile, source, func(selection sessions.Selection) (sessions.Session, bool, error) {
		return sessions.Select(list, engine, id, selection)
	}, findSnapshotProfile)
}

func (s *Server) sessionWorkspaceReadOnly(id string) (workspace.Workspace, error) {
	if id == "" {
		return workspace.Workspace{}, invalid("缺少 ws 参数")
	}
	return s.WS.GetReadOnly(id)
}

func lookupSessionSource(engine, profile, source string, lookup func(sessions.Selection) (sessions.Session, bool, error), find func(string) (model.Profile, error)) (sessions.Session, bool, error) {
	sess, ok, err := lookup(sessions.Selection{Source: source})
	var ambiguous *sessions.AmbiguousError
	if source != "" || profile == "" || !errors.As(err, &ambiguous) {
		return sess, ok, err
	}
	selection, err := sessionSelection(engine, profile, source, find)
	if err != nil {
		return sessions.Session{}, false, err
	}
	return lookup(selection)
}

// sessionSelection uses a profile only to disambiguate native source homes.
// An explicit source wins; the existing launch/home checks still validate the
// selected profile afterwards. A cross-engine handoff target is not a source.
func (s *Server) sessionSelection(engine, profile, source string) (sessions.Selection, error) {
	return sessionSelection(engine, profile, source, findSnapshotProfile)
}

func findSnapshotProfile(name string) (model.Profile, error) {
	profiles, err := providers.SnapshotProfiles()
	if err != nil {
		return model.Profile{}, err
	}
	return findProfileIn(profiles, name)
}

func sessionSelection(engine, profile, source string, find func(string) (model.Profile, error)) (sessions.Selection, error) {
	selection := sessions.Selection{Source: source}
	if source != "" || profile == "" {
		return selection, nil
	}
	p, err := find(profile)
	if err != nil {
		return selection, err
	}
	if engine != "" && engine != p.Engine {
		return selection, nil
	}
	home, _ := providers.EffectiveHome(p)
	selection.Engine, selection.Home = p.Engine, home
	return selection, nil
}

package server

import (
	"context"
	"errors"
	"net/http"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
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
		if other.Engine == sess.Engine && other.ID == sess.ID && providers.SameSessionDir(other.Home, sess.Home) && sessions.SessionSource(other) != sessions.SessionSource(sess) {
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
	home := providers.SessionDir(providers.TranscriptHome(engine, binding.Transcript))
	transcript := providers.SessionDir(binding.Transcript)
	if home == "" || transcript == "" {
		return ""
	}
	return sessions.SessionSource(sessions.Session{Engine: engine, ID: binding.SessionID, Home: home, Transcript: transcript})
}

func manualSessionSource(ms providers.ManualSession) string {
	return sessionSourceOf(ms.Engine, providers.Binding{SessionID: ms.ID, Transcript: ms.Transcript})
}

// lookupSession keeps unique-source reads independent of profile validity.
// Only an ambiguous ID needs a profile's engine/home to select its source;
// launch callers still validate the target CLI after this lookup.
func (s *Server) lookupSession(ctx context.Context, engine, id, profile, source string) (sessions.Session, bool, error) {
	return s.lookupSessionWithEnv(ctx, engine, id, profile, source, s.loginEnvSnapshot(), findProfile)
}

func (s *Server) lookupSessionWithEnv(ctx context.Context, engine, id, profile, source string, env []string, find func(string) (model.Profile, error)) (sessions.Session, bool, error) {
	s.addProfileHomes()
	// The index starts with the daemon's environment. Include homes from
	// this login before scanning, including when no engine was specified.
	if len(env) != 0 {
		for _, name := range []string{"claude", "codex"} {
			if engine == "" || engine == name {
				home, _ := providers.NativeHomePath(model.Profile{Engine: name}, env)
				s.sessions.AddHome(name, home)
			}
		}
	}
	return lookupSessionSource(engine, profile, source, func(selection sessions.Selection) (sessions.Session, bool, error) {
		return s.sessions.Lookup(ctx, engine, id, selection)
	}, find, env)
}

// Detail reads select only published records; Lookup would refresh the
// persistent index. Adding configured homes changes process-local inputs only.
func (s *Server) lookupSessionReadOnly(_ context.Context, engine, id, profile, source string) (sessions.Session, bool, error) {
	s.addProfileHomes()
	list, _ := s.sessions.Snapshot()
	return lookupSessionSource(engine, profile, source, func(selection sessions.Selection) (sessions.Session, bool, error) {
		return s.sessions.SelectSnapshot(list, engine, id, selection)
	}, findSnapshotProfile, s.loginEnvSnapshot())
}

// An external detail can be present in the index, the observed report, or
// both. Keep the matching records for native commands, which must also
// reject multiple transcripts in the selected home.
func (s *Server) lookupExternalSessionReadOnly(engine, id, profile, source string) (sessions.Session, []sessions.Session, bool, error) {
	indexed, _ := s.sessions.Snapshot()
	var records []sessions.Session
	readable := map[string]bool{}
	add := func(record sessions.Session, bound bool) {
		if record.ID != id || (engine != "" && record.Engine != engine) {
			return
		}
		key := sessions.SessionSource(record)
		if _, exists := readable[key]; !exists {
			records = append(records, record)
		}
		readable[key] = readable[key] || bound
	}
	for _, record := range indexed {
		if record.ID == id {
			add(record, s.sessions.HasHome(record))
		}
	}
	if s.external != nil {
		rep, _, _ := s.external.snapshot()
		for _, row := range rep.Sessions {
			add(row.RecordCandidate())
		}
	}
	sess, ok, err := lookupSessionSource(engine, profile, source, func(selection sessions.Selection) (sessions.Session, bool, error) {
		return sessions.Select(records, engine, id, selection)
	}, findSnapshotProfile, s.loginEnvSnapshot())
	return sess, records, ok && readable[sessions.SessionSource(sess)], err
}

// Answer and resume-command links work before the first list request.
// Refresh once, then select from the same sources for both endpoints.
func (s *Server) requestedSession(w http.ResponseWriter, r *http.Request) (sessions.Session, []sessions.Session, bool) {
	q := r.URL.Query()
	ws, err := s.workspaceOf(q.Get("ws"))
	if err != nil {
		fail(w, err)
		return sessions.Session{}, nil, false
	}
	engine := q.Get("engine")
	if engine != "claude" && engine != "codex" {
		fail(w, invalid("engine 只能是 claude 或 codex"))
		return sessions.Session{}, nil, false
	}
	id, profile, source := r.PathValue("id"), q.Get("profile"), q.Get("source")
	external := q.Get("external") == "1"
	var sess sessions.Session
	var records []sessions.Session
	var ok bool
	if external {
		s.addProfileHomes()
		if err = s.sessions.Scan(r.Context()); err == nil {
			sess, records, ok, err = s.lookupExternalSessionReadOnly(engine, id, profile, source)
		}
	} else {
		sess, ok, err = s.lookupSession(r.Context(), engine, id, profile, source)
	}
	if err != nil {
		fail(w, err)
		return sessions.Session{}, nil, false
	}
	if !ok || (!external && newSessionScope(ws).context(sess.CWD) == "") {
		writeError(w, http.StatusNotFound, errors.New("没有这个工作区的会话"))
		return sessions.Session{}, nil, false
	}
	return sess, records, true
}

func (s *Server) sessionWorkspaceReadOnly(id string) (workspace.Workspace, error) {
	if id == "" {
		return workspace.Workspace{}, invalid("缺少 ws 参数")
	}
	return s.WS.GetReadOnly(id)
}

func lookupSessionSource(engine, profile, source string, lookup func(sessions.Selection) (sessions.Session, bool, error), find func(string) (model.Profile, error), env []string) (sessions.Session, bool, error) {
	sess, ok, err := lookup(sessions.Selection{Source: source})
	var ambiguous *sessions.AmbiguousError
	if source != "" || profile == "" || !errors.As(err, &ambiguous) {
		return sess, ok, err
	}
	selection, err := sessionSelection(engine, profile, source, find, env)
	if err != nil {
		return sessions.Session{}, false, err
	}
	return lookup(selection)
}

// sessionSelection uses a profile only to disambiguate native source homes.
// An explicit source wins; the existing launch/home checks still validate the
// selected profile afterwards. A cross-engine handoff target is not a source.
func (s *Server) sessionSelection(engine, profile, source string) (sessions.Selection, error) {
	return sessionSelection(engine, profile, source, findSnapshotProfile, s.loginEnvSnapshot())
}

func findSnapshotProfile(name string) (model.Profile, error) {
	profiles, err := providers.SnapshotProfiles()
	if err != nil {
		return model.Profile{}, err
	}
	return findProfileIn(profiles, name)
}

func sessionSelection(engine, profile, source string, find func(string) (model.Profile, error), env []string) (sessions.Selection, error) {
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
	home, _ := providers.EffectiveHome(p, env)
	selection.Engine, selection.Home = p.Engine, home
	return selection, nil
}

package server

import (
	"errors"
	"net/http"
	"path/filepath"

	"loom/internal/agent/providers"
	"loom/internal/sessions"
)

// nativeResumeCommand is also used by session details. It uses the same
// profile/home checks as an actual resume and quotes cwd, env and argv. It
// only returns text: observing an exit never launches or writes to a CLI.
func (s *Server) nativeResumeCommand(sess sessions.Session, name string) (string, error) {
	profile, err := s.sessionProfile(name, sess, sessionPreparation{profiles: providers.SnapshotProfiles, runs: newestRunsBySession})
	if err != nil {
		return "", err
	}
	if err := checkSessionHome(sess, profile); err != nil {
		return "", err
	}
	if err := s.checkNativeSessionSource(sess); err != nil {
		return "", err
	}
	args := append([]string{profile.Command}, profile.Args...)
	if sess.Engine == "claude" {
		args = append(args, "--resume", sess.ID)
	} else {
		args = append(args, "resume", sess.ID)
	}
	env := "CLAUDE_CONFIG_DIR"
	if sess.Engine == "codex" {
		env = "CODEX_HOME"
	}
	command := "env " + shellQuote(append([]string{env + "=" + sess.Home}, args...))
	if filepath.IsAbs(sess.CWD) {
		command = "cd " + shellQuote([]string{sess.CWD}) + " && " + command
	}
	return command, nil
}

func (s *Server) sessionResumeCommand(w http.ResponseWriter, r *http.Request) {
	ws, err := s.workspaceOf(r.URL.Query().Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	engine := r.URL.Query().Get("engine")
	if engine != "claude" && engine != "codex" {
		fail(w, invalid("engine 只能是 claude 或 codex"))
		return
	}
	sess, ok, err := s.lookupSession(r.Context(), engine, r.PathValue("id"), r.URL.Query().Get("profile"), r.URL.Query().Get("source"))
	if err != nil {
		fail(w, err)
		return
	}
	if !ok || (newSessionScope(ws).context(sess.CWD) == "" && r.URL.Query().Get("external") != "1") {
		writeError(w, http.StatusNotFound, errors.New("没有这个工作区的会话"))
		return
	}
	command, err := s.nativeResumeCommand(sess, r.URL.Query().Get("profile"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Command string `json:"command"`
	}{command})
}

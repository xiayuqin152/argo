package server

import (
	"net/http"
	"path/filepath"

	"loom/internal/agent/providers"
	"loom/internal/sessions"
)

// nativeResumeCommand is also used by session details. It uses the same
// profile/home checks as an actual resume and quotes cwd, env and argv. It
// only returns text: observing an exit never launches or writes to a CLI.
func (s *Server) nativeResumeCommand(sess sessions.Session, name string, sources ...sessions.Session) (string, error) {
	// A live file descriptor can identify a transcript outside a known
	// native layout. An empty HOME would let the CLI choose a different copy.
	if sess.Home == "" {
		return "", invalid("无法确定原生会话目录，无法复制续接命令")
	}
	profile, err := s.sessionProfile(name, sess, sessionPreparation{profiles: providers.SnapshotProfiles, runs: newestRunsBySession})
	if err != nil {
		return "", err
	}
	if err := checkSessionHome(sess, profile, s.loginEnvSnapshot()); err != nil {
		return "", err
	}
	if sources == nil {
		sources, _ = s.sessions.Snapshot()
	}
	if err := checkNativeSessionSourceIn(sources, sess); err != nil {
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
	home := env + "=" + sess.Home
	// Both the receiving shell and the login shell can interpret cd
	// logically. Use the directory verified for this native record.
	cwd := providers.SessionDir(sess.CWD)
	if sess.CWD != "" && cwd == "" {
		return "", invalid("无法确定原会话的工作目录，无法复制续接命令")
	}
	if profile.Alias {
		args = providers.LoginShellCommandIn(cwd, args, home)
	} else if filepath.IsAbs(profile.Path) {
		// The terminal receiving the copied command may have a different PATH.
		args[0] = profile.Path
	}
	command := shellQuote(append([]string{"env", home}, args...))
	if cwd != "" {
		command = "cd " + shellQuote([]string{cwd}) + " && " + command
	}
	return command, nil
}

func (s *Server) sessionResumeCommand(w http.ResponseWriter, r *http.Request) {
	sess, records, ok := s.requestedSession(w, r)
	if !ok {
		return
	}
	command, err := s.nativeResumeCommand(sess, r.URL.Query().Get("profile"), records...)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Command string `json:"command"`
	}{command})
}

package sessions

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SourceReadError describes a failure observed by the ordinary scanner. It
// does not probe homes or transcripts separately to infer their readability.
type SourceReadError struct {
	Engine string `json:"engine"`
	Home   string `json:"home"`
	Path   string `json:"path"`
	Error  string `json:"error"`
}

func (e SourceReadError) affects(s Session) bool {
	return s.Engine == e.Engine && s.Home == e.Home &&
		(s.Transcript == e.Path || strings.HasPrefix(s.Transcript, e.Path+string(filepath.Separator)))
}

func readFailure(path string, err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return err
	}
	return &os.PathError{Op: "read", Path: path, Err: err}
}

// recordSourceReadError retains only the failed portion's last good records;
// successfully enumerated portions can still remove genuinely deleted files.
func (ix *Index) recordSourceReadError(engine, home string, err error, next map[string]*fileState) {
	ix.recordSourceReadErrorFrom(engine, home, err, ix.states, next)
}

func (ix *Index) recordSourceReadErrorFrom(engine, home string, err error, prevStates, next map[string]*fileState) {
	if group, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range group.Unwrap() {
			ix.recordSourceReadErrorFrom(engine, home, child, prevStates, next)
		}
		return
	}
	failure := SourceReadError{Engine: engine, Home: home, Path: home, Error: err.Error()}
	var pe *os.PathError
	if errors.As(err, &pe) {
		failure.Path = pe.Path
	}
	for path, st := range prevStates {
		if failure.affects(Session{Engine: st.Engine, Home: st.Home, Transcript: path}) {
			next[path] = st
		}
	}
	ix.vaultMu.Lock()
	defer ix.vaultMu.Unlock()
	ix.vaultStatus.SourceErrors = append(ix.vaultStatus.SourceErrors, failure)
	message := fmt.Sprintf("%s %s: %s", engine, home, failure.Error)
	if ix.vaultStatus.Error == "" {
		ix.vaultStatus.Error = "读取会话来源失败：" + message
	} else {
		ix.vaultStatus.Error += "; " + message
	}
}

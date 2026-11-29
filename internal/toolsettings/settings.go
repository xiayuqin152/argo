// Package toolsettings is the tiny Agent-tools switch shared by Argo's
// tool-server settings (browser, phone): one JSON file in Argo's private
// state directory holding {"agentTools":true}, default on, atomic writes.
package toolsettings

import (
	"encoding/json"
	"net/http"
	"path/filepath"

	"loom/internal/apierr"
	"loom/internal/statefile"
)

// Store is one tool server's settings file.
type Store struct {
	Dir  string          // Argo's private directory for this feature
	Kind *statefile.Kind // the file's schema and label (D68); see NewKind
}

// NewKind registers the settings file of a feature whose directory is
// glob's directory, e.g. NewKind("browser", "浏览器", "browser/settings.json").
// Version 0 is the A2 file without a version field.
func NewKind(class, label, glob string) *statefile.Kind {
	return statefile.Register(statefile.Kind{
		Text: statefile.NoText,
		Name: class + "-settings", Class: class, Label: label + "设置",
		Root: statefile.StateRoot, Glob: glob, Current: 1, Legacy: 1,
		Steps: []statefile.Step{{From: 0, Up: statefile.SameShape}},
	})
}

type file struct {
	Version    int   `json:"version"`
	AgentTools *bool `json:"agentTools"`
}

func (s Store) Path() string { return filepath.Join(s.Dir, "settings.json") }

// AgentTools reads the switch; a missing file is the default (on). A file
// that cannot be read (also an empty one) is set aside and the switch reads
// off, on every later read too, until the user sets it again: it grants
// Agents tools, so it must not fail open.
func (s Store) AgentTools() (bool, error) {
	doc, err := s.Kind.Load(s.Path())
	if err != nil {
		return false, err
	}
	if doc.Data == nil {
		return doc.Warning == nil && !statefile.SetAside(s.Path()), nil
	}
	var v file
	if err := json.Unmarshal(doc.Data, &v); err != nil {
		_, err = s.Kind.Reject(s.Path(), doc, err)
		return false, err
	}
	if v.AgentTools == nil {
		return true, nil
	}
	return *v.AgentTools, nil
}

// Save writes the switch atomically.
func (s Store) Save(agentTools bool) error {
	return s.Kind.Write(s.Path(), file{Version: s.Kind.Current, AgentTools: &agentTools})
}

// Get answers GET /api/<feature>/settings.
func (s Store) Get(w http.ResponseWriter) {
	v, err := s.AgentTools()
	if err != nil {
		JSONError(w, err)
		return
	}
	JSON(w, view(v))
}

// Put answers PUT /api/<feature>/settings, rejecting a missing field.
func (s Store) Put(w http.ResponseWriter, r *http.Request) {
	var v struct {
		AgentTools *bool `json:"agentTools"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&v); err != nil || v.AgentTools == nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]any{"error": "需要 agentTools"})
		return
	}
	if err := s.Save(*v.AgentTools); err != nil {
		JSONError(w, err)
		return
	}
	JSON(w, view(*v.AgentTools))
}

// view is the settings answer: the value and the default a missing file reads.
func view(agentTools bool) map[string]any {
	return map[string]any{"agentTools": agentTools, "defaults": map[string]bool{"agentTools": true}}
}

// JSON writes v as a JSON response.
func JSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(v)
}

// JSONError writes err as a 500 JSON response.
func JSONError(w http.ResponseWriter, err error) {
	apierr.Write(w, http.StatusInternalServerError, err)
}

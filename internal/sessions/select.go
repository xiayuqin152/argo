package sessions

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"loom/internal/agent/providers"
)

// Selection narrows a native ID to an indexed physical source. Source is an
// opaque SessionSource value, never a path. Engine/Home describe an explicitly
// chosen profile and disambiguate only when Source is absent.
type Selection struct {
	Source string
	Engine string
	Home   string
}

var ErrSourceChanged = errors.New("会话来源不存在或已变化，请刷新列表后重新选择 source")

type SourceChoice struct {
	Source     string `json:"source"`
	Engine     string `json:"engine"`
	ID         string `json:"id"`
	Home       string `json:"home"`
	Transcript string `json:"logPath"`
}

type AmbiguousError struct {
	Choices []SourceChoice
}

func (e *AmbiguousError) Error() string {
	choices := make([]string, 0, len(e.Choices))
	for _, c := range e.Choices {
		choices = append(choices, fmt.Sprintf("%s (%s, %s)", c.Source, c.Engine, c.Home))
	}
	return "会话 ID 有多个来源，请用 --source 或匹配会话目录的 --profile 选择；可选 source：" + strings.Join(choices, "；")
}

// SelectSnapshot rejects a stale physical home without refreshing the index.
// Check after selection so a stale row cannot hide a duplicate ID.
func (ix *Index) SelectSnapshot(list []Session, engine, id string, selection Selection) (Session, bool, error) {
	s, ok, err := Select(list, engine, id, selection)
	if ok && !ix.HasHome(s) {
		return Session{}, false, ErrSourceChanged
	}
	return s, ok, err
}

// Select uses only indexed records. Recency orders the list but never chooses
// between physical sources. A unique source keeps the original profile/home
// validation in its caller, including a mismatching explicit profile.
func Select(list []Session, engine, id string, selection Selection) (Session, bool, error) {
	var matches []Session
	for _, s := range list {
		if s.ID == id && (engine == "" || s.Engine == engine) {
			matches = append(matches, s)
		}
	}
	if len(matches) == 0 {
		return Session{}, false, nil
	}
	if selection.Source != "" {
		for _, s := range matches {
			if SessionSource(s) == selection.Source {
				return s, true, nil
			}
		}
		return Session{}, false, ErrSourceChanged
	}
	if len(matches) > 1 && selection.Home != "" {
		var byHome []Session
		for _, s := range matches {
			if s.Engine == selection.Engine && providers.SameSessionDir(s.Home, selection.Home) {
				byHome = append(byHome, s)
			}
		}
		if len(byHome) > 0 {
			matches = byHome
		}
	}
	if len(matches) == 1 {
		return matches[0], true, nil
	}
	err := &AmbiguousError{Choices: make([]SourceChoice, 0, len(matches))}
	for _, s := range matches {
		err.Choices = append(err.Choices, SourceChoice{Source: SessionSource(s), Engine: s.Engine, ID: s.ID, Home: s.Home, Transcript: s.Transcript})
	}
	sort.Slice(err.Choices, func(i, j int) bool { return err.Choices[i].Source < err.Choices[j].Source })
	return Session{}, false, err
}

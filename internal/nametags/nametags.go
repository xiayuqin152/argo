// Package nametags is the FT67-02 same-title suffix rule on the server side:
// Agents with the same title in one workspace get the shortest suffix that
// tells them apart, tried in a fixed order: worktree, then CLI, then start
// time (HH:MM). Display only; a stored title never changes. web/js/name-tags.js
// and LoomKit's AgentNameTags are the same function; all three run the cases
// in mac/Tests/LoomKitTests/Fixtures/name-tags.json. The daily review and the
// usage statistics use it (FT143-03).
package nametags

import (
	"path/filepath"
	"strings"
	"time"
)

// Item is one Agent. Group is its workspace.
type Item struct {
	Key   string `json:"key"`
	Group string `json:"group"`
	Title string `json:"title"`
	Place string `json:"place"`
	CLI   string `json:"cli"`
	Time  string `json:"time"`
}

func (it Item) field(f string) string {
	switch f {
	case "place":
		return it.Place
	case "cli":
		return it.CLI
	}
	return it.Time
}

var fields = []string{"place", "cli", "time"}

// Tags returns key → suffix for every item whose title is shared in its
// group; a unique or empty title has no entry. A field with one value for the
// whole group says nothing and is skipped; fields are added in order until
// every member reads differently.
func Tags(items []Item) map[string]string {
	groups := map[string][]Item{}
	order := []string{}
	for _, it := range items {
		if it.Title == "" {
			continue
		}
		g := it.Group + "\x00" + it.Title
		if _, ok := groups[g]; !ok {
			order = append(order, g)
		}
		groups[g] = append(groups[g], it)
	}
	out := map[string]string{}
	for _, g := range order {
		members := groups[g]
		if len(members) < 2 {
			continue
		}
		used := []string{}
		for _, f := range fields {
			values := map[string]bool{}
			for _, m := range members {
				values[m.field(f)] = true
			}
			if len(values) < 2 {
				continue
			}
			used = append(used, f)
			read := map[string]bool{}
			for _, m := range members {
				parts := make([]string, len(used))
				for i, u := range used {
					parts[i] = m.field(u)
				}
				read[strings.Join(parts, "\x00")] = true
			}
			if len(read) == len(members) {
				break
			}
		}
		for _, m := range members {
			parts := []string{}
			for _, u := range used {
				if v := m.field(u); v != "" {
					parts = append(parts, v)
				}
			}
			if tag := strings.Join(parts, " · "); tag != "" {
				out[m.Key] = tag
			}
		}
	}
	return out
}

// ContextName is the worktree a terminal context names: a task's name, or
// the last directory of a root context ("root:/w/repos/loom/feat-a" → feat-a).
func ContextName(key string) string {
	if name, ok := strings.CutPrefix(key, "task:"); ok {
		return name
	}
	if p, ok := strings.CutPrefix(key, "root:"); ok {
		p = strings.TrimRight(p, "/")
		if i := strings.LastIndex(p, "/"); i >= 0 {
			return p[i+1:]
		}
		return p
	}
	return ""
}

// Place is the worktree of a directory: the last element of the longest
// workspace root holding cwd, as the page's root context would name it; ""
// when no root holds it.
func Place(roots []string, cwd string) string {
	best := ""
	for _, r := range roots {
		r = strings.TrimRight(r, "/")
		if r == "" {
			continue
		}
		c := strings.TrimRight(cwd, "/")
		if (c == r || strings.HasPrefix(c, r+"/")) && len(r) > len(best) {
			best = r
		}
	}
	if best == "" {
		return ""
	}
	return filepath.Base(best)
}

// Clock is a start time as the suffix shows it, HH:MM in loc; "" for none.
func Clock(t time.Time, loc *time.Location) string {
	if t.IsZero() {
		return ""
	}
	if loc == nil {
		loc = time.Local
	}
	return t.In(loc).Format("15:04")
}

// Join is how a title and its suffix read together (sidebar-model taggedName).
func Join(title, tag string) string {
	if tag == "" {
		return title
	}
	return title + " · " + tag
}

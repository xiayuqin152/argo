package statefile

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
)

// Range is the state versions one build reads: it writes Current and
// upgrades anything from Min.
type Range struct {
	Min     int `json:"min"`
	Current int `json:"current"`
}

// Declared is this build's compatibility declaration (`loomd version
// --json` → state), one entry per user-state kind.
func Declared() map[string]Range {
	out := map[string]Range{}
	for _, k := range Kinds() {
		if !k.Cache {
			out[k.Name] = Range{Min: k.Min(), Current: k.Current}
		}
	}
	return out
}

// Problem is a file another build could not read as it is.
type Problem struct {
	Kind    string `json:"kind"`
	Class   string `json:"class"`
	Path    string `json:"path"`
	Version int    `json:"version"`
	Range   Range  `json:"range"`
	Message string `json:"message"`
}

// CheckReadable compares the user state on disk with target, the
// declaration of the build about to run. A nil target is a build from
// before declarations existed: it is taken to read each kind's Legacy
// version. Kinds the target does not declare are ignored (it does not read
// them). Unreadable bytes are not a compatibility problem: every build
// quarantines them.
func CheckReadable(d Dirs, target map[string]Range) ([]Problem, error) {
	var out []Problem
	for _, k := range Kinds() {
		if k.Cache {
			continue
		}
		r, ok := Range{Min: 0, Current: k.Legacy}, true
		if target != nil {
			r, ok = target[k.Name]
		}
		if !ok {
			continue
		}
		list, err := d.files(k)
		if err != nil {
			return nil, err
		}
		for _, p := range list {
			b, err := os.ReadFile(p)
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return nil, err
			}
			b = bytes.TrimSpace(b)
			if len(b) == 0 {
				continue
			}
			v, err := versionOf(b)
			if err != nil {
				continue
			}
			switch {
			case v > r.Current:
				out = append(out, Problem{Kind: k.Name, Class: k.Class, Path: p, Version: v, Range: r,
					Message: fmt.Sprintf("%s是版本 %d，要安装的 Argo 最高只认 %d（%s）", k.Label, v, r.Current, p)})
			case v < r.Min:
				out = append(out, Problem{Kind: k.Name, Class: k.Class, Path: p, Version: v, Range: r,
					Message: fmt.Sprintf("%s是版本 %d，要安装的 Argo 只能从 %d 升级（%s）", k.Label, v, r.Min, p)})
			}
		}
	}
	return out, nil
}

// PutBack makes the state readable by target before it runs (a rollback,
// BG53-01): each file CheckReadable names is replaced by the newest snapshot
// copy, else the newest <file>.pre-v*-* original, at a version target reads.
// It returns the files put back and, for the others (nothing to replace them
// with, or the write failed), why; those are left as they are.
func PutBack(d Dirs, target map[string]Range) (put, failed []string, err error) {
	problems, err := CheckReadable(d, target)
	if err != nil || len(problems) == 0 {
		return nil, nil, err
	}
	snaps, err := Snapshots(d)
	if err != nil {
		return nil, nil, err
	}
	for _, p := range problems {
		b, from := olderCopy(d, kindNamed(p.Kind), p.Path, p.Range, snaps)
		if b == nil {
			failed = append(failed, fmt.Sprintf("%s：没有能用的旧副本（%s）", p.Path, p.Message))
			continue
		}
		if err := WriteAtomic(p.Path, b); err != nil {
			failed = append(failed, fmt.Sprintf("%s：%v", p.Path, err))
			continue
		}
		log.Printf("statefile: %s 换回为 %s（版本 %d 旧版本读不了）", p.Path, from, p.Version)
		put = append(put, p.Path)
	}
	return put, failed, nil
}

// olderCopy is the newest copy of path at a version in r, and where it is.
func olderCopy(d Dirs, k *Kind, path string, r Range, snaps []Snapshot) ([]byte, string) {
	fits := func(b []byte) bool {
		v, err := versionOf(bytes.TrimSpace(b))
		return err == nil && len(bytes.TrimSpace(b)) > 0 && v >= r.Min && v <= r.Current
	}
	if rel, ok := relTo(d.root(k.Root), path); ok {
		for _, s := range snaps {
			for _, f := range s.Files {
				if f.Kind != k.Name || f.Rel != rel {
					continue
				}
				if b, err := os.ReadFile(filepath.Join(s.Dir, string(f.Root), filepath.FromSlash(f.Rel))); err == nil && fits(b) {
					return b, "备份 " + s.ID
				}
			}
		}
	}
	originals, _ := filepath.Glob(escapeGlob(path) + ".pre-v*-*")
	sort.Sort(sort.Reverse(sort.StringSlice(originals))) // the name carries the time
	for _, o := range originals {
		if b, err := os.ReadFile(o); err == nil && fits(b) {
			return b, o
		}
	}
	return nil, ""
}

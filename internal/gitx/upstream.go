package gitx

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
)

// ParseConfigUpstreams parses every [branch "<name>"] section in raw git config
// bytes and returns a map of branch name → upstream ref path. Split or repeated
// sections accumulate remote/merge across the entire file (including empty-value
// overrides and remote = .).
func ParseConfigUpstreams(raw []byte) map[string]string {
	type branchTrack struct {
		remote string
		merge  string
	}
	var branches map[string]branchTrack
	var curBranch string
	inBranch := false

	for len(raw) > 0 {
		var line []byte
		if nl := bytes.IndexByte(raw, '\n'); nl >= 0 {
			line = raw[:nl]
			raw = raw[nl+1:]
		} else {
			line = raw
			raw = nil
		}
		t := bytes.TrimSpace(line)
		if len(t) == 0 || t[0] == '#' || t[0] == ';' {
			continue
		}
		if t[0] == '[' {
			section := t[1:]
			if len(section) > 0 && section[len(section)-1] == ']' {
				section = section[:len(section)-1]
			}
			name, sub, hasSub := bytes.Cut(section, []byte{' '})
			if hasSub && bytes.EqualFold(name, []byte("branch")) {
				curBranch = string(bytes.Trim(bytes.TrimSpace(sub), `"`))
				inBranch = true
			} else {
				inBranch = false
			}
			continue
		}
		if !inBranch {
			continue
		}
		key, value, found := bytes.Cut(t, []byte{'='})
		if !found {
			continue
		}
		k := bytes.TrimSpace(key)
		var isRemote, isMerge bool
		if bytes.EqualFold(k, []byte("remote")) {
			isRemote = true
		} else if bytes.EqualFold(k, []byte("merge")) {
			isMerge = true
		} else {
			continue
		}
		if branches == nil {
			branches = make(map[string]branchTrack)
		}
		bt := branches[curBranch]
		val := string(bytes.TrimSpace(value))
		if isRemote {
			bt.remote = val
		} else if isMerge {
			bt.merge = val
		}
		branches[curBranch] = bt
	}

	if len(branches) == 0 {
		return nil
	}
	const heads = "refs/heads/"
	var out map[string]string
	for br, bt := range branches {
		if bt.remote == "" || bt.merge == "" {
			continue
		}
		var up string
		if bt.remote == "." {
			up = bt.merge // a local upstream branch
		} else if suffix, ok := strings.CutPrefix(bt.merge, heads); ok {
			up = "refs/remotes/" + bt.remote + "/" + suffix
		}
		if up != "" {
			if out == nil {
				out = make(map[string]string, len(branches))
			}
			out[br] = up
		}
	}
	return out
}

// UpstreamRefPath parses branch.<name>.remote/merge from the repository
// config. It is the ref ahead/behind is measured against; the default fetch
// refspec puts it at refs/remotes/<remote>/<branch>.
func UpstreamRefPath(commonDir, branchRef string) string {
	const heads = "refs/heads/"
	branch, ok := strings.CutPrefix(branchRef, heads)
	if !ok || branch == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(commonDir, "config"))
	if err != nil {
		return ""
	}
	return ParseConfigUpstreams(raw)[branch]
}

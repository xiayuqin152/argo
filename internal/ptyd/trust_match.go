package ptyd

import (
	"os"
	"path/filepath"
	"strings"
)

// The native Claude trust screen is the only startup prompt this daemon
// recognizes. It is matched on the full visible screen produced by the
// approved VT emulator; this is not a generic substring or permission-prompt
// matcher.

const (
	claudeTrustQuick = "Quick safety check: Is this a project you created or one you trust? (Like your own code, a well-known open source project, or work from your team). If not, take a moment to review what's in this folder first."
	claudeTrustAble  = "Claude Code'll be able to read, edit, and execute files here."
)

type trustAction int

const (
	trustActionNone trustAction = iota
	trustActionDown
	trustActionEnter
	trustActionComposer
	trustActionReject
)

type trustMatch struct {
	action trustAction
	reason string
}

func claudeTrustMatchText(text, cwd string) trustMatch {
	lines := strings.Split(text, "\n")
	// A current composer wins over trust text left in scrollback/history.
	if claudeComposer(lines) {
		return trustMatch{action: trustActionComposer}
	}
	if m, ok := claudeTrustMatchV2(lines, cwd); ok {
		return m
	}
	access := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "Accessing workspace:" {
			access = i
			break
		}
	}
	if access < 0 {
		return trustMatch{action: trustActionNone}
	}

	pathLines := []string{}
	i := access + 1
	for ; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "" {
			continue
		}
		break
	}
	for ; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if t == "" {
			break
		}
		pathLines = append(pathLines, t)
	}
	if len(pathLines) == 0 {
		return trustMatch{action: trustActionNone}
	}
	pathOK := trustPathMatches(pathLines, cwd)

	quick := -1
	for j := i; j < len(lines); j++ {
		if strings.HasPrefix(strings.TrimSpace(lines[j]), "Quick safety check:") {
			quick = j
			break
		}
	}
	if quick < 0 {
		return trustMatch{action: trustActionNone}
	}
	quickText := normalizeTrustBlock(lines[quick:])
	able := -1
	for j := quick; j < len(lines); j++ {
		if strings.HasPrefix(strings.TrimSpace(lines[j]), "Claude Code'll be able to read") {
			able = j
			break
		}
	}
	ableText := ""
	if able >= 0 {
		ableText = normalizeTrustBlock(lines[able:])
	}
	security := exactTrustLine(lines, "Security guide")
	noExit := focusedTrustLine(lines, "No, exit")
	yesTrust := exactTrustLine(lines, "Yes, I trust this folder")
	yesFocused := focusedTrustLine(lines, "Yes, I trust this folder")
	if yesTrust < 0 {
		yesTrust = yesFocused
	}
	footer := exactTrustLine(lines, "Enter to confirm · Esc to cancel")
	unsafeGrants := hasUnsafeTrustGrants(lines, false)
	if quickText != claudeTrustQuick || ableText != claudeTrustAble ||
		security < 0 || yesTrust < 0 || footer < 0 {
		return trustMatch{action: trustActionNone}
	}
	if !pathOK {
		return trustMatch{action: trustActionReject, reason: "directory in native trust screen does not match the selected cwd"}
	}
	if unsafeGrants {
		return trustMatch{action: trustActionReject, reason: "native trust screen also grants project settings or additional directories"}
	}
	if noExit >= 0 {
		return trustMatch{action: trustActionDown}
	}
	if yesFocused >= 0 {
		return trustMatch{action: trustActionEnter}
	}
	return trustMatch{action: trustActionNone}
}

func isForbiddenTrustDir(p string) bool {
	c := filepath.Clean(p)
	if c == "/" {
		return true
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cleanHome := filepath.Clean(home)
		if c == cleanHome {
			return true
		}
		if rh, err := filepath.EvalSymlinks(cleanHome); err == nil && c == filepath.Clean(rh) {
			return true
		}
	}
	return false
}

func trustPathMatches(lines []string, cwd string) bool {
	cleanCwd := filepath.Clean(cwd)
	if isForbiddenTrustDir(cleanCwd) {
		return false
	}
	want := []string{cleanCwd}
	if real, err := filepath.EvalSymlinks(cleanCwd); err == nil {
		realClean := filepath.Clean(real)
		if isForbiddenTrustDir(realClean) {
			return false
		}
		want = append(want, realClean)
	}
	joined := []string{strings.Join(lines, ""), strings.Join(lines, " ")}
	for _, candidate := range joined {
		if isForbiddenTrustDir(candidate) {
			continue
		}
		if realCand, err := filepath.EvalSymlinks(candidate); err == nil && isForbiddenTrustDir(realCand) {
			continue
		}
		for _, w := range want {
			if candidate == w {
				return true
			}
		}
	}
	return false
}

func normalizeTrustLines(lines []string) string {
	return strings.Join(strings.Fields(strings.Join(lines, " ")), " ")
}

func hasUnsafeTrustGrants(lines []string, includeHome bool) bool {
	joined := strings.ToLower(normalizeTrustLines(lines))
	if strings.Contains(joined, "this folder adds") ||
		strings.Contains(joined, "this folder runs commands") ||
		strings.Contains(joined, "will apply without asking") ||
		strings.Contains(joined, "no, continue without these permissions") {
		return true
	}
	return includeHome && strings.Contains(joined, "my home folder")
}

func exactTrustLine(lines []string, want string) int {
	for i, line := range lines {
		if strings.TrimSpace(line) == want {
			return i
		}
	}
	return -1
}

func focusedTrustLine(lines []string, want string) int {
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "❯") && strings.TrimSpace(strings.TrimPrefix(t, "❯")) == want {
			return i
		}
	}
	return -1
}

func normalizeTrustBlock(lines []string) string {
	parts := []string{}
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" {
			if len(parts) > 0 {
				break
			}
			continue
		}
		parts = append(parts, t)
	}
	return strings.Join(strings.Fields(strings.Join(parts, " ")), " ")
}

func exactTrustLineFold(lines []string, want string) int {
	for i, line := range lines {
		if strings.EqualFold(strings.TrimSpace(line), want) {
			return i
		}
	}
	return -1
}

// claudeTrustMatchV2 handles Claude Code 2.1.358+'s redesigned workspace trust
// screen ("Trust this folder?" / "Trust this repository..."), while refusing
// broadened scopes ("and your home folder", project permissions, or extra dirs).
func claudeTrustMatchV2(lines []string, cwd string) (trustMatch, bool) {
	headingIdx := -1
	broadHome := false
	for i, line := range lines {
		t := strings.TrimSpace(line)
		switch {
		case t == "Trust this folder?" || t == "Trust this repository?":
			headingIdx = i
		case strings.HasPrefix(t, "Trust this "):
			block := strings.ToLower(normalizeTrustBlock(lines[i:]))
			if strings.Contains(block, "home folder?") {
				headingIdx = i
				broadHome = true
			}
		}
		if headingIdx >= 0 {
			break
		}
	}
	if headingIdx < 0 {
		return trustMatch{}, false
	}
	if broadHome {
		return trustMatch{action: trustActionReject, reason: "native trust screen requests home folder trust"}, true
	}

	i := headingIdx + 1
	for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
		i++
	}
	var pathLines []string
	for ; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if t == "" || strings.HasPrefix(t, "Opened from ") {
			break
		}
		pathLines = append(pathLines, t)
	}
	if len(pathLines) == 0 {
		return trustMatch{action: trustActionNone}, true
	}
	pathOK := trustPathMatches(pathLines, cwd)

	hasFilesNote := false
	for _, line := range lines[headingIdx+1:] {
		if strings.HasPrefix(strings.TrimSpace(line), "Files here can run code without asking.") {
			hasFilesNote = true
			break
		}
	}
	unsafeGrants := hasUnsafeTrustGrants(lines[headingIdx+1:], true)
	noExit := focusedTrustLine(lines, "No, exit")
	yesFolder := exactTrustLine(lines, "Yes, I trust this folder")
	yesFocused := focusedTrustLine(lines, "Yes, I trust this folder")
	if yesFolder < 0 {
		yesFolder = exactTrustLine(lines, "Yes, I trust this repository")
	}
	if yesFocused < 0 {
		yesFocused = focusedTrustLine(lines, "Yes, I trust this repository")
	}
	if yesFolder < 0 {
		yesFolder = yesFocused
	}
	footer := exactTrustLineFold(lines, "Enter to confirm · Esc to cancel")
	if !hasFilesNote || footer < 0 || (yesFolder < 0 && !unsafeGrants) {
		return trustMatch{action: trustActionNone}, true
	}
	if !pathOK {
		return trustMatch{action: trustActionReject, reason: "directory in native trust screen does not match the selected cwd"}, true
	}
	if unsafeGrants {
		return trustMatch{action: trustActionReject, reason: "native trust screen also grants project settings or additional directories"}, true
	}
	if noExit >= 0 {
		return trustMatch{action: trustActionDown}, true
	}
	if yesFocused >= 0 {
		return trustMatch{action: trustActionEnter}, true
	}
	return trustMatch{action: trustActionNone}, true
}

func claudeComposer(lines []string) bool {
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if strings.Contains(t, "auto mode on") || strings.Contains(t, "bypass permissions on") || strings.Contains(t, "? for shortcuts") || strings.HasPrefix(t, "Try \"") {
			return true
		}
	}
	return false
}

package ptyd

import (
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
	unsafeGrants := false
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if strings.Contains(t, "This folder adds") ||
			strings.Contains(t, "This folder runs commands") ||
			strings.Contains(t, "will apply without asking") ||
			strings.Contains(t, "No, continue without these permissions") {
			unsafeGrants = true
		}
	}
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

func trustPathMatches(lines []string, cwd string) bool {
	want := []string{filepath.Clean(cwd)}
	if real, err := filepath.EvalSymlinks(cwd); err == nil {
		want = append(want, filepath.Clean(real))
	}
	joined := []string{strings.Join(lines, ""), strings.Join(lines, " ")}
	for _, candidate := range joined {
		for _, w := range want {
			if candidate == w {
				return true
			}
		}
	}
	return false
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

func claudeComposer(lines []string) bool {
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if strings.Contains(t, "auto mode on") || strings.Contains(t, "bypass permissions on") || strings.Contains(t, "? for shortcuts") || strings.HasPrefix(t, "Try \"") {
			return true
		}
	}
	return false
}

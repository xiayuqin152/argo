package providers

import "strings"

// ChatUserTextWanted exposes the native user-text admission rule for bounded
// block indexing, without cleaning/clipping a body that isn't on the page.
// The ordinary ChatRecord projection remains unchanged.
func ChatUserTextWanted(text string) bool {
	if text == "" || isHarnessInjectedUserText(text) || strings.HasPrefix(strings.TrimSpace(text), "# AGENTS.md") {
		return false
	}
	return UnwrapPastedContent(text) != ""
}

// ChatClaudeLocalCommandWanted reports whether a filtered Claude user text
// block projects as a ChatItem local-command event (<command-name>,
// <local-command-stdout>, or <local-command-stderr>).
func ChatClaudeLocalCommandWanted(text string) bool {
	if !isFilteredChatUserText(text) {
		return false
	}
	_, _, _, ok := claudeLocalCommandEvent(text)
	return ok
}

// ChatClaudeImageWanted reports whether a Claude user/queued image block holds
// a validated base64 raster payload that ChatRecord projects as a ChatItem.
func ChatClaudeImageWanted(block map[string]any) bool {
	_, ok := claudeBase64ChatImage(obj(block), 0)
	return ok
}

package providers

// ChatUserTextWanted exposes the native user-text admission rule for bounded
// block indexing, without cleaning/clipping a body that isn't on the page.
// The ordinary ChatRecord projection remains unchanged.
func ChatUserTextWanted(text string) bool {
	if text == "" || isHarnessInjectedUserText(text) {
		return false
	}
	return UnwrapPastedContent(text) != ""
}

// ChatClaudeLocalCommandWanted reports whether a filtered Claude user text
// block projects as a ChatItem local-command event (<command-name>,
// <local-command-stdout>, or <local-command-stderr>).
func ChatClaudeLocalCommandWanted(text string) bool {
	if !isHarnessInjectedUserText(text) {
		return false
	}
	_, _, _, ok := claudeLocalCommandEvent(text)
	return ok
}

// ChatClaudeImage returns the metadata for a validated user or queued
// image block. The block index can discard the original base64 payload.
func ChatClaudeImage(block map[string]any) (ChatImage, bool) {
	return claudeBase64ChatImage(obj(block), 0)
}

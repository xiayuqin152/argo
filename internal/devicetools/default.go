package devicetools

// DefaultRegistry is the process-wide catalog of Argo's device-tool plugins.
// Tool packages register here at init (see internal/adbtools); native
// protocols that ship inside Argo are marked built-in so they show as ready
// without a download.
var DefaultRegistry = func() *Registry {
	r := NewRegistry()
	// iOS usbmux channel: pure-Go native protocol in internal/channel, no
	// external binary, nothing to install or update.
	r.MarkBuiltin("usbmux")
	return r
}()

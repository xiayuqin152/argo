// Package vscodeext embeds the loom-bridge VS Code extension, which loomd
// installs into Loom's own openvscode-server extensions directory.
package vscodeext

import "embed"

// LoomBridge holds loom-bridge/package.json and its JavaScript modules
// (the tests under loom-bridge/test are not shipped).
//
//go:embed loom-bridge/package.json loom-bridge/*.js loom-bridge/*.css loom-bridge/*.txt loom-bridge/MERMAID_VERSION
var LoomBridge embed.FS

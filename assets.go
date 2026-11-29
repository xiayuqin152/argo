// Package loom holds the web UI embedded into loomd.
package loom

import "embed"

// Web is the static web UI under web/, served by loomd. Only release assets
// are embedded: web/dev/ (mocks, e2e scripts, fixtures and *.test.mjs) must
// never ship in loomd. assets_test.go guards this list.
//
//go:embed web/index.html web/favicon.svg web/css web/js web/vendor web/docs
var Web embed.FS

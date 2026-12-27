// Package loom holds the web UI embedded into loomd.
package loom

import "embed"

// Web is the static web UI under web/, served by loomd. Only release assets
// are embedded: web/dev/ (mocks, e2e scripts, fixtures and *.test.mjs) must
// never ship in loomd. assets_test.go guards this list.
//
//go:embed web/index.html web/favicon.svg web/css web/js web/docs
//go:embed web/vendor/VERSIONS.md web/vendor/fonts web/vendor/icons web/vendor/terminal-themes web/vendor/xterm
//go:embed web/vendor/code-editor/dist web/vendor/code-editor/LICENSES.txt
//go:embed web/vendor/rich-markdown/diff3.mjs web/vendor/rich-markdown/katex.mjs web/vendor/rich-markdown/katex.css web/vendor/rich-markdown/fonts web/vendor/rich-markdown/rich-markdown.mjs web/vendor/rich-markdown/LICENSES.txt
var Web embed.FS

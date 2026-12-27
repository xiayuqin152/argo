# Vendored third-party files

Pinned releases. Unless a bundle is documented below, copied unmodified from the npm tarballs (`npm pack <pkg>@<version>`,
unpacked under /tmp, then copied). Source maps (`*.map`) were not copied; the
`sourceMappingURL` comments that point at them are left as shipped.

| Package | Version | Files here | Source | Integrity (npm `dist.integrity`) | License |
|-|-|-|-|-|-|
| @xterm/xterm | 6.0.0 | `xterm/xterm.mjs`, `xterm/xterm.css` | https://registry.npmjs.org/@xterm/xterm/-/xterm-6.0.0.tgz | sha512-TQwDdQGtwwDt+2cgKDLn0IRaSxYu1tSUjgKarSDkUM0ZNiSRXFpjxEsvc/Zgc5kq5omJ+V0a8/kIM2WD3sMOYg== | MIT, `xterm/LICENSE` |
| @xterm/addon-fit | 0.11.0 | `xterm/addon-fit.mjs` | https://registry.npmjs.org/@xterm/addon-fit/-/addon-fit-0.11.0.tgz | sha512-jYcgT6xtVYhnhgxh3QgYDnnNMYTcf8ElbxxFzX0IZo+vabQqSPAjC3c1wJrKB5E19VwQei89QCiZZP86DCPF7g== | MIT, `xterm/LICENSE.addon-fit` |
| @xterm/addon-search | 0.16.0 | `xterm/addon-search.mjs` | https://registry.npmjs.org/@xterm/addon-search/-/addon-search-0.16.0.tgz | sha512-9OeuBFu0/uZJPu+9AHKY6g/w0Czyb/Ut0A5t79I4ULoU4IfU5BEpPFVGQxP4zTTMdfZEYkVIRYbHBX1xWwjeSA== | MIT, `xterm/LICENSE.addon-search` |
| @xterm/addon-unicode11 | 0.9.0 | `xterm/addon-unicode11.mjs` | https://registry.npmjs.org/@xterm/addon-unicode11/-/addon-unicode11-0.9.0.tgz | sha512-FxDnYcyuXhNl+XSqGZL/t0U9eiNb/q3EWT5rYkQT/zuig8Gz/VagnQANKHdDWFM2lTMk9ly0EFQxxxtZUoRetw== | MIT, `xterm/LICENSE.addon-unicode11` |
| @xterm/addon-webgl | 0.19.0 | `xterm/addon-webgl.mjs` | https://registry.npmjs.org/@xterm/addon-webgl/-/addon-webgl-0.19.0.tgz | sha512-b3fMOsyLVuCeNJWxolACEUED0vm7qC0cy4wRvf3oURSzDTYVQiGPhTnhWZwIHdvC48Y+oLhvYXnY4XDXPoJo6A== | MIT, `xterm/LICENSE.addon-webgl` |
| magpie icons | git 72ed121f (2026-10-31) | `icons/{claudecode,codex,kiro,deepseek,gemini,geminicli,doubao}-color.svg` | https://github.com/yetone/magpie `internal/gui/assets/icons/` | — | MIT, `icons/LICENSE` (Copyright (c) 2026 yetone) |
| terminal color schemes | generated 2026-11-10 | `terminal-themes/NOTICE.md`, `terminal-themes/licenses/*` (data in `web/js/terminal-theme-data.js`) | transcribed from Orca v1.4.255 `src/shared/terminal-themes` (MIT), cross-checked against mbadolato/iTerm2-Color-Schemes | — | per scheme, MIT or Apache-2.0: `terminal-themes/licenses/` (provenance table in `terminal-themes/NOTICE.md`) |

The WebGL renderer (docs/api.md v1.7) is loaded on demand; when WebGL is not
available or the context is lost, xterm falls back to its DOM renderer.

On WebKit the WebGL atlas requests a 2D backing store with `willReadFrequently`.
The CPU writes glyph subregions and the renderer reads the canvas for texture
uploads. This avoids the expensive first partial writes on WebKit while
retaining glyph warmup and the existing Chromium path.

`xterm/addon-webgl.mjs` has a local patch to 0.19.0's atlas/render ordering.
Merging atlas pages changes cached glyph texture pages and UV coordinates.
When a merge happens during `WebglRenderer._updateModel`, vertices already
written in that frame still contain the old coordinates. The atlas now counts
layout changes, and `renderRows` rebuilds the current model before drawing if
its update relocated glyphs. The atlas remains shared across terminals; no
terminal buffer, selection, scroll position, or renderer is reset.
The redraw permits at most two additional full rebuilds: the first full pass
caches all visible glyphs, so a second full pass reuses them without another
merge. Revalidate with `web/dev/e2e-xterm-atlas.mjs` when upgrading. Its `--addon` option accepts
the original bundle for the same before/after pixel check. The npm integrity
above identifies the original tarball, not this patched file.

GlyphRenderer also invalidates its GPU uploads when the atlas layout revision
changes. Per-page versions can collide after page deletion shifts another
canvas into an existing texture slot; a rebuilt model then uses correct UVs
against stale GPU pixels. The renderer reuses `setAtlas` to upload the current
pages after a merge. Stable layouts retain the existing per-page upload check.
Rebinding the same atlas at the same layout revision now preserves uploaded
page versions: non-graphical option changes (such as scrollback) no longer
upload every page again. A different atlas or layout still invalidates uploads;
new GlyphRenderers, including those created on context restoration, bind and
upload normally. Changed page contents retain their per-page version check.
`web/dev/test/xterm-atlas-texture.test.mjs` exercises real atlas merges and
upload methods with controlled canvas/WebGL transport. Browser pixels require
a separate visible-fixture verification.

`WebglModel.resize` now rebuilds `lineLengths` whenever the row count changes,
even when `cols * rows` keeps the same cell capacity. New bottom rows therefore
receive glyph counts and removed rows cannot retain theirs. Model clear/resize
also marks the rectangle model dirty: an empty alternate screen with a hidden
cursor still rebuilds its background instead of retaining the previous
buffer's status-bar rectangles.

Explicit `clearTextureAtlas` resets every page's glyphs and allocation
metadata, rather than checking only page zero, and page merges take indices
from `_pages` so empty pages can merge safely. All WebGL owners of the shared
atlas discard their UV models and request a redraw; paused owners use the
existing full-refresh-on-reveal path. These cases and the same-cell-count grid
resize are covered by `web/dev/test/xterm-atlas-texture.test.mjs` without a
browser or GPU.

When a terminal closes or switches to a different atlas, the cache detaches
the scratch canvas if it still belongs to that terminal's DOM. The next glyph
can reattach it to another owner. This keeps the shared atlas from retaining
the previous terminal, its event handlers and its scrollback.

`WebglRenderer`'s constructor also registers `_renderLayers`/`_canvas`/atlas
disposal before appending `_canvas` and wraps `_initializeWebGLState()` in
`try { ... } catch (h) { this.dispose(); throw h; }`, so a failed WebGL
initialization (for example, shader compilation or context loss during startup)
never leaks orphan canvases, the 600 ms cursor blink timer, or event listeners.
Covered by `web/dev/test/xterm-atlas-texture.test.mjs`.

`WebglRenderer.handleResize` owns both the framebuffer and the WebGL viewport.
The extra canvas `ResizeObserver` could replace the framebuffer with dimensions
from a rounded CSS box after the viewport had been set in grid pixels. On a
2× Chromium viewport this clipped the top and right of a resized terminal.
Grid, font, window and DPR changes still run through xterm's render service.
Check the first and last cells in `web/dev/e2e-terminal-theme-fit.mjs --dpr 2`
and the atlas pixel tests above when upgrading.

`xterm/xterm.mjs` has a local patch to xterm 6.0.0's
`RenderService.handleSelectionChanged`: scroll events with no previous or new
selection skip selection redraws; changes while paused use the existing pending
selection/full-refresh path on reveal. This prevents hidden DOM terminals from
measuring every character at zero width. The real-browser regression is
`web/dev/e2e-xterm-selection.mjs` (Chromium and WebKit), including clearing a
selection while hidden. Preserve or revalidate this patch when upgrading.
The npm integrity above identifies the original tarball, not this patched file.

SelectionService invalidates physical endpoints only in affected reflow/crop ranges.
The buffer line collection publishes those ranges for native width reflow, bottom
row removal and deferred parser reflow, including reflow without a resize event.
Changes in row count also invalidate following coordinates; same-count repacking
only invalidates its group. Unchanged wrap boundaries (including wide-cell pads),
unaffected groups, valid height changes and same-size cached reveals retain their
selection. Front-history trim evaluates both effective endpoints before adjusting
anchors, including implicit lengths and reversed selections. It clears fully lost
ranges and clips surviving suffixes without extending the old implicit length.
Implicit lengths retain their original column grid until a new selection starts;
select-all retains its full-buffer meaning. Buffer activation rebinds the listeners
before notifying user code, so reentrant resize observes the new buffer's ranges.
Layout invalidation clears internal anchors immediately and coalesces the public
selection notification at the microtask checkpoint, after synchronous reflow/trim
has finished. A listener can then reselect against the completed buffer. Explicit
selection APIs still notify synchronously and consume any pending invalidation;
disposal cancels it. The event's endpoint snapshot is saved before invoking listeners.
Revalidate with `web/dev/test/terminal-selection-resize.test.mjs` and
`web/dev/test/terminal-selection-reflow.test.mjs`, plus trim/notification reentry
in `web/dev/test/terminal-selection-lifecycle.test.mjs`.

The bundle also imports `xterm/deferred-reflow.mjs` for normal-buffer cursor
rows skipped by upstream reflow. Their BufferLine spans and live/saved columns
survive resizing. Cursor/erase controls continue editing those physical rows.
The next printable parser run or LF normally repacks retained cells and maps both cursors.
An expanded pending prefix with a wrapped suffix keeps its physical coordinates
across printable runs, so editing its newly visible blank columns cannot overwrite
the suffix early. The native wrap branch records the traversed row span, keeping
actual cross-row overwrites, Unicode joining, charset and insert mode decisions.
Both new hooks use constant-time pending-row lookups; LF and later normalization
continue using the existing live/saved cursor, marker and reading-position map.
When normalization maps an existing wide-wrap pad to another right-edge gap,
it copies the full empty cell, including SGR and extended attributes. The pad
remains excluded from logical lengths and disappears when the wide cell fits.
This keeps background, inverse and underline rendering independent of write
chunk boundaries, including a subsequent SGR reset.
Full erasure retires the retained span. Alternate-buffer reflow is unchanged.
The active row may keep its old physical layout until normalization or LF;
copy/export uses normal row spans rather than clipping them to the viewport.
This adds no PTY replay or application/shell detection. The regression at
`web/dev/test/terminal-stdout-resize.test.mjs` includes captured stdout and Bash
SIGWINCH output with their original geometry, saved cursors, reading position,
wide cells and configured scrollback. Preserve or revalidate when upgrading.
When a retained active group expands beyond the configured history plus viewport,
normalization reuses the discarded destination prefix's BufferLines. Only the
last capacity-sized set of cells is allocated; untrimmed row indices still map
cursors, markers and the reading position before the existing final trim.
The narrow-reflow regression also checks this allocation bound, independently
of the final buffer length.
Retained logical spans are stored separately from cell capacity. Growing a
pending row uses native BufferLine.resize to initialize every addressable cell
with width-one blanks; ICH/DCH at new columns cannot wrap into old content.
Reflow and export use the retained span (or text extended by cell edits), so
capacity padding does not enter wrapped text. Revalidate with
`web/dev/test/terminal-deferred-controls.test.mjs`, including CJK, wrapped
prefixes, saved cursors and the reviewed 20→10→40 / CSI 30G sequences.
TermMask shares these retained spans and the wide-wrap-pad exclusion when
mapping credentials to physical cells. A per-buffer revision advances on an
actual deferred reflow so masks also discard stale cell ranges and replies
when parsing relocates rows without a resize event.
`web/dev/test/terminal-deferred-physical-edit.test.mjs` covers wrapped-prefix edits,
whole/split writes, native right-edge cells and the retained-print history cost.

`xterm/xterm.mjs` 的 `Buffer.resize` 另有本地补丁：用户位于 normal buffer 底部上方时，
用临时 marker 锚定视口首行：真实列宽 reflow 时映射到逻辑行起点，仅改高度或
scrollback 时保留幸存的物理续行；若该行已被裁掉，则落到最近幸存内容的首行。
marker 随插入、删除和裁切移动，并在 `finally` 中释放。scrollback setter 与尺寸
变化统一经过 `BufferService.resize`，恢复后发出滚动通知；仅实际尺寸变化触发 resize
事件，scrollback 设置不向 PTY 发送尺寸事件。`Viewport._sync` 同步更新
位置缓存，使首次滚轮、到底操作及排队刷新使用同一锚点。底部跟随、输出内容、
scrollback 上限和 alternate screen 不变；`reflowCursorLine` 仍为 false。
升级时保留或复验 `web/dev/test/terminal-reading-position.test.mjs`。

`Viewport` also coalesces buffer-scroll notifications in the existing render
frame. While `RenderService` is paused, it retains only a pending display sync;
the next render applies the current buffer's scroll range and `ydisp`, even
without new output. A cached scrollbar position is never a pending buffer
position. Explicit scroll methods and capture-phase wheel/pointerdown flush any
pending display sync before the scrollbar reads its range or starts a drag;
mousedown is too late for its pointerdown handlers. Hidden programmatic scrolling
updates the buffer directly. Disposal invalidates queued callbacks. `Viewport`
also calls `queueSync()` at construction and `RenderService.setRenderer()` calls
`_fireOnCanvasResize()`, so a terminal whose replay filled its buffer before
`Terminal.open()` (or whose renderer swapped to WebGL at the same grid size)
never starts stuck at `scrollHeight: 0` waiting for new output. This patch
does not defer parsing or acknowledgements, or change reading anchors.
Revalidate with `web/dev/test/xterm-viewport.test.mjs` (real parser, Viewport,
scrollbar and RenderService, controlled DOM/frame delivery).

`xterm/xterm.mjs` also patches four scroll/dimension sync gaps in 6.0.0:
1. `InputHandler.eraseInDisplay` case 3 (CSI 3 J): after trimming scrollback and
   clamping `ybase`/`ydisp`, reconciles `_bufferService.isUserScrolling` when
   the active buffer is the normal buffer (preserving alt-screen isolation),
   marks `0..rows-1` dirty when the viewport was previously scrolled above
   `ybase` (including under DECSTBM scroll regions), and emits
   `_bufferService._onScroll` instead of `_inputHandler._onScroll` so public
   `onScroll`, `Viewport.queueSync()`, and overview ruler updates run once
   without freezing auto-scroll or leaving stale "新输出"/"更早的输出" hints.
2. `CoreBrowserTerminal.clear()`: resets `_bufferService.isUserScrolling` when
   clearing the normal buffer and emits `_bufferService._onScroll` instead of
   bypassing `BufferService` with `this._onScroll`.
3. `RenderService.handleDevicePixelRatioChange()`: calls
   `_fireOnCanvasResize()` after `renderer.handleDevicePixelRatioChange()` and
   before `refreshRows(0, _rowCount - 1)` so cell-height changes across
   Retina/non-Retina displays at unchanged cols×rows queue a viewport sync for
   the same frame (and stay DOM-write-free while paused until reveal).
4. `RenderService.handleCharSizeChanged()`: when `_renderer.value` is present,
   calls `_fireOnCanvasResize()` after `renderer.handleCharSizeChanged()` so
   recovering from an initial 0×0 char measurement syncs viewport dimensions
   immediately without waiting for a resize.
Revalidate these four patches with `web/dev/test/xterm-viewport.test.mjs` and
`web/dev/test/terminal-reading-position.test.mjs`.

`RenderService.refreshRows` also flushes a completed synchronized-output block
while paused. DEC2026 END requests this refresh after clearing the mode; the
old early return left its timer alive, allowing that deadline to terminate a
later block. The paused path now cancels the completed block's timer without
drawing. Its existing pending full refresh covers the discarded row range on
reveal. Active blocks retain their timer, atomic display and 1000ms fallback.
The paused refresh path still defers arming a new timer until reveal.
Revalidate with `web/dev/test/xterm-synchronized-output.test.mjs`, including
END/BEGIN in one parser write, detached DOM and full-range reveal.

The same bundle measures its initial character size after attaching the DOM and
before opening a renderer. The DOM renderer then starts with valid dimensions,
avoiding a zero-size spacing calculation and a second width-cache measurement.
Glyph widths still use xterm's DOM measurement. Revalidate terminal geometry and
selection in both engines when upgrading.

The UTF-8 decoder's interim scan tests whether a continuation byte is present
before masking its six payload bits. A valid `0x80` byte has a zero payload;
treating that zero as the end of the interim buffer dropped CJK and punctuation
across binary writes (for example, byte-at-a-time `总态思怀ABC` became `ABC`).
The existing code-point validation remains in place. The regression is
`web/dev/test/xterm-utf8-stream.test.mjs`, covering every split boundary,
repeated one/two-byte chunks, wide cells, and invalid UTF-8 rejection.

`CompositionHelper` retains each ended composition as a one-shot pending record.
The normal deferred timer, textarea blur (before clearing its value), the next
compositionstart (before resetting `_dataAlreadySent`) and keydown finalization
consume the same record. Each timer retains its own record identity, so a timer
retired by blur cannot consume a later composition. The record keeps native
compositionend `data` as the confirmed text, since the textarea can still
contain preedit after end and even when blur or the timer runs. If the entire
textarea region from the original start offset exactly equals that confirmed
text at end, the helper records the complete textarea value as a known boundary.
It can then retain a suffix appended beyond that unchanged value; a preedit that
merely starts with the confirmed text does not establish this boundary.
Already-sent exclusion retains xterm's UTF-16 string offsets and the original
coreService/onData route. Blur never finalizes active preedit. The compositionend
binding passes the native event so empty `data` cancels without submitting stale
preedit.
Revalidate with `web/dev/test/xterm-composition-blur.test.mjs`, which reuses the
real TerminalPane/input fixture and pinned helper with controlled DOM events.
Native IME event ordering and candidate-window behavior need separate platform
validation when upgrading; the offline checks do not open an IME or terminal.

`DecorationRenderer._doRefreshDecorations` queries the sorted decoration index
only for viewport rows during ordinary scrolling, plus previously displayed
decorations that must be hidden. It no longer copies and visits every history
decoration per rendered viewport. Dimension changes retain the full refresh so
already-created hidden elements keep their horizontal geometry. Removal and
renderer disposal clear the retained displayed set. This set is updated from
live elements after each render callback, independently of the stable candidate
snapshot. A dimension callback that scrolls the viewport cannot leave a newly
displayed element outside subsequent cleanup; nested refreshes do not replace
the outer refresh's cleanup set. Snapshot entries disposed by earlier callbacks
are skipped rather than recreated. Registration keeps its existing scheduled
refresh, without adding frames to hide missed cleanup. Revalidate these cases
with `web/dev/test/xterm-decoration-reentrancy.test.mjs`.
The deterministic operation
counts and visibility checks are in `web/dev/test/xterm-decoration-scroll.test.mjs`;
these are offline renderer checks, not browser FPS measurements.

`SortedList.delete` locates a decoration by object identity before queuing its
existing batched removal. A marker sets `line=-1` before notifying disposal;
binary deletion by that changed key could miss the entry, corrupt row lookups,
and suppress the service's removal event. Identity lookup costs O(n) only on
deletion; viewport queries retain their binary lookup and stable snapshots.
The renderer also releases displayed-set ownership in its decoration disposal
listener and when skipping a disposed snapshot entry. Public marker disposal
state and event ordering are unchanged. Revalidate with
`web/dev/test/xterm-decoration-disposal.test.mjs`, including shared markers,
pending insertions, varied removal order and scrollback trim.

`OverviewRulerRenderer` retains its existing canvas across viewport-only renders
instead of rebuilding all history color zones on every scroll. It invalidates
on decoration add/remove, normal-buffer trim/insert/delete and replacement,
buffer activation, resize, deferred-reflow revision, history-length changes,
theme, DPR, height and ruler-option changes. Line listeners are rebound when
the normal buffer is replaced and disposed with the renderer. No additional
color-zone cache or fixed scrollback limit is introduced. Offline operation
counts and canvas-command comparisons against forced full redraws live in
`web/dev/test/xterm-overview-ruler.test.mjs`; these are not browser FPS tests.

Viewport renders also compare each live decoration's ruler presence, color and
position with the scalar values last drawn. The renderer reuses that projection
list and its records across stable scrolls, without enumerating a fresh service
snapshot or rebuilding zones/clearing/filling the canvas. This is O(D) property
reading for D decorations, including decorations that currently have no ruler.
Public options keep their original objects, aliases, descriptors and getters;
deletion, replacement and deep mutation become visible on the next viewport
render. A changed frame draws from the same scalar projection that it retains,
so getter values are not re-read while constructing its color zones.

The rAF callback consumes its frame token and dirty flags before drawing, so a
getter that registers, removes or resizes during drawing can queue one successor
frame without losing its invalidation. Dispose cancels a pending frame; refresh
and queue entrypoints honor the existing DisposableStore state. Projection
values are read before cache writes, with disposal checked after each public
getter, so a running refresh cannot republish decoration references after dispose.
Callback errors propagate with the consumed frame token already released.

Its `DecorationRenderer._refreshStyle` also skips an off-screen decoration's
repeated `display=none` write and `onRender` notification when the element is
already hidden. Scrolling through history previously notified every decoration
that had ever been shown on every frame, repeatedly repainting hidden command
marks. The first hide, visible notifications, reveal, sizing and marker disposal
keep their existing behavior. Revalidate with
`web/dev/test/xterm-decorations.test.mjs` and compare the same 5000-line scroll
trace with `web/dev/bench-terminal-decorations.mjs --xterm <bundle>` on upgrades.
That probe uses the real parser and decoration renderer with an instrumented DOM
substitute; it reports work counts and V8 timing, not browser frame timing.

`DecorationRenderer` accepts a local `buffer: 'alternate'` decoration option;
the default remains the normal buffer. TermMask supplies the active buffer so
presentation covers render in alternate-screen programs while normal command
marks stay hidden there. The renderer initializes its active-buffer state when
created, including after a hidden terminal has already entered alternate mode.
Revalidate `web/dev/test/termmask-real.test.mjs` when upgrading.

The Monaco editor was removed in v1.5 (the right side is a real VS Code).

Upgrading: re-run `npm pack` for the new exact version, replace the files,
update this table, keep the LICENSE files.

## Rich Markdown editor (2026-11-10)

`rich-markdown/rich-markdown.mjs` is a single ESM bundle, built under `/tmp`
using esbuild 0.28.2. The frontend still uses native ESM and needs no build step.
It is loaded when a Markdown file is opened. All runtime dependencies are local;
KaTeX renders Computer Modern math using local WOFF2 fonts and `katex.css` (no CDN requests). The Markdown editor reuses
`vscode-ext/loom-bridge/mermaid.min.js` (11.12.1, MIT) through
`/api/files/mermaid.js`, without embedding another copy.

| Package | Version | Source | License |
|-|-|-|-|
| prosemirror-model | 1.25.13 | https://registry.npmjs.org/prosemirror-model/-/prosemirror-model-1.25.13.tgz | MIT |
| prosemirror-state | 1.4.4 | https://registry.npmjs.org/prosemirror-state/-/prosemirror-state-1.4.4.tgz | MIT |
| prosemirror-view | 1.42.9 | https://registry.npmjs.org/prosemirror-view/-/prosemirror-view-1.42.9.tgz | MIT |
| prosemirror-commands | 1.7.2 | https://registry.npmjs.org/prosemirror-commands/-/prosemirror-commands-1.7.2.tgz | MIT |
| prosemirror-history | 1.5.1 | https://registry.npmjs.org/prosemirror-history/-/prosemirror-history-1.5.1.tgz | MIT |
| prosemirror-keymap | 1.2.3 | https://registry.npmjs.org/prosemirror-keymap/-/prosemirror-keymap-1.2.3.tgz | MIT |
| prosemirror-schema-list | 1.6.0 | https://registry.npmjs.org/prosemirror-schema-list/-/prosemirror-schema-list-1.6.0.tgz | MIT |
| prosemirror-tables | 1.8.5 | https://registry.npmjs.org/prosemirror-tables/-/prosemirror-tables-1.8.5.tgz | MIT |
| mdast-util-from-markdown | 2.1.0 | https://registry.npmjs.org/mdast-util-from-markdown/-/mdast-util-from-markdown-2.1.0.tgz | MIT |
| mdast-util-to-markdown | 2.2.3 | https://registry.npmjs.org/mdast-util-to-markdown/-/mdast-util-to-markdown-2.2.3.tgz | MIT |
| mdast-util-gfm / micromark-extension-gfm | 3.1.0 / 3.0.0 | npm, exact tarball URLs and integrity in `rich-markdown/package-lock.json` | MIT |
| mdast-util-math / micromark-extension-math | 3.0.0 / 3.1.0 | npm, same lockfile | MIT |
| mdast-util-frontmatter / micromark-extension-frontmatter | 2.0.1 / 2.0.0 | npm, same lockfile | MIT |
| katex | 0.19.1 | https://registry.npmjs.org/katex/-/katex-0.19.1.tgz | MIT |
| node-diff3 | 3.2.1 | https://registry.npmjs.org/node-diff3/-/node-diff3-3.2.1.tgz | MIT |

Bundles:
- `rich-markdown/rich-markdown.mjs`: 410451 bytes (126128 bytes gzip), SHA-256 `125c3b9469fed667e48a85c38dc717e6ef3a426410e46c37b464dc2e64d2567c`
- `rich-markdown/katex.mjs`: 268166 bytes (76805 bytes gzip), SHA-256 `74eee47e9df07fca227d17395c9923904b78d23d7e61945475e2b2864bff82a4`
- `rich-markdown/katex.css`: 23099 bytes (3384 bytes gzip), SHA-256 `544349468a81653d3584c5864e23ccb704a93201e53f687a933c4a35ea7c72ea`
- `rich-markdown/fonts/*.woff2`: 20 Computer Modern WOFF2 font files (259792 bytes total) from `katex@0.19.1`
- `rich-markdown/diff3.mjs`: 2718 bytes (1153 bytes gzip), SHA-256 `30706ff861602a4337148b7bf9ab077b54827351ac97cfd5200c89b0179f7d23`

`rich-markdown/LICENSES.txt` includes the licenses of all 70 bundled packages.
The `format` tarball links its MIT terms from Readme.md; that text was retrieved
from https://sjs.mit-license.org/ with the tarball's 2010–2014 copyright notice.
The exact dependency tree (source URLs and npm integrity), build input and
reproduction commands are in `rich-markdown/{package-lock.json,entry.js,diff3.js,katex.js,build.mjs,BUILD.md}`.
Downloads used the SG proxy wrapper; no node_modules is committed.

Terminal search also consumes the retained `lineSpan` and `reflowRevision`
contract. Reader snapshots and Worker rows carry their logical spans; wrapped
navigation offsets use those spans while decoration segments retain physical
coordinates and omit expanded capacity padding. A match using cells outside
the current viewport reports that the row awaits reflow; workspace results
remain available for preview. An actual deferred reflow invalidates the full
reader, including cached history relocated without a resize event.

The 6.0.0 linkifier clears its last buffer cell and active row on mouse
leave. On re-entry the same cell needs a fresh lookup, including when a new
process has replaced the text on that row. Recheck the repeated localhost
hover in `e2e-terminal-links.mjs` on Chromium and WebKit after an upgrade.

`xterm/addon-search.mjs` has a local patch to 0.16.0: the search engine
reuses its compiled RegExp per query/case option, wraps reverse navigation to
the start of the selected logical line (including a match on the final wrapped
row), resolves forward wrapped starts iteratively to avoid stack overflow on
long lines, treats the first available wrapped row as a logical start after
clear/scrollback trim, and exports SearchEngine and
SearchLineCache for the dedicated terminal-search Worker. refreshDecorations
repaints the retained results without rerunning a query or moving selection.
The page uses web/js/termsrch-addon.js for deadline/cancellation and marker
reuse. Revalidate with termsrch-worker and termsrch-theme tests when upgrading;
the npm integrity above describes the original tarball.

## CodeMirror code view

The source files and locked npm tree are in [code-editor](code-editor/BUILD.md).
CodeMirror view 6.44.3 and state 6.7.6 are bundled with esbuild 0.28.2.
The [license list](code-editor/LICENSES.txt) gives the exact versions of the
bundled packages. Language parsers load separately on first use.

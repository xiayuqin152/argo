# Browser latency / rendering review (evidence, 2026-11-01)

Scope: architecture and performance investigation for the server-side Argo browser, plus two bounded prototypes. No product browser code was changed in this round; this document and the scratch harness are the deliverables for root to choose the implementation.

## 0. Measurement validity

The first network shim used one `setTimeout` per received TCP chunk. Root's `/tmp/argo-feedback-20261101/proxy-order-probe.mjs` proved it reordered bytes: four profiles received the same 22,417,450 bytes but `Buffer.equals=false` at offsets 2,075,843 / 2,142,345 / 4,236,150 / 2,152,320. Therefore:

- All earlier shaped-link numbers, viewer disconnects and `Invalid frame header` results from that shim are **invalid**; they are not product evidence.
- The shim was replaced with a strict single-FIFO-per-direction scheduler (one queue, one timer, arrival order preserved). Root's probe now reports `equals=true, mismatch=-1` for 0/1/20/50 ms one-way latency at 30 Mbps (same total bytes). New measurements below use only this ordered shim.
- Local (no shim) measurements were valid before; they are re-run with the same marker harness for consistency.
- The shim models added latency and serialization only; it does not model TCP congestion, retransmission, or the real Mac path. Every result is a Linux loopback/host measurement, not a physical-Mac claim.

Raw data (new, valid):
`/tmp/argo-feedback-20261101/browser-latency/baseline-local-final/`, `final-rtt40-10/`, `final-rtt100-10/` (current PNG pipeline);
`/tmp/argo-feedback-20261101/browser-latency/proto2-local/`, `proto2-rtt40-10/`, `proto2-rtt100-10/` (JPEG prototype);
`marker-local7/` is the earlier local marker run with identical settings.
Each directory has `results.json`, `daemon.log`, `canvas-clarity.png`, `static-png.png` (where captured).

## 1. End-to-end pipeline (current code, `76be394`)

Input path: Web viewer `inputEvent` → viewer WebSocket → server `viewerMessage` → CDP input → page damage → `Page.startScreencast` PNG full-frame → base64 decode/PNG validation → per-viewer `outgoing` → WebSocket binary → client `createImageBitmap`/`drawImage` → two `requestAnimationFrame` → ACK → next frame.

Facts from the current source:

- `internal/browser/viewer.go`: one screencast session per page; at most one frame outstanding per viewer (`v.outstanding == 0` before send); the client ACKs after two rAF; the server only sends the next accepted frame after that ACK. PNG is viewport×DPR (Chromium may round ±1); no max scaling; resize does not restart the session.
- `web/js/browser-viewer.js`: `frame` metadata includes width/height/viewport/bytes; `paint` decodes, draws, waits two rAF, then sends `ack`; `layout()` uses `Math.min(1, container/width, container/height)`; `resize()` sends a new viewport **only when `this.controlled`**; `hello` calls `layout()`, not a viewport negotiation.
- `internal/browser/PROTOCOL.md`: viewer geometry and ACK contract as above.

Consequence: the user-visible frame rate is bounded by full-frame capture/encode + transport + decode/draw + ACK round trip; on a WAN the ACK RTT is inside every frame cadence. The current 2× PNG frame on the test page is ~221–315 KB (2000×1600), so at 10 Mbps a frame alone is ~180–250 ms on the wire.

## 2. Marker-based event→visible measurement

`inputSeq` metadata alone does not prove the new DOM reached the screen (frames can be stale/coalesced). The fixture paints a 64×64 palette block at the viewport center; every trusted text input, wheel scroll event, or hover event increments a counter, changes the block to a unique palette color, and logs `window.__marks`. The client samples the canvas **inside `CanvasRenderingContext2D.drawImage`** at the block's pixel. An input is "visible" only when a later frame's canvas pixel equals that input's marker color (nearest palette for JPEG, tolerance 20 RGB distance).

The fixture also has a left color strip for scroll-position checks, a same-origin iframe with canvas, typed text/Chinese, and a `__ticks` interval to prove the page continues while no viewer is attached.

### Scenarios and results

13 typed characters (`latency中文1234`) at 150 ms; 8 wheel events at 150 ms (450 px each); 8 hover moves at 150 ms; one viewer-pane resize (1000×800 → 900×700 CSS, DPR 2), then restore; close viewer, wait, change page, reopen same tab.

Current PNG pipeline (valid ordered shim; `marker-local7` / `baseline-local-final`, `final-rtt40-10`, `final-rtt100-10`):

| profile | typing frames | typing visible (content) | typing p50 / p95 | bytes/frame | scroll frames | scroll visible | hover frames | resize settle | server / client CPU (typing) |
|---|---|---|---|---|---|---|---|---|---|
| local | 19 | 13/13 | 91.7–95.5 / 102.6 ms | 311 KB | 10 | 0–1/8 | 15 | 167 ms | 50% / 34% |
| 40 ms RTT / 10 Mbps | 12 | 7/13 | 460 / 585 ms | 311 KB | 5 | 0/8 | 7 | 431 ms | 40% / 24% |
| 100 ms RTT / 10 Mbps | 11 | 6/13 | 504 / 687 ms | 312 KB | 4 | 1/8 | 7 | 643 ms | 42% / 23% |

Missed typing inputs are reported in each `results.json` (e.g. 6/13 and 7/13 under WAN); missed scroll steps are listed with the expected marker color and server `scrollY`. Hover produces 15/7/7 frames and all sampled hover marker colors reach the canvas; it is not one-to-one because the fixture throttles hover marks to 40 ms.

Interpretation:
- Local typing is interactive (~92 ms p50, all 13 markers visible) but a 13-character burst produces 19 full frames and 5.8 MB.
- Adding 40 ms RTT already loses about half the visible keystrokes; 100 ms RTT loses more and takes ~0.5 s p50 with a ~0.7 s p95. Scroll is much worse: almost all scroll steps never appear as distinct visible frames even locally (frame coalescing/backpressure).
- CPU per scenario is not the bottleneck at idle but full-frame PNG capture/encode and client decode/draw are substantial (`/proc` ticks over the scenario; one core = 100%).
- Persistence is correct in every profile: after closing the viewer, `window.__ticks` advanced (e.g. 77→81), a server-side mutation (`after-close`) survived, and reopening the same tab restored the same page. This confirms the server page keeps running while the viewer is gone.

Raw missed lists and frame/interval distributions are in the `results.json` files.

## 3. Low-latency prototype: JPEG q85 + early ACK (same server page)

Prototype (scratch only, not committed): built from the same source into `src-proto/`:
- Chromium `Page.startScreencast` format JPEG, quality 85, same DPR 2/max bounds; server frame `encoding:"jpeg"`.
- Client decodes the JPEG blob and sends `ack` immediately after `drawImage`/layout (no two-rAF wait), preserving the one-outstanding/latest-only server behavior.

Results (`proto2-local`, `proto2-rtt40-10`, `proto2-rtt100-10`):

| profile | typing frames | visible | p50 / p95 | bytes/frame | static PNG | server / client CPU |
|---|---|---|---|---|---|---|
| local | 19 | 13/13 | 94.8 / 106.5 ms | 292 KB | 237,110 B @ 2000×1600 | 45% / 30% |
| 40 ms/10 Mbps | 12 | 7/13 | 448 / 570 ms | 292 KB | 237,139 B | 36% / 21% |
| 100 ms/10 Mbps | 11 | 6/13 | 490 / 655 ms | 292 KB | 237,139 B | 35% / 19% |

- JPEG q85 is only ~6% smaller than the live PNG frames on this text page (292 vs 311 KB); it is **larger than the static PNG capture** (237 KB). The canvas-clarity image shows visibly softer text edges than the PNG image.
- Early ACK/latest-only does not change the visible-input distribution or the p95 tail; the frame size/transport and capture cadence dominate on this page. It is not a sufficient latency fix by itself.
- A static PNG at rest is feasible and cheap in bytes (one 237 KB frame) and is visually sharp; the hybrid would need an explicit format switch at idle. No WebRTC/video stack was built.

Clarity comparison: `baseline-local-final/canvas-clarity.png` (PNG) vs `proto2-local/canvas-clarity.png` (JPEG q85); both are the actual client canvas at 2000×1600.

## 4. Orca reference behavior (read-only source)

Orca is an Electron app with two browser backends (`src/main/browser/browser-backend.ts:1-24`): a desktop renderer hosts a `<webview>`; a headless `orca serve` hosts main-process offscreen `WebContents`. Both register the same WebContents into BrowserManager; the page always executes on the host. For a remote/web client, the runtime streams the page:

- `src/renderer/src/components/browser-pane/stream-remote/remote-browser-screencast-subscription.ts`: subscribes `browser.screencast` with `format:'jpeg', quality:70, maxWidth:3840, maxHeight:2160, everyNthFrame:2`, plus `viewportWidth/Height` and `deviceScaleFactor`.
- `src/main/browser/browser-screencast-frame-pacer.ts`: sends each frame to the transport, then ACKs Chromium immediately; throttles with `minFrameIntervalMs`; keeps only the newest pending frame; retries the same frame after 50 ms only when the transport returns backpressure. The comment is explicit that CDP only sends the next frame after ACK and that delaying ACK applies backpressure before Chromium/base64 work piles up.
- `src/main/browser/browser-screencast-device-metrics.ts`: applies `Emulation.setDeviceMetricsOverride` and `setVisibleSize` from the **client** viewport; reapplies after navigations.
- `src/main/browser/browser-screencast-frame-metadata.ts` and `browser-screencast-viewport-fit.ts`: enriches frame metadata with the requested CSS viewport and image size; rejects host-sized/stale frames; accepts CSS-sized, DPR-sized or max-scaled images.
- `src/renderer/src/components/browser-pane/stream-remote/remote-browser-frame-style.ts`: renders frames with `width:100%; height:100%; objectFit:fill; objectPosition:top left`.
- `src/renderer/src/components/browser-pane/stream-remote/use-remote-browser-page-stream.ts` / `use-remote-browser-page-input.ts`: the client reads the pane rect, calls `browser.viewport`, and maps input through the viewport rect and authoritative CSS viewport.
- `remote-browser-stream-liveness.ts`: 30 s ready deadline, 10 s healthy window; bounded restart budget; no unbounded retry.
- `src/shared/browser-screencast-protocol.ts`: a binary frame envelope carries seq/format/metadata (including imageWidth/Height) + image bytes.

Conclusion: Orca's remote browser is **not local DOM execution** either. One engine executes the page on the host and the Mac/Web client renders received pixels; Orca's smoothness comes from JPEG/everyNthFrame, a client-authoritative viewport, immediate transport ACKs and latest-only frame pacing, not from a local website engine.

## 5. Local rendering / state boundary

A local second engine (local Chromium/WebView/CEF/Electron) with the same URL is a **different JS session**: separate JS heap, timers, WebSocket/SSE, IndexedDB/localStorage for that profile, service workers, canvas, iframes and login cookies. Sending HTML or the URL to the client cannot preserve the server page's live state; cross-origin frames and SSO would authenticate in the local engine's network, not the server's. To keep "Agent keeps operating the same page while the Mac is closed" there must be exactly one executing engine; the client can only display its pixels (current/Orca) or run a remote DOM/JS protocol executed on the server. A WebRTC/video path is a **transport for the server page's pixels**, not a local page engine; it can lower latency but is a large new stack. No Electron/CEF/dual-engine migration is justified by this evidence.

## 6. Black bars on first open (confirmed defect)

Fixture evidence (`browser-latency/defect/results.json`, screenshots `defect-readonly.png`, `defect-after-release.png`):

- Read-only first open, pane 1600×900, server still at default 1024×768: canvas bitmap 2048×1536, CSS 1024×768 at the pane origin, **black right/bottom 576×132**. The solid-color fixture page shows the same, so this is not the site's layout.
- After taking control at 1600×900, the canvas fills exactly (0 black).
- After releasing control and enlarging the pane to 1800×1000, the server keeps the last controlled viewport 1600×900; black right/bottom 200×100.

Code candidates match root's review: `browser-viewer.js` `resize()` sends a viewport only when `controlled`; `hello` only calls `layout()`; `layout()` caps `scale` at 1 and anchors top-left. A read-only viewer therefore never adapts the server viewport to its pane, and a larger pane shows the default/last size at top-left.

Minimal product proposal (root decision):
1. Separate **viewport ownership** from **input control**. The controller owns input; the viewport follows the **active visible pane's viewer** even when it is read-only. On first visible paint/hello and on pane resize, that viewer sends its desired viewport; the server accepts it only from the active viewer (or the controller when present). Other viewers render the server size with `object-fit:contain` centered and never resize it. While no viewer is visible, keep the last viewport for the Agent; do not reset to the default on disconnect.
2. This makes a normal open fill the pane without clicking "接管"; takeover remains an input-only action, so the default UX does not require an extra lease. Two viewers cannot fight because only the active pane is the viewport owner; a controller, if any, is the owner.
3. Do not solve this by client upscaling (it changes apparent CSS font size and blurs) or by stretching to the pane (distorts); CSS 100% and DPR2 must remain.
4. Multi-viewer rule must be explicit in the protocol and tested: owner change, hidden owner, controller release, no-viewer Agent continuation.

Likely files: `web/js/browser-viewer.js` (hello/first-visible viewport, layout), `web/js/browser.js` (active pane/notification), `internal/browser/viewer.go`/`browser.go` (accept viewport from the active viewer without a controller), `internal/browser/PROTOCOL.md`, plus Go/web tests.

## 7. URL display / double encoding (source-URL check)

Synthetic evidence (`browser-latency/urltest/results.json`):

- `normalizeUrl('https%3A%2F%2F127.0.0.1%3A<port>%2Fredirect%3Fto%3D%2Fapp')` (an already percent-encoded URL, no scheme) becomes `https://www.google.com/search?q=https%253A%252F%252F...` — the `%` is encoded again, producing `%252F`. This matches the selected address-bar text in the screenshot if the source was a pasted encoded URL.
- A normal redirect: tab URL becomes `/app`, but while the address field is still focused it keeps the typed `/redirect?to=%2Fapp`; the client only syncs the address when it is not the active element.

The screenshot's exact source cannot be reconstructed without the original input; the visible selected field may be the typed value rather than the current page URL. Do not repeatedly decode SSO/auth links. Minimal proposal:
1. In `normalizeUrl`, only when the trimmed input matches `^https?%3A%2F%2F` (case-insensitive, no whitespace), decode it exactly once and run the normal URL validation; do not search it and do not decode arbitrary other strings.
2. After a submitted navigation commits/redirects, update the address to the actual tab URL when the field was not edited again (a dirty flag); do not rewrite or decode authentication URLs.
3. Verify with a fixture redirect and an encoded local URL; never with real SSO.

Likely files: `web/js/browser-model.js`, `web/js/browser.js`, web tests.

## 8. Recommendation (no big system first)

1. **Viewport ownership/layout fix** (section 6): highest user-visible value; removes the first-open black bars without takeover, keeps CSS 100%/DPR2, and remains a single server page. No new engine, no WebRTC.
2. **Motion frame policy**: full-frame 2× PNG + per-paint ACK is the dominant cost (311 KB/frame, 460–504 ms p50 at 40–100 ms RTT/10 Mbps; 6–7 of 13 typing markers visible). A no-big-system next step is an explicit interaction policy: during motion use a lower-bandwidth encoding/resolution with latest-only bounded frames, then send one lossless PNG at idle for crisp text. Our JPEG q85+early-ACK prototype alone was neutral (~6% bytes, same visible distribution, softer text); a lower-quality/quality-adaptive or DPR-adaptive experiment (keeping DPR2 for the final/idle frame) is the next measurable option. Do not claim 1× as a clarity improvement; do not fake 2× by upscaling.
3. **Frame pacing/ACK decoupling** is a small secondary lever; keep the latest-only bound and no unbounded queue. The reconnect budget (3 failures, 5 s stable reset) and scope/controller rules stay unchanged.
4. **Not first**: Electron/CEF/local DOM mirror/dual-engine (breaks the same JS session and the server-page/offline continuity), or a full WebRTC stack (large new system; preserves the server page but needs a media stack and a real quality/latency evaluation).

Tradeoffs: DPR2/CSS 100% clarity vs. 10 Mbps WAN bytes; motion can be softer/faster while idle text stays lossless PNG; the server page must remain the single executing engine; the Mac client continues to decode/paint frames (it is not a local page engine). Persistence is proven in every profile.

## 9. Uncovered / limits

- Physical Mac Retina/IME/clipboard/trackpad, real SSO/auth pages and the user's live tabs were not touched; measurements are Linux headless Chromium and private fixtures.
- The shim models added latency/serialization, not congestion/retransmit; the real Mac path and server network must be re-measured for the final choice.
- The scroll marker is a sampled color strip at the viewport center; a missed count means no sampled frame showed that scroll step's marker, not that the page failed to scroll. The typing marker is one-to-one (13/13 locally).
- The static PNG capture uses the server `screenshot` op at 2000×1600 once; the hybrid format-switch path is not implemented.
- The screenshot's source URL/`%252F` origin is unknown; no SSO credentials or URLs were read or logged.
- Orca was read-only; no Orca instance was run or modified.

## 10. Artifacts

- Harness: `/tmp/argo-feedback-20261101/browser-latency/{fixture.mjs,proxy.mjs,measure.mjs,wsbrowser.mjs}`; ordered-proxy probe: `/tmp/argo-feedback-20261101/proxy-order-probe.mjs` (4× Buffer.equals=true after the fix).
- Current-pipeline data: `baseline-local-final/`, `final-rtt40-10/`, `final-rtt100-10/` (plus `marker-local7/`).
- Prototype data: `proto2-local/`, `proto2-rtt40-10/`, `proto2-rtt100-10/`; prototype source/build under `src-proto/`, `argo-proto`.
- Defect/URL data: `defect/`, `urltest/`.
- Clarity images: `baseline-local-final/canvas-clarity.png`, `proto2-local/canvas-clarity.png`, `baseline-local-final/static-png.png`.

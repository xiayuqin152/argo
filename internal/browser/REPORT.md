# Browser local-host broker — integration repair notes

This branch replaces the server Chromium/viewer backend with a Mac-local
WKWebView host and a server broker. It is an implementation report, not a
physical-Mac acceptance claim. Base: `c1519b8`; root integration/merge is still
required.

## Fixed in the cross-end review

- Empty catalogs encode `tabs:[]`, never null; new empty installs send a valid
  Swift-shaped hello. `loadCatalog` validates IDs, duplicates, `next`, and
  cross-workspace active/current references instead of silently repairing them.
- Every host->server message has an exact epoch; state/closed/event/adopt/ui
  handlers recheck `h.host==hs` and readiness under the mutation lock. Old-host
  in-flight messages cannot mutate the new catalog. `resync` is current-host
  guarded.
- Pending failure clears Go channels and sends native `cancel` for the exact
  outstanding IDs. Reply delivery validates current host/epoch/grant
  token/workspace/expiry; close/open post-reply catalog commits revalidate the
  same grant. `Hub.Close` closes the real WS and cancels pending work.
- Agent `open` carries full `tabMeta`; success requires bounded valid
  `tabState` (URL/seq/title/bools). Revoke/epoch/save failure sends explicit
  `rollback`, preserves canonical tabs, closes only the uncommitted native page,
  and never reuses the consumed ID.
- Outbound catalog/command ordering is serialized with an outbound lock and
  `sentRevision`; a command whose revision the host has not seen is preceded by
  a full catalog. Concurrent commits/commands have a deterministic test.
- Host close now gets `closedAck` (success, duplicate success, or failure with
  the current catalog); only current host + `user_close`/`web_close` can commit.
  `uiResult` persistence failures send the current full catalog. State seq is
  advanced and takeover events are emitted only after a successful save.
- Exact fault status/CLI exit table is implemented for usage, unsupported,
  workspace/tab, scope/forbidden, takeover, timeout (504), cancelled,
  catalog_stale, client/control, and failed; `resolve` errors map to
  `scope_mismatch`, not blanket usage. Batch stops on timeout.
- Screenshot/PDF host results are base64-decoded, magic-checked and bounded by
  8 MiB even without `copy`; empty/invalid results fail. Existing clipboard
  grant/audit remains for `copy`.
- Ready deadline is 10 s; WS ping is 10 s/silent-close; detach clears grant,
  pending, ready timer and provisional ownership. Initial stale ready is
  resync+ready until success; after initial ready catalog revisions keep ready.
- All event envelopes include exact `ws`; Web validates it. `browserFrame`
  `tab:null` clears the native page; ordinary adjacent-terminal focus does not
  hide. `releaseTakeover`/`closedAck`/adopt rollback contract is in
  `PROTOCOL.md` / `browser-local-wire.md`.

## Post-453253d root regressions

Root independently reproduced and this round fixes:

- `saveLocked` rollback now replaces the whole `catalog` value from a fresh
  unmarshal (never reuses non-nil maps); failed open/adopt/activate cannot leave
  dangling Active/Current, and a later save/restart is exact. Root's real
  `tabs.json.tmp` EISDIR test passes.
- `hostReply.OK` is enforced; missing/null/non-object result, contradictory
  `ok:true`+error, or `ok:false` without fields are explicit 500/exit1 failures.
  A legitimate `{}` object remains success; invalid/missing open result triggers
  rollback and no catalog commit. Root's real WS probe passes.
- `Do use` returns a Tab value snapshot, not a live catalog pointer; root's
  mutation-after-result probe passes. Other result sites were audited for copies.
- Fault construction is canonical (`faultFor` for failed/unsupported real
  callsites); usage remains 400/2, unsupported 400/1, failed 500/1.

## Tests (current branch)

- `go test ./internal/browser`: PASS; real authenticated WebSocket fake host.
- `go test -race ./internal/browser`: PASS.
- `go test ./internal/server`: PASS.
- `go vet ./internal/browser ./internal/server ./cmd/loomd ./internal/ext`: PASS.
- `node --test web/dev/test/*.test.mjs`: PASS.
- `node web/dev/e2e-browser-server.mjs <private Chrome>`: PASS (fake native
  bridge; bounds/toolbar, pure Web, URL escaping, null frame, overlay/pane/
  workspace hiding, reconnect budget, no grant forgery).
- `LOOM_TEST_BIN=<current loomd> node --test web/dev/test/browser-real-events.test.mjs`:
  PASS against real loomd HTTP/events + real `web/js/browser-client.js` with an
  actual created workspace (native host is raw-WS fake only). It asserts initial
  scoped event, adopt tabs mutation, grant host mutation, same open connection,
  and a stripped-ws event stops the production client.
- Root's exact `TestRootRejectUnsuccessfulReply`, `TestRootRollbackDropsUncommittedMaps`,
  `TestRootUseReturnsSnapshot` pass on the current source.
- Full `go test ./...` only fails the unrelated `cmd/loomd`
  `TestMakeInstallReplacesByRename` pinned-Tailcat/Go-1.27.1 environment test.
  Full `web/dev/e2e.mjs` still fails at its initial sidebar bootstrap before the
  browser scenario; no page console exception.

## Limits

- No physical Mac WKWebView/IME/SSO/Safari Inspector/lock/Retina/SOCKS-DNS
  verification; `mac/**` is a parallel author.
- Agent uploads and Agent dialog answers remain explicitly unsupported; native
  user picker/dialog/download are Mac-side.
- No merge/push/deploy; existing old server Chromium profile files are neither
  opened nor deleted; the server starts no Chromium process.

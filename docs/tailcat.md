# Tailcat gateway transport

Tailcat is optional. It transports the existing TLS gateway to a Mac loopback
port; the gateway's certificate pin, device token, HTTP, control, PTY and
reverse attach protocol remain unchanged. Web pages rendered by the server
browser use the development machine's default network directly; they do not use
a Mac SOCKS egress. There is no network-route, DNS, system-proxy or browser-egress
fallback change. This feature does not change cloud pages or diagnose the cloud
blank-page issue.

## Connect

Use an Argo/argo build that includes the helper (see below).

* New Mac pairing: on the development machine run
  `argo pair --transport tailcat` (optional `--host dev.example` keeps the
  usual address for a later direct connection). Paste the `argotc1:` code into
  Argo's **添加远程**. The existing 10-minute, single-use pairing still applies.
* Existing paired host: run `argo tailcat code`. In Argo, edit that host, choose
  **Tailcat**, paste the code and save, then reconnect the existing window.
  The code must match its saved certificate pin and gateway port. The host ID,
  device token, HTTP/SOCKS ports, workspace layout and development-machine PTYs
  are retained. Choose **直连网关** and reconnect to use the original address.
* `argo tailcat status` shows enabled/running/error only. `enable` explicitly
  starts or retries the helper and persists intent; `disable` stops Tailcat
  without stopping argo or its PTYs. A normal argo update restarts the helper
  with the same saved identity. An unexpected helper exit is reported by status;
  the server does not enter an unbounded restart loop.

**The entire Tailcat address/code is a credential containing a PSK.** Deliver it
only to your own Argo, as with a pairing code. It is intentionally printed only
by `pair --transport tailcat` and `tailcat code`, never status or diagnostics.
Do not paste it into a URL, DNS, group chat, issue, analytics or logs. Mac stores
it in the per-host Keychain service `dev.loom.Loom.tailcat`, separate from the
device token; host UserDefaults contain only `transport: tailcat`.

The development machine keeps identity and enabled intent under
`$XDG_CONFIG_HOME/loom/gateway/tailcat/` (or `~/.config/loom/gateway/tailcat/`),
directory 0700, identity file 0600. Disabling preserves identity for resuming.
To replace a disclosed Tailcat credential: disable, remove only this directory's
`identity.json`, enable, and issue a fresh code to your Mac. Revoke a disclosed
gateway device token with `argo devices revoke <id>`.

The helper serves exactly the running gateway's TCP port, dialing only
`127.0.0.1:<that port>`; there is no arbitrary forwarding, shell, UDP or exit
node. The gateway must listen on an address reachable via loopback. Possession
of the Tailcat PSK does not bypass gateway TLS/device authentication.

Mac starts one bundled helper per host/connection attempt. Each helper chooses
its own random `127.0.0.1` listener. Configuration is JSON on a private stdin
pipe; PSKs are never command-line arguments. Parent EOF, stop, cancellation and
helper termination close its streams/listener. Helper startup/exit failures use
the existing three-failure reconnect budget. Wake/online cannot reset it;
manual retry starts a new cycle. Closing Argo closes only its own transport and
local streams, leaving development-machine PTYs managed by Argo/ptyd.

## Pinned build and distribution

The adapter imports **github.com/tailscale/tailcat v0.7.0**, release commit
`15ab9e68bfc6534a61797d7af28cedd42b54a3a5`, BSD-3-Clause
([license](../tools/tailcat-helper/TAILCAT-LICENSE)). Its separate Go module and
`go.sum` lock the complete dependency graph without changing Argo's Go module.
The official v0.7.0 source archive SHA-256 is
`54a97d9046d0bf2afbf99987ff630fc425ee79272c6c7ccd645a49a076d3cecb`.
The build uses **Go 1.27.1**, CGO disabled, and the official `build-tags.txt`
omit list. Set `TAILCAT_GO` to that Go executable when the main `go` is older.
An optional `TAILCAT_MODCACHE` selects the helper's module cache independently.
Run `go mod download` in `tools/tailcat-helper` with that toolchain to provision
a build cache once; subsequent builds can use `GOTOOLCHAIN=local GOPROXY=off`.
`go.sum` verifies downloaded module content; `go mod verify` verifies the cache.

Why a small official-package adapter instead of invoking the official CLI:
v0.7.0 has no Mac release artifact, its `forward <address> local:remote` accepts
the PSK address in argv and emits mappings to diagnostic output, and it has no
private address-file/stdin interface. The adapter uses official Server/Client
and ProxyConns, adds only private input/readiness and single-port ownership;
it does not implement a new network stack or gateway protocol.

* `scripts/build-tailcat.sh OUTPUT linux|darwin amd64|arm64`: standalone helper.
* `scripts/build-argo.sh /absolute/output/argo [go build flags]` / `make build`:
  embed the matching Linux helper in argo through a private Go build overlay.
  Extraction uses a content-addressed, owner-only file; the atomic argo upgrade
  therefore carries its helper, with no system installation or PATH lookup.
  An ordinary `go build ./cmd/loomd` remains useful for development/tests, and
  explicitly rejects Tailcat enable because it has no bundled helper.
* `mac/build.sh` bundles the signed helper for the selected Mac architecture
  in Resources/tailcat. A manifest records its SHA-256 and size after signing.
  The client verifies the manifest before each launch. No brew or user-installed
  tailcat is required. Bundles license/notice files of every linked module;
  `scripts/tailcat-notices.py OUTPUT` collects them from the locked graph.
  It copies only license/notice documents (source files such as
  `license_test.go` are excluded) and rebuilds OUTPUT on every run, so a built
  tree stays valid for `go list ./...` and `go vet ./...`.
  The app's signature covers helpers, manifest and notices.
* `scripts/build-linux-release.sh` builds both Linux architectures independently.
  Each service includes its matching helper. The `make` build also writes `bin/tailcat-licenses`; keep these notices when
  redistributing Linux binaries (`scripts/tailcat-notices.py OUTPUT` can produce
  another copy).

No build or test command here deploys, pushes or changes an existing service.

## Validation

`make check`; `node --test web/dev/test/*.test.mjs`;
`node --test vscode-ext/loom-bridge/test/*.test.js`; `swift test --package-path mac`.
Use private HOME/XDG/GOCACHE and clear LOOM_* / Agent configuration variables.
For actual Tailcat + private DERP/STUN + real TLS gateway tests, run
`scripts/test-tailcat.sh` on Linux with Go 1.27.1 available as `TAILCAT_GO`.
It uses only random loopback test endpoints and never contacts a business
service or public relay. It also boots a privately configured bundled argo and exercises its CLI/control
socket enable, status, connection code, pairing code, disable and retry. It tests
pairing, pin mismatch, refused token,
HTTP/control/reverse attach, dev egress, denial of another port, stream/listener
close, separate helpers and identity/device continuity across restart. The
printed path is the helper's observed direct/relay path at readiness.

Linux Swift tests exercise parsing, host persistence, helper processes,
startup failures, close/isolation and the three-failure reconnect state.
Network.framework, Keychain UI, wake behavior and installed/signed app execution
need macOS. Cross-SDK typechecking covers the Mac code but is not a Mac runtime
test. The CI Mac job builds both helper architectures and verifies signatures,
architectures and resource hashes.

Validation on the Linux development host (2026-11-01):

| Check | Result |
| --- | --- |
| `make check` with pinned helper toolchain/cache | `go test ./...` and `go vet ./...` passed |
| `scripts/test-tailcat.sh` | Real private DERP/STUN, embedded-helper CLI and TLS gateway E2E passed; readiness observed both `direct` and `relay` |
| Helper `go vet -mod=readonly -tags <official omit tags> ./...` | Passed |
| `go test -race ./internal/tailtransport` | Passed |
| `swift test --package-path mac` with private scratch/cache | 158 tests passed |
| Private macOS 15.2 SDK typecheck | LoomKit, app and tests passed; read-only SDK/compiler, private output/cache and private XCTest typecheck stub |
| `node --test web/dev/test/*.test.mjs` | 365 passed |
| `node --test vscode-ext/loom-bridge/test/*.test.js` | 34 passed |
| Helper cross-build | Mach-O arm64 + x86_64; static Linux amd64 + arm64 |
| `mac/remote.sh <private-output>` | Both static Linux argo builds and SHA-256/size manifest verified |
| Third-party notice collection | 32 linked modules across all four targets, each with packaged license files |

All runtime checks used private HOME/XDG/GOCACHE, fake Agent CLIs and random
loopback endpoints; all test secrets stayed in private files/pipes. No live
service/host/Keychain was used. The Mac app installation, codesigning/notarizing,
Network.framework runtime, actual Keychain UI, sleep/wake and installed-app
multi-host interaction have not been run on this Linux host. CI packaging and
Mac acceptance remain for the coordinator; the CI changes were not triggered.

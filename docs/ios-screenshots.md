# iOS screenshots

`phone_devices(platform="ios")` and `phone_screenshot(platform="ios", serial="…")`
use the Mac's existing authorized usbmux channel. iOS 16 and earlier retain the
paired `screenshotr` path. After a paired session reports `InvalidService` on a
known iOS 17.4 or later version (including 26.6), screenshots use the pinned
`pymobiledevice3` **11.52.1** backend in a short-lived Python process.

The adapter calls the upstream `UserspaceRsdTunnel`, `DvtProvider` and `Screenshot`
APIs. It disables automatic pairing and Bonjour/RemotePairing fallback, fixes the
selected UDID and authorized Unix socket, and checks the RSD UDID before opening
DVT. It uses no root, native `remoted`, `tunneld`, WDA, or handwritten protocol
stack. The previous paired session closes before the helper starts. Cancellation
interrupts the helper, then kills it after two seconds if necessary, waits for
exit and removes its private scratch directory. PNG output goes through the
existing image dimension, decoding, resize and permissions path.

The 11.52.1 adapter explicitly binds the high-level tunnel's `create_using_usbmux`
reference to the public factory with `connection_type="USB"` and the authorized
socket. This version-specific binding happens once inside the disposable helper,
after checking the installed version and before opening a transport. It preserves
the upstream `UserspaceRsdTunnel` disconnect watcher and serialized cleanup while
preventing a detached USB phone from being reselected as a Network connection.

iOS **17.0–17.3** is outside this remote USB implementation. Use Xcode's Devices
and Simulators window for those versions. For modern devices, enable Developer
Mode, unlock and trust the Mac, and let Xcode prepare the developer image. A
missing service, image, permission or dependency produces an explicit error.

## Install on the screenshot execution host

Open Settings → device tools → **截图执行主机**, whose heading names the selected
Argo service host. Choose **安装截图工具**. The Mac's ADB/USB controls use the native
Mac bridge; screenshot installation and configuration use the selected service
host's authorized HTTP API. A remote Linux service therefore installs its own
backend while the Mac forwards the authorized USB socket.

The explicit `POST /api/device-tools/update` body `{"id":"ios-screenshot"}`
requires the existing `WriteGlobal` permission. An empty body still updates ADB.
The screenshot installer downloads fixed CPython **3.13.17+20261021** runtime
archives for Linux or macOS, amd64 or arm64, and verifies their published size
and SHA-256. It creates a private venv at its final absolute generation path,
uses standard pip to download only hash-pinned wheels from official PyPI, installs
from that wheel directory without network access, then checks the exact
pymobiledevice3 version and userspace/DVT imports offline. It uses the service's
existing network/proxy settings and does not require system Python.

Each successful install lives under
`<XDG_DATA_HOME>/loom/pymobiledevice3-11.52.1+<generation>/` (default data root
`~/.local/share`). `devicetools` activates the completed generation only after
the checks pass. Failed or cancelled installations remove their own generation
and preserve the previous selection. venv launchers keep their original absolute
paths. Runtime and installed wheel license files, locked requirements, the pip
installation report and `THIRD-PARTY-NOTICES.json` remain in the generation.

An existing complete environment can be selected by entering its Python
executable's absolute path in the same host row. Saving an enabled custom path
runs the offline version/import check. The setting is
`deviceTools.ios-screenshot.path` in the service host's existing `config.json`;
`deviceTools.ios-screenshot.disabled` disables it. Resolution uses that explicit
path or the activated managed generation. The original fixed-version managed
path is also recognized when present. It never searches system `PATH`; invalid
paths or version mismatches produce an explicit error. Screenshot capture never
invokes pip or installs software.

The 94 conditional requirements and 129 wheel SHA-256 values were generated from
uv 0.13.7 target resolutions and official pip wheel reports for the four supported
platforms. The pinned-library USB/Network regression and private Linux amd64
runtime/offline installation are automated checks. macOS/arm64 execution and
dedicated Mac+iPhone screenshot acceptance require their target hardware.

Upstream package: <https://pypi.org/project/pymobiledevice3/11.52.1/>, Python
`>=3.9`, **GPL-3.0-or-later**. The verified release source SHA-256 is
`097eefb68b9f04f33d564c122a78b7d2d7d71437c0a438f0a086954e755ccd29`;
the wheel SHA-256 is
`022cca3da808218fb9b415901d4cf7fde55992fe0752ac3f584cf6f748993c48`.
The application embeds the adapter and lock file; the explicit installer downloads
upstream runtime and wheel artifacts. Their license files and version/provenance
records are retained in the private managed environment.

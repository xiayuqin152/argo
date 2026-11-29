"""Short-lived USB-only screenshot adapter for pymobiledevice3 11.52.1."""

import asyncio
import importlib.metadata
import logging
import os
import sys
from functools import partial
from pathlib import Path


class ScreenshotAdapterError(Exception):
    pass


async def capture():
    installed = importlib.metadata.version("pymobiledevice3")
    if installed != "11.52.1":
        raise ScreenshotAdapterError("requires pymobiledevice3 11.52.1; installed " + installed)

    # Import after checking the version and before opening any device socket.
    from pymobiledevice3.lockdown import create_using_usbmux
    from pymobiledevice3.remote import userspace_tunnel
    from pymobiledevice3.services.dvt.instruments.dvt_provider import DvtProvider
    from pymobiledevice3.services.dvt.instruments.screenshot import Screenshot

    udid, socket, output = sys.argv[1:]
    if os.environ.get("USBMUXD_SOCKET_ADDRESS") != socket:
        raise ScreenshotAdapterError("authorized USB socket missing")
    # 11.52.1's high-level tunnel does not expose connection_type. Bind its
    # one factory reference inside this disposable process before any I/O;
    # re-selection must never switch a disconnected USB phone to Network.
    userspace_tunnel.create_using_usbmux = partial(
        create_using_usbmux, connection_type="USB", usbmux_address=socket
    )
    async with userspace_tunnel.UserspaceRsdTunnel(
        serial=udid, autopair=False, remotepairing_fallback=False
    ) as rsd:
        if rsd.udid != udid:
            raise ScreenshotAdapterError("RSD device does not match the selected UDID")
        async with DvtProvider(rsd) as dvt, Screenshot(dvt) as screenshot:
            data = await screenshot.get_screenshot()
            if not data or len(data) > 16 << 20 or not data.startswith(b"\x89PNG\r\n\x1a\n"):
                raise ScreenshotAdapterError("screenshot is not PNG or exceeds 16 MiB")
            with Path(output).open("xb") as target:
                target.write(data)


logging.disable(logging.CRITICAL)
os.umask(0o077)
try:
    asyncio.run(capture())
except KeyboardInterrupt:
    sys.exit(130)
except Exception as error:
    # No traceback or protocol payloads: pairing records stay in the socket
    # transport and are never returned as diagnostics.
    if isinstance(error, ScreenshotAdapterError):
        print(str(error), file=sys.stderr)
    elif isinstance(error, importlib.metadata.PackageNotFoundError):
        print("missing pymobiledevice3 11.52.1 in the configured Python environment; screenshot never installs dependencies", file=sys.stderr)
    elif isinstance(error, ModuleNotFoundError):
        print("missing pymobiledevice3 dependency: " + str(error.name), file=sys.stderr)
    else:
        print(type(error).__name__, file=sys.stderr)
    sys.exit(1)

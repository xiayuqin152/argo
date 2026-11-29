"""Exercise the shipped adapter without importing a device transport."""

import base64
import contextlib
import importlib.metadata
import io
import logging
import os
from pathlib import Path
import runpy
import sys
import tempfile
import types
import unittest
from unittest.mock import patch

ADAPTER = Path(__file__).resolve().parents[1] / "rsd_screenshot.py"
PNG = base64.b64decode("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a6V8AAAAASUVORK5CYII=")


class AdapterTests(unittest.TestCase):
    def run_adapter(self, *, version="11.52.1", udid="selected-phone", data=PNG,
                    error=None, socket="/authorized.sock", existing=None):
        events = []

        class Context:
            def __init__(self, name):
                self.name = name

            async def __aenter__(self):
                events.append("open " + self.name)
                if self.name == "tunnel":
                    await modules["pymobiledevice3.remote.userspace_tunnel"].create_using_usbmux(
                        serial="selected-phone", autopair=False
                    )
                return types.SimpleNamespace(udid=udid) if self.name == "tunnel" else self

            async def __aexit__(self, *args):
                events.append("close " + self.name)

            async def get_screenshot(self):
                events.append("screenshot")
                if error:
                    raise error
                return data

        def tunnel(**kwargs):
            self.assertEqual(kwargs, {"serial": "selected-phone", "autopair": False,
                                      "remotepairing_fallback": False})
            events.append("userspace only")
            return Context("tunnel")

        async def create_using_usbmux(**kwargs):
            self.assertEqual(kwargs, {"serial": "selected-phone", "autopair": False,
                                      "connection_type": "USB", "usbmux_address": "/authorized.sock"})
            events.append("select USB")

        modules = {}
        for name in ["pymobiledevice3", "pymobiledevice3.lockdown", "pymobiledevice3.remote", "pymobiledevice3.services",
                     "pymobiledevice3.services.dvt", "pymobiledevice3.services.dvt.instruments",
                     "pymobiledevice3.remote.userspace_tunnel",
                     "pymobiledevice3.services.dvt.instruments.dvt_provider",
                     "pymobiledevice3.services.dvt.instruments.screenshot"]:
            modules[name] = types.ModuleType(name)
            modules[name].__path__ = []
        modules["pymobiledevice3.remote.userspace_tunnel"].UserspaceRsdTunnel = tunnel
        modules["pymobiledevice3.lockdown"].create_using_usbmux = create_using_usbmux
        modules["pymobiledevice3.remote"].userspace_tunnel = modules["pymobiledevice3.remote.userspace_tunnel"]
        modules["pymobiledevice3.services.dvt.instruments.dvt_provider"].DvtProvider = lambda rsd: Context("dvt")
        modules["pymobiledevice3.services.dvt.instruments.screenshot"].Screenshot = lambda dvt: Context("shot")
        stderr = io.StringIO()
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory) / "screenshot.png"
            if existing is not None:
                output.write_bytes(existing)
            old_mask = os.umask(0o077)
            old_logging = logging.root.manager.disable
            code = 0
            try:
                with patch.dict(sys.modules, modules), patch.object(sys, "argv", [str(ADAPTER), "selected-phone", "/authorized.sock", str(output)]), patch.dict(os.environ, {"USBMUXD_SOCKET_ADDRESS": socket}), contextlib.redirect_stderr(stderr):
                    if isinstance(version, Exception):
                        version_patch = patch.object(importlib.metadata, "version", side_effect=version)
                    else:
                        version_patch = patch.object(importlib.metadata, "version", return_value=version)
                    with version_patch:
                        try:
                            runpy.run_path(str(ADAPTER), run_name="__main__")
                        except SystemExit as exit_error:
                            code = exit_error.code
                result = output.read_bytes() if output.exists() else None
                mode = output.stat().st_mode & 0o777 if output.exists() else None
            finally:
                os.umask(old_mask)
                logging.disable(old_logging)
        return code, result, mode, events, stderr.getvalue()

    def test_png_and_all_contexts_close(self):
        code, data, mode, events, stderr = self.run_adapter()
        self.assertEqual((code, data, mode, stderr), (0, PNG, 0o600, ""))
        self.assertEqual(events, ["userspace only", "open tunnel", "select USB", "open dvt", "open shot",
                                  "screenshot", "close shot", "close dvt", "close tunnel"])

    def test_version_missing_package_and_socket_fail_before_transport(self):
        for version, socket, message in [("11.52.0", "/authorized.sock", "requires pymobiledevice3 11.52.1"),
                                          (importlib.metadata.PackageNotFoundError("pymobiledevice3"), "/authorized.sock", "missing pymobiledevice3 11.52.1"),
                                          ("11.52.1", "/foreign.sock", "authorized USB socket missing")]:
            with self.subTest(version=str(version), socket=socket):
                code, data, _, events, stderr = self.run_adapter(version=version, socket=socket)
                self.assertEqual((code, data, events), (1, None, []))
                self.assertIn(message, stderr)

    def test_wrong_device_closes_tunnel_before_dvt(self):
        code, data, _, events, stderr = self.run_adapter(udid="foreign-phone")
        self.assertEqual((code, data, events), (1, None, ["userspace only", "open tunnel", "select USB", "close tunnel"]))
        self.assertIn("selected UDID", stderr)

    def test_invalid_png_and_size_close_all_resources(self):
        for data in [b"", b"TIFF", b"\x89PNG\r\n\x1a\n" + bytes(16 << 20)]:
            with self.subTest(size=len(data)):
                code, result, _, events, stderr = self.run_adapter(data=data)
                self.assertEqual((code, result), (1, None))
                self.assertEqual(events[-3:], ["close shot", "close dvt", "close tunnel"])
                self.assertIn("not PNG or exceeds 16 MiB", stderr)

    def test_library_errors_do_not_disclose_protocol_payload(self):
        code, result, _, events, stderr = self.run_adapter(error=RuntimeError("secret-pair-record-payload"))
        self.assertEqual((code, result, stderr), (1, None, "RuntimeError\n"))
        self.assertEqual(events[-3:], ["close shot", "close dvt", "close tunnel"])

    def test_existing_output_is_not_overwritten(self):
        code, result, _, events, stderr = self.run_adapter(existing=b"keep")
        self.assertEqual((code, result, stderr), (1, b"keep", "FileExistsError\n"))
        self.assertEqual(events[-3:], ["close shot", "close dvt", "close tunnel"])


if __name__ == "__main__":
    unittest.main()

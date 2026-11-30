#!/usr/bin/env python3
"""Unit tests for scripts/verify-mac-bundle.py using temporary mock Argo.app fixtures."""
import hashlib
import importlib.util
import json
import os
import stat
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

SCRIPT_PATH = Path(__file__).resolve().parent / "verify-mac-bundle.py"


def _load_module():
    spec = importlib.util.spec_from_file_location("verify_mac_bundle", SCRIPT_PATH)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


verify_mod = _load_module()


def _write_file(path: Path, data: bytes) -> dict:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(data)
    return {"size": len(data), "sha256": hashlib.sha256(data).hexdigest()}


def _write_exec(path: Path, body: str) -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(body, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)
    return path


def _make_mock_bundle(root: Path, arch: str = "arm64") -> Path:
    app = root / "Argo.app"
    res = app / "Contents" / "Resources"

    _write_file(app / "Contents" / "MacOS" / "Argo", b"fake-argo-macho")

    r_amd64 = _write_file(res / "remote" / "linux-amd64" / "argo", b"fake-linux-amd64")
    r_arm64 = _write_file(res / "remote" / "linux-arm64" / "argo", b"fake-linux-arm64")
    (res / "remote" / "manifest.json").write_text(
        json.dumps(
            {
                "loomd": {"version": "1.0.50", "commit": "abc123456789", "ptyd": 2, "build": 5300},
                "files": {
                    "linux-amd64/argo": r_amd64,
                    "linux-arm64/argo": r_arm64,
                },
            },
            indent=2,
        )
        + "\n",
        encoding="utf-8",
    )

    tc_rel = f"darwin-{arch}/argo-tailcat"
    tc_meta = _write_file(res / "tailcat" / tc_rel, b"fake-tailcat-macho")
    (res / "tailcat" / "manifest.json").write_text(
        json.dumps({tc_rel: tc_meta}, indent=2) + "\n",
        encoding="utf-8",
    )
    _write_file(res / "tailcat" / "licenses" / "modules.json", b'{"modules": []}\n')

    loc_rel = f"darwin-{arch}/argo"
    loc_meta = _write_file(res / "local" / loc_rel, b"fake-local-argo-macho")
    (res / "local" / "manifest.json").write_text(
        json.dumps(
            {
                "loomd": {"version": "1.0.50", "commit": "abc123456789", "ptyd": 2, "build": 5300},
                "files": {loc_rel: loc_meta},
            },
            indent=2,
        )
        + "\n",
        encoding="utf-8",
    )
    return app


def _make_fake_tools(
    root: Path,
    *,
    lipo_archs: str = "arm64",
    go_tags: str = "-tags=herdrcorebundle",
) -> tuple[str, str]:
    bin_dir = root / "fakebin"
    lipo = _write_exec(
        bin_dir / "lipo",
        f"#!/bin/sh\necho '{lipo_archs}'\n",
    )
    go_bin = _write_exec(
        bin_dir / "go",
        f"#!/bin/sh\ncat <<'EOF'\n/fake/argo: go1.27.1\n\tpath\tloom/cmd/loomd\n\tbuild\t{go_tags}\nEOF\n",
    )
    return str(lipo), str(go_bin)


class VerifyMacBundleTest(unittest.TestCase):
    def test_valid_arm64_and_amd64_bundles(self):
        for arch, swift_arch in (("arm64", "arm64"), ("amd64", "x86_64")):
            with self.subTest(arch=arch), tempfile.TemporaryDirectory() as td:
                tmp = Path(td)
                app = _make_mock_bundle(tmp, arch=arch)
                lipo, go_bin = _make_fake_tools(tmp, lipo_archs=swift_arch)
                summary = verify_mod.verify_bundle(app, arch, lipo_bin=lipo, go_bin=go_bin)
                self.assertEqual(summary["local"]["loomd"]["version"], "1.0.50")
                self.assertIn(f"darwin-{arch}/argo-tailcat", summary["tailcat"])

    def test_wrong_lipo_arch_fails(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            app = _make_mock_bundle(tmp, arch="arm64")
            lipo, go_bin = _make_fake_tools(tmp, lipo_archs="x86_64")
            with self.assertRaisesRegex(verify_mod.BundleVerifyError, "arch mismatch"):
                verify_mod.verify_bundle(app, "arm64", lipo_bin=lipo, go_bin=go_bin)

    def test_local_argo_with_tailcatbundle_fails(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            app = _make_mock_bundle(tmp, arch="arm64")
            lipo, go_bin = _make_fake_tools(tmp, go_tags="-tags=tailcatbundle,herdrcorebundle")
            with self.assertRaisesRegex(verify_mod.BundleVerifyError, "tailcatbundle"):
                verify_mod.verify_bundle(app, "arm64", lipo_bin=lipo, go_bin=go_bin)

    def test_local_argo_missing_herdrcorebundle_fails(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            app = _make_mock_bundle(tmp, arch="arm64")
            lipo, go_bin = _make_fake_tools(tmp, go_tags="-tags=netgo")
            with self.assertRaisesRegex(verify_mod.BundleVerifyError, "herdrcorebundle"):
                verify_mod.verify_bundle(app, "arm64", lipo_bin=lipo, go_bin=go_bin)

    def test_remote_manifest_sha256_mismatch_fails(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            app = _make_mock_bundle(tmp, arch="arm64")
            lipo, go_bin = _make_fake_tools(tmp)
            target = app / "Contents/Resources/remote/linux-amd64/argo"
            target.write_bytes(b"TAMPERED-amd64!!")
            with self.assertRaisesRegex(verify_mod.BundleVerifyError, "remote sha256 mismatch"):
                verify_mod.verify_bundle(app, "arm64", lipo_bin=lipo, go_bin=go_bin)

    def test_remote_manifest_size_mismatch_fails(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            app = _make_mock_bundle(tmp, arch="arm64")
            lipo, go_bin = _make_fake_tools(tmp)
            target = app / "Contents/Resources/remote/linux-arm64/argo"
            target.write_bytes(b"short")
            with self.assertRaisesRegex(verify_mod.BundleVerifyError, "remote size mismatch"):
                verify_mod.verify_bundle(app, "arm64", lipo_bin=lipo, go_bin=go_bin)

    def test_missing_tailcat_licenses_modules_json_fails(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            app = _make_mock_bundle(tmp, arch="arm64")
            lipo, go_bin = _make_fake_tools(tmp)
            (app / "Contents/Resources/tailcat/licenses/modules.json").unlink()
            with self.assertRaisesRegex(verify_mod.BundleVerifyError, "modules.json"):
                verify_mod.verify_bundle(app, "arm64", lipo_bin=lipo, go_bin=go_bin)

    def test_local_manifest_missing_ptyd_fails(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            app = _make_mock_bundle(tmp, arch="arm64")
            lipo, go_bin = _make_fake_tools(tmp)
            manifest = app / "Contents/Resources/local/manifest.json"
            doc = json.loads(manifest.read_text(encoding="utf-8"))
            doc["loomd"]["ptyd"] = None
            manifest.write_text(json.dumps(doc), encoding="utf-8")
            with self.assertRaisesRegex(verify_mod.BundleVerifyError, "loomd.ptyd"):
                verify_mod.verify_bundle(app, "arm64", lipo_bin=lipo, go_bin=go_bin)

    def test_cli_end_to_end_via_path(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            app = _make_mock_bundle(tmp, arch="arm64")
            lipo, _ = _make_fake_tools(tmp, lipo_archs="arm64")
            env = dict(os.environ)
            env["PATH"] = f"{Path(lipo).parent}:{env.get('PATH', '')}"

            ok = subprocess.run(
                [sys.executable, str(SCRIPT_PATH), str(app), "--arch", "arm64"],
                capture_output=True,
                text=True,
                env=env,
                check=False,
            )
            self.assertEqual(ok.returncode, 0, ok.stderr)
            parsed = json.loads(ok.stdout)
            self.assertEqual(parsed["remote"]["loomd"]["version"], "1.0.50")

            # Tamper tailcat binary and confirm non-zero exit
            (app / "Contents/Resources/tailcat/darwin-arm64/argo-tailcat").write_bytes(b"bad")
            bad = subprocess.run(
                [sys.executable, str(SCRIPT_PATH), str(app), "--arch", "arm64"],
                capture_output=True,
                text=True,
                env=env,
                check=False,
            )
            self.assertNotEqual(bad.returncode, 0)
            self.assertIn("tailcat", bad.stderr)


if __name__ == "__main__":
    unittest.main()

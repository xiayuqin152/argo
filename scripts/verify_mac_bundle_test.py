#!/usr/bin/env python3
"""Tests for macOS bundle verification and signing with synthetic fixtures."""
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
BUILD_SCRIPT = SCRIPT_PATH.parent.parent / "mac" / "build.sh"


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

    def test_unexpected_remote_payload_fails(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            app = _make_mock_bundle(tmp, arch="arm64")
            lipo, go_bin = _make_fake_tools(tmp)
            _write_file(app / "Contents/Resources/remote/linux-amd64/argo", b"legacy")
            with self.assertRaisesRegex(verify_mod.BundleVerifyError, "unexpected remote payload"):
                verify_mod.verify_bundle(app, "arm64", lipo_bin=lipo, go_bin=go_bin)

    def test_corrupt_local_manifest_fails(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            app = _make_mock_bundle(tmp, arch="arm64")
            lipo, go_bin = _make_fake_tools(tmp)
            target = app / "Contents/Resources/local/darwin-arm64/argo"
            size = target.stat().st_size
            for data, error in [(b"x" * size, "sha256 mismatch"), (b"short", "size mismatch")]:
                with self.subTest(error=error):
                    target.write_bytes(data)
                    with self.assertRaisesRegex(verify_mod.BundleVerifyError, "local " + error):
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
            self.assertNotIn("remote", parsed)
            self.assertEqual(parsed["local"]["loomd"]["version"], "1.0.50")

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


class MacBuildSigningTest(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.root = Path(work.name)
        self.pem = self.root / "explicit signing.pem"
        self.log = self.root / "signer.log"
        self.cached_pem = self.root / "argo-build/signing/loom-local-signing.pem"
        bin_dir = self.root / "bin"
        sdk = self.root / "sdk"
        sdk.mkdir()
        (sdk / "SDKSettings.json").write_text('{"Version":"26.2"}', encoding="utf-8")

        stop = "#!/bin/sh\nexit 99\n"
        for tool in ("go", "swift", "hdiutil", "ditto", "lipo", "plutil", "shasum", "curl"):
            _write_exec(bin_dir / tool, stop)
        _write_exec(self.root / "toolchain/usr/bin/swiftc", stop)
        _write_exec(bin_dir / "uname", '#!/bin/sh\ncase "$1" in -s) echo "$TEST_HOST";; -m) echo arm64;; esac\n')
        _write_exec(bin_dir / "security", """#!/bin/sh
case "$1" in
    list-keychains) if [ "$#" -eq 3 ]; then printf ' "%s/login.keychain-db"\\n' "$HOME"; fi ;;
    import) test -s "$2" ;;
esac
""")
        _write_exec(bin_dir / "codesign", '#!/bin/sh\nprintf "%s\\n" "$@" >>"$TEST_SIGN_LOG"\n')
        rcodesign = _write_exec(bin_dir / "rcodesign", """#!/bin/sh
case "$1" in
    --version) echo 'apple-codesign 0.29.0' ;;
    generate-self-signed-certificate) cp "$TEST_SIGN_PEM" "$5" ;;
    sign|verify) printf '%s\\n' "$@" >>"$TEST_SIGN_LOG" ;;
    *) exit 99 ;;
esac
""")
        openssl_conf = self.root / "openssl.cnf"
        openssl_conf.write_text(
            "[req]\nprompt = no\ndistinguished_name = dn\n[dn]\nCN = Argo Signing Test\n",
            encoding="utf-8",
        )
        self.env = {
            "PATH": f"{bin_dir}:{Path(sys.executable).parent}:/usr/bin:/bin",
            "HOME": str(self.root),
            "TMPDIR": str(self.root),
            "OPENSSL_CONF": str(openssl_conf),
            "GO": str(bin_dir / "go"),
            "LOOM_VERSION": "1.0.0",
            "LOOM_BUILD": "1",
            "ARGO_BUILD_HOME": str(self.root / "argo-build"),
            "ARGO_DARWIN_TOOLCHAIN": str(self.root / "toolchain"),
            "ARGO_MACOS_SDK": str(sdk),
            "RCCODESIGN": str(rcodesign),
            "TEST_SIGN_LOG": str(self.log),
            "TEST_SIGN_PEM": str(self.pem),
        }
        self.cert = self.root / "test.crt"
        self.key = self.root / "test.key"
        subprocess.run(
            ["/usr/bin/openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
             "-out", str(self.cert), "-keyout", str(self.key)],
            env=self.env, capture_output=True, check=True,
        )
        self.pem.write_bytes(self.cert.read_bytes() + self.key.read_bytes())

        # Execute build.sh's setup and signer, stopping before the Swift build.
        setup, _ = BUILD_SCRIPT.read_text(encoding="utf-8").split("\n# Swift build\n", 1)
        self.script = self.root / "signing.sh"
        self.script.write_text(setup + '\nsign_macho "synthetic Mach-O"\n', encoding="utf-8")

    def run_signing(self, host, pem="", signing="local"):
        self.log.write_text("", encoding="utf-8")
        result = subprocess.run(
            ["/bin/bash", str(self.script)], cwd=self.root, text=True, capture_output=True,
            env=dict(self.env, TEST_HOST=host, LOOM_SIGN_PEM=str(pem), LOOM_SIGNING=signing),
        )
        return result, self.log.read_text(encoding="utf-8").splitlines()

    def test_explicit_pem_is_used_on_both_hosts(self):
        linux, args = self.run_signing("Linux", self.pem)
        self.assertEqual(linux.returncode, 0, linux.stderr)
        self.assertEqual(args, ["sign", "--pem-file", str(self.pem), "--timestamp-url", "none",
                                "synthetic Mach-O", "verify", "synthetic Mach-O"])
        self.assertFalse(self.cached_pem.exists())

        fingerprint = subprocess.check_output(
            ["/usr/bin/openssl", "x509", "-in", str(self.cert), "-noout", "-fingerprint", "-sha1"],
            env=self.env, text=True,
        ).strip().split("=", 1)[1].replace(":", "").upper()
        darwin, args = self.run_signing("Darwin", self.pem)
        self.assertEqual(darwin.returncode, 0, darwin.stderr)
        keychain = Path(args[5])
        self.assertEqual(keychain.name, "build.keychain-db")
        self.assertEqual(keychain.parent.parent, self.root)
        self.assertEqual(args, ["--force", "--sign", fingerprint, "--timestamp=none", "--keychain", str(keychain),
                                "synthetic Mach-O", "--verify", "--strict", "synthetic Mach-O"])

    def test_invalid_explicit_pem_is_rejected_on_both_hosts(self):
        empty = self.root / "empty.pem"
        empty.touch()
        for host in ("Linux", "Darwin"):
            for pem, error in ((self.root / "missing.pem", "文件不存在或为空"), (empty, "文件不存在或为空"),
                               (self.cert, "缺少私钥"), (self.key, "缺少证书")):
                with self.subTest(host=host, pem=pem.name):
                    result, args = self.run_signing(host, pem)
                    self.assertEqual(result.returncode, 1, result.stderr)
                    self.assertIn(f"LOOM_SIGN_PEM {error}", result.stderr)
                    self.assertEqual(args, [])
                    self.assertFalse(self.cached_pem.exists())

    def test_adhoc_takes_precedence_over_explicit_pem(self):
        for host, expected in (
            ("Linux", ["sign", "--timestamp-url", "none", "synthetic Mach-O", "verify", "synthetic Mach-O"]),
            ("Darwin", ["--force", "--sign", "-", "--timestamp=none", "synthetic Mach-O",
                        "--verify", "--strict", "synthetic Mach-O"]),
        ):
            with self.subTest(host=host):
                result, args = self.run_signing(host, self.root / "missing.pem", signing="adhoc")
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(args, expected)

    def test_linux_without_pem_uses_local_identity(self):
        result, args = self.run_signing("Linux")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(self.cached_pem.is_file())
        self.assertEqual(args, ["sign", "--pem-file", str(self.cached_pem), "--timestamp-url", "none",
                                "synthetic Mach-O", "verify", "synthetic Mach-O"])


if __name__ == "__main__":
    unittest.main()

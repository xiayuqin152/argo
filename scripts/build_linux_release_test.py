#!/usr/bin/env python3
"""Exercise the Linux release entry point and installer with an offline builder."""
import hashlib
import json
import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path


SCRIPT = Path(__file__).resolve().with_name("build-linux-release.sh")
VERSION = "v1.0.90"
COMMIT = "0123456789abcdefABCDEF0123456789abcdefAB"
BUILDER = r"""#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")/.."
printf '%s\n' "$GOOS/$GOARCH/$CGO_ENABLED" "${1##*/}" "${@:2}" >> builds.log
if [[ "$GOARCH" == arm64 && "${FAIL_ARM64:-0}" == 1 ]]; then
	echo 'mock arm64 build failed' >&2
	exit 42
fi
printf 'mock %s/%s binary\n%s\n' "$GOOS" "$GOARCH" "$4" > "$1"
printf 'finished %s\n' "$GOARCH" >> builds.log
"""


class BuildLinuxReleaseTest(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        scripts = self.root / "mock repo" / "scripts"
        scripts.mkdir(parents=True)
        self.release = scripts / SCRIPT.name
        shutil.copy2(SCRIPT, self.release)
        self.template = scripts / "argo-install.sh.in"
        shutil.copy2(SCRIPT.with_name(self.template.name), self.template)
        builder = scripts / "build-argo.sh"
        builder.write_text(BUILDER, encoding="utf-8")
        builder.chmod(0o755)
        self.log = scripts.parent / "builds.log"
        self.output = self.root / "output dir"

    def invoke(self, *args, **env):
        return subprocess.run(
            [str(self.release), *args],
            cwd=self.root,
            env={
                "PATH": os.environ["PATH"],
                "GOOS": "windows",
                "GOARCH": "386",
                "CGO_ENABLED": "1",
                **env,
            },
            capture_output=True,
            text=True,
            umask=0o077,
        )

    def run_release(self, version=VERSION, build="5247", commit=COMMIT, **env):
        return self.invoke(self.output.name, version, build, commit, **env)

    def test_usage_rejects_missing_extra_or_empty_arguments(self):
        for args in ((), ("", VERSION, "1", COMMIT), (self.output.name, VERSION, "1", COMMIT, "extra")):
            with self.subTest(args=args):
                result = self.invoke(*args)
                self.assertEqual(result.returncode, 2, result.stderr)
                self.assertIn("OUTPUT_DIR VERSION BUILD COMMIT", result.stderr)
                self.assertFalse(self.log.exists())

    def test_release_builds_both_architectures_and_renders_installer(self):
        result = self.run_release()
        self.assertEqual(result.returncode, 0, result.stderr)

        flags = (
            f"-s -w -X loom/internal/server.Version={VERSION} "
            f"-X loom/internal/server.Commit={COMMIT} -X loom/internal/server.buildText=5247"
        )
        expected_calls = []
        hashes = {}
        for arch in ("amd64", "arm64"):
            name = f"argo-linux-{arch}"
            expected_calls.extend(
                [f"linux/{arch}/0", name, "-trimpath", "-ldflags", flags, f"finished {arch}"]
            )
            binary = self.output / name
            self.assertEqual(binary.stat().st_mode & 0o777, 0o755)
            data = binary.read_bytes()
            self.assertEqual(data, f"mock linux/{arch} binary\n{flags}\n".encode())
            hashes[arch] = hashlib.sha256(data).hexdigest()
        self.assertEqual(self.log.read_text().splitlines(), expected_calls)

        manifest = json.loads((self.output / "argo-linux.json").read_text())
        self.assertEqual(manifest, {"version": VERSION, "build": 5247, "commit": COMMIT, "sha256": hashes})
        self.assertIs(type(manifest["build"]), int)
        installer = self.output / "argo-install.sh"
        rendered = installer.read_text()
        self.assertIn(f"version='{VERSION}'", rendered)
        for arch, digest in hashes.items():
            self.assertIn(f"{arch}_sha256='{digest}'", rendered)
        self.assertNotIn("@VERSION@", rendered)
        self.assertNotIn("_SHA256@", rendered)
        self.assertEqual(installer.stat().st_mode & 0o777, 0o755)
        self.assertEqual((self.output / "argo-linux.json").stat().st_mode & 0o777, 0o644)
        self.assertEqual(
            {path.name for path in self.output.iterdir()},
            {"argo-linux-amd64", "argo-linux-arm64", "argo-linux.json", "argo-install.sh"},
        )

    def test_zero_padded_build_number_is_encoded_as_decimal(self):
        result = self.run_release(build="0008")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads((self.output / "argo-linux.json").read_text())["build"], 8)
        self.assertIn("loom/internal/server.buildText=8\n", self.log.read_text())

    def test_invalid_metadata_fails_before_building(self):
        for args, diagnostic in (
            ({"version": "1.0.90"}, "VERSION"),
            ({"version": "v1.0." + "9" * 60}, "VERSION"),
            ({"build": "0"}, "BUILD"),
            ({"build": "-1"}, "BUILD"),
            ({"build": "9223372036854775808"}, "BUILD"),
            ({"commit": COMMIT[:-1]}, "COMMIT"),
            ({"commit": "g" + COMMIT[1:]}, "COMMIT"),
        ):
            with self.subTest(args=args):
                result = self.run_release(**args)
                self.assertEqual(result.returncode, 2, result.stderr)
                self.assertIn(diagnostic, result.stderr)
                self.assertFalse(self.log.exists())
                self.assertFalse(self.output.exists())

    def test_missing_template_fails_before_building(self):
        self.template.unlink()
        result = self.run_release()
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("missing installer template", result.stderr)
        self.assertFalse(self.log.exists())
        self.assertFalse(self.output.exists())

    def test_never_merges_release_sets(self):
        self.output.mkdir()
        conflict = self.output / "argo-linux-arm64"
        conflict.mkdir()
        result = self.run_release()
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(list(self.output.iterdir()), [conflict])
        self.assertEqual(list(self.output.parent.glob(".argo-linux-release.*")), [])

    def test_failed_second_build_preserves_previous_release(self):
        first = self.run_release()
        self.assertEqual(first.returncode, 0, first.stderr)
        previous = {path.name: path.read_bytes() for path in self.output.iterdir()}
        result = self.run_release(version="v1.0.91", build="5248", FAIL_ARM64="1")
        self.assertEqual(result.returncode, 42, result.stderr)
        self.assertIn("mock arm64 build failed", result.stderr)
        self.assertEqual({path.name: path.read_bytes() for path in self.output.iterdir()}, previous)


if __name__ == "__main__":
    unittest.main()

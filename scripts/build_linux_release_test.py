#!/usr/bin/env python3
"""Exercise the Linux release entry point and installer with an offline builder."""
import hashlib
import importlib.util
import json
import os
import shutil
import stat
import subprocess
import sys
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

    def _make_portable_bin(self, *, with_shasum: bool) -> tuple[Path, Path, Path]:
        bin_dir = self.root / ("portable-shasum-bin" if with_shasum else "portable-py-bin")
        bin_dir.mkdir(parents=True, exist_ok=True)
        for tool in ("dirname", "mkdir", "mktemp", "rm", "sed", "chmod", "cut"):
            src = shutil.which(tool)
            self.assertIsNotNone(src, f"missing host tool {tool}")
            dst = bin_dir / tool
            if not dst.exists():
                dst.symlink_to(src)
        py_dst = bin_dir / "python3"
        if not py_dst.exists():
            py_dst.symlink_to(sys.executable)

        mv_log = self.root / f"mv-{bin_dir.name}.log"
        bsd_mv = bin_dir / "mv"
        bsd_mv.write_text(
            f"""#!/bin/bash
printf '%s\\n' "$*" >> "{mv_log}"
for arg in "$@"; do
    if [ "$arg" = "-T" ]; then
        echo "mv: illegal option -- T" >&2
        exit 64
    fi
done
echo "unexpected mv invocation" >&2
exit 65
""",
            encoding="utf-8",
        )
        bsd_mv.chmod(bsd_mv.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)

        shasum_log = self.root / f"shasum-{bin_dir.name}.log"
        if with_shasum:
            shasum = bin_dir / "shasum"
            shasum.write_text(
                f"""#!/bin/bash
set -euo pipefail
printf '%s\\n' "$*" >> "{shasum_log}"
[ "$1" = "-a" ] && [ "$2" = "256" ]
"{sys.executable}" -c 'import hashlib, sys; print(hashlib.sha256(sys.stdin.buffer.read()).hexdigest() + "  -")'
""",
                encoding="utf-8",
            )
            shasum.chmod(shasum.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)
        return bin_dir, shasum_log, mv_log

    def test_portable_without_gnu_sha256sum_and_mv_t(self):
        for with_shasum in (True, False):
            with self.subTest(with_shasum=with_shasum):
                if self.output.exists():
                    shutil.rmtree(self.output)
                bin_dir, shasum_log, mv_log = self._make_portable_bin(with_shasum=with_shasum)
                out_arg = f"{self.output.name}/" if with_shasum else self.output.name
                result = self.invoke(out_arg, VERSION, "5247", COMMIT, PATH=str(bin_dir))
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertFalse(mv_log.exists(), "portable rename must not invoke mv -T")
                if with_shasum:
                    self.assertEqual(len(shasum_log.read_text(encoding="utf-8").splitlines()), 2)

                hashes = {
                    arch: hashlib.sha256((self.output / f"argo-linux-{arch}").read_bytes()).hexdigest()
                    for arch in ("amd64", "arm64")
                }
                manifest = json.loads((self.output / "argo-linux.json").read_text(encoding="utf-8"))
                self.assertEqual(manifest["sha256"], hashes)
                installer = (self.output / "argo-install.sh").read_text(encoding="utf-8")
                for arch, digest in hashes.items():
                    self.assertIn(f"{arch}_sha256='{digest}'", installer)

                # Non-empty destination must still be refused without merging or leaking staging dirs.
                before = {p.name: p.read_bytes() for p in self.output.iterdir()}
                conflict = self.invoke(out_arg, VERSION, "5248", COMMIT, PATH=str(bin_dir))
                self.assertNotEqual(conflict.returncode, 0)
                self.assertEqual({p.name: p.read_bytes() for p in self.output.iterdir()}, before)
                self.assertEqual(list(self.output.parent.glob(".argo-linux-release.*")), [])


def load_tests(loader, standard_tests, pattern):
    """Also execute scripts/build_tailcat_test.py when Makefile's check-scripts runs this module."""
    sibling = Path(__file__).resolve().with_name("build_tailcat_test.py")
    if sibling.is_file():
        spec = importlib.util.spec_from_file_location("build_tailcat_test", sibling)
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)
        standard_tests.addTests(loader.loadTestsFromModule(mod))
    return standard_tests


if __name__ == "__main__":
    unittest.main()

#!/usr/bin/env python3
"""Unit tests for build-tailcat.sh, build-argo.sh, and mac/build.sh Mach-O bindfix."""
import os
import shutil
import stat
import struct
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path


SCRIPTS_DIR = Path(__file__).resolve().parent
REPO_ROOT = SCRIPTS_DIR.parent
BUILD_TAILCAT = SCRIPTS_DIR / "build-tailcat.sh"
BUILD_ARGO = SCRIPTS_DIR / "build-argo.sh"
MAC_BUILD = REPO_ROOT / "mac" / "build.sh"

TARGET_BIND_SYMBOL = "_$s7SwiftUI16_FixedSizeLayoutVAA12ViewModifierAAWP"
SWIFTUI_DYLIB = "/System/Library/Frameworks/SwiftUI.framework/Versions/A/SwiftUI"
SWIFTUICORE_DYLIB = "/System/Library/PrivateFrameworks/SwiftUICore.framework/Versions/A/SwiftUICore"
FOUNDATION_DYLIB = "/System/Library/Frameworks/Foundation.framework/Versions/C/Foundation"


def _write_exec(path: Path, body: str) -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(body, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)
    return path


def _link_tools(bin_dir: Path, names) -> Path:
    bin_dir.mkdir(parents=True, exist_ok=True)
    for name in names:
        src = shutil.which(name)
        if src is None:
            raise RuntimeError(f"required tool not found on PATH: {name}")
        dst = bin_dir / name
        if not dst.exists():
            dst.symlink_to(src)
    return bin_dir


def _extract_bindfix_script() -> str:
    text = MAC_BUILD.read_text(encoding="utf-8")
    marker = 'python3 - "$swift_out/Loom" "$swift_out/Loom.pre-bindfix" <<\'PY\'\n'
    start = text.index(marker) + len(marker)
    end = text.index("\nPY\n", start)
    return text[start:end] + "\n"


def _uleb128(value: int) -> bytes:
    out = bytearray()
    while True:
        byte = value & 0x7F
        value >>= 7
        if value:
            out.append(byte | 0x80)
        else:
            out.append(byte)
            return bytes(out)


def _build_synthetic_macho(dylibs: list[str], bind_stream: bytes) -> tuple[bytes, list[int], int]:
    """Build a minimal thin 64-bit Mach-O with LC_LOAD_DYLIBs and LC_DYLD_INFO_ONLY."""
    load_cmds = bytearray()
    dylib_offsets = []
    for name in dylibs:
        dylib_offsets.append(32 + len(load_cmds))
        raw_name = name.encode("utf-8") + b"\x00"
        cmdsize = 24 + len(raw_name)
        pad = (-cmdsize) % 8
        cmdsize += pad
        # LC_LOAD_DYLIB = 0xC, name_offset = 24
        load_cmds += struct.pack("<6I", 0xC, cmdsize, 24, 0, 0, 0)
        load_cmds += raw_name + (b"\x00" * pad)

    dyld_info_size = 48
    sizeofcmds = len(load_cmds) + dyld_info_size
    bind_off = 32 + sizeofcmds
    # LC_DYLD_INFO_ONLY = 0x80000022: rebase_off/size, bind_off/size, weak, lazy, export
    load_cmds += struct.pack(
        "<2I10I",
        0x80000022,
        dyld_info_size,
        0,
        0,
        bind_off,
        len(bind_stream),
        0,
        0,
        0,
        0,
        0,
        0,
    )
    header = struct.pack(
        "<8I",
        0xFEEDFACF,  # MH_MAGIC_64
        0x0100000C,  # CPU_TYPE_ARM64
        0,           # cpusubtype
        2,           # MH_EXECUTE
        len(dylibs) + 1,
        sizeofcmds,
        1,           # MH_NOUNDEFS
        0,
    )
    return bytes(header + load_cmds + bind_stream), dylib_offsets, bind_off


class BuildTailcatTest(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.repo = self.root / "repo"
        (self.repo / "scripts").mkdir(parents=True)
        (self.repo / "tools" / "tailcat-helper").mkdir(parents=True)
        self.script = self.repo / "scripts" / "build-tailcat.sh"
        shutil.copy2(BUILD_TAILCAT, self.script)
        (self.repo / "tools" / "tailcat-helper" / "build-tags.txt").write_text(
            "ts_omit_test\n", encoding="utf-8"
        )
        self.caller_cwd = self.root / "caller cwd"
        self.caller_cwd.mkdir()
        self.clean_bin = _link_tools(self.root / "clean-bin", ("dirname", "mkdir", "tr"))
        self.log = self.root / "go.log"

    def _make_fake_go(
        self,
        path: Path,
        *,
        goversion: str = "go1.27.1",
        modcache: str = "/synthetic/go127-modcache",
        fail_gomodcache: int = 0,
    ) -> Path:
        return _write_exec(
            path,
            f"""#!/bin/bash
set -euo pipefail
printf '%s | cwd=%s | GOMODCACHE=%s\\n' "$*" "$PWD" "${{GOMODCACHE-}}" >> "{self.log}"
if [ "${{1:-}}" = env ] && [ "${{2:-}}" = GOVERSION ]; then
    printf '%s\\n' "{goversion}"
    exit 0
fi
if [ "${{1:-}}" = env ] && [ "${{2:-}}" = GOMODCACHE ]; then
    if [ "{fail_gomodcache}" -ne 0 ]; then
        exit "{fail_gomodcache}"
    fi
    printf '%s\\n' "{modcache}"
    exit 0
fi
if [ "${{1:-}}" = mod ] && [ "${{2:-}}" = verify ]; then
    exit 0
fi
if [ "${{1:-}}" = build ]; then
    out=""
    while [ "$#" -gt 0 ]; do
        if [ "$1" = -o ]; then
            out="$2"
            shift 2
            continue
        fi
        shift
    done
    case "$out" in
        /*) ;;
        *) echo "expected absolute -o path, got $out" >&2; exit 88 ;;
    esac
    printf 'built-tailcat:%s\\n' "${{GOMODCACHE-}}" > "$out"
    exit 0
fi
echo "unexpected go args: $*" >&2
exit 89
""",
        )

    def test_uses_tailcat_go_without_go_on_path_and_resolves_relative_out(self):
        fake_go = self._make_fake_go(self.root / "toolchains" / "go127" / "bin" / "go")
        result = subprocess.run(
            [str(self.script), "./rel/out/helper", "linux", "amd64"],
            cwd=self.caller_cwd,
            env={"PATH": str(self.clean_bin), "TAILCAT_GO": str(fake_go)},
            capture_output=True,
            text=True,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stderr, "")
        out = self.caller_cwd / "rel" / "out" / "helper"
        self.assertTrue(out.is_file())
        self.assertEqual(out.read_text(encoding="utf-8"), "built-tailcat:/synthetic/go127-modcache\n")
        self.assertEqual(
            {p.name for p in (self.repo / "tools" / "tailcat-helper").iterdir()},
            {"build-tags.txt"},
        )
        log_lines = self.log.read_text(encoding="utf-8").splitlines()
        self.assertTrue(any("mod verify" in line and "GOMODCACHE=/synthetic/go127-modcache" in line for line in log_lines))
        self.assertTrue(any("build " in line and "GOMODCACHE=/synthetic/go127-modcache" in line for line in log_lines))

    def test_ignores_different_go_on_path_when_tailcat_go_is_set(self):
        _write_exec(
            self.clean_bin / "go",
            "#!/bin/sh\necho 'wrong PATH go invoked' >&2\nexit 99\n",
        )
        fake_go = self._make_fake_go(
            self.root / "toolchains" / "go127" / "bin" / "go",
            modcache="/synthetic/expected-cache",
        )
        result = subprocess.run(
            [str(self.script), "helper-bin", "darwin", "arm64"],
            cwd=self.caller_cwd,
            env={"PATH": str(self.clean_bin), "TAILCAT_GO": str(fake_go)},
            capture_output=True,
            text=True,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stderr, "")
        self.assertEqual(
            (self.caller_cwd / "helper-bin").read_text(encoding="utf-8"),
            "built-tailcat:/synthetic/expected-cache\n",
        )

    def test_explicit_tailcat_modcache_exported_before_goversion(self):
        fake_go = self._make_fake_go(
            self.root / "toolchains" / "go127" / "bin" / "go",
            fail_gomodcache=77,
        )
        result = subprocess.run(
            [str(self.script), "helper-bin", "linux", "arm64"],
            cwd=self.caller_cwd,
            env={
                "PATH": str(self.clean_bin),
                "TAILCAT_GO": str(fake_go),
                "TAILCAT_MODCACHE": "/synthetic/explicit-cache",
            },
            capture_output=True,
            text=True,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        log_lines = self.log.read_text(encoding="utf-8").splitlines()
        self.assertTrue(log_lines[0].startswith("env GOVERSION |"))
        self.assertIn("GOMODCACHE=/synthetic/explicit-cache", log_lines[0])
        self.assertFalse(any("env GOMODCACHE" in line for line in log_lines))

    def test_gomodcache_failure_is_not_masked_by_export(self):
        fake_go = self._make_fake_go(
            self.root / "toolchains" / "go127" / "bin" / "go",
            fail_gomodcache=17,
        )
        result = subprocess.run(
            [str(self.script), "helper-bin", "linux", "amd64"],
            cwd=self.caller_cwd,
            env={"PATH": str(self.clean_bin), "TAILCAT_GO": str(fake_go)},
            capture_output=True,
            text=True,
        )
        self.assertEqual(result.returncode, 17, result.stderr)
        log_lines = self.log.read_text(encoding="utf-8").splitlines()
        self.assertFalse(any("mod verify" in line or "build " in line for line in log_lines))

    def test_missing_tailcat_go_reports_go_127_diagnostic(self):
        result = subprocess.run(
            [str(self.script), "helper-bin", "linux", "amd64"],
            cwd=self.caller_cwd,
            env={"PATH": str(self.clean_bin), "TAILCAT_GO": str(self.root / "missing-go")},
            capture_output=True,
            text=True,
        )
        self.assertEqual(result.returncode, 1)
        self.assertIn("Go 1.27.1", result.stderr)


class BuildArgoTest(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.repo = self.root / "repo"
        (self.repo / "scripts").mkdir(parents=True)
        (self.repo / "web" / "docs" / "licenses").mkdir(parents=True)
        (self.repo / "web" / "docs" / "licenses" / "tailcat.txt").write_text(
            "tailcat base notice\n", encoding="utf-8"
        )
        self.script = self.repo / "scripts" / "build-argo.sh"
        shutil.copy2(BUILD_ARGO, self.script)
        self.tailcat_log = self.root / "tailcat.log"
        _write_exec(
            self.repo / "scripts" / "build-tailcat.sh",
            f"""#!/bin/bash
set -euo pipefail
printf 'tailcat:%s:%s:%s:%s\\n' "$2" "$3" "${{TAILCAT_GO-}}" "${{TAILCAT_MODCACHE-}}" >> "{self.tailcat_log}"
printf 'fake-helper' > "$1"
""",
        )
        _write_exec(
            self.repo / "scripts" / "stage-herdr-core.sh",
            "#!/bin/bash\nset -euo pipefail\nprintf 'fake-herdr' > \"$1\"\n",
        )
        _write_exec(
            self.repo / "scripts" / "tailcat-notices.py",
            """#!/usr/bin/env python3
import pathlib, sys
out = pathlib.Path(sys.argv[1])
out.mkdir(parents=True, exist_ok=True)
(out / "modules.json").write_text("[]", encoding="utf-8")
""",
        )
        self.caller_cwd = self.root / "outside caller"
        self.caller_cwd.mkdir()
        self.clean_bin = _link_tools(
            self.root / "clean-bin", ("dirname", "mkdir", "mktemp", "rm", "python3")
        )

    def _make_fake_go(self, path: Path, *, fail_gomodcache: int = 0) -> Path:
        return _write_exec(
            path,
            f"""#!/bin/bash
set -euo pipefail
if [ "${{1:-}}" = env ] && [ "${{2:-}}" = GOARCH ]; then
    printf 'amd64\\n'
    exit 0
fi
if [ "${{1:-}}" = env ] && [ "${{2:-}}" = GOMODCACHE ]; then
    if [ "{fail_gomodcache}" -ne 0 ]; then
        exit "{fail_gomodcache}"
    fi
    printf '/synthetic/argo-modcache\\n'
    exit 0
fi
if [ "${{1:-}}" = build ]; then
    out=""
    while [ "$#" -gt 0 ]; do
        if [ "$1" = -o ]; then
            out="$2"
            shift 2
            continue
        fi
        shift
    done
    case "$out" in
        /*) ;;
        *) echo "expected absolute -o path, got $out" >&2; exit 88 ;;
    esac
    printf 'built-argo:%s\\n' "$PWD" > "$out"
    exit 0
fi
exit 89
""",
        )

    def test_relative_out_writes_to_caller_cwd_not_repo_root(self):
        fake_go = self._make_fake_go(self.root / "bin" / "go")
        result = subprocess.run(
            [str(self.script), "./rel/argo-bin"],
            cwd=self.caller_cwd,
            env={"PATH": str(self.clean_bin), "GO": str(fake_go)},
            capture_output=True,
            text=True,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        out = self.caller_cwd / "rel" / "argo-bin"
        self.assertTrue(out.is_file())
        self.assertEqual(out.read_text(encoding="utf-8"), f"built-argo:{self.repo}\n")
        self.assertFalse((self.repo / "rel").exists())
        self.assertIn(
            f"tailcat:linux:amd64:{fake_go}:/synthetic/argo-modcache",
            self.tailcat_log.read_text(encoding="utf-8"),
        )

    def test_gomodcache_failure_is_not_masked_by_export(self):
        fake_go = self._make_fake_go(self.root / "bin" / "go", fail_gomodcache=23)
        result = subprocess.run(
            [str(self.script), "./rel/argo-bin"],
            cwd=self.caller_cwd,
            env={
                "PATH": str(self.clean_bin),
                "GO": str(fake_go),
                "GOOS": "linux",
                "GOARCH": "amd64",
            },
            capture_output=True,
            text=True,
        )
        self.assertEqual(result.returncode, 23, result.stderr)
        self.assertFalse(self.tailcat_log.exists())


class MacBuildBindfixTest(unittest.TestCase):
    def setUp(self):
        self.bindfix_code = _extract_bindfix_script()

    def _run_bindfix(self, macho_bytes: bytes) -> tuple[subprocess.CompletedProcess, bytes]:
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            final = root / "Loom"
            pre = root / "Loom.pre-bindfix"
            final.write_bytes(macho_bytes)
            pre.write_bytes(macho_bytes)
            proc = subprocess.run(
                [sys.executable, "-", str(final), str(pre)],
                input=self.bindfix_code,
                capture_output=True,
                text=True,
            )
            return proc, final.read_bytes()

    def test_rebinds_set_dylib_ordinal_imm_for_ordinals_le_15(self):
        dylibs = [SWIFTUI_DYLIB, SWIFTUICORE_DYLIB, FOUNDATION_DYLIB]
        stream = bytearray()
        # Non-target Foundation bind (ordinal 3 -> 0x13)
        foundation_op_pos = len(stream)
        stream += bytes([0x13, 0x40]) + b"_NSLog\x00" + bytes([0x51, 0x90])
        # Target SwiftUICore bind (ordinal 2 -> 0x12)
        target_op_pos = len(stream)
        stream += bytes([0x12, 0x40]) + TARGET_BIND_SYMBOL.encode("ascii") + b"\x00" + bytes([0x51, 0x90])
        # Non-target SwiftUI bind (ordinal 1 -> 0x11)
        swiftui_op_pos = len(stream)
        stream += bytes([0x11, 0x40]) + b"_$s7SwiftUI4ViewP4body4BodyQzvgTq\x00" + bytes([0x51, 0x90])
        stream += bytes([0x00])  # BIND_OPCODE_DONE

        macho, dylib_offsets, bind_off = _build_synthetic_macho(dylibs, bytes(stream))
        proc, patched = self._run_bindfix(macho)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("bind fix OK: SwiftUI ordinal 1, SwiftUICore ordinal 2", proc.stdout)
        # SwiftUICore converted from LC_LOAD_DYLIB (0xC) to LC_LOAD_WEAK_DYLIB (0x80000018).
        self.assertEqual(struct.unpack_from("<I", patched, dylib_offsets[0])[0], 0xC)
        self.assertEqual(struct.unpack_from("<I", patched, dylib_offsets[1])[0], 0x80000018)
        self.assertEqual(struct.unpack_from("<I", patched, dylib_offsets[2])[0], 0xC)
        # Target SET_DYLIB_ORDINAL_IMM patched from 0x12 -> 0x11; non-target binds untouched.
        self.assertEqual(patched[bind_off + target_op_pos], 0x11)
        self.assertEqual(patched[bind_off + foundation_op_pos], 0x13)
        self.assertEqual(patched[bind_off + swiftui_op_pos], 0x11)

    def test_rebinds_set_dylib_ordinal_imm_at_boundary_15(self):
        dylibs = [f"/usr/lib/libdummy{i}.dylib" for i in range(1, 14)] + [
            SWIFTUI_DYLIB,      # ordinal 14 (0x1E)
            SWIFTUICORE_DYLIB,  # ordinal 15 (0x1F)
        ]
        stream = bytes([0x1F, 0x40]) + TARGET_BIND_SYMBOL.encode("ascii") + b"\x00" + bytes([0x51, 0x90, 0x00])
        macho, dylib_offsets, bind_off = _build_synthetic_macho(dylibs, stream)
        proc, patched = self._run_bindfix(macho)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(struct.unpack_from("<I", patched, dylib_offsets[14])[0], 0x80000018)
        self.assertEqual(patched[bind_off], 0x1E)

    def test_set_dylib_ordinal_imm_rejects_swiftui_ordinal_above_15(self):
        dylibs = (
            [FOUNDATION_DYLIB, SWIFTUICORE_DYLIB]  # SwiftUICore = ordinal 2 (0x12)
            + [f"/usr/lib/libdummy{i}.dylib" for i in range(3, 16)]
            + [SWIFTUI_DYLIB]  # SwiftUI = ordinal 16 (> 15)
        )
        stream = bytes([0x12, 0x40]) + TARGET_BIND_SYMBOL.encode("ascii") + b"\x00" + bytes([0x51, 0x90, 0x00])
        macho, _, _ = _build_synthetic_macho(dylibs, stream)
        proc, _ = self._run_bindfix(macho)
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("cannot encode SwiftUI ordinal in SET_DYLIB_ORDINAL_IMM", proc.stderr)

    def test_rebinds_set_dylib_ordinal_uleb_for_ordinals_gt_15(self):
        dylibs = [f"/usr/lib/libdummy{i}.dylib" for i in range(1, 16)] + [
            SWIFTUI_DYLIB,      # ordinal 16
            SWIFTUICORE_DYLIB,  # ordinal 17
        ]
        stream = (
            bytes([0x20]) + _uleb128(17)
            + bytes([0x40]) + TARGET_BIND_SYMBOL.encode("ascii") + b"\x00"
            + bytes([0x51, 0x90, 0x00])
        )
        macho, dylib_offsets, bind_off = _build_synthetic_macho(dylibs, stream)
        proc, patched = self._run_bindfix(macho)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(struct.unpack_from("<I", patched, dylib_offsets[16])[0], 0x80000018)
        self.assertEqual(patched[bind_off:bind_off + 2], bytes([0x20]) + _uleb128(16))


if __name__ == "__main__":
    unittest.main()

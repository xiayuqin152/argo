#!/usr/bin/env python3
"""Verify Mach-O architectures, Go build tags, and payload manifests of Argo.app.

    python3 scripts/verify-mac-bundle.py mac/build/Argo.app --arch arm64
"""
from __future__ import annotations

import argparse
import hashlib
import json
import subprocess
import sys
from pathlib import Path

ARCH_TO_SWIFT = {
    "arm64": "arm64",
    "amd64": "x86_64",
}

EXPECTED_REMOTE_FILES = {"linux-amd64/argo", "linux-arm64/argo"}


class BundleVerifyError(Exception):
    """Raised when an Argo.app bundle fails integrity verification."""


def _digest(path: Path) -> tuple[int, str]:
    if not path.is_file():
        raise BundleVerifyError(f"missing bundled file: {path}")
    data = path.read_bytes()
    return len(data), hashlib.sha256(data).hexdigest()


def _load_json(path: Path, label: str):
    if not path.is_file():
        raise BundleVerifyError(f"missing {label}: {path}")
    try:
        return json.loads(path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as exc:
        raise BundleVerifyError(f"invalid {label} ({path}): {exc}") from exc


def _run_tool(cmd: list[str], label: str) -> str:
    try:
        proc = subprocess.run(cmd, capture_output=True, text=True, check=False)
    except OSError as exc:
        raise BundleVerifyError(f"failed to run {label}: {exc}") from exc
    if proc.returncode != 0:
        detail = (proc.stderr or proc.stdout).strip()
        raise BundleVerifyError(f"{label} failed (exit {proc.returncode}): {detail}")
    return proc.stdout


def _verify_lipo_arch(path: Path, swift_arch: str, label: str, lipo_bin: str) -> None:
    if not path.is_file():
        raise BundleVerifyError(f"missing {label} binary: {path}")
    output = _run_tool([lipo_bin, "-archs", str(path)], f"lipo -archs ({label})").strip()
    archs = output.split()
    if swift_arch not in archs:
        raise BundleVerifyError(f"{label} arch mismatch: got {output!r}, want {swift_arch!r}")


def _verify_local_go_tags(path: Path, go_bin: str) -> None:
    modinfo = _run_tool([go_bin, "version", "-m", str(path)], "go version -m (local argo)")
    if "tailcatbundle" in modinfo:
        raise BundleVerifyError("local argo must not embed the remote Tailcat helper (tailcatbundle)")
    if "herdrcorebundle" not in modinfo:
        raise BundleVerifyError("local argo must embed the herdr-core seed (herdrcorebundle)")


def _verify_file_entries(base_dir: Path, files: dict, expected_keys: set[str], label: str) -> None:
    if not isinstance(files, dict):
        raise BundleVerifyError(f"{label} manifest files must be an object")
    got_keys = set(files.keys())
    if got_keys != expected_keys:
        raise BundleVerifyError(
            f"{label} manifest files mismatch: got {sorted(got_keys)}, want {sorted(expected_keys)}"
        )
    for name, entry in sorted(files.items()):
        if not isinstance(entry, dict):
            raise BundleVerifyError(f"{label} manifest entry for {name!r} must be an object")
        size, sha = _digest(base_dir / name)
        if entry.get("size") != size:
            raise BundleVerifyError(
                f"{label} size mismatch for {name}: manifest={entry.get('size')}, actual={size}"
            )
        if entry.get("sha256") != sha:
            raise BundleVerifyError(
                f"{label} sha256 mismatch for {name}: manifest={entry.get('sha256')}, actual={sha}"
            )


def verify_bundle(
    app_path: str | Path,
    arch: str,
    *,
    lipo_bin: str = "lipo",
    go_bin: str = "go",
) -> dict:
    if arch not in ARCH_TO_SWIFT:
        raise BundleVerifyError(f"unsupported arch {arch!r}; expected one of {sorted(ARCH_TO_SWIFT)}")
    swift_arch = ARCH_TO_SWIFT[arch]

    app = Path(app_path)
    if not app.is_dir():
        raise BundleVerifyError(f"app bundle directory not found: {app}")
    res = app / "Contents" / "Resources"

    app_bin = app / "Contents" / "MacOS" / "Argo"
    tailcat_rel = f"darwin-{arch}/argo-tailcat"
    tailcat_bin = res / "tailcat" / tailcat_rel
    local_rel = f"darwin-{arch}/argo"
    local_bin = res / "local" / local_rel

    _verify_lipo_arch(app_bin, swift_arch, "Argo", lipo_bin)
    _verify_lipo_arch(tailcat_bin, swift_arch, "tailcat", lipo_bin)
    _verify_lipo_arch(local_bin, swift_arch, "local argo", lipo_bin)

    _verify_local_go_tags(local_bin, go_bin)

    remote = _load_json(res / "remote" / "manifest.json", "remote manifest")
    if not isinstance(remote, dict):
        raise BundleVerifyError("remote manifest must be a JSON object")
    remote_loomd = remote.get("loomd")
    if not isinstance(remote_loomd, dict) or not remote_loomd.get("version"):
        raise BundleVerifyError("remote manifest lacks loomd.version")
    _verify_file_entries(res / "remote", remote.get("files"), EXPECTED_REMOTE_FILES, "remote")

    tailcat = _load_json(res / "tailcat" / "manifest.json", "tailcat manifest")
    _verify_file_entries(res / "tailcat", tailcat, {tailcat_rel}, "tailcat")
    _load_json(res / "tailcat" / "licenses" / "modules.json", "tailcat licenses modules.json")

    local = _load_json(res / "local" / "manifest.json", "local manifest")
    if not isinstance(local, dict):
        raise BundleVerifyError("local manifest must be a JSON object")
    _verify_file_entries(res / "local", local.get("files"), {local_rel}, "local")
    local_loomd = local.get("loomd")
    if not isinstance(local_loomd, dict):
        raise BundleVerifyError("local manifest lacks loomd metadata")
    if not local_loomd.get("version") or not local_loomd.get("commit"):
        raise BundleVerifyError("local manifest lacks loomd.version or loomd.commit")
    if local_loomd.get("ptyd") is None:
        raise BundleVerifyError("local manifest lacks loomd.ptyd")

    return {"remote": remote, "tailcat": tailcat, "local": local}


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Verify Argo.app bundle integrity.")
    parser.add_argument("app", help="Path to Argo.app bundle directory")
    parser.add_argument("--arch", required=True, choices=sorted(ARCH_TO_SWIFT), help="Target Mac architecture")
    parser.add_argument("--lipo", default="lipo", help="Path to lipo executable")
    parser.add_argument("--go", dest="go_bin", default="go", help="Path to go executable")
    args = parser.parse_args(argv)

    try:
        summary = verify_bundle(args.app, args.arch, lipo_bin=args.lipo, go_bin=args.go_bin)
    except BundleVerifyError as exc:
        print(f"verify-mac-bundle: {exc}", file=sys.stderr)
        return 1

    print(json.dumps(summary, indent=2))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

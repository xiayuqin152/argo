#!/usr/bin/env python3
"""Prove image safety tests fail when each boundary is removed.

Uses Go build overlays in a temporary directory: no tracked source is changed.
Run with the same isolated HOME/XDG and offline Go environment as make check.
"""
import json
from pathlib import Path
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parents[1]

# Each mutant must compile and make its selected test fail. A compile failure
# is a broken experiment, never a successful mutation result.
MUTANTS = [
    ("response bytes revalidated", "internal/artifact/read.go", [("actual, err := imageinfo.Header(data[:min(len(data), 1<<20)])", "actual, err := expected, error(nil)")], "./internal/artifact", "TestImageSnapshotValidation"),
    ("temporary directory limits", "internal/artifact/read.go", [("!temporary || scope.Recent == nil", "!temporary && false || scope.Recent == nil")], "./internal/artifact", "TestImageSafety/temporary"),
    ("XDG runtime scope", "internal/artifact/read.go", [('"/tmp", os.Getenv("XDG_RUNTIME_DIR")', '"/tmp"')], "./internal/artifact", "TestRuntimeDirectoryGrant"),
    ("root containment", "internal/artifact/read.go", [("return err == nil && rel !=", "return true || err == nil && rel !=")], "./internal/artifact", "TestImageSafety/scope"),
    ("canonical path", "internal/artifact/read.go", [("real, err := filepath.EvalSymlinks(path)", "real, err := path, error(nil)")], "./internal/artifact", "TestImageSafety/nofollow"),
    ("temporary output authorization", "internal/artifact/read.go", [("allowed, err = scope.Recent(real)", "allowed, err = true, nil")], "./internal/artifact", "TestImageSafety/temporary"),
    ("no-follow all components", "internal/artifact/read.go", [("| syscall.O_NOFOLLOW", "")], "./internal/artifact", "TestImageSafety/nofollow"),
    ("single hard link", "internal/artifact/read.go", [("stat.Nlink != 1", "stat.Nlink < 0"), ("st.Nlink != 1", "st.Nlink < 0")], "./internal/artifact", "TestImageSafety/hardlink"),
    ("regular file only", "internal/artifact/read.go", [("!before.Mode().IsRegular()", "!before.Mode().IsRegular() && false"), ("!info.Mode().IsRegular()", "false")], "./internal/artifact", "TestImageSafety/regular"),
    ("20 MiB", "internal/artifact/read.go", [("info.Size() > MaxBytes", "false"), ("len(data) > MaxBytes", "false")], "./internal/artifact", "TestImageSafety/bytes"),
    ("magic and valid header", "internal/imageinfo/image.go", [("kind := \"\"", "return \"image/png\", nil\n kind := \"\"")], "./internal/artifact", "TestImageSafety/magic"),
    ("32M pixels", "internal/imageinfo/image.go", [("int64(w)*int64(h) > 32_000_000", "false")], "./internal/artifact", "TestImageSafety/pixels"),
    ("32768 edge", "internal/imageinfo/image.go", [("w > 32768 || h > 32768", "false")], "./internal/artifact", "TestImageSafety/pixels"),
    ("SVG XML and dimensions", "internal/artifact/read.go", [("imageinfo.ValidateSVG(data)", "error(nil)")], "./internal/artifact", "TestImageSafety/svg"),
    ("nosniff", "internal/artifact/service.go", [("Set(\"X-Content-Type-Options\", \"nosniff\")", "Set(\"X-Mutated\", \"nosniff\")")], "./internal/artifact", "TestArtifactRoutes"),
    ("inline disposition", "internal/artifact/service.go", [("mime.FormatMediaType(\"inline\"", "mime.FormatMediaType(\"attachment\"")], "./internal/artifact", "TestArtifactRoutes"),
    ("SVG/HTML sandbox", "internal/artifact/service.go", [("Set(\"Content-Security-Policy\",", "Set(\"X-Mutated-CSP\",")], "./internal/artifact", "TestArtifactRoutes"),
    ("workspace binding", "internal/artifact/service.go", [("t.WS != ws", "false")], "./internal/artifact", "TestArtifactRoutes"),
    ("run binding", "internal/artifact/service.go", [("a.Run != req.Run", "false")], "./internal/artifact", "TestArtifactRoutes"),
    ("terminal binding", "internal/ptyd/path_grants.go", [("t.grants.allows(req.Path, time.Now())", "true")], "./internal/artifact", "TestArtifactRoutes"),
    ("ten minute expiry", "internal/ptyd/path_grants.go", [("now.Sub(at) < PathGrantTTL", "true")], "./internal/ptyd", "TestPathGrants"),
    ("old output does not renew", "internal/ptyd/path_grants.go", [("loc[1] <= boundary", "loc[1] < 0 && boundary < 0")], "./internal/ptyd", "TestPathGrants"),
]

failed = []
with tempfile.TemporaryDirectory(prefix="loom-image-mutations-") as directory:
    temp = Path(directory)
    for i, (name, source, replacements, package, tests) in enumerate(MUTANTS):
        original = ROOT / source
        text = original.read_text()
        for old, new in replacements:
            if old not in text:
                raise RuntimeError(f"mutation no longer matches: {name}: {old}")
            text = text.replace(old, new)
        changed = temp / f"mutant-{i}.go"
        changed.write_text(text)
        overlay = temp / "overlay.json"
        overlay.write_text(json.dumps({"Replace": {str(original): str(changed)}}))
        result = subprocess.run(["go", "test", "-vet=off", f"-overlay={overlay}", package, "-run", tests, "-count=1"], cwd=ROOT, text=True, errors="replace", stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=60)
        killed = result.returncode != 0 and "--- FAIL:" in result.stdout and "[build failed]" not in result.stdout
        print(f"{'KILLED' if killed else 'FAILED'}: {name}", flush=True)
        if not killed:
            failed.append(name)
            print(result.stdout)
if failed:
    raise SystemExit(f"Mutation verification failed: {', '.join(failed)}")
print(f"All {len(MUTANTS)} safety mutations were caught.")

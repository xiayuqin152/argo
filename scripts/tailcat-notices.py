#!/usr/bin/env python3
"""Collect licenses of modules linked into the helper, using go's locked graph.

OUTPUT belongs to this collector: every run rebuilds it from the current
graph, so a file left by an older run cannot survive.
"""
import json, os, pathlib, shutil, subprocess, sys

NOTICE_PREFIXES = ('LICENSE', 'COPYING', 'NOTICE', 'PATENTS')
# Modules can ship source files with a notice prefix (Tailscale has
# license_test.go). They are code, not license text, and a .go file under a
# module directory makes `go list ./...` resolve the generated
# '<module>@<version>' path as a package and fail.
SOURCE_SUFFIXES = frozenset({
    '.go', '.c', '.cc', '.cpp', '.h', '.hpp', '.m', '.mm', '.rs', '.py',
    '.js', '.ts', '.java', '.kt', '.rb', '.sh',
})


def notice_files(directory):
    return sorted(
        p for p in directory.iterdir()
        if p.is_file()
        and p.name.upper().startswith(NOTICE_PREFIXES)
        and p.suffix.lower() not in SOURCE_SUFFIXES
    )


root = pathlib.Path(__file__).resolve().parents[1]
out = pathlib.Path(sys.argv[1])
go = os.environ.get('TAILCAT_GO', 'go')
if 'TAILCAT_MODCACHE' in os.environ: os.environ['GOMODCACHE'] = os.environ['TAILCAT_MODCACHE']
tags = ','.join((root/'tools/tailcat-helper/build-tags.txt').read_text().split())
lines = set()
for target_os, arch in [('linux','amd64'),('linux','arm64'),('darwin','amd64'),('darwin','arm64')]:
    env = dict(os.environ, GOOS=target_os, GOARCH=arch, CGO_ENABLED='0')
    lines.update(subprocess.check_output([go, 'list', '-mod=readonly', '-tags', tags, '-deps', '-f', '{{with .Module}}{{.Path}}|{{.Version}}|{{.Dir}}{{end}}', '.'], cwd=root/'tools/tailcat-helper', text=True, env=env).splitlines())
entries = []
for line in sorted(lines):
    if not line: continue
    name, version, directory = line.split('|')
    if name == 'argo-tailcat-helper': continue
    files = notice_files(pathlib.Path(directory))
    if not files:
        raise SystemExit('Missing license: '+name)
    entries.append((name, version, files))
# Rebuild the owned output only after the graph and every license were read, so
# a repeat run cannot keep a stale copied file or a module that left the graph.
if out.exists():
    if not out.is_dir():
        raise SystemExit('Output is not a directory: '+str(out))
    for child in out.iterdir():
        if child.is_dir() and not child.is_symlink(): shutil.rmtree(child)
        else: child.unlink()
out.mkdir(parents=True, exist_ok=True)
manifest = []
for name, version, files in entries:
    dest = out / (name.replace('/','_')+'@'+version)
    dest.mkdir()
    for f in files: shutil.copyfile(f, dest/f.name)
    manifest.append({'module':name, 'version':version, 'files':[str((dest/f.name).relative_to(out)) for f in files]})
(out/'modules.json').write_text(json.dumps(manifest, indent=2)+'\n')

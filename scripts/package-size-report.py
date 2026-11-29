#!/usr/bin/env python3
"""Report where an Argo App/DMG/ZIP spends its bytes.

Reads an .app directory, a .zip or (on macOS) a .dmg without modifying it and
prints logical bytes, disk allocation, the largest resources, component
totals and duplicate Darwin architectures. JSON output is meant for later CI
recording/comparison; it does not define a size gate.

    scripts/package-size-report.py dist/Argo.zip
    scripts/package-size-report.py mac/build/Argo.app --top 30
    scripts/package-size-report.py dist/Argo.dmg --json > size.json

Disk allocation is st_blocks*512 for directories and the mounted DMG, and is
unavailable for zip entries (the archive itself is the compressed footprint).
A .dmg on a non-macOS host is reported as an opaque file rather than guessed.
On macOS, a missing hdiutil, a failed read-only attach/detach, or an
unreadable file/zip entry is an error and exits non-zero; it is never
silently reported as an opaque or smaller result.
"""
import argparse
import json
import os
import plistlib
import re
import shutil
import stat
import struct
import subprocess
import sys
import tempfile
import zipfile
from collections import defaultdict

SCHEMA = 1
ARCH_RE = re.compile(r'(?i)(darwin|linux|macos|osx)[-_](arm64|amd64|x64|x86_64|aarch64)')
ARCH_NORMAL = {'aarch64': 'arm64', 'x64': 'amd64', 'x86_64': 'amd64'}
FAT_MAGICS = {0xCAFEBABE, 0xCAFEBABF}
FAT_CIGAM = {0xBEBAFECA, 0xBFBAFECA}
CPU_ARCH = {
    0x00000007: 'x86', 0x01000007: 'x86_64', 0x0000000C: 'arm',
    0x0100000C: 'arm64', 0x01000012: 'arm64_32',
}


class ReportError(Exception):
    """A path or tool the report was asked to read could not be inspected."""


def _remove_empty_dir(path):
    """Remove our empty mountpoint; return a cleanup note when that fails."""
    try:
        os.rmdir(path)
        return ''
    except OSError as e:
        return f'; mountpoint cleanup failed at {path}: {e}'


def arch_of(path):
    """Return a normalised darwin-*/linux-* marker in a path, or None."""
    m = ARCH_RE.search(path)
    if not m:
        return None
    return (m.group(1).lower().replace('macos', 'darwin').replace('osx', 'darwin')
            + '-' + ARCH_NORMAL.get(m.group(2).lower(), m.group(2).lower()))


def file_type(head):
    if head.startswith(b'\x7fELF'):
        return 'elf'
    if head.startswith(b'\xcf\xfa\xed\xfe') or head.startswith(b'\xce\xfa\xed\xfe'):
        return 'macho-thin'
    if head.startswith(b'\xfe\xed\xfa\xce') or head.startswith(b'\xfe\xed\xfa\xcf'):
        return 'macho-thin'
    if len(head) >= 8:
        magic = struct.unpack('>I', head[:4])[0]
        if magic in FAT_MAGICS or magic in FAT_CIGAM:
            return 'macho-fat'
    if head.startswith(b'MZ'):
        return 'pe'
    return 'data'


def fat_slices(head):
    """Parse a fat Mach-O header from at least the first 8 bytes + table."""
    if len(head) < 8:
        return []
    magic = struct.unpack('>I', head[:4])[0]
    if magic in FAT_MAGICS:
        endian, width = '>', 32
    elif magic in FAT_CIGAM:
        endian, width = '<', 32
    else:
        return []
    if magic == 0xCAFEBABF or magic == 0xBFBAFECA:
        width = 64
    count = struct.unpack(endian + 'I', head[4:8])[0]
    if count > 64:
        return []
    table = 8 + count * (20 if width == 32 else 32)
    if len(head) < table:
        return []
    out = []
    for i in range(count):
        at = 8 + i * (20 if width == 32 else 32)
        if width == 32:
            cpu, _sub, off, size, _align = struct.unpack(endian + 'iiIII', head[at:at + 20])
        else:
            cpu, _sub, off, size, _align, _res = struct.unpack(endian + 'iiQQII', head[at:at + 32])
        out.append({'arch': CPU_ARCH.get(cpu & 0xffffffff, hex(cpu & 0xffffffff)),
                    'offset': off, 'size': size})
    return out


def read_head(open_file, path, limit=4096):
    try:
        return open_file.read(limit)
    except (OSError, RuntimeError, NotImplementedError, zipfile.BadZipFile) as e:
        raise ReportError(f'cannot read {path}: {e}') from e


def component(path):
    """Map a bundle-relative path to a stable accounting bucket."""
    parts = path.split('/')
    if parts and parts[0].endswith('.app'):
        parts = parts[1:]
    if parts and parts[0] == 'Contents':
        parts = parts[1:]
        if not parts:
            return 'metadata'
        if parts[0] == 'MacOS':
            return 'app/executable'
        if parts[0] == '_CodeSignature':
            return 'signature'
        if parts[0] in ('Info.plist', 'PkgInfo'):
            return 'metadata'
        if parts[0] == 'Frameworks':
            return 'frameworks'
        if parts[0] == 'Resources':
            parts = parts[1:]
            if not parts:
                return 'resources/other'
            if parts[0] == 'remote':
                return 'remote/' + (parts[1] if len(parts) > 1 else '')
            if parts[0] == 'tailcat':
                if len(parts) > 1 and parts[1] == 'licenses':
                    return 'tailcat/licenses'
                return 'tailcat/' + (parts[1] if len(parts) > 1 else '')
            if parts[0] == 'local':
                return 'local/' + (parts[1] if len(parts) > 1 else '')
            if parts[0] == 'herdr-core':
                return 'herdr-core/' + (parts[1] if len(parts) > 1 else '')
            if parts[0] == 'editor':
                if len(parts) > 1 and parts[1] in ('arm64', 'amd64', 'x64', 'x86_64', 'aarch64'):
                    a = 'darwin-' + ARCH_NORMAL.get(parts[1], parts[1])
                else:
                    a = arch_of(parts[1]) if len(parts) > 1 else None
                return 'editor/' + a if a else 'editor'
            if parts[0] in ('AppIcon.icns',):
                return 'resources/icon'
            return 'resources/other'
        return 'other/' + parts[0]
    # Plain directories: keep the first two path components.
    return '/'.join(parts[:2]) or 'root'


def add_file(files, rel, logical, disk, compressed, head):
    kind = file_type(head)
    item = {
        'path': rel,
        'logical': logical,
        'disk': disk,
        'compressed': compressed,
        'type': kind,
        'component': component(rel),
        'arch': arch_of(rel),
        'fat_slices': fat_slices(head) if kind == 'macho-fat' else [],
    }
    files.append(item)


def scan_dir(root):
    files, dirs = [], 0

    def onerror(err):
        raise ReportError(f'cannot scan {getattr(err, "filename", root)}: {err}')

    for dirpath, dirnames, filenames in os.walk(root, followlinks=False, onerror=onerror):
        dirs += len(dirnames)
        for name in filenames:
            full = os.path.join(dirpath, name)
            try:
                st = os.lstat(full)
            except OSError as e:
                raise ReportError(f'cannot stat {full}: {e}') from e
            rel = os.path.relpath(full, root)
            if stat.S_ISLNK(st.st_mode):
                continue
            if not stat.S_ISREG(st.st_mode):
                continue
            try:
                with open(full, 'rb') as f:
                    head = read_head(f, full)
            except OSError as e:
                raise ReportError(f'cannot read {full}: {e}') from e
            add_file(files, rel, st.st_size, getattr(st, 'st_blocks', 0) * 512, None, head)
    return files, dirs


def scan_zip(path):
    files = []
    try:
        zf = zipfile.ZipFile(path)
    except (OSError, zipfile.BadZipFile) as e:
        raise ReportError(f'cannot open zip {path}: {e}') from e
    with zf as z:
        for info in z.infolist():
            if info.is_dir():
                continue
            try:
                f = z.open(info)
            except (OSError, RuntimeError, NotImplementedError, zipfile.BadZipFile) as e:
                raise ReportError(f'cannot read zip entry {info.filename}: {e}') from e
            with f:
                head = read_head(f, f'{path}:{info.filename}')
            add_file(files, info.filename, info.file_size, 0, info.compress_size, head)
    return files, 0


def dmg_info(path):
    """Return (format, mounted_root, mount_cleanup).

    Only a host without hdiutil (non-macOS) returns (None, None, None). On
    macOS, a missing tool or a failed read-only attach raises ReportError so
    CI cannot treat an uninspected DMG as a successful report.
    """
    hdiutil = shutil.which('hdiutil')
    if not hdiutil:
        if sys.platform == 'darwin':
            raise ReportError('hdiutil not found on macOS; cannot inspect the DMG')
        return None, None, None
    fmt = None
    try:
        raw = subprocess.check_output([hdiutil, 'imageinfo', '-plist', path],
                                      stderr=subprocess.PIPE, timeout=20)
        fmt = (plistlib.loads(raw) or {}).get('Format')
    except subprocess.TimeoutExpired:
        print('warning: hdiutil imageinfo timed out after 20s; continuing with attach',
              file=sys.stderr)
    except (OSError, subprocess.SubprocessError, plistlib.InvalidFileException) as e:
        print(f'warning: hdiutil imageinfo failed: {e}', file=sys.stderr)
    mount = tempfile.mkdtemp(prefix='argo-size-dmg-')
    print(f'mounting {path} read-only on {mount}', file=sys.stderr)
    try:
        subprocess.run([hdiutil, 'attach', '-readonly', '-nobrowse', '-noautoopen',
                        '-mountpoint', mount, path],
                       check=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                       text=True, timeout=60)
    except subprocess.TimeoutExpired as e:
        note = _remove_empty_dir(mount)
        raise ReportError(f'hdiutil attach timed out after 60s for {path}{note}') from e
    except subprocess.CalledProcessError as e:
        detail = (e.stderr or '').strip() or (e.stdout or '').strip()
        note = _remove_empty_dir(mount)
        raise ReportError(
            f'hdiutil attach failed (exit {e.returncode}) for {path}: {detail}{note}') from e
    except OSError as e:
        note = _remove_empty_dir(mount)
        raise ReportError(f'hdiutil attach could not run for {path}: {e}{note}') from e

    def detach():
        print(f'detaching {mount}', file=sys.stderr)
        try:
            subprocess.run([hdiutil, 'detach', mount, '-quiet'], check=True,
                           stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                           text=True, timeout=30)
        except subprocess.TimeoutExpired as e:
            raise ReportError(
                f'hdiutil detach timed out after 30s; {mount} may still be mounted') from e
        except subprocess.CalledProcessError as e:
            detail = (e.stderr or '').strip() or (e.stdout or '').strip()
            raise ReportError(
                f'hdiutil detach failed (exit {e.returncode}); {mount} may still be mounted: '
                f'{detail}') from e
        except OSError as e:
            raise ReportError(
                f'hdiutil detach could not run; {mount} may still be mounted: {e}') from e
        try:
            os.rmdir(mount)
        except OSError as e:
            raise ReportError(f'DMG detached but mountpoint cleanup failed at {mount}: {e}') from e
    return fmt, mount, detach


def summarize(files, archive_bytes, disk_available, dirs=0):
    logical = sum(f['logical'] for f in files)
    disk = sum(f['disk'] for f in files) if disk_available else 0
    has_compressed = any(f['compressed'] is not None for f in files)
    compressed = sum(f['compressed'] or 0 for f in files) if has_compressed else 0
    components = defaultdict(lambda: {'files': 0, 'logical': 0, 'disk': 0,
                                      'compressed': 0, 'types': defaultdict(int)})
    by_arch = defaultdict(lambda: {'files': 0, 'logical': 0, 'disk': 0, 'compressed': 0})
    arch_components = defaultdict(lambda: defaultdict(lambda: {'files': 0, 'logical': 0,
                                                               'disk': 0, 'compressed': 0}))
    fat = []
    for f in files:
        c = components[f['component']]
        c['files'] += 1
        c['logical'] += f['logical']
        c['disk'] += f['disk']
        c['compressed'] += f['compressed'] or 0
        c['types'][f['type']] += 1
        if f['arch']:
            a = by_arch[f['arch']]
            a['files'] += 1
            a['logical'] += f['logical']
            a['disk'] += f['disk']
            a['compressed'] += f['compressed'] or 0
            base = f['component'].rsplit('/', 1)[0] if f['component'].count('/') else f['component']
            arch_components[base][f['arch']]['files'] += 1
            arch_components[base][f['arch']]['logical'] += f['logical']
            arch_components[base][f['arch']]['disk'] += f['disk']
            arch_components[base][f['arch']]['compressed'] += f['compressed'] or 0
        if f['fat_slices']:
            fat.append({'path': f['path'], 'logical': f['logical'],
                        'compressed': f['compressed'], 'slices': f['fat_slices']})
    out_components = []
    for name, c in components.items():
        row = {'component': name, 'files': c['files'], 'logical': c['logical'],
               'disk': c['disk'], 'compressed': c['compressed']}
        if archive_bytes is None:
            del row['compressed']
        elif not has_compressed:
            del row['compressed']
        row['types'] = dict(c['types'])
        out_components.append(row)
    out_components.sort(key=lambda r: r['logical'], reverse=True)

    darwin_arches = sorted(a for a in by_arch if a.startswith('darwin-'))
    split = {}
    for selected in darwin_arches:
        keep = by_arch[selected]
        drop = {'files': 0, 'logical': 0, 'disk': 0, 'compressed': 0}
        for a in darwin_arches:
            if a == selected:
                continue
            for k in drop:
                drop[k] += by_arch[a][k]
        split[selected] = {'keep': dict(keep), 'drop_other_darwin': drop}
    # A universal Mach-O carries both slices in one file. Thinning to one slice
    # removes the other slice's bytes but keeps headers/padding.
    if fat:
        for selected in ('arm64', 'x86_64'):
            add = 0
            for f in files:
                slices = f['fat_slices']
                if not slices:
                    continue
                keep = next((s['size'] for s in slices if s['arch'] == selected), None)
                if keep is not None:
                    add += f['logical'] - keep
            split['fat_' + selected] = {'drop_other_slices_logical': add}

    warnings = []
    if len(darwin_arches) > 1:
        warnings.append('bundle contains multiple Darwin architectures: '
                        + ', '.join(darwin_arches))
    if fat:
        warnings.append('%d universal Mach-O file(s); per-arch packaging can thin them'
                        % len(fat))
    if len([a for base in arch_components for a in arch_components[base]]) > 1:
        marks = sorted({a for base in arch_components for a in arch_components[base]})
        if len(marks) > 1:
            warnings.append('architecture markers found: ' + ', '.join(marks))
    return {
        'files': len(files),
        'dirs': dirs,
        'logical_bytes': logical,
        'disk_bytes': disk,
        'disk_available': disk_available,
        'compressed_bytes': compressed,
        'archive_bytes': archive_bytes,
        'components': out_components,
        'arch': {'by_arch': dict(by_arch),
                 'arch_components': {k: dict(v) for k, v in arch_components.items()},
                 'single_arch_split': split},
        'fat_binaries': fat,
        'warnings': warnings,
    }


def human(n):
    if n is None:
        return '-'
    return f'{n:,} B ({n / (1024 * 1024):.2f} MiB)'


def largest(files, n):
    return sorted(files, key=lambda f: f['logical'], reverse=True)[:n]


def print_text(path, kind, summary, top):
    print(f'input: {path}')
    print(f'container: {kind}')
    if summary['archive_bytes'] is not None:
        print(f'archive bytes: {human(summary["archive_bytes"])}')
    if not summary['files'] and summary['archive_bytes'] is not None:
        print('contents: not inspected (run on macOS with hdiutil for a DMG breakdown)')
    print(f'logical bytes: {human(summary["logical_bytes"])}'
          + (f' in {summary["files"]} files' if summary['files'] else ''))
    if summary['disk_available']:
        print(f'disk allocated: {human(summary["disk_bytes"])}')
    if summary['compressed_bytes']:
        print(f'compressed entries: {human(summary["compressed_bytes"])}')
    print('\ncomponents:')
    for c in summary['components']:
        line = f'  {c["logical"]:>12,}  {c["files"]:>6}  {c["component"]}'
        if 'compressed' in c:
            line += f'  (compressed {c["compressed"]:,})'
        print(line)
    if summary['arch']['by_arch']:
        print('\narch markers:')
        for a, v in sorted(summary['arch']['by_arch'].items()):
            print(f'  {a:>16}  {v["logical"]:>12,}  {v["files"]:>6} files')
    split = summary['arch']['single_arch_split']
    if split:
        print('\nsingle-Darwin-arch selection:')
        for a, v in split.items():
            if a.startswith('fat_'):
                print(f'  thin {a[4:]:>10}: remove {v["drop_other_slices_logical"]:,} bytes'
                      ' of other Mach-O slices')
            else:
                other = v['drop_other_darwin']['logical']
                print(f'  keep {a:>10}: remove {other:,} bytes of other Darwin arch-marked components')
    if summary['fat_binaries']:
        print('\nuniversal Mach-O:')
        for f in summary['fat_binaries']:
            sl = ', '.join(f'{s["arch"]}={s["size"]:,}' for s in f['slices'])
            print(f'  {f["logical"]:>12,}  {f["path"]}  [{sl}]')
    if summary['warnings']:
        print('\nwarnings:')
        for w in summary['warnings']:
            print('  - ' + w)
    print(f'\nlargest {top}:')
    for f in largest(summary['_files'], top):
        extra = f'  {f["type"]}' if f['type'] != 'data' else ''
        comp = f'  compressed {f["compressed"]:,}' if f['compressed'] else ''
        print(f'  {f["logical"]:>12,}  {f["path"]}{extra}{comp}')


def report(path, top):
    if os.path.isdir(path):
        files, dirs = scan_dir(path)
        summary = summarize(files, None, True, dirs)
        summary['_files'] = files
        return 'app directory', summary
    if not os.path.isfile(path):
        raise ReportError(f'not a file or directory: {path}')
    size = os.path.getsize(path)
    if zipfile.is_zipfile(path):
        files, dirs = scan_zip(path)
        summary = summarize(files, size, False, dirs)
        summary['_files'] = files
        return 'zip archive', summary
    if path.lower().endswith('.zip'):
        raise ReportError(f'not a readable zip archive: {path}')
    if path.lower().endswith('.dmg'):
        fmt, mount, detach = dmg_info(path)
        if mount is None:
            summary = summarize([], size, False, 0)
            summary['_files'] = []
            summary['dmg_format'] = fmt
            summary['warnings'].append(
                'hdiutil unavailable on non-macOS: only the DMG file size is reported')
            return 'dmg (opaque)', summary
        scan_error = None
        summary = None
        try:
            files, dirs = scan_dir(mount)
            summary = summarize(files, size, True, dirs)
            summary['_files'] = files
            summary['dmg_format'] = fmt
        except Exception as e:  # keep the detach attempt, then report the read failure
            scan_error = e
        try:
            detach()
        except ReportError as e:
            if scan_error is not None:
                raise ReportError(f'{scan_error}; additionally {e}') from scan_error
            raise
        if scan_error is not None:
            raise scan_error
        return 'dmg (mounted)', summary
    raise ReportError(f'unsupported input (want .app directory, .zip or .dmg): {path}')


def main():
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument('paths', nargs='+', help='.app directory, .zip or .dmg')
    ap.add_argument('--json', action='store_true', help='machine-readable output')
    ap.add_argument('--top', type=int, default=20, help='largest resources to list (default 20)')
    ap.add_argument('--out', help='also write the JSON report here')
    args = ap.parse_args()
    try:
        results = []
        for path in args.paths:
            kind, summary = report(path, args.top)
            files = summary.pop('_files')
            summary['input'] = path
            summary['kind'] = kind
            results.append(summary)
            if not args.json:
                if len(args.paths) > 1:
                    print('=' * 78)
                print_text(path, kind, {**summary, '_files': files}, args.top)
                if len(args.paths) > 1:
                    print()
        payload = {'tool': 'package-size-report', 'schema': SCHEMA, 'reports': results}
        if args.out:
            with open(args.out, 'w') as f:
                json.dump(payload, f, indent=2, sort_keys=True)
                f.write('\n')
        if args.json:
            json.dump(payload, sys.stdout, indent=2, sort_keys=True)
            sys.stdout.write('\n')
    except (ReportError, OSError) as e:
        print(f'error: {e}', file=sys.stderr)
        return 1
    return 0


if __name__ == '__main__':
    sys.exit(main())

#!/usr/bin/env python3
"""Fail when the repository holds private, intranet, or employer-specific values.

    python3 scripts/privacy_check.py                                  # all tracked files (content and paths)
    python3 scripts/privacy_check.py --staged                         # staged changes
    python3 scripts/privacy_check.py --staged --commit-msg FILE       # staged changes + commit message
    python3 scripts/privacy_check.py --range origin/master..HEAD      # commits in range + commit messages
    python3 scripts/privacy_check.py --range A..B --message FILE      # range + explicit message file

Every mode reads what Git records (symlinks as link text, never targets).
"""
import argparse
import hashlib
import io
import ipaddress
import json
import os
import re
import subprocess
import sys
from urllib.parse import unquote, urlsplit

ROOT = subprocess.run(
    ["git", "-C", os.environ.get("ARGO_PRIVACY_ROOT") or os.path.dirname(os.path.dirname(os.path.abspath(__file__))),
     "rev-parse", "--show-toplevel"],
    capture_output=True, text=True, check=True,
).stdout.strip()
HOME = os.path.expanduser("~")

SKIP_FILES = {"scripts/privacy_check.py", "scripts/privacy_check_test.py"}

IPV4 = re.compile(r"(?<!\d)(?<!\d\.)(\d{1,3}(?:\.\d{1,3}){3})(?!\d|\.\d)")
IPV4_HINT = re.compile(r"\d\.\d")
DOC_NETS = [ipaddress.ip_network(n) for n in ("192.0.2.0/24", "198.51.100.0/24", "203.0.113.0/24", "192.0.0.0/24")]

EMAIL = re.compile(r"[A-Za-z0-9._%+-]+@([A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,})")
EMAIL_HINT = re.compile(r"[A-Za-z0-9._%+-]@[A-Za-z0-9-]")
OK_EMAIL_DOMAINS = re.compile(
    r"(^|\.)(example(\.(com|org|net))?|test|invalid|localhost|users\.noreply\.github\.com|"
    r"anthropic\.com|openai\.com|apple\.com|google\.com|github\.com|npmjs\.org|"
    r"gmail\.com|googlemail\.com|outlook\.com|hotmail\.com|icloud\.com|yahoo\.com|"
    r"qq\.com|163\.com|126\.com|foxmail\.com|b\.com)$"
)
REAL_TLDS = {
    "com", "net", "org", "io", "cn", "dev", "app", "ai", "co", "me", "cc", "info", "so", "xyz",
    "top", "edu", "gov", "uk", "jp", "us", "de", "fr", "hk", "tw", "sg", "in", "ru", "kr",
    "tech", "cloud", "site", "work", "biz",
}

# SHA-256 hex digests of lowercased tokens/compound identifiers that must never
# appear in public Argo (checked in CI without exposing plaintext terms in source).
BANNED_WORD_HASHES = frozenset([
    "02e58ce332490cd7df737ae60a7097bc4e1c40cadf7ef4812b7b4da66508017b",
    "05e1efecb18bd60d5c8acddbffb152658791dfc5d45f80b9682d22a6a794e185",
    "0e36f6dfd3aa7d268f231ea83a1e0f1ba45a823e4dbeafca3e0fbf6ef242b450",
    "19ad800315760919cb2988cc89decca28516feeceaf96e87d7b2d21d1af3c91b",
    "2a5fd951eba4e21dee7f61bcf372a5b138b8300400b646e807ecca3439f973d7",
    "30aa5c701ea0b45d4b780d6b8c45f3330c7cde7d5412dfb172a1ba2b0cbc82fd",
    "385c38acbb9c5e62d37df7d63c5f6bfd37b85fcb6c33fddd97667adc6dc82a21",
    "39807831567078f0ef95f149bea8320dde42633a71183e026e22b433f633ce6c",
    "3f1f1f31dc80a94610c9ce3576987f41099a85a9d4e078c45875eddb23de8b20",
    "5388bc10736a0eff09be2ab9c8369a9c1cd14ef7916dafe4e177da6903aefdec",
    "5beeafeac2e27eae5d4ba62590257718673461b2af52383ef7e3a53c7df14306",
    "6c620ea84e847f2d6e4f7356fb74f06de2b3ca1cab3cd61c8128ed968976d970",
    "7308d70119febf1780c48f8eccaa959f352a03d24991b967697205c43dce27ff",
    "73b73fce02fb573e43b7f975fb0fb317fb7c004be0b28f46db376311f8d7d400",
    "82d25cab9276e223960fc2792e7ad329d058aee26b1ac32ca43076ebfa8c5819",
    "87e1b6e012005c9c7e65e66ebc8147e72d0acc7623e4e88ecd92954784cfb652",
    "89a2fc97c906d37f58d7cfb11d77b20e03e173f013031c6ed65577d2a4ef0ca6",
    "9a524f3570b7320080b0c8851e56fc2ff6d858d9fb94b7178c16397630837061",
    "b4f4684ad21cab7a153005ca072c67e90555e7eb65d461a06232f542d2d02dc0",
    "c222763144ad1c98973e6dd45da43b5a21c1e5169e716060ed6999268e89a46a",
    "c8b9bb379f4166405c97547c07dc9427337e2a17386cab0be793c7db0fdcb6ee",
    "c8e7ddf2f8ce7e8a8699a0cdeb751f8fbfb04c82173e725f9cdcd95cf4e7cee4",
    "c92441ddf70cfcee384ba2c508b8efed1667a702ec6cc8ae3f3462197a58b735",
    "d3e75ab5921a95ad0f34af070ddbc8204a879ecf16efd342967aeb038d7000ed",
    "d436fa5270cf9112d343d09c3cf0898739ee6f2dc4e1e97dfd114034c8d95355",
    "d96a8dc12b0e57dd0569a535b59f658bcb70fc5bc2b2b70068d2aedf0387a937",
    "e3a30d9b41de1f1481bf86908ddb84f55d78f1c172b7b2d0f3c24ef117072fcd",
    "e4297c5b73bb6fb4950c5fe5e4bec621d3dc8dcc93f1b05bbbce770705eab004",
    "ec4226d81f9f875455b2182a567ccc96f31e480ef5346d716f9a69ca0acb17c5",
    "ee41ccee32cad6b10b17fd12705d47b2904b4d183fa49019df2f20034fe888d1",
    "f01ea329ad9fc5d007b0e0442ad991f93b0c4be9f0ee729cffd1194774a1eeaf",
    "f3dec374ed2283068110e00695af5ef449124b8c1af913de7364fe8b46d92614",
    "f65b4875f5fd126aa79887f5d488d7065805d52fa17c2b63aaf5ba00fd1846fb",
    "fc1be8d321cdd17cc2c27b012a2b10cdb9c90d5e1ca6a6037dc81d05bfedefde",
    "fd48809c1d06f40895dee20f4ac7a2786568b66db5680f4353e159697a9f10f6",
])

# Public third-party license/lockfile files that carry upstream author emails.
EXEMPT_EMAIL_FILES = {
    "web/vendor/rich-markdown/LICENSES.txt",
    "web/vendor/rich-markdown/package-lock.json",
    "dev/browser-dogfood/package-lock.json",
    "web/docs/licenses/mermaid-LICENSE.txt",
    "web/docs/licenses/mermaid-NOTICE.txt",
}

NPM_LOCK_FILES = {"package-lock.json", "npm-shrinkwrap.json"}
NPM_REGISTRY_HOST = "registry.npmjs.org"


def git(*args, root=None):
    return subprocess.run(["git", "-C", root or ROOT, *args], capture_output=True, check=True).stdout


def private_words(root=None):
    root = root or ROOT
    out = {}
    user = os.path.basename(HOME)
    if len(user) >= 3:
        for prefix in ("/Users/", "/home/"):
            out[prefix + user] = "the home directory"
        real_home = os.path.realpath(HOME)
        if real_home and real_home != HOME and os.path.basename(real_home) == user:
            out[real_home] = "the home directory"
    base = os.environ.get("XDG_CONFIG_HOME") or os.path.join(HOME, ".config")
    data_base = os.environ.get("XDG_DATA_HOME") or os.path.join(HOME, ".local", "share")
    pw_files = [os.path.join(base, brand, "private-words.txt") for brand in ("argo", "loom")]
    for brand in ("argo", "loom"):
        ext_root = os.path.join(data_base, brand, "extensions")
        try:
            for entry in sorted(os.listdir(ext_root)):
                pw_files.append(os.path.join(ext_root, entry, "private-words.txt"))
        except OSError:
            pass
    for pw in pw_files:
        try:
            with open(pw) as f:
                for line in f:
                    w = line.strip()
                    if len(w) >= 4 and not w.startswith("#") and not w.startswith("!"):
                        out.setdefault(w, "private-words.txt")
        except OSError:
            pass
    return out


def npm_source_allowed(source, link=False):
    if not isinstance(source, str) or not source or any(ord(c) < 32 or ord(c) == 127 or c == "\\" for c in source):
        return False
    try:
        url = urlsplit(source)
        if url.query or url.fragment or url.username is not None or url.password is not None:
            return False
        if url.scheme == "https":
            return url.hostname == NPM_REGISTRY_HOST and url.port in (None, 443)
        if url.scheme != "file" and not (link and not url.scheme):
            return False
        path = unquote(url.path)
        return not url.netloc and bool(path) and not path.startswith("/")
    except ValueError:
        return False


def npm_resolutions(node):
    if isinstance(node, dict):
        for key, value in node.items():
            if key == "resolved":
                yield value, node.get("link") is True
            yield from npm_resolutions(value)
    elif isinstance(node, list):
        for value in node:
            yield from npm_resolutions(value)


def npm_lock_problems(text):
    try:
        lock = json.loads(text)
    except (ValueError, RecursionError):
        return [(1, "invalid npm lockfile")]
    if not isinstance(lock, dict):
        return [(1, "invalid npm lockfile")]
    found = []
    for source, link in npm_resolutions(lock):
        if not isinstance(source, str):
            found.append((1, "invalid npm resolved field"))
        elif not npm_source_allowed(source, link):
            found.append((1, "unapproved npm source"))
    return found


IDENT_RE = re.compile(r"[A-Za-z0-9]+(?:[-_][A-Za-z0-9]+)*")
PART_SPLIT_RE = re.compile(r"[-_]+")
CAMEL_SPLIT_RE = re.compile(r"[A-Z]+(?=[A-Z][a-z]|$)|[A-Z]?[a-z]+|[0-9]+")
CAMEL_JOIN = re.compile(r"[a-z][A-Z]")

_HASH_CACHE = {}


def _sha256_hex(token):
    digest = _HASH_CACHE.get(token)
    if digest is None:
        digest = hashlib.sha256(token.encode("utf-8")).hexdigest()
        _HASH_CACHE[token] = digest
    return digest


def is_camel_join_only(span):
    """Ignore accidental matches formed purely across a camel-case boundary (e.g. fooBar matching oBar)."""
    return span.isalpha() and bool(CAMEL_JOIN.search(span)) and span[0].islower()


def _has_private_word(text, low, w_low):
    start = 0
    wlen = len(w_low)
    while True:
        idx = low.find(w_low, start)
        if idx < 0:
            return False
        span = text[idx:idx + wlen]
        if not (idx > 0 and text[idx - 1].isalpha() and is_camel_join_only(span)):
            return True
        start = idx + 1


def _iter_token_candidates(text):
    for ident in IDENT_RE.findall(text):
        if "-" not in ident and "_" not in ident:
            low = ident.lower()
            yield low
            if not (ident.islower() and ident.isalpha()) and not ident.isdigit():
                parts = [p.lower() for p in CAMEL_SPLIT_RE.findall(ident)]
                if len(parts) > 1:
                    for part in parts:
                        yield part
                    for i in range(len(parts) - 1):
                        yield parts[i] + parts[i + 1]
            continue
        segs = PART_SPLIT_RE.split(ident)
        low_segs = [s.lower() for s in segs]
        for s, low in zip(segs, low_segs):
            yield low
            if not (s.islower() and s.isalpha()) and not s.isdigit():
                parts = [p.lower() for p in CAMEL_SPLIT_RE.findall(s)]
                if len(parts) > 1:
                    for part in parts:
                        yield part
                    for i in range(len(parts) - 1):
                        yield parts[i] + parts[i + 1]
        n = len(low_segs)
        yield "".join(low_segs)
        for i in range(n - 1):
            yield low_segs[i] + low_segs[i + 1]
        for i in range(n - 2):
            yield low_segs[i] + low_segs[i + 1] + low_segs[i + 2]


def line_problems(text, words, emails=True):
    found = []
    low = text.lower()
    for w, src in words.items():
        w_low = w.lower()
        if w_low in low and _has_private_word(text, low, w_low):
            found.append(f"private value ({len(w)} chars) from {src}")
    seen_hits = set()
    for cand in _iter_token_candidates(text):
        if 4 <= len(cand) <= 32 and cand not in seen_hits and _sha256_hex(cand) in BANNED_WORD_HASHES:
            seen_hits.add(cand)
            found.append(f"banned term ({len(cand)} chars)")
    if "." in text and IPV4_HINT.search(text):
        for m in IPV4.finditer(text):
            try:
                ip = ipaddress.ip_address(m.group(1))
            except ValueError:
                continue
            if ip.is_private and not ip.is_loopback and not ip.is_unspecified and ip.packed[0] != 0 and not any(ip in n for n in DOC_NETS):
                found.append("private IP")
    if emails and "@" in text and EMAIL_HINT.search(text):
        for m in EMAIL.finditer(text):
            domain = m.group(1).lower()
            if not OK_EMAIL_DOMAINS.search(domain) and domain.rsplit(".", 1)[-1] in REAL_TLDS:
                found.append("email")
    return found


def scan_blob(path, data, words):
    hits = []
    for kind in line_problems(path, words, emails=True):
        hits.append((path, 0, f"path: {kind}"))
    if path in SKIP_FILES:
        return hits
    if b"\x00" in data[:8192]:
        return hits
    try:
        text = data.decode("utf-8", errors="replace")
    except Exception:
        return hits
    if os.path.basename(path) in NPM_LOCK_FILES:
        for ln, reason in npm_lock_problems(text):
            hits.append((path, ln, reason))
    allow_emails = path not in EXEMPT_EMAIL_FILES
    for lineno, line in enumerate(text.splitlines(), 1):
        for kind in line_problems(line, words, emails=allow_emails):
            hits.append((path, lineno, kind))
    return hits


def scan_message(label, text, words, strip_comments=False):
    hits = []
    for lineno, line in enumerate(text.splitlines(), 1):
        if strip_comments and line.startswith("#"):
            continue
        for kind in line_problems(line, words, emails=True):
            hits.append((label, lineno, kind))
    return hits


def git_batch(names, prefix, root=None):
    root = root or ROOT
    if not names:
        return {}
    requests = b"".join((prefix + n).encode() + b"\n" for n in names if "\n" not in n)
    raw = subprocess.run(
        ["git", "-C", root, "cat-file", "--batch"],
        input=requests, capture_output=True, check=True, timeout=120,
    ).stdout
    stream = io.BytesIO(raw)
    data = {}
    for name in [n for n in names if "\n" not in n]:
        header = stream.readline()
        if header.endswith(b" missing\n"):
            continue
        parts = header.split()
        if len(parts) != 3:
            continue
        size = int(parts[2])
        payload = stream.read(size)
        stream.read(1)
        if parts[1] == b"blob":
            data[name] = payload
    return data


def read_worktree_file(root, rel):
    full = os.path.join(root, rel)
    try:
        st = os.lstat(full)
    except OSError:
        return None
    if os.path.islink(full):
        return os.readlink(full).encode("utf-8", errors="replace")
    if os.path.isfile(full):
        with open(full, "rb") as f:
            return f.read()
    return None


def scan_tracked(root, words):
    files = [f for f in git("ls-files", "-z", root=root).decode("utf-8", errors="replace").split("\0") if f]
    missing = []
    hits = []
    for rel in files:
        data = read_worktree_file(root, rel)
        if data is None:
            missing.append(rel)
            continue
        hits.extend(scan_blob(rel, data, words))
    if missing:
        for rel, data in git_batch(missing, ":", root=root).items():
            hits.extend(scan_blob(rel, data, words))
    return hits


def scan_staged(root, words):
    raw = git("diff", "--cached", "--name-only", "--diff-filter=ACMRT", "-z", root=root)
    files = [f for f in raw.decode("utf-8", errors="replace").split("\0") if f]
    blobs = git_batch(files, ":", root=root)
    hits = []
    for rel in files:
        hits.extend(scan_blob(rel, blobs.get(rel, b""), words))
    return hits


def scan_range(root, rev_range, words):
    if "..." in rev_range:
        head_ref = rev_range.split("...", 1)[1] or "HEAD"
    elif ".." in rev_range:
        head_ref = rev_range.split("..", 1)[1] or "HEAD"
    else:
        raise ValueError(
            f"--range requires an explicit commit range (A..B or A...B), got {rev_range!r}"
        )
    head = git("rev-parse", "--verify", f"{head_ref}^{{commit}}", root=root).decode("utf-8").strip()
    raw = git("diff", "--raw", "--no-abbrev", "--diff-filter=ACMRT", "-z", rev_range, root=root)
    tokens = raw.decode("utf-8", errors="replace").split("\0")
    entries = []
    i = 0
    while i < len(tokens):
        meta = tokens[i]
        if not meta:
            i += 1
            continue
        if not meta.startswith(":"):
            raise RuntimeError(f"unexpected git diff --raw entry: {meta!r}")
        fields = meta.lstrip(":").split()
        if len(fields) < 5:
            raise RuntimeError(f"unexpected git diff --raw entry: {meta!r}")
        dst_mode, status = fields[1], fields[4]
        if status.startswith(("R", "C")):
            if i + 2 >= len(tokens):
                raise RuntimeError(f"truncated git diff --raw rename/copy entry: {meta!r}")
            rel = tokens[i + 2]
            i += 3
        else:
            if i + 1 >= len(tokens):
                raise RuntimeError(f"truncated git diff --raw entry: {meta!r}")
            rel = tokens[i + 1]
            i += 2
        if not rel:
            raise RuntimeError(f"empty path in git diff --raw entry: {meta!r}")
        entries.append((rel, dst_mode))
    blob_files = [rel for rel, mode in entries if mode != "160000"]
    blobs = git_batch(blob_files, head + ":", root=root)
    missing = [rel for rel in blob_files if rel not in blobs]
    if missing:
        raise RuntimeError(f"missing blob(s) at {head}: {', '.join(missing)}")
    hits = []
    for rel, mode in entries:
        data = b"" if mode == "160000" else blobs[rel]
        hits.extend(scan_blob(rel, data, words))
    log_args = ["log", "--format=%H%x00%B%x00"]
    if "..." in rev_range:
        log_args.append("--right-only")
    log_args.append(rev_range)
    msgs = git(*log_args, root=root).decode("utf-8", errors="replace").split("\0")
    for i in range(0, len(msgs) - 1, 2):
        sha, body = msgs[i].strip(), msgs[i + 1]
        if sha:
            hits.extend(scan_message(f"commit {sha[:12]}", body, words))
    return hits


def main(argv=None):
    ap = argparse.ArgumentParser(description="Scan repository for private, intranet, or banned terms.")
    ap.add_argument("--staged", action="store_true", help="Scan staged index changes")
    ap.add_argument("--range", dest="rev_range", help="Scan commits in git revision range (e.g. origin/master..HEAD)")
    ap.add_argument("--commit-msg", help="Also scan commit message file (ignoring # comments)")
    ap.add_argument("--message", help="Also scan plain message file (every line)")
    ap.add_argument("--root", default=ROOT, help="Override git repository root")
    args = ap.parse_args(argv)

    words = private_words(args.root)
    if args.staged:
        hits = scan_staged(args.root, words)
    elif args.rev_range is not None:
        hits = scan_range(args.root, args.rev_range, words)
    else:
        hits = scan_tracked(args.root, words)

    if args.commit_msg:
        with open(args.commit_msg, encoding="utf-8", errors="replace") as f:
            hits.extend(scan_message(args.commit_msg, f.read(), words, strip_comments=True))
    if args.message:
        with open(args.message, encoding="utf-8", errors="replace") as f:
            hits.extend(scan_message(args.message, f.read(), words, strip_comments=False))

    if hits:
        for loc, ln, kind in hits:
            if ln:
                print(f"{loc}:{ln}: {kind}")
            else:
                print(f"{loc}: {kind}")
        print(f"\nprivacy_check: {len(hits)} finding(s)", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())

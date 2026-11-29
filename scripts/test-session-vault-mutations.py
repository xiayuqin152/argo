#!/usr/bin/env python3
"""Temporarily revert Vault invariants; targeted repository tests must fail.

Run from the worktree root. Every edited file is restored in finally. Logs and
results default to /tmp/argo-verify-1110/session-vault/mutations.
"""
import json
import os
from pathlib import Path
import signal
import subprocess
import time

ROOT = Path(__file__).resolve().parents[1]
OUT = Path(os.environ.get('ARGO_VAULT_MUTATION_OUT', '/tmp/argo-verify-1110/session-vault/mutations'))
OUT.mkdir(parents=True, exist_ok=True)

def interrupt(signum, frame):
    raise KeyboardInterrupt(f'signal {signum}')

signal.signal(signal.SIGTERM, interrupt)
mutations = [
    ('default_and_wrapper_homes', 'internal/sessions/sessions.go',
     'if h, err := os.UserHomeDir(); err == nil {',
     'if h, err := os.UserHomeDir(); err == nil && os.Getenv("CLAUDE_CONFIG_DIR") == "" {',
     ['go', 'test', './internal/sessions', '-run', '^TestVaultIncremental$', '-count=1']),
    ('nonblocking_snapshot', 'internal/sessions/vault.go',
     'func (ix *Index) Snapshot() ([]Session, ScanStatus) {',
     'func (ix *Index) Snapshot() ([]Session, ScanStatus) {\n ix.mu.Lock(); defer ix.mu.Unlock()',
     ['go', 'test', './internal/sessions', '-run', '^TestVaultSnapshot$', '-count=1']),
    ('cached_publication', 'internal/sessions/vault.go',
     'ix.publishVault(merged)', 'ix.publishVault(next)',
     ['go', 'test', './internal/sessions', '-run', '^TestVaultCachedPublication$', '-count=1']),
    ('removed_file_cache', 'internal/sessions/sessions.go',
     'if len(next) != len(ix.states) {\n\t\tdirty = true\n\t}', '',
     ['go', 'test', './internal/sessions', '-run', '^TestVaultIncremental$', '-count=1']),
    ('deepest_worktree_owner', 'internal/server/session_vault.go',
     'len(root.spelling) > depth', 'depth == 0',
     ['go', 'test', './internal/server', '-run', '^TestVaultOwner$', '-count=1']),
    ('delete_confirmation', 'internal/server/session_vault.go',
     'if !body.Confirm || body.Engine != "claude" && body.Engine != "codex" {',
     'if body.Engine != "claude" && body.Engine != "codex" {',
     ['go', 'test', './internal/server', '-run', '^TestSessionVault$', '-count=1']),
    ('search_pagination', 'internal/sessions/search.go',
     'start, opt.Offset)', 'start, 0)',
     ['go', 'test', './internal/server', '-run', '^TestSessionVault$', '-count=1']),
    ('append_offset', 'internal/sessions/sessions.go',
     'consume(ctx, path, prev.Offset,', 'consume(ctx, path, 0,',
     ['go', 'test', './internal/sessions', '-run', '^TestVaultIncremental$', '-count=1']),
    ('new_tab_current_workspace', 'web/js/session-vault-model.js',
     'ws: currentWS, context:', 'ws: session.ws, context:',
     ['node', '--test', 'web/dev/test/session-vault.test.mjs']),
    ('history_tab_reuse', 'web/js/session-vault.js',
     'let pane = allPanes().find((p) => p.key === key);', 'let pane = null;',
     ['node', '--test', 'web/dev/test/session-vault-pane.test.mjs']),
    ('history_tab_layout_registration', 'web/js/session-vault.js',
     "registerPaneType('session-vault', { create: (leaf, ctx) => leaf.id === app.wsId ? createSessionVault(leaf, ctx) : null });",
     '',
     ['node', '--test', 'web/dev/test/session-vault-pane.test.mjs']),
    ('detail_shared_time', 'web/js/session-vault-model.js',
     'fullText(s.created)', 'new Date(s.created).toLocaleString()',
     ['node', '--test', 'web/dev/test/session-vault.test.mjs']),
]
results = []
for name, filename, before, after, command in mutations:
    while os.getloadavg()[0] > 57:
        print(f'{name}: waiting for load below 57', flush=True)
        time.sleep(5)
    path = ROOT / filename
    original = path.read_text()
    if before not in original:
        raise RuntimeError(f'{name}: mutation anchor absent')
    try:
        path.write_text(original.replace(before, after))
        result = subprocess.run(command, cwd=ROOT, text=True, stdout=subprocess.PIPE,
                                stderr=subprocess.STDOUT, timeout=120)
        (OUT / f'{name}.log').write_text(result.stdout)
        killed = result.returncode != 0 and ('FAIL' in result.stdout or 'not ok' in result.stdout) and '[build failed]' not in result.stdout
        row = {'mutation': name, 'command': command, 'exitCode': result.returncode,
               'killedByTest': killed, 'log': str(OUT / f'{name}.log')}
        results.append(row)
        print(f'{name}: {"KILLED" if killed else "SURVIVED / INVALID"}', flush=True)
    finally:
        path.write_text(original)
        (OUT / 'results.json').write_text(json.dumps(results, ensure_ascii=False, indent=2))
if not all(r['killedByTest'] for r in results):
    raise SystemExit(1)
print(f'All {len(results)} mutations killed; source restored.', flush=True)

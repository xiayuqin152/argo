#!/usr/bin/env python3
"""Revert external-session fixes in Go overlays / private JS copies.

Usage: python3 scripts/test-external-live-cache-mutations.py OUTPUT_DIR
No worktree source, native HOME, daemon or terminal is modified.
"""
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import time

ROOT = Path(__file__).resolve().parents[1]
OUT = Path(sys.argv[1]).resolve()
OUT.mkdir(parents=True, exist_ok=True)
ENV = {**os.environ, 'GOFLAGS': '-buildvcs=false -p=2', 'GOMAXPROCS': '2', 'GORACE': 'atexit_sleep_ms=0', 'LC_ALL': 'C'}


def run(command, name):
    while True:
        cpu = subprocess.check_output(['top', '-bn1'], text=True, env=ENV)
        idle = float(re.search(r'([\d.]+)\s+id', cpu)[1])
        mem = subprocess.check_output(['free', '-m'], text=True, env=ENV)
        fields = next(s.split() for s in mem.splitlines() if s.startswith('Mem:'))
        used = int(fields[2]) / int(fields[1])
        if idle >= 15 and used <= .5:
            break
        print(f'WAIT {name}: idle={idle}% memory={used:.1%}', flush=True)
        time.sleep(15)
    with (OUT / (name+'.log')).open('w') as log:
        log.write(f'idle={idle}% memory={used:.1%}\n')
        log.flush()
        result = subprocess.run(['nice', '-n', '19', *command], cwd=ROOT, env=ENV, stdout=log, stderr=subprocess.STDOUT)
    return result.returncode


go = [
    ('live-retention', 'internal/server/external_sessions.go', 'if r.Live {', 'if r.Live && (r.Status == "waiting" || !r.StatusAt.IsZero()) {', './internal/server', '^TestExternalLiveSurvives'),
    ('interactive-only', 'internal/sessions/live.go', 'if !group.interactive() {\n\t\t\t\tcontinue\n\t\t\t}', '', './internal/sessions', '^TestExternalUnboundCountsOnlyInteractive'),
    ('host-environment', 'internal/sessions/host.go', 'env, _ := processEnv(p.PID, p.Start, "TMUX", "TMUX_PANE", "STY", "ORCA_TERMINAL_HANDLE", "TERM_PROGRAM", "ZELLIJ")', 'env := map[string]string{}', './internal/sessions', '^TestExternalHostLabels'),
    ('one-hour-tier', 'internal/agent/providers/native_turn.go', 'ttl = time.Hour', 'ttl = 5 * time.Minute', './internal/agent/providers', '^TestNativeTurnsClaudeCache'),
    ('registry-work', 'internal/server/external_answer.go', 'if row.Status == "waiting" || row.Status == "busy" || row.Status == "shell" {', 'if row.Status == "waiting" || ((row.Status == "busy" || row.Status == "shell") && !row.StatusAt.Before(st.At)) {', './internal/server', '^TestExternalCacheAndRegistryWork'),
]
go.append(('interpreter-arguments', 'internal/sessions/host.go', 'argv = providers.InvocationArgs(argv)', 'argv = argv[1:]; _ = providers.InvocationArgs', './internal/sessions', '^TestExternalUnboundCountsOnlyInteractive'))
web = [
    ('persistent-expired-cache', 'usage.js', 'if (inferred) return', 'if (false) return'),
    ('busy-not-done', 'external-sessions-model.js', "if (row.status === 'busy' || row.status === 'shell') return 'working';", ''),
    ('cache-order', 'usage.js', 'return x === y ? 0 : x < y ? -1 : 1;', 'return 0;'),
]
results = []
with tempfile.TemporaryDirectory(prefix='argo-live-cache-mutations-') as d:
    temp = Path(d)
    for name, file, before, after, package, test in go:
        source = (ROOT / file).read_text()
        assert source.count(before) == 1, (name, 'mutation anchor changed')
        mutated = temp / (name+'.go')
        mutated.write_text(source.replace(before, after))
        overlay = temp / (name+'.json')
        overlay.write_text(json.dumps({'Replace': {str(ROOT/file): str(mutated)}}))
        code = run(['go', 'test', '-race', '-overlay', str(overlay), package, '-count=1', '-run', test, '-timeout=5m'], name)
        killed = code != 0 and '--- FAIL:' in (OUT/(name+'.log')).read_text()
        results.append({'name': name, 'exit': code, 'killed': killed})
        print(f'{"KILLED" if killed else "SURVIVED"} {name}', flush=True)
    shutil.copytree(ROOT/'web/js', temp/'web/js')
    (temp/'web/dev/test').mkdir(parents=True)
    shutil.copy2(ROOT/'web/dev/test/external-live-cache.test.mjs', temp/'web/dev/test/external-live-cache.test.mjs')
    for name, file, before, after in web:
        target = temp/'web/js'/file
        source = target.read_text()
        assert source.count(before) == 1, (name, 'mutation anchor changed')
        target.write_text(source.replace(before, after))
        try:
            code = run(['node', '--test', str(temp/'web/dev/test/external-live-cache.test.mjs')], name)
        finally:
            target.write_text(source)
        killed = code != 0 and 'not ok' in (OUT/(name+'.log')).read_text()
        results.append({'name': name, 'exit': code, 'killed': killed})
        print(f'{"KILLED" if killed else "SURVIVED"} {name}', flush=True)
(OUT/'results.json').write_text(json.dumps(results, indent=2)+'\n')
sys.exit(0 if all(r['killed'] for r in results) else 1)

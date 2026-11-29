#!/usr/bin/env python3
"""Remove each critical guard/callback with Go overlays; require a failing test.

Production sources remain unchanged. Each mutant and its test log is retained
in the selected artifact directory, followed by an unmutated green check.
"""
import argparse
import json
import os
from pathlib import Path
import subprocess


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--out', type=Path, required=True)
    args = parser.parse_args()
    repo = Path(__file__).resolve().parents[1]
    out = args.out.resolve()
    out.mkdir(parents=True, exist_ok=True)
    variants = [
        ('ownership', 'internal/server/cli_control.go',
         'if caller.Agent && (queue &&', 'if false && caller.Agent && (queue &&',
         'TestAgentQueueOwnershipAndLimit', 'cross-owner'),
        ('busy', 'internal/server/terminals.go',
         'if body.automatic && (u.State != string(state.Done) || u.Ask != nil)',
         'if false && body.automatic && (u.State != string(state.Done) || u.Ask != nil)',
         'TestTerminalWakeLifecycle', 'FAIL'),
        ('unmanaged-identity', 'internal/server/control_gate.go',
         'agent := len(term.Agent) != 0 || s.unmanagedOf(term) != nil',
         'agent := len(term.Agent) != 0',
         'TestUnmanagedCLIControlIdentity', 'unmanaged identity'),
        ('feedback', 'internal/server/agent_approvals.go',
         'a.server.approvalFeedback(out)', '// mutation: omitted feedback',
         'TestApprovalFeedbackToOrigin', 'missing feedback'),
    ]
    env = {**os.environ, 'GOFLAGS': '-buildvcs=false', 'GOMAXPROCS': '4'}
    results = []
    for name, relative, old, new, test, expected in variants:
        source = repo / relative
        text = source.read_text()
        if old not in text:
            raise SystemExit(f'{name}: mutation anchor missing')
        replacement = out / f'{name}.go'
        replacement.write_text(text.replace(old, new))
        overlay = out / f'{name}.json'
        overlay.write_text(json.dumps({'Replace': {str(source): str(replacement)}}))
        command = ['go', 'test', '-p', '2', '-parallel', '2', '-overlay', str(overlay),
                   './internal/server', '-run', f'^{test}$', '-count=1', '-v']
        r = subprocess.run(command, cwd=repo, env=env, capture_output=True, text=True)
        log = r.stdout + r.stderr
        (out / f'{name}.log').write_text(log)
        killed = r.returncode != 0 and expected in log and 'build failed' not in log
        results.append({'mutant': name, 'test': test, 'exit': r.returncode, 'detected': killed})
        print(f'{name}: detected={killed}, exit={r.returncode}', flush=True)
        if not killed:
            print(log)
            raise SystemExit(1)
    command = ['go', 'test', '-p', '2', '-parallel', '2', './internal/server',
               '-run', '^(TestAgentQueueOwnershipAndLimit|TestTerminalWakeLifecycle|TestApprovalFeedbackToOrigin)$', '-count=1']
    r = subprocess.run(command, cwd=repo, env=env, capture_output=True, text=True)
    (out / 'restored.log').write_text(r.stdout + r.stderr)
    (out / 'result.json').write_text(json.dumps({'mutants': results, 'restoredExit': r.returncode}, indent=2) + '\n')
    print(f'unmutated: exit={r.returncode}', flush=True)
    raise SystemExit(r.returncode)


if __name__ == '__main__':
    main()

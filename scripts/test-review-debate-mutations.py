#!/usr/bin/env python3
"""Verify debate guards by compiling mutants through Go overlays.

The worktree's production sources are never changed. --swift additionally
checks the real notification reducer in a private copy of the Linux package.
"""
import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--out', required=True, type=Path)
    parser.add_argument('--swift', type=Path)
    parser.add_argument('--only', action='append', default=[])
    args = parser.parse_args()
    repo = Path(__file__).resolve().parents[1]
    out = args.out.resolve()
    out.mkdir(parents=True, exist_ok=True)
    variants = [
        ('max-rounds', 'internal/debate/debate.go', [('if d.Round >= d.Config.MaxRounds {', 'if false && d.Round >= d.Config.MaxRounds {')], 'internal/debate', 'TestStopMaxRoundsConfigurable'),
        ('quiet-rounds', 'internal/debate/debate.go', [('if d.Quiet >= d.Config.QuietRounds {', 'if false && d.Quiet >= d.Config.QuietRounds {')], 'internal/debate', 'TestStopQuietRoundsConfigurable'),
        ('suggestions', 'internal/debate/debate.go', [('if d.Config.ArgueSuggestions {\n\t\tissues', 'if false && d.Config.ArgueSuggestions {\n\t\tissues')], 'internal/debate', 'TestArgueSuggestionsConfigurable'),
        ('token-budget', 'internal/debate/debate.go', [('return d.Config.TokenBudget > 0 &&', 'return false && d.Config.TokenBudget > 0 &&')], 'internal/debate', 'TestStopTokenBudgetConfigurable'),
        ('conclusion', 'internal/debate/debate.go', [('if o.Conclusion {\n\t\treturn stop', 'if false && o.Conclusion {\n\t\treturn stop')], 'internal/debate', 'TestStopConclusionMarker'),
        ('page-draft', 'internal/server/debate.go', [('if sub.drafts[terminal] {', 'if false && sub.drafts[terminal] {')], 'internal/server', 'TestDebatePageDraftWaitsAcrossWindows'),
        ('terminal-draft', 'internal/server/debate_side.go', [('err == nil && providers.ComposerDraft(', 'false && err == nil && providers.ComposerDraft('), ('automatic: true, origin: side.Origin', 'automatic: false, origin: side.Origin')], 'internal/server', 'TestDebateRelayWaitsForUserDraft'),
        ('queued-pause', 'internal/server/debate_side.go', [('return "对抗审阅已暂停，继续后送达"', 'return ""')], 'internal/server', 'TestDebatePauseHoldsAlreadyQueuedRelay'),
        ('queue-receipt', 'internal/server/queue.go', [('if opt.ID != "" {', 'if false && opt.ID != "" {')], 'internal/server', 'TestDebateQueueReceiptCrashDoesNotDuplicate'),
        ('new-decision-notice', 'internal/server/debate.go', [('NotifyNewWaiting: true', 'NotifyNewWaiting: false')], 'internal/server', 'TestDebateVerdictAndAttention'),
        ('session-before-submit', 'internal/agent/model/terminal.go', [('return i.Valid() && i == current', 'return i.Valid()')], 'internal/server', '(TestDebateUnmanagedSessionCheckedInsideSubmitLock|TestDebateUnmanagedOriginChangeInterrupts|TestTerminalWakeSessionBinding)'),
        ('foreign-transcript', 'internal/agent/providers/manual.go', [('append(slices.Clone(argvIDs), managedSessions...)', 'argvIDs')], 'internal/agent/providers', 'TestManualClaudeFollowsClearToTheNewSession'),
        ('inherited-owner', 'internal/agent/providers/manual.go', [('if owner {', 'if owner || true {')], 'internal/agent/providers', 'TestManualSessionKeepsOwningProcessAcrossInheritedDescriptors'),
        ('cold-token-base', 'internal/server/debate_side.go', [('return out, nil\n\t}\n\tv, err := s.agents.team', 'return debateSnap{Info: info}, nil\n\t}\n\tv, err := s.agents.team')], 'internal/server', 'TestDebateTokenBaseIndependentOfAnswerLoading'),
        ('inherited-readonly', 'internal/server/debate_api.go', [('if permission.Level != providers.PermissionReadonly {', 'if false && permission.Level != providers.PermissionReadonly {')], 'internal/server', 'TestDebateReviewerRefusesInheritedWriteTools'),
    ]
    env = {**os.environ, 'GOFLAGS': '-buildvcs=false', 'GOMAXPROCS': '4'}
    results = []
    for name, relative, edits, package, test in variants:
        if args.only and name not in args.only:
            continue
        source = repo / relative
        text = source.read_text()
        for old, new in edits:
            if old not in text:
                raise SystemExit(f'{name}: mutation anchor missing: {old}')
            text = text.replace(old, new, 1)
        mutant = out / f'{name}.go'
        mutant.write_text(text)
        overlay = out / f'{name}.json'
        overlay.write_text(json.dumps({'Replace': {str(source): str(mutant)}}))
        cmd = ['go', 'test', '-p', '2', '-parallel', '2', '-overlay', str(overlay), './' + package, '-run', '^' + test + '$', '-count=1', '-v']
        r = subprocess.run(cmd, cwd=repo, env=env, capture_output=True, text=True, timeout=180)
        log = r.stdout + r.stderr
        (out / f'{name}.log').write_text(log)
        killed = r.returncode != 0 and '--- FAIL:' in log and '[build failed]' not in log
        results.append({'mutant': name, 'test': test, 'exit': r.returncode, 'detected': killed})
        print(f'{name}: detected={killed}, exit={r.returncode}', flush=True)
        (out / 'results.json').write_text(json.dumps(results, indent=2))
        if not killed:
            raise SystemExit(log or 1)
    if args.swift:
        package = out / 'swift-package'
        shutil.copytree(repo / 'mac', package, ignore=shutil.ignore_patterns('.build', '.swiftpm'), dirs_exist_ok=True)
        source = package / 'Sources/LoomKit/AgentNotifications.swift'
        old = 'if agent.state == "waiting", agent.notifyNewWaiting == true, fresh, !firstSnapshot {'
        text = source.read_text()
        if old not in text:
            raise SystemExit('Swift notification mutation anchor missing')
        source.write_text(text.replace(old, 'if false, agent.state == "waiting", agent.notifyNewWaiting == true, fresh, !firstSnapshot {', 1))
        cmd = [str(args.swift), 'test', '--package-path', str(package), '--scratch-path', str(out / 'swift-build'), '--cache-path', str(out / 'swift-cache'), '--config-path', str(out / 'swift-config'), '--security-path', str(out / 'swift-security'), '-j', '4', '--filter', 'AgentNotificationsTests.testNewDecisionWaitingNotifiesOnceEvenWithoutEarlierRun']
        r = subprocess.run(cmd, cwd=repo, capture_output=True, text=True, timeout=240)
        log = r.stdout + r.stderr
        (out / 'swift-notice.log').write_text(log)
        killed = r.returncode != 0 and 'XCTAssertEqual failed' in log
        results.append({'mutant': 'swift-new-decision-notice', 'exit': r.returncode, 'detected': killed})
        print(f'swift-new-decision-notice: detected={killed}, exit={r.returncode}', flush=True)
        (out / 'results.json').write_text(json.dumps(results, indent=2))
        if not killed:
            raise SystemExit(log or 1)


if __name__ == '__main__':
    main()

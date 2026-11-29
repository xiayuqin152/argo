#!/usr/bin/env python3
"""Remove hosted-delivery safeguards in Go overlays / private JS copies.

Each command checks resource headroom, uses nice 19 and build parallelism 2.
The worktree, user HOME and user terminal sockets are never modified.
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
ENV = {**os.environ, 'GOFLAGS': '-buildvcs=false -p=2', 'GORACE': 'atexit_sleep_ms=0', 'LANG': 'C.UTF-8', 'LC_ALL': 'C.UTF-8'}


def run(command, name):
    while True:
        top = subprocess.check_output(['top', '-bn1'], text=True, env=ENV)
        idle = float(re.search(r'([\d.]+)\s+id', top)[1])
        mem = subprocess.check_output(['free', '-b'], text=True, env=ENV).splitlines()[1].split()
        used = int(mem[2]) / int(mem[1])
        if idle >= 15 and used <= .5:
            break
        time.sleep(5)
    with (OUT / (name + '.log')).open('w') as log:
        log.write(f'idle={idle}% memory={used:.1%}\n')
        log.flush()
        process = subprocess.Popen(['nice', '-n', '19', *command], cwd=ROOT, env=ENV, stdout=log, stderr=subprocess.STDOUT)
        stat = Path(f'/proc/{process.pid}/stat').read_text().rsplit(')', 1)[1].split()
        (OUT / (name + '.process.json')).write_text(json.dumps({'pid': process.pid, 'start': stat[19], 'command': command}) + '\n')
        return process.wait()


mutations = [
    ('automatic-native-source', 'internal/server/external_continue.go', 'if expected == nil || !expected.matches(origin, destination) {', 'if false && (expected == nil || !expected.matches(origin, destination)) {', '^TestHostedDeliveryBindsClickedSource$'),
    ('clicked-native-source', 'internal/server/external_delivery.go', 'if admission == nil && !body.Expected.matches(origin, d) {', 'if false {', '^TestHostedDeliveryBindsClickedSource$'),
    ('composer-empty-proof', 'internal/agent/providers/composer.go', '', '', '^TestHostedDeliveryEmptyComposerRequired$'),
    ('registry-state-priority', 'internal/server/external_answer.go', 'return state.Waiting', 'return state.State("")', '^TestHostedDeliveryRegistryWinsAtBothStages$'),
    ('registry-before-enter', 'internal/server/delivery_target.go', '', '', '^TestHostedDeliveryRegistryWinsAtBothStages/before-enter'),
    ('nearest-native-cli', 'internal/server/external_delivery.go', 'distances[ancestors[i]] < distances[ancestors[j]]', 'distances[ancestors[i]] > distances[ancestors[j]]', '^TestHostedExternalPeerChoosesNearestCLI$'),
    ('initial-refusal-receipt', 'internal/server/external_delivery.go', 'h.writeMu.Lock()', 'if admission != nil { return terminalWake{}, admission }; h.writeMu.Lock()', '^TestHostedDeliveryInitialRefusalsHaveReceipts$'),
    ('compact-refusal-receipt', 'internal/server/external_delivery.go', 'it, err := s.wakes.sendHosted(sess, d, origin, text, body.Source, admission)', 'if body.Source == "compact" && admission == nil { if err := s.hostedReady(sess, origin, terminalInput{compact:true}); err != nil { hostedFail(w, err); return } }; it, err := s.wakes.sendHosted(sess, d, origin, text, body.Source, admission)', '^TestHostedDeliveryInitialRefusalsHaveReceipts/compact$'),
    ('automation-home-observer', 'internal/sessions/live.go', 'l.inHomes = true', 'l.inHomes = false', '^TestAutomationHomesDoNotLetAForeignCopyShadowTheSession$'),
    ('held-intent-receipt', 'internal/server/terminal_wakes.go', 'if *it != before || it.Destination.Kind != \"\" {', 'if *it != before {', '^TestHostedWakeRestoresAnUnchangedHoldAfterItsIntentReceipt$'),
    ('native-home-scope', 'internal/server/external_delivery.go', '!os.SameFile(want, actual)', 'false /* file boundary removed */ || want == nil || actual == nil', '^TestHostedSameIDInAnotherNativeHomeCannotReceiveInput$'),
    ('target-routing', 'internal/server/delivery_target.go', 'if it.Destination.Kind != "" {', 'if false {', '^TestHostedDeliveryRealPrivateTmux$'),
    ('draft-guard', 'internal/server/delivery_target.go', 'if !providers.ComposerIdle(t.origin.Engine, screen.Lines, screen.CursorX, screen.CursorY) {', 'if false && !providers.ComposerIdle(t.origin.Engine, screen.Lines, screen.CursorX, screen.CursorY) {', '^TestHostedDeliveryRefusesUnsafePane$'),
    ('identity-before-enter', 'internal/server/delivery_target.go', 'screen, err = t.verify()', 'screen, err = screen, nil', '^TestHostedDeliveryRefusesUnsafePane$'),
    ('pane-pid-chain', 'internal/server/delivery_target.go', 'if !matched || procid.Start(origin.PID) != origin.Start {', 'if false && !matched || procid.Start(origin.PID) != origin.Start {', '^TestHostedDestinationMustOwnTheCLIPIDChain$'),
]
expected_failures = {
    'automatic-native-source': 'automatic observation of B retargeted indexed A:',
    'clicked-native-source': 'clicked foreign B must not retarget A:',
    'composer-empty-proof': 'nonempty/unknown composer accepted:',
    'registry-state-priority': 'registry busy accepted',
    'registry-before-enter': 'registry receipt before-enter/',
    'nearest-native-cli': 'nearest CLI not stable:',
    'initial-refusal-receipt': 'missing initial refusal receipt:',
    'compact-refusal-receipt': 'missing initial refusal receipt:',
    'automation-home-observer': 'foreign native home shadowed',
    'held-intent-receipt': 'hold 1 lost after intent receipt',
    'native-home-scope': 'same native ID in another HOME selected',
    'target-routing': 'send:',
    'draft-guard': 'unsafe accepted:',
    'identity-before-enter': 'unsafe accepted:',
    'pane-pid-chain': 'same-user pane accepted without matching the CLI PID ancestry',
}
for name, command in [
    ('control-hosted', ['go', 'test', './internal/server', '-count=1', '-run', '^TestHosted', '-parallel=2', '-timeout=5m']),
    ('control-homes', ['go', 'test', './internal/sessions', '-count=1', '-run', '^TestAutomationHomes', '-timeout=5m']),
    ('control-web', ['node', '--test', 'web/dev/test/external-delivery.test.mjs']),
]:
    if run(command, name) != 0:
        print('CONTROL FAILED ' + name, flush=True)
        sys.exit(1)
results = []
with tempfile.TemporaryDirectory(prefix='argo-hosted-mutations-') as tmp:
    temp = Path(tmp)
    for name, file, before, after, test in mutations:
        source = (ROOT / file).read_text()
        if name == 'composer-empty-proof':
            base = subprocess.check_output(['git', 'show', 'c4d1bbc34989f83dca4324d825ca0a839e5e7ef1:' + file], cwd=ROOT, text=True)
            start, end = 'func ComposerIdle(', '// ComposerAtPrompt'
            source = source[:source.index(start)] + base[base.index(start):base.index(end)] + source[source.index(end):]
        elif name == 'registry-before-enter':
            before = 'if err := t.ready(body); err != nil {'
            at = source.rindex(before)
            source = source[:at] + source[at:].replace(before, 'if err := error(nil); err != nil {', 1)
        else:
            assert source.count(before) == 1, (name, 'mutation anchor changed')
            source = source.replace(before, after)
        if name == 'identity-before-enter':
            before = 'if err := t.ready(body); err != nil {'
            at = source.rindex(before)
            source = source[:at] + source[at:].replace(before, 'if err := error(nil); err != nil {', 1)
        if name == 'registry-state-priority':
            source = source.replace('return state.Working', 'return state.State("")')
        mutated = temp / (name + '.go')
        mutated.write_text(source)
        overlay = temp / (name + '.json')
        overlay.write_text(json.dumps({'Replace': {str(ROOT / file): str(mutated)}}))
        package = './internal/sessions' if file.startswith('internal/sessions/') else './internal/server'
        code = run(['go', 'test', '-overlay', str(overlay), package, '-count=1', '-run', test, '-parallel=2', '-timeout=5m'], name)
        failure = (OUT / (name + '.log')).read_text()
        killed = code != 0 and '--- FAIL:' in failure and expected_failures[name] in failure and '[build failed]' not in failure and 'timed out:' not in failure
        results.append({'name': name, 'exit': code, 'killed': killed})
        print(f'{"KILLED" if killed else "SURVIVED"} {name}', flush=True)
    shutil.copytree(ROOT / 'web/js', temp / 'web/js')
    (temp / 'web/dev/test').mkdir(parents=True)
    shutil.copy2(ROOT / 'web/dev/test/external-delivery.test.mjs', temp / 'web/dev/test/external-delivery.test.mjs')
    (temp / 'package.json').write_text('{"type":"module"}')
    model = temp / 'web/js/external-sessions-model.js'
    source = model.read_text()
    before = "!['done', 'idle'].includes(stateOf(row))"
    assert source.count(before) == 1
    model.write_text(source.replace(before, 'false'))
    code = run(['node', '--test', str(temp / 'web/dev/test/external-delivery.test.mjs')], 'compact-idle-guard')
    killed = code != 0 and 'not ok' in (OUT / 'compact-idle-guard.log').read_text()
    results.append({'name': 'compact-idle-guard', 'exit': code, 'killed': killed})
    print(f'{"KILLED" if killed else "SURVIVED"} compact-idle-guard', flush=True)
(OUT / 'results.json').write_text(json.dumps(results, indent=2) + '\n')
sys.exit(0 if all(r['killed'] for r in results) else 1)

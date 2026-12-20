import test from 'node:test';
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { HOOK_RELAY_SCRIPT, sendAgentHookSync } from '../e2e-args.mjs';

const readJS = (file) => fs.readFileSync(new URL(`../../js/${file}`, import.meta.url), 'utf8');
const readCSS = (file) => fs.readFileSync(new URL(`../../css/${file}`, import.meta.url), 'utf8');

test('Spec #1: read-only/preview modal controls and batch session cleanup opt out of modal draft discard trap', () => {
  assert.match(readJS('image-diff-view.js'), /class:\s*'imgdiff',\s*dataset:\s*\{\s*mode:\s*state\.mode,\s*draft:\s*'off'\s*\}/);
  assert.match(readJS('scheduled.js'), /h\('div\.sched-demo-pick',\s*\{\s*dataset:\s*\{\s*draft:\s*'off'\s*\}\s*\}/);
  assert.match(readJS('notifyout.js'), /'aria-label':\s*'预览事件',\s*dataset:\s*\{\s*draft:\s*'off'\s*\}/);
  assert.match(readJS('session-cleanup.js'), /'aria-label':\s*'批量清理计划',\s*dataset:\s*\{\s*draft:\s*'off'\s*\}/);
});

test('Spec #2: .ws-details-pop stacks at z-index 1000 above .disk-bar and .disk-bar yields to 850 when #activity-timeline is open', () => {
  const appCss = readCSS('app.css');
  assert.match(appCss, /\.ws-details-pop\s*\{\s*position:\s*fixed;\s*z-index:\s*1000;/);
  assert.match(appCss, /\.ws-details-pop:has\(~\s*\.backdrop\),\s*\.ws-details-pop:has\(~\s*\.usage-backdrop\),\s*\.ws-details-pop:has\(~\s*\.monitor-backdrop\)\s*\{\s*z-index:\s*850;\s*\}/);
  assert.match(appCss, /body:has\(#activity-timeline:not\(\[hidden\]\)\)\s*\.disk-bar\s*\{\s*z-index:\s*850;\s*\}/);
});

test('e2e-hook-relay forwards hook payloads inside the managed CLI process tree', async () => {
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-hook-relay-test-'));
  const relay = (() => {
    const fakeArgo = path.join(tmp, 'argo-fake');
    const outFile = path.join(tmp, 'hook.out');
    fs.writeFileSync(fakeArgo, `#!/bin/sh\n{ printf '%s\\n' "$*"; cat; } > '${outFile}'\n`, { mode: 0o755 });
    const sessionDir = path.join(tmp, 'loom', 'sessions', 'r-test');
    fs.mkdirSync(sessionDir, { recursive: true });
    fs.writeFileSync(path.join(sessionDir, 'manifest.json'), JSON.stringify({ id: 'r-test', launch_id: 'l-1', root_session_id: 's-1' }));
    fs.writeFileSync(path.join(sessionDir, 'runtime.json'), JSON.stringify({ pid: process.pid, launch_id: 'l-1', exited: null }));
    const child = spawn(process.execPath, [HOOK_RELAY_SCRIPT, fakeArgo], {
      env: { ...process.env, XDG_STATE_HOME: tmp, LOOM_RUN_ID: 'r-test', LOOM_LAUNCH_ID: 'l-1' },
      stdio: 'ignore',
    });
    return { child, outFile };
  })();
  try {
    const res = sendAgentHookSync(tmp, 'r-test', { hook_event_name: 'Stop', session_id: 's-1' }, 5000);
    assert.equal(res.status, 0, res.stderr);
    const recorded = fs.readFileSync(relay.outFile, 'utf8');
    assert.match(recorded, /^hook\n/);
    assert.equal(JSON.parse(recorded.slice('hook\n'.length)).hook_event_name, 'Stop');
  } finally {
    relay.child.kill('SIGTERM');
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

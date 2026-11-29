import { test } from 'node:test';
import { execFileSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';

function run(scenario) {
  execFileSync(process.execPath, ['--experimental-vm-modules', fileURLToPath(new URL('./transcript-hidden.vm.mjs', import.meta.url)), scenario], { timeout: 10000, stdio: 'pipe' });
}

test('transcript: page visibility gates timers and refreshes share one request', () => {
  run('page');
});

test('transcript: an inactive tab or collapsed pane stops and resumes its own poller', () => {
  run('pane');
});

test('transcript: an empty middle page advances to the final reply and a real EOF stops', () => {
  run('pages');
});

test('transcript: a changed log generation resets and drains the new cursor', () => {
  run('generation');
});

test('chat: hidden panes skip status projection and DOM writes, visible panes update', () => {
  run('chat-counts');
});

test('chat: first display and resumed history show current questions and background approvals', () => {
  run('chat-resume');
});

for (const [scenario, label] of [
  ['search-mac', 'Cmd+F routes through find and supports navigation, Esc and close focus'],
  ['search-other', 'Ctrl+Shift+F routes through find and never sends terminal input'],
  ['search-lifecycle', 'search reuses the highlight cap, survives hide/show and releases listeners/addon on disposal'],
  ['search-ime', 'search commits Chinese candidates once and releases composition callbacks with their owner'],
]) test(`transcript: ${label}`, () => run(scenario));

test('chat: an older approval list preserves the rejected receipt from a later feed event', () => {
  run('approval-race');
});

test('chat: old and new global list echoes preserve snapshot order and live events', () => {
  run('approval-overlap');
});

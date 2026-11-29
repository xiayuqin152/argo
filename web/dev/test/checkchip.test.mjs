// FT29-03 pane-head mark: the last test/build/lint command. node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { checkChip, locateCommandRow } from '../../js/checkchip-model.js';

const now = Date.parse('2026-11-06T01:10:00Z');
const at = '2026-11-06T01:07:00Z';

test('text and tone: passed, failed, edited after', () => {
  assert.equal(checkChip(null), null);
  assert.equal(checkChip({}), null);
  const cases = [
    [{ label: 'go test', ok: true, at, editsAfter: 0 }, '✓ go test · 3 分钟前', 'ok'],
    [{ label: 'make lint', ok: false, at, editsAfter: 0, exitCode: 2 }, '✗ make lint · 3 分钟前', 'bad'],
    [{ label: 'go test', ok: true, at, editsAfter: 2 }, '✓ go test · 之后又改了 2 个文件', 'warn'],
    [{ label: 'go test', ok: false, at, editsAfter: 1 }, '✗ go test · 之后又改了 1 个文件', 'bad'],
  ];
  for (const [c, text, tone] of cases) {
    const chip = checkChip({ command: c.label, ...c }, now);
    assert.deepEqual([chip.text, chip.tone], [text, tone]);
  }
  const t = checkChip({ command: 'cd x && make lint', label: 'make lint', ok: false, exitCode: 2, at, editsAfter: 2, edited: ['/r/a.go', '/r/b.go'] }, now).title;
  for (const part of ['cd x && make lint', '退出码 2', 'a.go', 'b.go', '点击跳到终端里的这条命令']) assert.ok(t.includes(part), part);
});

// Real TUIs' normal buffers (fixtures/tui-check-lines.json): the latest
// tool-call line of that command, never its output or the user's prompt.
test('locates the command line in real Claude and Codex screens', () => {
  const real = JSON.parse(fs.readFileSync(new URL('./fixtures/tui-check-lines.json', import.meta.url), 'utf8'));
  for (const engine of ['claude', 'codex']) {
    const lines = real[engine].map((text, row) => ({ row, end: row, text }));
    const row = locateCommandRow(lines, 'make lint');
    assert.ok(row !== null && /make lint/.test(lines[row].text) && /^\s?[●•]/u.test(lines[row].text), engine);
    assert.equal(locateCommandRow(lines, 'make test'), null, engine);
  }
});

test('locating: latest run, long commands by prefix, nothing in output', () => {
  const lines = ['● Bash(go test ./x)', '  ⎿  ok', '● Bash(go test ./x)', '  ⎿  go test ./x printed in output',
    '• Ran nice -n 10 go test ./internal/agent/providers -run TestCheckLabel -count=1', '❯ go test ./x']
    .map((text, row) => ({ row, end: row, text }));
  assert.equal(locateCommandRow(lines, 'go test ./x'), 2);
  assert.equal(locateCommandRow(lines, 'nice -n 10 go test ./internal/agent/providers -run TestCheckLabel -count=1 -v'), 4);
  assert.equal(locateCommandRow(lines, 'go test ./internal'), null);
});

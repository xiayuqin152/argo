import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { TermMask } from '../../js/termmask.js';
import { api } from '../../js/api.js';
const write = (term, text) => new Promise(resolve => term.write(text, resolve));
function setup(t, cols) {
  const old = globalThis.window; globalThis.window = { loomNative: { presentation: true } };
  const term = new Terminal({ cols, rows: 4, scrollback: 5000, allowProposedApi: true });
  const mask = new TermMask({ term });
  const pane = { term, mask, syncing: false, remoteResize: false, sendResize() {} };
  const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
  new Function(source.slice(source.indexOf('    this.term.onResize('), source.indexOf('    this.term.registerLinkProvider('))).call(pane);
  t.mock.method(api, 'redactSpans', async lines => ({ spans: lines.map(line => {
    const match = /TOKEN=\S+/u.exec(line); return match ? [[match.index + 6, match.index + match[0].length]] : [];
  }) }));
  t.after(() => { mask.dispose(); term.dispose(); if (old === undefined) delete globalThis.window; else globalThis.window = old; });
  return { term, mask };
}
test('pending-span mask scan has the same logical credential as copy/export', async t => {
  const { term, mask } = setup(t, 20);
  await write(term, ' '.repeat(16) + 'TOKEN=abcd1234');
  term.resize(10, 4); term.resize(40, 4);
  const lines = mask.touched(term, 0).lines;
  assert.ok(lines[0].text.includes('TOKEN=abcd1234'), 'capacity padding must not split a logical credential');
  await mask.scan();
  assert.ok([...mask.decos].some(d => d.marker.line === 1 && d.options.x === 2 && d.options.width === 8));
});
test('resize rebuilds rough masks in the reading viewport before a new reply', async t => {
  const { term, mask } = setup(t, 40);
  await write(term, 'TOKEN=abcd1234\r\n' + 'safe\r\n'.repeat(20));
  await mask.scan(); term.scrollToTop();
  assert.equal(term.buffer.active.viewportY, 0);
  term.resize(80, 4);
  assert.equal(term.buffer.active.viewportY, 0);
  assert.ok([...mask.decos].some(d => d.rough && d.marker.line === 0 && d.options.x === 0 && d.options.width >= 14), 'reading viewport needs immediate coverage');
});

test('wide-character wrap padding does not split a masked value', async t => {
  const { term, mask } = setup(t, 20);
  const input = ' '.repeat(13) + 'TOKEN=中abcd1234';
  await write(term, input); term.resize(10, 4); term.resize(40, 4);
  assert.equal(mask.touched(term, 0).lines[0].text.trimEnd(), input);
  await mask.scan();
  assert.ok([...mask.decos].some(d => d.marker.line === 1 && d.options.x === 0 && d.options.width === 10));
});

for (const answer of ['answered', 'pending']) {
  test(`deferred LF reflow invalidates ${answer} precise ranges without a resize event`, async t => {
    const { term, mask } = setup(t, 40);
    const parsed = term.onWriteParsed(() => mask.output()); t.after(() => parsed.dispose());
    await write(term, ' '.repeat(30) + 'TOKEN=abcd1234');
    term.resize(20, 4); term.resize(80, 4);
    let finish, oldScan;
    if (answer === 'pending') {
      t.mock.method(api, 'redactSpans', lines => new Promise(resolve => {
        finish = () => resolve({ spans: lines.map(line => {
          const at = line.indexOf('TOKEN='); return at < 0 ? [] : [[at + 6, at + 14]];
        }) });
      }));
      oldScan = mask.scan();
    } else await mask.scan();
    const oldAnswer = finish;
    await write(term, '\r\n');
    assert.equal(term.buffer.active.getLine(0).translateToString(true), ' '.repeat(30) + 'TOKEN=abcd1234');
    const current = [...mask.decos];
    const covered = x => current.some(d => !d.marker.isDisposed && d.marker.line === 0 && x >= d.options.x && x < d.options.x + d.options.width);
    assert.ok(Array.from({ length: 8 }, (_, i) => 36 + i).every(covered), 'LF reflow updates coverage synchronously');
    if (oldAnswer) {
      oldAnswer(); await oldScan;
      assert.deepEqual([...mask.decos], current, 'pre-reflow reply cannot restore stale cell ranges');
    }
  });
}

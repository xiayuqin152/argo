// background.js on the shipped events.js: what the sidebar shows between a
// subscription and its first list, and which lists it takes.
import test from 'node:test';
import assert from 'node:assert/strict';
import { pageEvents } from './events-harness.mjs';
import { withBackground, backgroundProfiles } from '../../js/background-model.js';

class Element {
  constructor(sel, attrs, children) { this.sel = sel; this.attrs = attrs || {}; this.children = children.flat().filter((x) => x != null); this.value = ''; this.textContent = ''; }
  get options() { return this.children; }
  replaceChildren(...children) { this.children = children; }
  setAttribute(key, value) { this.attrs[key] = value; }
}
function h(sel, attrs, ...children) {
  if (attrs instanceof Element || typeof attrs !== 'object' || attrs === null) { children.unshift(attrs); attrs = null; }
  return new Element(sel, attrs, children);
}
const find = (el, sel) => el?.sel === sel ? el : el?.children?.map((c) => find(c, sel)).find(Boolean);

function page() {
  const profiles = [
    { name: 'Native', engine: 'claude', available: true, command: 'claude' },
    { name: 'Wrapper', engine: 'claude', available: true, command: 'gemcc' },
  ];
  const ws = { id: 'one', roots: [{ path: '/repo', name: 'repo' }] };
  const app = { wsId: 'one', ws, profiles };
  const p = pageEvents([{ file: 'background.js', names: ['withBackgroundAgents', 'backgroundControls'] }], { globals: {
    api: { profiles: async () => profiles }, loadProfiles: async () => profiles, app, h, errorLine: (e) => e.message, cliLogo: (n) => h('logo', n),
    adoptTerminal() {}, defaultSize: () => ({ cols: 80, rows: 24 }), focusTerminal() {}, toast() {},
    withBackground, backgroundProfiles,
  } });
  const jobs = () => [...p.withBackgroundAgents(new Map(), ws).values()].flat().map((a) => a.background.id);
  const message = () => find(p.backgroundControls(), 'div.bg-message').textContent;
  return { ...p, ws, jobs, message };
}
const job = (id) => ({ id, cwd: '/repo/src', name: 'job ' + id, state: 'working' });

test('between subscribing and the first list the sidebar says it is reading, not that there are none', () => {
  const p = page();
  p.bus.emit('workspace');
  p.sock().up();
  assert.equal(p.subscribes().length, 1);
  assert.deepEqual(p.jobs(), []);
  assert.equal(p.message(), '正在读取后台会话…');
  p.frame('background', 'one', { profile: 'Native', sessions: [] });
  assert.equal(p.message(), '当前工作区没有后台会话');
});

test('a list the previous CLI subscription wrote before argo saw the new one is not shown as the new CLI', () => {
  const p = page();
  p.bus.emit('workspace');
  p.sock().up();
  const native = p.subOf('background', 'one');
  p.frame('background', 'one', { profile: 'Native', sessions: [job('n1')] });
  assert.deepEqual([...p.jobs()], ['n1']);
  const chooser = find(p.backgroundControls(), 'select');
  chooser.attrs.onchange({ target: { value: 'Wrapper' } });
  assert.deepEqual({ ...p.subscribes().at(-1) }, { type: 'subscribe', src: 'background', ws: 'one', sub: native + 1, profile: 'Wrapper' });
  // The same feed and workspace: only the sub of the Native subscription
  // tells its late list apart.
  p.frame('background', 'one', { profile: 'Native', sessions: [job('n2')] }, native);
  assert.deepEqual(p.jobs(), [], 'the old CLI list is not the new snapshot');
  assert.equal(p.message(), '正在读取后台会话…');
  p.frame('background', 'one', { profile: 'Wrapper', sessions: [], error: 'Wrapper agents --json 失败' });
  assert.match(p.message(), /Wrapper agents --json 失败/, 'the new CLI failure is shown');
  p.frame('background', 'one', { profile: 'Wrapper', sessions: [job('w1')] });
  assert.deepEqual([...p.jobs()], ['w1']);
});

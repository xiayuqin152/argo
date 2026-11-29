import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { planOf, planDone, currentStep, planHidden, chipText, chipLabel, stepMark } from '../../js/agentplan-model.js';

class Element {
  constructor({ visible = true, key = '', owner = null, rect = null } = {}) {
    this.offsetParent = visible ? {} : null;
    this.isConnected = true;
    this.dataset = key ? { planKey: key } : {};
    this.owner = owner;
    this.rect = rect || { left: 100, right: 180, top: 0, bottom: 36 };
    this.attrs = {};
    this.style = {};
    this.children = [];
  }
  closest(selector) { return selector === '.tab, .t-row' ? this.owner : null; }
  matches() { return false; }
  contains() { return false; }
  setAttribute(name, value) { this.attrs[name] = String(value); }
  getBoundingClientRect() { return this.rect; }
  replaceChildren(...children) { this.children = children; }
  focus() { this.focused = true; }
  remove() { this.isConnected = false; this.offsetParent = null; }
}

function fixture() {
  const source = fs.readFileSync(new URL('../../js/agentplan.js', import.meta.url), 'utf8');
  const start = source.indexOf('let pop = null;');
  const end = source.indexOf("document.addEventListener('pointerdown'", start);
  const code = source.slice(start, end).replaceAll('export function ', 'function ');
  const nodes = new Map();
  const document = {
    activeElement: null,
    querySelector(selector) { return nodes.get(selector.match(/data-plan-key="([^"]+)"/)[1]) || null; },
    body: { append(el) { document.pop = el; } },
  };
  const h = (_selector, props, ...children) => {
    const el = new Element({ rect: { width: 320, height: 200 } });
    Object.assign(el.dataset, props.dataset || {});
    if (props.role) el.attrs.role = props.role;
    el.replaceChildren(...children.flat().filter((x) => x != null));
    return el;
  };
  const sandbox = {
    document, window: { innerWidth: 800, innerHeight: 600 }, CSS: { escape: (s) => s }, h,
    planOf, planDone, currentStep, planHidden, chipText, chipLabel, stepMark,
    captureFocusTarget: () => null, restoreFocus() {}, setTimeout, clearTimeout,
  };
  vm.runInNewContext(code + '\nglobalThis.api = { openPlan, fill, close, state: () => ({ pop, open }) };', sandbox);
  const chip = (key, visible, owner) => {
    const el = new Element({ key, visible, owner });
    nodes.set(key, el);
    return el;
  };
  return { api: sandbox.api, document, nodes, chip, Element };
}

const plan = { items: [{ text: '继续实现', status: 'in_progress' }], done: 0, total: 1 };
const resolve = () => plan;

test('a hidden tab chip opens against its own visible tab and follows a re-render', () => {
  const f = fixture();
  const tab = new f.Element({ rect: { left: 120, right: 248, top: 0, bottom: 36 } });
  const row = new f.Element({ visible: false });
  f.chip('tab:lead', false, tab);
  f.chip('row:lead', false, row);
  f.chip('tab:other', true, new f.Element());
  assert.equal(f.api.openPlan(['tab:lead', 'row:lead'], resolve), true);
  assert.equal(f.api.state().open.key, 'tab:lead');
  assert.equal(f.api.state().open.anchor, tab);
  assert.equal(f.api.state().pop.attrs.role, 'dialog');
  assert.equal(tab.attrs['aria-expanded'], undefined);
  assert.equal(f.api.state().pop.style.left, '120px');
  assert.equal(f.api.state().pop.style.top, '40px');

  const nextTab = new f.Element({ rect: { left: 144, right: 272, top: 0, bottom: 36 } });
  f.chip('tab:lead', false, nextTab);
  f.api.fill();
  assert.equal(f.api.state().open.anchor, nextTab);
  assert.equal(f.api.state().pop.style.left, '144px');
  assert.equal(f.api.state().pop.isConnected, true);
  f.api.close();
});

test('a visible chip keeps priority over fallback owners', () => {
  const f = fixture();
  const tab = new f.Element();
  const rowChip = f.chip('row:lead', true, new f.Element());
  f.chip('tab:lead', false, tab);
  assert.equal(f.api.openPlan(['tab:lead', 'row:lead'], resolve), true);
  assert.equal(f.api.state().open.anchor, rowChip);
  assert.equal(f.api.state().open.key, 'row:lead');
  f.api.close();
});

test('no visible chip or owner still returns false without opening a popover', () => {
  const f = fixture();
  f.chip('tab:lead', false, new f.Element({ visible: false }));
  f.chip('row:lead', false, new f.Element({ visible: false }));
  assert.equal(f.api.openPlan(['tab:lead', 'row:lead'], resolve), false);
  assert.equal(f.api.state().pop, null);
});

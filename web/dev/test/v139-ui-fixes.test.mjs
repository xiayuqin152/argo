import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const readJS = (file) => fs.readFileSync(new URL(`../../js/${file}`, import.meta.url), 'utf8');

test('Spec #1: RichMarkdownEditor .rmd-menu binds capture-phase document Escape and Tab handling without leaking listeners', () => {
  const rmdSrc = readJS('rich-markdown.js');
  assert.match(rmdSrc, /if \(!this\.onMenuKeyDown && typeof document !== 'undefined' && typeof document\.addEventListener === 'function'\)/);
  assert.match(rmdSrc, /document\.addEventListener\('keydown', this\.onMenuKeyDown, true\);/);
  assert.match(rmdSrc, /closeMenu\(\) \{ clearTimeout\(this\.slashTimer\); this\.slashTimer = 0; const kd = this\.onMenuKeyDown;/);

  // Behavioral VM test for table-menu Tab cycling & Escape after Tab-out, plus slash-menu Tab dismissal:
  const classSrc = rmdSrc.slice(rmdSrc.indexOf('export class RichMarkdownEditor {')).replace('export class ', 'class ');
  const docKeydowns = [];
  let focusCalls = 0;
  let dialogRemoved = 0;
  const doc = {
    activeElement: null,
    getElementById: () => null,
    body: { append() {} },
    addEventListener: (t, fn, cap) => { if (t === 'keydown' && cap) docKeydowns.push(fn); },
    removeEventListener: (t, fn, cap) => { if (t === 'keydown' && cap) { const i = docKeydowns.indexOf(fn); if (i >= 0) docKeydowns.splice(i, 1); } },
  };
  const makeBtn = (label) => {
    const b = { label, attrs: {}, classList: { toggle() {} }, setAttribute(k, v) { this.attrs[k] = v; }, focus() { doc.activeElement = b; } };
    return b;
  };
  const ctx = vm.createContext({
    document: doc,
    innerWidth: 1200,
    innerHeight: 800,
    Math, String, clearTimeout, setTimeout,
    registerDialog: () => ({ isTop: () => true, remove: () => { dialogRemoved++; } }),
    menuOpen: () => false,
    h: (sel, _attrs, ...kids) => {
      if (sel === 'button') return makeBtn(kids[0]);
      const buttons = [];
      return {
        offsetHeight: 80,
        style: {},
        append(child) { if (child?.label) buttons.push(child); },
        querySelectorAll: () => buttons,
        contains: (x) => buttons.includes(x),
        remove() {},
      };
    },
  });
  const RichMarkdownEditor = vm.runInContext(`(${classSrc})`, ctx);
  const ed = Object.create(RichMarkdownEditor.prototype);
  ed.destroyed = false;
  ed.slashTimer = 0;
  ed.menu = null;
  ed.menuDialog = null;
  ed.onMenuKeyDown = null;
  ed.slash = null;
  ed.view = { isDestroyed: false, focus() { focusCalls++; } };

  // 1. Table menu: Tab cycles menuIndex and keeps focus inside menu; Escape from outside closes and restores view focus:
  ed.openMenu([{ label: '增加行', run() {} }, { label: '增加列', run() {} }], { left: 20, bottom: 40 }, false);
  assert.equal(docKeydowns.length, 1);
  assert.equal(ed.menuIndex, 0);
  let tabPrevented = false;
  docKeydowns[0]({ key: 'Tab', preventDefault() { tabPrevented = true; }, stopPropagation() {} });
  assert.equal(tabPrevented, true);
  assert.equal(ed.menuIndex, 1);
  doc.activeElement = { external: true };
  docKeydowns[0]({ key: 'Escape', preventDefault() {}, stopPropagation() {} });
  assert.equal(ed.menu, null);
  assert.equal(docKeydowns.length, 0);
  assert.equal(dialogRemoved, 1);
  assert.equal(focusCalls, 1);

  // 2. Slash menu: repeated openMenu() does not leak listeners, and Tab closes menu without preventDefault:
  ed.slash = { from: 1, to: 2 };
  ed.openMenu([{ label: '表格', run() {} }], { left: 20, bottom: 40 }, true);
  ed.openMenu([{ label: '表格', run() {} }], { left: 20, bottom: 40 }, true);
  assert.equal(docKeydowns.length, 1, 'no duplicate keydown listener on slash filtering');
  let slashTabPrevented = false;
  docKeydowns[0]({ key: 'Tab', preventDefault() { slashTabPrevented = true; }, stopPropagation() {} });
  assert.equal(slashTabPrevented, false);
  assert.equal(ed.menu, null);
  assert.equal(docKeydowns.length, 0);
});

test('Spec #2: terminals.js .usage-pop mounts in #overlays and uses capture-phase Escape + Tab focus trap', () => {
  const termSrc = readJS('terminals.js');
  assert.match(termSrc, /\(document\.getElementById\('overlays'\) \|\| document\.body\)\.append\(usagePop\);/);
  assert.match(termSrc, /if \(e\.key === 'Tab' && !e\.metaKey && !e\.ctrlKey && !e\.altKey\) \{[\s\S]*?\}, true\);/);
});

test('Spec #3: taskProgressDialog openCore and team progressCheckCell switch to inactive workspaces via open-in-workspace', () => {
  const tasksSrc = readJS('tasks.js');
  assert.match(tasksSrc, /const openCore = \(cell, w, ws, hostID = ws\?\.hostID \|\| activeHostID\(\)\) => \{/);
  assert.match(tasksSrc, /if \(stillFocused\(target\)\) return runInWorkspace\(\);\s*bus\.emit\('open-in-workspace'/);

  const teamSrc = readJS('team.js');
  assert.match(teamSrc, /if \(stillFocused\(target\)\) \{ openTaskProcess\(cell\.task\); return; \}\s*bus\.emit\('open-in-workspace'/);

  const sbSrc = readJS('sidebar.js');
  assert.match(sbSrc, /const offWs = bus\.on\('workspace', \(\) => ctl\?\.close\(null, \{ restoreFocus: false \}\)\);/);
});

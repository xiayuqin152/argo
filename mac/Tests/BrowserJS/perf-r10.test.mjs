import test from 'node:test';
import assert from 'node:assert/strict';
import { openPage, serve } from '../../../web/dev/browser-agent-page.mjs';

let server, page;

test.before(async () => {
  server = await serve({
    '/demo-perf': `<!doctype html><meta charset="utf-8"><title>demo-perf</title>
      <div id="host"></div>
      <button id="go">提交</button>
      <div id="alerts"></div>`,
    '/agent-perf': `<!doctype html><meta charset="utf-8"><title>agent-perf</title>
      <header id="hdr" style="position:fixed;top:0;left:0;visibility:visible !important">顶栏</header>
      <nav id="nav" style="position:sticky;top:0">导航</nav>
      <main id="main">
        <button id="only-btn">唯一提交</button>
        <ul id="list">${Array.from({ length: 40 }, (_, i) => `<li><a href="#${i}">条目 ${i}</a></li>`).join('')}</ul>
      </main>
      <button id="open-dlg">打开弹窗</button>
      <dialog id="dlg">
        <h2>大量按钮</h2>
        ${Array.from({ length: 20 }, (_, i) => `<button id="db-${i}">操作 ${i}</button>`).join('')}
      </dialog>
      <script>
        document.getElementById('open-dlg').onclick = () => document.getElementById('dlg').showModal();
      </script>`,
  });
  page = await openPage();
});

test.after(async () => {
  await page?.close();
  await server?.close();
});

test('mac-r10-05: loom-demo avoids querySelectorAll("*") and regex splits on non-form DOM churn while tracking sensitive fields', async () => {
  await page.goto(server.origin + '/demo-perf');
  await page.snapshot();

  const stats = await page.frames.world(`await (async () => {
    let starScans = 0, regexSplits = 0;
    const origElQSA = Element.prototype.querySelectorAll;
    const origDocQSA = Document.prototype.querySelectorAll;
    const origSplit = String.prototype.split;
    Element.prototype.querySelectorAll = function(sel) {
      if (sel === '*') starScans++;
      return origElQSA.call(this, sel);
    };
    Document.prototype.querySelectorAll = function(sel) {
      if (sel === '*') starScans++;
      return origDocQSA.call(this, sel);
    };
    String.prototype.split = function(sep, limit) {
      if (sep instanceof RegExp) regexSplits++;
      return origSplit.call(this, sep, limit);
    };
    try {
      const host = document.getElementById('host');
      const frag = document.createDocumentFragment();
      for (let i = 0; i < 1000; i++) {
        const d = document.createElement('div');
        const s = document.createElement('span');
        s.textContent = 'row ' + i;
        d.append(s);
        frag.append(d);
      }
      host.append(frag);
      await new Promise(r => setTimeout(r, 30));
      const churnStarScans = starScans;
      const churnRegexSplits = regexSplits;

      const pw = document.createElement('input');
      pw.type = 'password';
      const otp = document.createElement('input');
      otp.setAttribute('autocomplete', 'one-time-code');
      const cc = document.createElement('input');
      cc.setAttribute('autocomplete', 'billing cc-number');
      const mutated = document.createElement('input');
      mutated.type = 'password';
      host.append(pw, otp, cc, mutated);
      await new Promise(r => setTimeout(r, 30));
      mutated.type = 'text';
      otp.setAttribute('autocomplete', 'off');
      await new Promise(r => setTimeout(r, 30));

      return {
        churnStarScans,
        churnRegexSplits,
        pw: __loomDemo.secret(pw),
        otp: __loomDemo.secret(otp),
        cc: __loomDemo.secret(cc),
        mutated: __loomDemo.secret(mutated),
      };
    } finally {
      Element.prototype.querySelectorAll = origElQSA;
      Document.prototype.querySelectorAll = origDocQSA;
      String.prototype.split = origSplit;
    }
  })()`);

  assert.equal(stats.churnStarScans, 0, 'non-form DOM churn must trigger zero querySelectorAll("*") calls');
  assert.equal(stats.churnRegexSplits, 0, 'non-form DOM churn must trigger zero regex splits');
  assert.equal(stats.pw, 'password');
  assert.equal(stats.otp, 'otp');
  assert.equal(stats.cc, 'cc_number');
  assert.equal(stats.mutated, 'password');
});

test('mac-r10-05: loom-demo coalesces burst landmarks() calls during recording', async () => {
  await page.goto(server.origin + '/demo-perf');
  await page.snapshot();

  const result = await page.frames.world(`await (async () => {
    const sent = [];
    const origWebkit = globalThis.webkit;
    globalThis.webkit = { messageHandlers: { loomDemo: { postMessage: m => sent.push(m) } } };
    let rectCalls = 0;
    const origGetClientRects = Element.prototype.getClientRects;
    Element.prototype.getClientRects = function() {
      if (this.getAttribute && this.getAttribute('role') === 'status') rectCalls++;
      return origGetClientRects.call(this);
    };
    try {
      __loomDemo.start('s-perf');
      const status = document.createElement('div');
      status.setAttribute('role', 'status');
      status.textContent = '初始状态';
      document.getElementById('alerts').append(status);
      await new Promise(r => setTimeout(r, 40));
      const beforeBurst = rectCalls;
      for (let i = 0; i < 20; i++) {
        const d = document.createElement('span');
        d.textContent = String(i);
        document.getElementById('host').append(d);
        await Promise.resolve();
      }
      await new Promise(r => setTimeout(r, 40));
      const burstRectCalls = rectCalls - beforeBurst;
      __loomDemo.stop();
      return { burstRectCalls, sentCount: sent.length };
    } finally {
      __loomDemo.stop();
      Element.prototype.getClientRects = origGetClientRects;
      globalThis.webkit = origWebkit;
    }
  })()`);

  assert.ok(result.burstRectCalls <= 3, `expected coalesced getClientRects calls <= 3, got ${result.burstRectCalls}`);
});

test('mac-r10-06: snapshot reuses _ariaRef names, hideFixed batches reads/writes, diffLines & dialogInfo match', async () => {
  await page.goto(server.origin + '/agent-perf');
  const first = await page.snapshot();
  assert.ok(first.text.length > 100);

  const snapStats = await page.frames.world(`(() => {
    const links = Array.from(document.querySelectorAll('#list a'));
    const allHaveAriaRef = links.length === 40 && links.every(a => a._ariaRef && a._ariaRef.name.startsWith('条目 '));
    return { allHaveAriaRef };
  })()`);
  assert.equal(snapStats.allHaveAriaRef, true);

  // Verify hideFixed performs all getComputedStyle reads before any setProperty writes,
  // and restoreFixed restores original inline visibility + !important priority.
  const fixedRes = await page.frames.world(`(() => {
    const hdr = document.getElementById('hdr');
    const nav = document.getElementById('nav');
    const events = [];
    const origGCS = globalThis.getComputedStyle;
    const origSetProp = CSSStyleDeclaration.prototype.setProperty;
    globalThis.getComputedStyle = function(...args) {
      events.push('read');
      return origGCS.apply(this, args);
    };
    CSSStyleDeclaration.prototype.setProperty = function(prop, ...rest) {
      if (prop === 'visibility') events.push('write');
      return origSetProp.call(this, prop, ...rest);
    };
    let n, duringHdr, duringNav, restored;
    try {
      n = __loomAgent.hideFixed();
      duringHdr = hdr.style.getPropertyValue('visibility');
      duringNav = nav.style.getPropertyValue('visibility');
      restored = __loomAgent.restoreFixed();
    } finally {
      globalThis.getComputedStyle = origGCS;
      CSSStyleDeclaration.prototype.setProperty = origSetProp;
    }
    const firstWrite = events.indexOf('write');
    const lastRead = events.lastIndexOf('read');
    return {
      n,
      duringHdr,
      duringNav,
      restored,
      readsBeforeWrites: firstWrite === -1 || lastRead < firstWrite,
      afterHdrVal: hdr.style.getPropertyValue('visibility'),
      afterHdrPrio: hdr.style.getPropertyPriority('visibility'),
      afterNavVal: nav.style.getPropertyValue('visibility'),
    };
  })()`);
  assert.equal(fixedRes.n, 2);
  assert.equal(fixedRes.readsBeforeWrites, true, 'hideFixed must finish all getComputedStyle reads before writing styles');
  assert.equal(fixedRes.duringHdr, 'hidden');
  assert.equal(fixedRes.duringNav, 'hidden');
  assert.equal(fixedRes.restored, 2);
  assert.equal(fixedRes.afterHdrVal, 'visible');
  assert.equal(fixedRes.afterHdrPrio, 'important');
  assert.equal(fixedRes.afterNavVal, '');

  // Verify diffLines via snapshot({ diff: true }) after edits at start, middle, and end.
  await page.snapshot();
  await page.evaluate(`(() => {
    const ul = document.getElementById('list');
    ul.children[0].remove();
    ul.children[19].querySelector('a').textContent = '已改条目';
    const li = document.createElement('li');
    li.innerHTML = '<a href="#new">新增条目</a>';
    ul.append(li);
  })()`);
  const diffSnap = await page.snapshot({ diff: true });
  assert.match(diffSnap.text, /^- .*条目 0/m);
  assert.match(diffSnap.text, /^\+ .*已改条目/m);
  assert.match(diffSnap.text, /^\+ .*新增条目/m);

  // Verify dialogInfo collects at most 4 named buttons from a 20-button dialog.
  const effRes = await page.frames.world(`(() => {
    const token = __loomAgent.feedbackStart('');
    document.getElementById('open-dlg').click();
    const res = __loomAgent.effectsFinish(token, '');
    __loomAgent.feedbackFinish(token);
    return res;
  })()`);
  assert.equal(effRes.dialogs?.opened?.length, 1);
  assert.equal(effRes.dialogs.opened[0].buttons?.length, 4);
  assert.deepEqual(effRes.dialogs.opened[0].buttons.map(b => b.name), ['操作 0', '操作 1', '操作 2', '操作 3']);
});

test('mac-r10-fix4: loom-demo discovers shadowRoot on descendants of dynamically inserted wrappers for metadata and recording', async () => {
  await page.goto(server.origin + '/demo-perf');
  await page.snapshot();

  const res = await page.frames.world(`await (async () => {
    const sent = [];
    const origWebkit = globalThis.webkit;
    globalThis.webkit = { messageHandlers: { loomDemo: { postMessage: m => sent.push(m) } } };
    const shadowListeners = [];
    const origAdd = ShadowRoot.prototype.addEventListener;
    ShadowRoot.prototype.addEventListener = function(name, fn, opts) {
      shadowListeners.push({ root: this, name });
      return origAdd.call(this, name, fn, opts);
    };
    try {
      const host = document.getElementById('host');

      // 1. Metadata observer: wrapper <div> containing custom element with open shadowRoot
      // holding a password input AND a nested shadowRoot holding another password input.
      const modal = document.createElement('div');
      modal.className = 'modal';
      const login = document.createElement('my-login');
      const sr = login.attachShadow({ mode: 'open' });
      const pw = document.createElement('input');
      pw.type = 'password';
      const innerWrap = document.createElement('section');
      const innerHost = document.createElement('my-inner');
      const innerSR = innerHost.attachShadow({ mode: 'open' });
      const innerPw = document.createElement('input');
      innerPw.type = 'password';
      innerSR.append(innerPw);
      innerWrap.append(innerHost);
      sr.append(pw, innerWrap);
      modal.append(login);
      host.append(modal);

      await new Promise(r => setTimeout(r, 30));
      // Simulate "show password" toggle after mount; metadata must have remembered both inputs.
      pw.type = 'text';
      innerPw.type = 'text';
      await new Promise(r => setTimeout(r, 30));

      // 2. Demo recorder: start recording, then dynamically insert wrapper containing a shadowRoot with <select>.
      __loomDemo.start('s-shadow');
      const pickerWrap = document.createElement('div');
      const picker = document.createElement('my-picker');
      const pickerSR = picker.attachShadow({ mode: 'open' });
      const sel = document.createElement('select');
      const opt1 = document.createElement('option');
      opt1.value = 'a';
      opt1.textContent = 'A';
      const opt2 = document.createElement('option');
      opt2.value = 'b';
      opt2.textContent = 'B';
      sel.append(opt1, opt2);
      const pw2 = document.createElement('input');
      pw2.type = 'password';
      pickerSR.append(sel, pw2);
      pickerWrap.append(picker);
      host.append(pickerWrap);

      await new Promise(r => setTimeout(r, 30));
      pw2.type = 'text';
      await new Promise(r => setTimeout(r, 30));

      const pickerHasChangeListener = shadowListeners.some(x => x.root === pickerSR && x.name === 'change');
      const loginHasChangeListener = shadowListeners.some(x => x.root === sr && x.name === 'change');
      const innerHasChangeListener = shadowListeners.some(x => x.root === innerSR && x.name === 'change');

      __loomDemo.stop();
      return {
        pwSecret: __loomDemo.secret(pw),
        innerPwSecret: __loomDemo.secret(innerPw),
        pw2Secret: __loomDemo.secret(pw2),
        pickerHasChangeListener,
        loginHasChangeListener,
        innerHasChangeListener,
      };
    } finally {
      __loomDemo.stop();
      ShadowRoot.prototype.addEventListener = origAdd;
      globalThis.webkit = origWebkit;
    }
  })()`);

  assert.equal(res.pwSecret, 'password', 'descendant shadowRoot password input must stay classified after type -> text');
  assert.equal(res.innerPwSecret, 'password', 'nested descendant shadowRoot password input must stay classified after type -> text');
  assert.equal(res.pw2Secret, 'password', 'recorder dynamically inserted descendant shadowRoot password must stay classified');
  assert.equal(res.pickerHasChangeListener, true, 'recorder must attach change listener to dynamically inserted descendant shadowRoot');
  assert.equal(res.loginHasChangeListener, true, 'recorder must attach change listener to pre-existing shadowRoot');
  assert.equal(res.innerHasChangeListener, true, 'recorder must attach change listener to nested shadowRoot');
});


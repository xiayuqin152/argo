// Browser Agent frame and drag scenarios (api.md v1.42), shared by
// web/dev/test/browser-agent-{frames,drag}.test.mjs (raw CDP) and
// mac/Tests/BrowserJS/run.mjs (Playwright CDPSession). env holds page (a
// browser-agent-page.mjs page on browser-fixtures.mjs testPages), A and B
// (the two origins) and openPage(opts) for a second page; it is filled in
// before the first case runs.
import assert from 'node:assert/strict';

export const refOf = (text, re) => { const m = re.exec(text); assert.ok(m, `${re} not in\n${text}`); return m[1]; };

function helpers(env) {
  const until = async (fn, what, timeout = 3000) => {
    const start = Date.now();
    for (;;) {
      const v = await fn();
      if (v) return v;
      if (Date.now() - start > timeout) throw new Error('等待超时：' + what + ' ' + JSON.stringify(await env.page.evaluate('window.events')));
      await new Promise((r) => setTimeout(r, 30));
    }
  };
  return {
    until,
    events: () => env.page.evaluate('window.events.splice(0)'),
    eventsInclude: (want) => until(async () => { const e = await env.page.evaluate('window.events.slice()'); return e.some((x) => (want instanceof RegExp ? want.test(x) : x === want)) && e; }, String(want)),
  };
}

// [name, fn] pairs, run in order on one page.
export function frameCases(env) {
  const { until, events, eventsInclude } = helpers(env);
  const cases = [];
  const test = (name, fn) => cases.push([name, () => fn(env)]);
  let snap;

  test('snapshot inlines same-origin, cross-origin and nested frames under their iframe lines', async ({ page, A, B }) => {
    await page.goto(A.origin + '/');
    await page.frames.waitFrames(3);
    snap = (await page.snapshot()).text;
    const esc = (s) => s.replace(/[.*+?^${}()|[\]\\/]/g, '\\$&');
    // body is "generic [active]" at each level; children are indented below
    // the iframe line that holds them.
    assert.match(snap, /^ {2}- button "顶层按钮" \[ref=e\d+\]$/m);
    assert.match(snap, new RegExp(`^ {2}- iframe "同源" \\[ref=e\\d+\\] \\[frame f\\d+ ${esc(A.origin)}/same\\]:\n {4}- generic \\[active\\] \\[ref=f\\d+e\\d+\\]:\n {6}- paragraph \\[ref=f\\d+e\\d+\\]: 同源内容$`, 'm'));
    // cross-origin frame two levels down, and a frame inside it
    assert.match(snap, new RegExp(`^ {6}- iframe "登录" \\[ref=f\\d+e\\d+\\] \\[frame f\\d+ ${esc(B.origin)}/login\\]:$`, 'm'));
    assert.match(snap, /^ {10}- button "跨源登录按钮" \[ref=f\d+e\d+\]$/m);
    assert.match(snap, new RegExp(`^ {10}- iframe "深层" \\[ref=f\\d+e\\d+\\] \\[frame f\\d+ ${esc(A.origin)}/deep\\]:\n {12}- button "最深按钮" \\[ref=f\\d+e\\d+\\]$`, 'm'));
    // document.write frame: no frame script, read through its parent (its URL
    // is the writer's, per document.open)
    assert.match(snap, new RegExp(`^ {2}- iframe "空白编辑器" \\[ref=e\\d+\\] \\[frame f\\d+ ${esc(A.origin)}/\\]:\n {4}- button "本地按钮" \\[ref=f\\d+e\\d+\\]$`, 'm'));
    // each frame has its own prefix
    const prefixes = new Set([...snap.matchAll(/\[ref=(f\d+)e\d+\]/g)].map((m) => m[1]));
    assert.equal(prefixes.size, 4, snap);
  });

  test('find searches every frame by default; --frame limits it to one', async ({ page }) => {
    const all = await page.find({ role: 'button' });
    assert.deepEqual(all.matches.map((m) => m.name), ['顶层按钮', '本地按钮', '跨源登录按钮', '附件', '最深按钮']);
    const go = all.matches[2];
    assert.equal(go.ref, refOf(snap, /button "跨源登录按钮" \[ref=(f\d+e\d+)\]/));
    const frame = /^f\d+/.exec(go.ref)[0];
    const only = await page.find({ role: 'button', frame });
    assert.deepEqual(only.matches.map((m) => m.name), ['跨源登录按钮', '附件']);
    assert.equal(only.total, 2);
    await assert.rejects(page.find({ role: 'button', frame: 'f999' }), /没有 frame f999/);
    await assert.rejects(page.find({ role: 'button', frame: 'x' }), /--frame 应为 f2/);
  });

  test('click, hover, fill, select, press and scroll inside a cross-origin frame are trusted', async ({ page }) => {
    await events();
    const go = refOf(snap, /button "跨源登录按钮" \[ref=(f\d+e\d+)\]/);
    await page.click(await page.frames.actionPoint(go, 'hover'));
    await eventsInclude('hover go');
    await page.click(await page.frames.actionPoint(go, 'click'));
    await eventsInclude('click go true');

    const user = refOf(snap, /textbox "账号" \[ref=(f\d+e\d+)\]/);
    assert.equal((await page.frames.actionPoint(user, 'fill')).ok, true);
    const prep = await page.call(user, 'fillPrepare', '张三');
    assert.equal(prep.mode, 'needsinput');
    await page.insertText('张三');
    assert.deepEqual(await page.call(user, 'fillVerify', '张三', prep.before), { value: '张三', method: 'native' });
    await eventsInclude('input 张三 true');

    const city = refOf(snap, /combobox "城市" \[ref=(f\d+e\d+)\]/);
    assert.deepEqual(await page.call(city, 'select', ['上海']), ['sh']);
    await eventsInclude('change sh');

    assert.equal(await page.call(go, 'focus'), true);
    await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13 });
    await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13 });
    await eventsInclude('key Enter');

    const s = await page.call(go, 'scrollBy', 0, 120);
    assert.equal(s.scroller, 'document');
    assert.ok(s.y > 0, JSON.stringify(s));

    const deep = refOf(snap, /button "最深按钮" \[ref=(f\d+e\d+)\]/);
    await page.click(await page.frames.actionPoint(deep, 'click'));
    await eventsInclude('click deep true');

    const local = refOf(snap, /button "本地按钮" \[ref=(f\d+e\d+)\]/);
    await page.click(await page.frames.actionPoint(local, 'click'));
    await eventsInclude('click local true');
  });

  test('upload: the file input inside a cross-origin frame opens its chooser', async ({ page }) => {
    const file = refOf(snap, /button "附件" \[ref=(f\d+e\d+)\]/);
    await page.send('Page.setInterceptFileChooserDialog', { enabled: true });
    const opened = new Promise((r) => page.on('Page.fileChooserOpened', r));
    assert.deepEqual(await page.call(file, 'chooseFile', 1), { method: 'input', multiple: false });
    const ev = await opened;
    const login = [...page.frames.docs.values()].find((d) => d.alive && d.url.endsWith('/login'));
    assert.equal(ev.frameId, login.frameId);
    await page.send('Page.setInterceptFileChooserDialog', { enabled: false });
  });

  test('pick through two frame levels: rect in page pixels, frame URL and a usable ref', async ({ page, A }) => {
    const deep = refOf(snap, /button "最深按钮" \[ref=(f\d+e\d+)\]/);
    const p = await page.frames.actionPoint(deep, 'hover');
    const info = await page.pickInfo(p.x, p.y);
    assert.equal(info.tag, 'button');
    assert.equal(info.name, '最深按钮');
    assert.equal(info.frameURL, A.origin + '/deep');
    assert.equal(info.url, A.origin + '/');
    assert.equal(info.ref, deep, 'the same element keeps its ref');
    assert.ok(Math.abs(info.rect.x + info.rect.width / 2 - p.x) < 1 && Math.abs(info.rect.y + info.rect.height / 2 - p.y) < 1, JSON.stringify([info.rect, p]));
    const at = await page.pickAt(p.x, p.y);
    assert.match(at.label, /^button#deep /);
  });

  test('a ref in a reloaded frame fails explicitly and clicks nothing; a removed frame says so', async ({ page }) => {
    const go = refOf(snap, /button "跨源登录按钮" \[ref=(f\d+e\d+)\]/);
    const before = page.frames.docs.size;
    await page.evaluate(`document.getElementById('same').contentDocument.getElementById('cross').src += '?again'`);
    await until(() => page.frames.docs.size > before + 1, '重新加载的 frame 上报');
    await events();
    await assert.rejects(page.actionable(go, 'click'), new RegExp(`^Error: @${go} 所在的 iframe 已重新加载，请重新 snapshot$`));
    await assert.rejects(page.call(go, 'focus'), /所在的 iframe 已重新加载/);
    assert.deepEqual(await events(), []);
    // a fresh snapshot names the new document differently
    const again = (await page.snapshot()).text;
    const go2 = refOf(again, /button "跨源登录按钮" \[ref=(f\d+e\d+)\]/);
    assert.notEqual(/^f\d+/.exec(go2)[0], /^f\d+/.exec(go)[0]);

    const local = refOf(snap, /button "本地按钮" \[ref=(f\d+e\d+)\]/);
    await page.evaluate(`document.getElementById('blank').src = 'about:blank'`);
    await until(async () => (await page.evaluate(`!document.getElementById('blank').contentDocument.querySelector('button')`)), 'blank 重新加载');
    await assert.rejects(page.actionable(local, 'click'), new RegExp(`@${local} 所在的 iframe 已重新加载，请重新 snapshot`));

    await page.evaluate(`document.getElementById('same').contentDocument.getElementById('cross').remove()`);
    await assert.rejects(page.actionable(go2, 'click'), new RegExp(`@${go2} 所在的 iframe 已移除，请重新 snapshot`));
  });

  test('coordinates: scrolled page, scale(0.5) frame with border and padding, scrolled frame, scale(2) frame inside', async ({ page, A }) => {
    await page.goto(A.origin + '/coords');
    await page.frames.waitFrames(2);
    const s = (await page.snapshot()).text;
    const t = refOf(s, /button "缩放目标" \[ref=(f\d+e\d+)\]/);
    const n = refOf(s, /button "嵌套" \[ref=(f\d+e\d+)\]/);
    const p = await page.frames.actionPoint(t, 'click');
    assert.equal(p.ok, true, JSON.stringify(p));
    assert.ok(await page.evaluate('scrollY') > 0, 'the page scrolled to the frame');
    await page.click(p);
    // offset inside the 120×40 button: its center
    const e1 = await eventsInclude('click t true 60,20').catch(async () => assert.fail(JSON.stringify(await page.evaluate('window.events'))));
    assert.ok(e1);
    // the rect is in main viewport pixels: half size
    assert.deepEqual([Math.round(p.rect.width), Math.round(p.rect.height)], [60, 20]);
    const q = await page.frames.actionPoint(n, 'click');
    assert.equal(q.ok, true, JSON.stringify(q));
    await page.click(q);
    await eventsInclude('click n true 30,10');
    assert.deepEqual([Math.round(q.rect.width), Math.round(q.rect.height)], [60, 20], 'scale(0.5) × scale(2)');
  });

  test('a frame taller than the viewport scrolls the page to the element; a covered frame point is refused', async ({ page, A }) => {
    await page.goto(A.origin + '/tall');
    await page.frames.waitFrames(1);
    const s = (await page.snapshot()).text;
    const low = refOf(s, /button "底部按钮" \[ref=(f\d+e\d+)\]/);
    const head = refOf(s, /button "顶部按钮" \[ref=(f\d+e\d+)\]/);
    const p = await page.frames.actionPoint(low, 'click');
    assert.equal(p.ok, true, JSON.stringify(p));
    assert.ok(p.y > 0 && p.y < 700 && await page.evaluate('scrollY') > 1000, JSON.stringify(p));
    await page.click(p);
    await eventsInclude('click low true');
    await page.evaluate('scrollTo(0, 0)');
    const covered = await page.frames.actionPoint(head, 'click', 300);
    assert.equal(covered.ok, false);
    assert.equal(covered.reason, 'covered');
    assert.match(covered.detail, /<div id="cover"/);
    // hover needs the hit target too; fill/select/press do not
    assert.equal((await page.frames.actionPoint(head, 'press', 300)).ok, true);
  });

  test('a cross-origin frame without a frame script and a sandboxed one are reported, not skipped', async ({ A, B, openPage }) => {
    const other = await openPage({ width: 800, height: 600, frameOptions: { accept: (m) => !m.url.endsWith('/deep') } });
    try {
      await other.goto(B.origin + '/login');
      await new Promise((r) => setTimeout(r, 300));
      const text = (await other.snapshot()).text;
      assert.match(text, /- iframe "深层" \[ref=e\d+\] \[frame 不可访问：跨源 frame 的脚本未就绪\]$/m);
      assert.doesNotMatch(text, /最深按钮/);
      await other.evaluate(`document.body.insertAdjacentHTML('beforeend', '<iframe title="沙箱" sandbox src="${A.origin}/deep"></iframe>')`);
      await new Promise((r) => setTimeout(r, 300));
      const lines = await other.agent('frameLines', { remote: [] }, {});
      const sandboxed = lines.frames.find((f) => lines.lines[f.line].includes('"沙箱"'));
      assert.deepEqual([sandboxed.kind, sandboxed.noScripts], ['blocked', true]);
    } finally {
      await other.close();
    }
  });

  return cases;
}

export function dragCases(env) {
  const { eventsInclude } = helpers(env);
  const cases = [];
  const test = (name, fn) => cases.push([name, () => fn(env)]);
  async function open(path, frames = 0) {
    await env.page.goto(env.A.origin + path);
    if (frames) await env.page.frames.waitFrames(frames);
    return (await env.page.snapshot()).text;
  }

  test('dnd-kit style pointer drag into another zone (drag @eA @eB)', async ({ page }) => {
    const s = await open('/dnd-kit');
    const a = refOf(s, /button "任务甲" \[ref=(e\d+)\]/);
    const done = refOf(s, /region "已完成" \[ref=(e\d+)\]/);
    const r = await page.frames.drag(a, { to: done });
    assert.equal(r.method, 'pointer');
    await eventsInclude('activate a');
    await eventsInclude('drop a done true');
  });

  test('react-beautiful-dnd style mouse list reorders (drag --by)', async ({ page }) => {
    const s = await open('/mouse-list');
    const one = refOf(s, /listitem \[ref=(e\d+)\]: 一/);
    const r = await page.frames.drag(one, { by: [0, 100] });
    assert.equal(r.method, 'pointer');
    assert.ok(Math.abs(r.to.y - r.from.y - 100) < 0.01);
    await eventsInclude('order 二三一');
  });

  test('HTML5 DnD: script events carry the DataTransfer, drop lands at --offset', async ({ page }) => {
    const s = await open('/html5');
    const card = refOf(s, /button "卡片一" \[ref=(e\d+)\]/);
    const bin = refOf(s, /region "回收站" \[ref=(e\d+)\]/);
    // before the drop moves the card into the bin (the bin then moves up)
    const bb = JSON.parse(await page.evaluate(`JSON.stringify(document.getElementById('bin').getBoundingClientRect())`));
    const r = await page.frames.drag(card, { to: bin, offset: [30, 40] });
    assert.equal(r.method, 'html5-synthetic');
    assert.deepEqual([r.started, r.accepted, r.dropped], [true, true, true]);
    assert.match(r.target, /region "回收站"/);
    assert.match(r.note, /isTrusted 为 false/);
    await eventsInclude('dragstart src1 false');
    await eventsInclude('dragenter bin');
    await eventsInclude(`drop src1 at ${Math.round(bb.left + 30)},${Math.round(bb.top + 40)}`);
    // a constructed DataTransfer cannot carry dropEffect (said in the note)
    await eventsInclude('dragend src1 none');
    // a zone that does not accept: no drop, dropEffect none
    const card2 = refOf(s, /button "卡片二" \[ref=(e\d+)\]/);
    const nodrop = refOf(s, /region "不接收" \[ref=(e\d+)\]/);
    const n = await page.frames.drag(card2, { to: nodrop });
    assert.deepEqual([n.accepted, n.dropped], [false, false]);
    await eventsInclude('dragend src2 none');
  });

  test('a list that turns draggable on at mousedown: the trusted dragstart is cancelled and script DnD finishes', async ({ page }) => {
    const s = await open('/sortable');
    const one = refOf(s, /listitem \[ref=(e\d+)\]: 一/);
    const three = refOf(s, /listitem \[ref=(e\d+)\]: 三/);
    const r = await page.frames.drag(one, { to: three, offset: [10, 35] });
    assert.equal(r.method, 'html5-synthetic');
    assert.equal(r.switched, true);
    const ev = await eventsInclude(/^drop /);
    assert.ok(ev.includes('dragstart 一 false'), JSON.stringify(ev));
    assert.ok(!ev.includes('dragstart 一 true'), 'the native drag never reached the page');
    assert.ok(ev.includes('drop 二三一'), JSON.stringify(ev));
  });

  test('sliders: a pointer thumb and a native range input', async ({ page }) => {
    const s = await open('/slider');
    const thumb = refOf(s, /slider "音量" \[ref=(e\d+)\]/);
    await page.frames.drag(thumb, { by: [150, 0] });
    await eventsInclude('volume 50');
    const range = refOf(s, /slider "亮度" \[ref=(e\d+)\]/);
    // from the center (50) by a quarter of the width
    await page.frames.drag(range, { by: [75, 0] });
    const ev = await eventsInclude(/^range /);
    const v = Number(ev.filter((x) => x.startsWith('range ')).pop().slice(6));
    assert.ok(v >= 73 && v <= 77, `range ${v}`);
  });

  test('inside a scaled cross-origin frame: pointer slider and HTML5 DnD; HTML5 across frames is refused', async ({ page }) => {
    const s = await open('/drag-frames', 2);
    const thumb = refOf(s, /slider "音量" \[ref=(f\d+e\d+)\]/);
    // 150 page pixels in a scale(0.8) frame is 187.5 frame pixels: 62%
    await page.frames.drag(thumb, { by: [150, 0] });
    await eventsInclude('volume 63');
    const card = refOf(s, /button "卡片一" \[ref=(f\d+e\d+)\]/);
    const bin = refOf(s, /region "回收站" \[ref=(f\d+e\d+)\]/);
    const r = await page.frames.drag(card, { to: bin });
    assert.deepEqual([r.method, r.dropped], ['html5-synthetic', true]);
    await eventsInclude(/^drop src1 at /);
    const outside = refOf(s, /region "框外" \[ref=(e\d+)\]/);
    const card2 = refOf(s, /button "卡片二" \[ref=(f\d+e\d+)\]/);
    await assert.rejects(page.frames.drag(card2, { to: outside }), /不在同一个 frame 文档里/);
  });

  test('end points are checked: a hidden target, a point off the page, a covered source', async ({ page }) => {
    const s = await open('/dnd-kit');
    const a = refOf(s, /button "任务甲" \[ref=(e\d+)\]/);
    const done = refOf(s, /region "已完成" \[ref=(e\d+)\]/);
    await page.evaluate(`document.getElementById('done').style.visibility = 'hidden'`);
    await assert.rejects(page.frames.drag(a, { to: done, timeout: 300 }), /drop .*not_visible/);
    await assert.rejects(page.frames.drag(a, { by: [5000, 0] }), /不在页面可见区域内/);
    await page.evaluate(`document.body.insertAdjacentHTML('beforeend', '<div id="mask" style="position:fixed;inset:0;background:rgba(0,0,0,.2)"></div>')`);
    await assert.rejects(page.frames.drag(a, { by: [0, 50], timeout: 300 }), /drag .*covered/);
    assert.deepEqual(await page.evaluate('window.events'), [], 'nothing was dragged');
  });

  return cases;
}

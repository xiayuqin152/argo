import { redactURL as redactDemoURL } from './browser-demo-model.mjs';
// The Mac's frame orchestration (BrowserAutomation + LoomKit BrowserFrameMap,
// api.md v1.42) over the Chrome DevTools Protocol, for the Chromium tests of
// mac/Resources/browser. WebKit pieces and their stand-ins here:
//   WKUserScript(loom-frame.js, forMainFrameOnly: false, agent world)
//     -> Page.addScriptToEvaluateOnNewDocument({worldName: 'loom-agent'})
//   "loomFrame" WKScriptMessageHandler + message.frameInfo
//     -> Runtime.addBinding + bindingCalled (context id -> frame id)
//   callAsyncJavaScript(in: frameInfo, contentWorld: agentWorld)
//     -> Runtime.evaluate in that frame's 'loom-agent' context
// WebKit does not run user scripts in a frame's initial empty document, so
// beacons from about:blank are ignored: such frames stay "local" to their
// parent's instance, as on the Mac. Chromium must run without site isolation
// (FRAME_FLAGS) so every frame is in this one CDP session.
export const FRAME_FLAGS = ['--disable-site-isolation-trials', '--disable-features=IsolateOrigins,site-per-process'];

const WORLD = 'loom-agent';
const BINDING = '__loomFrameBinding';
const SHIM = `if (!globalThis.webkit) globalThis.webkit = { messageHandlers: { loomFrame: { postMessage: (m) => globalThis.${BINDING}(JSON.stringify(m)) } } };\n`;
const MAX_FRAMES = 64;
const MAX_DEPTH = 12;
// Actions whose point must reach the element through every parent frame.
const HIT = new Set(['click', 'hover', 'upload', 'drag']);

function fail(code, message, extra = {}) {
  const e = new Error(message);
  Object.assign(e, { code }, extra);
  return e;
}

// child -> parent viewport: p' = o + p * k
const IDENTITY = { ox: 0, oy: 0, kx: 1, ky: 1 };
const apply = (m, p) => ({ x: m.ox + p.x * m.kx, y: m.oy + p.y * m.ky });
const applyRect = (m, r) => ({ x: m.ox + r.x * m.kx, y: m.oy + r.y * m.ky, width: r.width * m.kx, height: r.height * m.ky });
const invertRect = (m, r) => ({ x: (r.x - m.ox) / m.kx, y: (r.y - m.oy) / m.ky, width: r.width / m.kx, height: r.height / m.ky });
// outer ∘ inner: inner maps child -> middle, outer middle -> top.
const then = (outer, inner) => ({ ox: outer.ox + inner.ox * outer.kx, oy: outer.oy + inner.oy * outer.ky, kx: outer.kx * inner.kx, ky: outer.ky * inner.ky });
function intersect(a, b) {
  const x = Math.max(a.x, b.x), y = Math.max(a.y, b.y);
  return { x, y, width: Math.max(0, Math.min(a.x + a.width, b.x + b.width) - x), height: Math.max(0, Math.min(a.y + a.height, b.y + b.height) - y) };
}

// "[frame f2 https://sso.example.com/login]": origin and path, no query.
export function frameLabel(id, url) {
  let shown = String(url || '');
  try {
    const u = new URL(shown);
    if (u.protocol === 'http:' || u.protocol === 'https:') shown = u.origin + u.pathname;
    else if (u.protocol === 'data:') shown = 'data:';
    else shown = u.protocol + u.pathname;
  } catch { /* not a URL: shown as is */ }
  if (shown.length > 120) shown = shown.slice(0, 119) + '…';
  return `[frame f${id} ${shown}]`;
}

export function staleMessage(ref, kind, main) {
  if (main) return `@${ref} 所在的页面已跳转或重新加载，请重新 snapshot`;
  return kind === 'removed' ? `@${ref} 所在的 iframe 已移除，请重新 snapshot` : `@${ref} 所在的 iframe 已重新加载，请重新 snapshot`;
}

const cleanRef = (ref) => String(ref || '').trim().replace(/^@|^ref=/, '');

// cdp: { send(method, params), on(event, fn) } of the page's session.
// accept(message): tests drop some beacons to stand in for a cross-origin
// frame whose script has not run (WebKit: sandbox without allow-scripts).
export async function attachFrames(cdp, { agentSource, beaconSource, accept = () => true }) {
  const worlds = new Map(); // frame id -> 'loom-agent' context id
  const ctxFrame = new Map();
  let mainFrameId = null;
  const docs = new Map(); // token -> doc
  const byId = new Map(); // id -> { token } | { owner, key }
  const locals = new Map(); // owner token + key -> id
  let next = 1;
  let mainToken = null;
  let demo = null;
  cdp.on('Runtime.bindingCalled', ({ name, payload }) => {
    if (name === '__loomDemoBinding' && demo) {
      const m = JSON.parse(payload);
      if (m.frames) { api.armDemo().catch(e => { if (demo) demo.error = e; }); }
      else demo.onStep(m);
    }
  });

  cdp.on('Runtime.executionContextCreated', ({ context }) => {
    if (context.name !== WORLD || !context.auxData?.frameId) return;
    worlds.set(context.auxData.frameId, context.id);
    ctxFrame.set(context.id, context.auxData.frameId);
  });
  cdp.on('Runtime.executionContextDestroyed', ({ executionContextId }) => {
    const f = ctxFrame.get(executionContextId);
    ctxFrame.delete(executionContextId);
    if (f && worlds.get(f) === executionContextId) worlds.delete(f);
  });
  cdp.on('Runtime.executionContextsCleared', () => { worlds.clear(); ctxFrame.clear(); });
  cdp.on('Page.frameNavigated', ({ frame }) => { if (!frame.parentId) mainFrameId = frame.id; });
  cdp.on('Runtime.bindingCalled', ({ name, payload, executionContextId }) => {
    if (name !== BINDING) return;
    const frameId = ctxFrame.get(executionContextId);
    if (!frameId) return;
    beacon(frameId, JSON.parse(payload));
  });

  // BrowserTabsController.frameReported on the Mac.
  function beacon(frameId, m) {
    if (m.type === 'gone') { const d = docs.get(m.token); if (d) d.alive = false; return; }
    if (m.type !== 'frame' || m.url === 'about:blank' || !accept(m)) return;
    const isMain = frameId === mainFrameId;
    if (isMain && m.token !== mainToken) {
      for (const d of docs.values()) d.alive = false;
      mainToken = m.token;
    }
    let d = docs.get(m.token);
    if (!d) {
      d = { token: m.token, id: isMain ? 0 : next++ };
      docs.set(m.token, d);
      if (!isMain) byId.set(d.id, { token: m.token });
    }
    Object.assign(d, { frameId, isMain, url: m.url, path: isMain ? [] : m.path, width: m.width, height: m.height, alive: true });
  }

  await cdp.send('Page.enable');
  await cdp.send('Runtime.enable');
  mainFrameId = (await cdp.send('Page.getFrameTree')).frameTree.frame.id;
  await cdp.send('Runtime.addBinding', { name: BINDING, executionContextName: WORLD });
  await cdp.send('Runtime.addBinding', { name: '__loomDemoBinding', executionContextName: WORLD });
  await cdp.send('Page.addScriptToEvaluateOnNewDocument', { source: SHIM + beaconSource, worldName: WORLD, runImmediately: true });

  async function evalIn(contextId, expression) {
    // userGesture: WebKit runs the shell's callAsyncJavaScript as a user gesture.
    const r = await cdp.send('Runtime.evaluate', { expression, contextId, awaitPromise: true, returnByValue: true, userGesture: true });
    if (r.exceptionDetails) throw new Error(r.exceptionDetails.exception?.description || r.exceptionDetails.text);
    return r.result.value;
  }

  const mainDoc = () => docs.get(mainToken) || { token: null, id: 0, isMain: true, path: [], alive: true, width: 0, height: 0, url: '' };
  const mainTarget = () => ({ doc: mainDoc(), key: '', prefix: '', token: null });

  async function frameExists(frameId) {
    const walk = (n) => n.frame.id === frameId || (n.childFrames || []).some(walk);
    return walk((await cdp.send('Page.getFrameTree')).frameTree);
  }

  // One call into a frame document's agent instance: token-checked (the
  // frame may now show another document), loading the agent on first use.
  async function call(t, method, args = [], { agent = true } = {}) {
    const frameId = t.doc.isMain ? mainFrameId : t.doc.frameId;
    const body = agent
      ? `if (!globalThis.__loomAgent) return { missing: true };
         try { return { ok: true, value: await globalThis.__loomAgent[${JSON.stringify(method)}](...${JSON.stringify(args)}) }; }
         catch (e) { return { ok: false, code: (e && e.loomCode) || 'js_error', message: String((e && e.message) || e) }; }`
      : `return { ok: true, value: ${method} };`;
    const expr = `(async () => { const token = ${JSON.stringify(t.token)}; const f = globalThis.__loomFrame;
      if (token !== null && (!f || f.token !== token)) return { stale: true };
      ${body} })()`;
    for (let attempt = 0; attempt < 2; attempt++) {
      const ctx = worlds.get(frameId);
      let r;
      try {
        if (ctx === undefined) throw new Error('Cannot find context');
        r = await evalIn(ctx, expr);
      } catch (e) {
        if (!/Cannot find context|context was destroyed|Inspected target navigated/i.test(e.message)) throw e;
        throw fail('frame_reloaded', 'frame 已变化', { stale: (await frameExists(frameId)) ? 'reloaded' : 'removed' });
      }
      if (r.stale) throw fail('frame_reloaded', 'frame 已变化', { stale: 'reloaded' });
      if (r.missing) {
        await evalIn(ctx, agentSource);
        continue;
      }
      if (r.ok) return r.value;
      throw fail(r.code, r.message);
    }
    throw fail('js_error', '页面里加载自动化脚本失败');
  }

  // Calls for one ref: a stale frame becomes the per-ref message.
  async function refCall(t, method, args, opts) {
    try { return await call(t, method, args, opts); } catch (e) {
      if (e.stale) throw fail('frame_reloaded', staleMessage(t.ref, e.stale, t.doc.isMain));
      throw e;
    }
  }

  // Current path and viewport size of every live frame document (indexes
  // shift when the page inserts iframes).
  async function refresh() {
    for (const d of docs.values()) {
      if (!d.alive) continue;
      try {
        const info = await call({ doc: d, token: d.token }, 'globalThis.__loomFrame.info()', [], { agent: false });
        Object.assign(d, { url: info.url, width: info.width, height: info.height, path: d.isMain ? [] : info.path });
      } catch (e) {
        if (!e.stale) throw e;
        d.alive = false;
      }
    }
  }

  const remotePaths = () => [...docs.values()].filter((d) => d.alive && !d.isMain && d.path).map((d) => d.path.join('.'));
  const docAt = (path) => [...docs.values()].find((d) => d.alive && !d.isMain && d.path && d.path.join('.') === path) || null;

  function localId(doc, key) {
    const k = (doc.token ?? '') + '\0' + key;
    if (!locals.has(k)) {
      const id = next++;
      locals.set(k, id);
      byId.set(id, { owner: doc.token, key });
    }
    return locals.get(k);
  }

  // f3e12 -> the document (and local frame key) that owns it.
  function route(ref) {
    const m = /^(?:@|ref=)?(?:f(\d+))?e\d+$/.exec(String(ref || '').trim());
    if (!m) throw fail('usage', `不是有效的元素引用：${ref}（应为 e12、@e12、f3e12 或 ref=e12）`);
    const clean = cleanRef(ref);
    if (!m[1]) return { ...mainTarget(), ref: clean };
    return { ...frameTarget(Number(m[1]), clean), ref: clean };
  }

  function frameTarget(id, clean = `f${id}`) {
    const e = byId.get(id);
    if (!e) throw fail('not_found', `找不到 ${clean}：先执行 snapshot 或 find（没有 frame f${id}）`);
    if (e.key !== undefined) {
      const owner = docs.get(e.owner) || mainDoc();
      return { doc: owner, key: e.key, prefix: `f${id}`, token: e.owner };
    }
    const d = docs.get(e.token);
    return { doc: d, key: '', prefix: `f${id}`, token: d.token };
  }

  // The instance that can reach a frame's parent window: the live document
  // whose path is the longest proper prefix; rel is the index path through
  // its local frames, slot the frame's index in its parent.
  function owner(d) {
    let best = mainDoc();
    for (const o of docs.values()) {
      if (!o.alive || o.isMain || o === d || !o.path || o.path.length >= d.path.length || o.path.length <= best.path.length) continue;
      if (o.path.every((v, i) => d.path[i] === v)) best = o;
    }
    return { owner: best, rel: d.path.slice(best.path.length, -1), slot: d.path[d.path.length - 1] };
  }

  // child viewport -> main viewport for a remote document, the visible part
  // of its viewport (its coordinates), and each level, top first.
  async function frameMap(d) {
    const levels = [];
    for (let c = d; !c.isMain;) {
      if (!c.path) throw fail('frame_reloaded', 'frame 已变化', { stale: 'reloaded' });
      const o = owner(c);
      levels.unshift({ ...o, child: c, ot: { doc: o.owner, key: '', prefix: '', token: o.owner.isMain ? null : o.owner.token } });
      c = o.owner;
    }
    const main = mainDoc();
    let m = IDENTITY;
    let clip = { x: 0, y: 0, width: main.width, height: main.height };
    for (const L of levels) {
      const b = await call(L.ot, 'frameBox', [L.rel, L.slot]);
      L.level = { ox: b.content.x, oy: b.content.y, kx: L.child.width > 0 ? b.content.width / L.child.width : 1, ky: L.child.height > 0 ? b.content.height / L.child.height : 1 };
      clip = intersect(clip, applyRect(m, b.clip));
      m = then(m, L.level);
    }
    return { m, clip: invertRect(m, clip), levels };
  }

  // One actionability attempt for a ref; the point is in main viewport CSS
  // pixels. outside_viewport in a remote frame scrolls the parents (reveal).
  async function attempt(t, action, allowRelocate = false) {
    if (t.doc.isMain) {
      const a = await refCall(t, 'actionable', [t.ref, action, null, allowRelocate]);
      return a.ok ? { ...a, m: IDENTITY, local: { x: a.x, y: a.y, rect: a.rect } } : a;
    }
    // A document that went away: removed or replaced (token check only).
    if (!t.doc.alive) await refCall(t, 'true', [], { agent: false });
    await refresh();
    let map;
    try { map = await frameMap(t.doc); } catch (e) {
      if (e.stale || e.code === 'frame_reloaded') throw fail('frame_reloaded', staleMessage(t.ref, e.stale || 'reloaded', false));
      throw e;
    }
    const a = await refCall(t, 'actionable', [t.ref, action, map.clip, allowRelocate]);
    if (!a.ok) {
      if (a.reason === 'outside_viewport' && a.rect) {
        let p = { x: a.rect.x + a.rect.width / 2, y: a.rect.y + a.rect.height / 2 };
        for (let i = map.levels.length - 1; i >= 0; i--) {
          const L = map.levels[i];
          p = await call(L.ot, 'frameReveal', [L.rel, L.slot, apply(L.level, p)]);
        }
        return { ...a, revealed: true };
      }
      return a;
    }
    let p = { x: a.x, y: a.y };
    for (let i = map.levels.length - 1; i >= 0; i--) {
      const L = map.levels[i];
      p = apply(L.level, p);
      if (!HIT.has(action)) continue;
      const covered = await call(L.ot, 'frameHit', [L.rel, L.slot, p.x, p.y]);
      if (covered) return { ...a, ok: false, reason: 'covered', detail: covered };
    }
    return { ...a, x: p.x, y: p.y, rect: a.rect && applyRect(map.m, a.rect), frame: t.prefix, m: map.m, local: { x: a.x, y: a.y, rect: a.rect } };
  }

  async function mustPoint(ref, action, timeout) {
    const a = await actionPoint(ref, action, timeout);
    if (!a.ok) throw fail('not_actionable', `${action} ${ref}：${a.reason}${a.detail ? ' ' + a.detail : ''}`);
    return a;
  }

  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const mouse = (type, p, extra = {}) => cdp.send('Input.dispatchMouseEvent', { type, x: p.x, y: p.y, button: 'left', buttons: type === 'mouseReleased' ? 0 : 1, clickCount: 1, ...extra });

  // BrowserAutomation.drag: trusted mouse along the line (pointer and mouse
  // libraries, sliders); HTML5 sources (draggable="true", or one the page
  // makes draggable at mousedown) get script DnD events in their instance.
  async function drag(src, { to, offset, by, steps = 12, timeout = 5000 } = {}) {
    const st = route(src);
    const s = await mustPoint(src, 'drag', timeout);
    let target;
    let tt = null;
    if (to) {
      tt = route(to);
      const a = await mustPoint(to, 'drop', timeout);
      target = offset ? apply(a.m, { x: a.local.rect.x + offset[0], y: a.local.rect.y + offset[1] }) : { x: a.x, y: a.y };
    } else if (by) {
      target = { x: s.x + by[0], y: s.y + by[1] };
    } else throw fail('usage', 'drag 需要目标：@eB、--to @eB 或 --by dx,dy');
    const main = mainDoc();
    if (target.x < 0 || target.y < 0 || target.x > main.width || target.y > main.height) {
      throw fail('not_visible', `拖放终点 ${Math.round(target.x)},${Math.round(target.y)} 不在页面可见区域内`);
    }
    const local = (p) => ({ x: (p.x - s.m.ox) / s.m.kx, y: (p.y - s.m.oy) / s.m.ky });
    const html5 = async () => {
      if (tt && (tt.doc.token !== st.doc.token || tt.doc.isMain !== st.doc.isMain)) {
        throw fail('unsupported', 'HTML5 拖放的起点和终点不在同一个 frame 文档里，脚本事件无法跨 frame 传递 DataTransfer');
      }
      return refCall(st, 'html5Drag', [st.ref, local(s), local(target), { remote: remotePaths(), steps: 10 }]);
    };
    await api.commitWrite({ ref: src, to });
    const mode = await refCall(st, 'dragStart', [st.ref]);
    try {
      if (mode.html5) return { ...(await html5()), from: { x: s.x, y: s.y }, to: target };
      await mouse('mouseMoved', s, { buttons: 0 });
      await mouse('mousePressed', s);
      // A small first move passes the libraries' activation distance.
      const len = Math.hypot(target.x - s.x, target.y - s.y) || 1;
      const nudge = { x: s.x + ((target.x - s.x) / len) * 6, y: s.y + ((target.y - s.y) / len) * 6 };
      const path = [nudge, ...Array.from({ length: steps }, (_, i) => ({ x: nudge.x + (target.x - nudge.x) * (i + 1) / steps, y: nudge.y + (target.y - nudge.y) * (i + 1) / steps }))];
      for (const p of path) {
        await mouse('mouseMoved', p);
        if (await refCall(st, 'dragTripped', [])) {
          const r = await html5();
          await mouse('mouseReleased', target);
          return { ...r, from: { x: s.x, y: s.y }, to: target, switched: true };
        }
        await sleep(16);
      }
      await sleep(50);
      await mouse('mouseReleased', target);
      return { method: 'pointer', from: { x: s.x, y: s.y }, to: target };
    } finally {
      await refCall(st, 'dragStop', []).catch(() => {});
    }
  }

  // BrowserAutomation.actionPoint: Playwright's backoff until the timeout.
  async function actionPoint(ref, action, timeout = 5000) {
    let t = route(ref), relocated, history;
    const backoff = [0, 20, 100, 100, 500];
    const start = Date.now();
    let reveals = 0;
    for (let n = 0; ; n++) {
      const a = await attempt(t, action, !relocated && ['click', 'hover'].includes(action));
      if (a.relocated) { relocated = a.relocated; history = a.history; t = route(relocated.to); }
      if (a.ok) return { ...a, ref: t.ref, ...(relocated ? { relocated, history } : {}) };
      if (a.revealed && reveals++ < 3) continue;
      const wait = backoff[Math.min(n, backoff.length - 1)];
      if (Date.now() - start + wait >= timeout) return a;
      await new Promise((r) => setTimeout(r, wait));
    }
  }

  // The target plus its local frames (searched one document at a time).
  async function expand(t, remote) {
    const out = [t];
    let frames;
    try { frames = await call(t, 'localFrames', [{ key: t.key, remote }]); } catch (e) { if (e.stale) return out; throw e; }
    for (const f of frames) {
      const id = localId(t.doc, f.key);
      out.push({ doc: t.doc, key: f.key, prefix: `f${id}`, token: t.doc.isMain ? (t.doc.token ?? null) : t.doc.token });
    }
    return out;
  }

  // Every document: the main one, then remote frames by id, each followed
  // by its local frames.
  async function allTargets(remote) {
    const roots = [mainTarget(), ...[...docs.values()].filter((d) => d.alive && !d.isMain).sort((a, b) => a.id - b.id)
      .map((d) => ({ doc: d, key: '', prefix: `f${d.id}`, token: d.token }))];
    const out = [];
    for (const r of roots) out.push(...await expand(r, remote));
    return out;
  }

  const api = {
    async commitWrite(args = {}) {
      if (args.ref) {
        const t = route(args.ref);
        await refCall(t, 'commitWrite', [args, { key: t.key, prefix: t.prefix }]);
        if (args.to) await api.commitWrite({ ref: args.to });
      } else if (args.focused) {
        await refresh(); const targets = await allTargets(remotePaths()); let t = mainTarget();
        for (let n = 0; n < MAX_DEPTH; n++) {
          const f = await call(t, 'historyFocus', [t.key]); if (!f.child) break;
          let next;
          for (const candidate of targets) if (await call(candidate, 'demoFramePath', [candidate.key]) === f.child) { next = candidate; break; }
          if (!next) throw fail('frame_reloaded', '焦点所在 frame 不可用；请重新 snapshot');
          t = next;
        }
        await call(t, 'commitWrite', [args, { key: t.key, prefix: t.prefix }]);
      } else if (Number.isFinite(args.x) && Number.isFinite(args.y)) await api.pickAt(args.x, args.y, false, true);
    },
    docs, route, refresh, actionPoint, attempt, frameMap, drag,
    call: (t, method, args) => call(t, method, args),
    // An expression in the main frame's agent world.
    world: (expression) => call(mainTarget(), expression, [], { agent: false }),
    refCall: async (ref, method, ...args) => { const t = route(ref); return refCall(t, method, [t.ref, ...args]); },
    main: (method, ...args) => call(mainTarget(), method, args),
    async locate(target, state = 'visible', timeout = 5000) {
      const start = Date.now();
      let last;
      while (true) {
        await refresh();
        let foundFrame = false;
        for (const t of await allTargets(remotePaths())) {
          const path = await call(t, 'demoFramePath', [t.key]);
          if (path !== target.framePath.join('.')) continue;
          foundFrame = true;
          try {
            const actual = await call(t, 'demoFrameURL', [t.key]);
            if (target.frameURL && redactDemoURL(actual) !== target.frameURL) throw fail('not_found', 'frame 地址已变化（定位用了 framePath/URL）');
            const r = await call(t, 'locate', [target, { key: t.key, prefix: t.prefix }]);
            if (state === 'visible') return r;
            last = fail('timeout', '元素仍然存在，等待 hidden 超时');
          } catch (e) {
            if (e.code !== 'not_found') throw e;
            if (state === 'hidden') return { via: 'testid → role+名称 → CSS', state: 'hidden' };
            last = e;
          }
        }
        if (!foundFrame) last = fail('not_found', `找不到演示的 frame 路径 ${target.framePath.join('.')}（定位用了 framePath）`);
        if (Date.now() - start >= timeout) throw last;
        await new Promise(r => setTimeout(r, 50));
      }
    },
    async startDemo(onStep, id = 'demo-test') {
      if (demo) throw new Error('already recording');
      const source = `globalThis.webkit ||= {messageHandlers:{}}; globalThis.webkit.messageHandlers.loomDemo = {postMessage:m=>globalThis.__loomDemoBinding(JSON.stringify(m))};\n` + agentSource + `\n;__loomDemo.start(${JSON.stringify(id)});0`;
      const { identifier } = await cdp.send('Page.addScriptToEvaluateOnNewDocument', { source, worldName: WORLD });
      demo = { id, identifier, onStep, source };
      await api.armDemo();
      return id;
    },
    async armDemo() {
      if (!demo) return;
      const { source, id } = demo;
      await refresh();
      for (const t of await allTargets(remotePaths())) {
        await call(t, 'demoFramePath', [t.key]); // lazy load the agent
        await call(t, `(async()=>{${source};return true})()`, [], { agent: false });
        await call(t, 'demoRecord', [id, t.key]);
      }
    },
    async stopDemo() {
      if (!demo) return;
      await cdp.send('Page.removeScriptToEvaluateOnNewDocument', { identifier: demo.identifier });
      await refresh();
      for (const t of await allTargets(remotePaths())) await call(t, 'globalThis.__loomDemo?.stop()', [], { agent: false });
      const error = demo.error; demo = null;
      if (error) throw error;
    },

    async waitFrames(count, timeout = 5000) {
      const start = Date.now();
      while ([...docs.values()].filter((d) => d.alive && !d.isMain).length < count) {
        if (Date.now() - start > timeout) throw new Error(`等待 ${count} 个 frame 上报超时：${JSON.stringify([...docs.values()].map((d) => [d.id, d.url, d.alive]))}`);
        await new Promise((r) => setTimeout(r, 30));
      }
    },

    async snapshot(opts = {}) {
      await refresh();
      const remote = remotePaths();
      const root = opts.root ? cleanRef(opts.root) : null;
      const start = root ? route(root) : mainTarget();
      let walked = 0;
      const walk = async (t, indent, depth, rootRef) => {
        walked++;
        const r = await call(t, 'frameLines', [{ key: t.key, prefix: t.prefix, remote }, { root: rootRef, viewport: !!opts.viewport }]);
        const near = new Set(r.near || []);
        const at = new Map(r.frames.map((f) => [f.line, f]));
        const lines = [];
        for (let i = 0; i < r.lines.length; i++) {
          const line = indent + r.lines[i];
          const f = at.get(i);
          if (!f) { lines.push(line); continue; }
          let child = null;
          let label = '';
          if (f.kind === 'local') {
            const id = localId(t.doc, f.key);
            child = { doc: t.doc, key: f.key, prefix: `f${id}`, token: t.doc.token ?? null };
            label = frameLabel(id, f.url);
          } else if (f.kind === 'remote' && docAt(f.path)) {
            const d = docAt(f.path);
            child = { doc: d, key: '', prefix: `f${d.id}`, token: d.token };
            label = frameLabel(d.id, d.url);
          } else if (f.kind === 'remote' || f.kind === 'blocked') {
            label = f.noScripts ? '[frame 不可访问：sandbox 未允许脚本]' : '[frame 不可访问：跨源 frame 的脚本未就绪]';
          }
          const head = line.replace(/:$/, '') + (label ? ' ' + label : '');
          if (!child) { lines.push(head); continue; }
          if (depth >= MAX_DEPTH || walked >= MAX_FRAMES) { lines.push(head + ' [未展开：frame 太多或嵌套太深]'); continue; }
          let sub;
          try { sub = await walk(child, indent + f.indent + '  ', depth + 1, null); } catch (e) {
            if (!e.stale && e.code === 'usage') throw e;
            lines.push(`${head} [读取失败：${e.stale ? 'frame 已变化' : e.message}]`);
            continue;
          }
          lines.push(sub.lines.length ? head + ':' : head, ...sub.lines);
          // A frame's content counts as near only when its iframe is.
          const iframeRef = /\[ref=([^\]]+)\]/.exec(line)?.[1];
          if (!opts.viewport || !iframeRef || near.has(iframeRef)) for (const n of sub.near) near.add(n);
        }
        return { lines, near };
      };
      let full;
      try { full = await walk(start, '', 0, root); } catch (e) {
        if (e.stale) throw fail('frame_reloaded', staleMessage(start.ref, e.stale, start.doc.isMain));
        throw e;
      }
      const { diff, viewport, interactive, max } = opts;
      return call(mainTarget(), 'snapshotFinish', [full.lines, [...full.near], { diff, viewport, interactive, max }, root || '']);
    },

    async find(q = {}) {
      await refresh();
      const remote = remotePaths();
      const { frame, ...query } = q;
      const limit = Math.max(1, Math.min(200, Math.floor(query.limit || 20)));
      let targets;
      if (query.root) targets = [route(query.root)];
      else if (frame) {
        if (!/^f\d+$/.test(frame)) throw fail('usage', `--frame 应为 f2 这样的 frame 名：${frame}`);
        targets = [frameTarget(Number(frame.slice(1)))];
      } else targets = await allTargets(remote);
      const matches = [];
      const errors = [];
      let total = 0;
      let selector;
      const search = { steps: 0, limited: false, containers: [] };
      const budget = query.scrollSteps ?? 80;
      for (const t of targets) {
        let r;
        try {
          const ctx = { key: t.key, prefix: t.prefix, remote };
          const find = () => call(t, 'find', [{ ...query, limit: Math.max(1, limit - matches.length) }, ctx]);
          r = await find();
          if (query.scroll && !r.total) {
            const scrollers = await call(t, 'findScrollers', [query, ctx]);
            search.limited ||= scrollers.truncated;
            for (const c of scrollers.containers) {
              if (search.steps >= budget) { search.limited = true; break; }
              const range = { ref: c.ref, frame: t.prefix, label: c.label, from: 0, to: 0 };
              search.containers.push(range);
              let reset = c.y > 0;
              while (search.steps < budget) {
                const at = await call(t, 'findScrollStep', [c.ref, reset]);
                reset = false; search.steps++; range.to = at.y; range.end = at.end;
                r = await find();
                if (r.total || !at.moved || at.y >= at.end) break;
              }
              if (r.total) break;
              if (search.steps >= budget) { search.limited = true; break; }
            }
          }
        } catch (e) {
          if (e.code === 'usage') throw e;
          if (frame || query.root) throw e.stale ? fail('frame_reloaded', staleMessage(t.prefix || 'e', e.stale, t.doc.isMain)) : e;
          errors.push({ frame: t.prefix, error: e.stale ? 'frame 已变化' : e.message });
          continue;
        }
        total += r.total;
        selector = r.selector;
        for (const m of r.matches) if (matches.length < limit) matches.push(m);
      }
      return { matches, total, selector, ...(query.scroll ? { search } : {}), ...(errors.length ? { frameErrors: errors } : {}) };
    },

    async feedbackStart() {
      await refresh();
      const marks = [];
      for (const target of await allTargets(remotePaths())) {
        try { marks.push({ target, token: await call(target, 'feedbackStart', [target.key]) }); }
        catch (e) { if (!e.stale) throw e; }
      }
      return marks;
    },

    // What the action changed (the shell's BrowserFeedback.effect): call
    // before feedbackFinish, which drops the baseline.
    async effectsFinish(marks = [], skipRef = '') {
      const parts = [];
      for (const { target, token } of marks) {
        try { parts.push(await call(target, 'effectsFinish', [token, target.prefix, skipRef])); }
        catch (e) { if (!e.stale) throw e; }
      }
      const rows = (list, key) => list.flatMap(p => p[key] || []);
      const out = {};
      const opened = parts.flatMap(p => p.dialogs?.opened || []).slice(0, 3);
      const closed = parts.flatMap(p => p.dialogs?.closed || []).slice(0, 3);
      if (opened.length || closed.length) out.dialogs = { ...(opened.length ? { opened } : {}), ...(closed.length ? { closed } : {}) };
      const options = parts.map(p => p.options).filter(Boolean);
      if (options.length) out.options = { total: options.reduce((n, o) => n + o.total, 0), items: options.flatMap(o => o.items).slice(0, 12) };
      const changed = rows(parts, 'changed').slice(0, 6);
      if (changed.length) out.changed = changed;
      const errors = rows(parts, 'errors').slice(0, 5);
      if (errors.length) out.errors = errors;
      const buttons = rows(parts, 'buttons').slice(0, 4);
      if (buttons.length) out.buttons = buttons;
      return out;
    },

    async feedbackFinish(marks = []) {
      const messages = [];
      for (const { target, token } of marks) {
        try { for (const m of await call(target, 'feedbackFinish', [token])) if (messages.length < 20) messages.push({ ...m, ...(target.prefix ? { frame: target.prefix } : {}) }); }
        catch (e) { if (!e.stale) throw e; }
      }
      return messages;
    },

    async text() {
      await refresh();
      const parts = [];
      for (const t of await allTargets(remotePaths())) {
        const text = await call(t, 'text', [t.key]);
        parts.push(t.prefix ? `[${t.prefix}]\n${text}` : text);
      }
      return parts.join('\n\n');
    },

    async hasText(text) {
      await refresh();
      for (const t of await allTargets(remotePaths())) if (await call(t, 'hasText', [text, t.key])) return true;
      return false;
    },

    // Toolbar pick: the element under a main-viewport point, through remote
    // frames; rect in main viewport pixels.
    async pickAt(x, y, info = false, commit = false) {
      await refresh();
      const remote = remotePaths();
      let t = mainTarget();
      let m = IDENTITY;
      let p = { x, y };
      for (let depth = 0; depth < MAX_DEPTH; depth++) {
        const r = await call(t, 'pickAt', [p.x, p.y, remote]);
        if (!r) return null;
        const d = r.frame && docAt(r.frame.path);
        if (d) {
          const c = r.frame.content;
          const level = { ox: c.x, oy: c.y, kx: d.width > 0 ? c.width / d.width : 1, ky: d.height > 0 ? c.height / d.height : 1 };
          p = { x: (p.x - level.ox) / level.kx, y: (p.y - level.oy) / level.ky };
          m = then(m, level);
          t = { doc: d, key: '', prefix: `f${d.id}`, token: d.token };
          continue;
        }
        if (commit) {
          const prefix = r.key ? `f${localId(t.doc, r.key)}` : t.prefix;
          return call(t, 'commitWrite', [{ x: p.x, y: p.y }, { remote, key: r.key, prefix }]);
        }
        if (!info) {
          const [rx, ry, rw, rh] = r.rect;
          const b = applyRect(m, { x: rx, y: ry, width: rw, height: rh });
          return { rect: [b.x, b.y, b.width, b.height], label: r.label };
        }
        const prefix = r.key ? `f${localId(t.doc, r.key)}` : t.prefix;
        const out = await call(t, 'pickInfo', [p.x, p.y, { remote, key: r.key, prefix }]);
        if (!out) return null;
        out.rect = applyRect(m, out.rect);
        if (!t.doc.isMain) {
          out.frameURL = out.frameURL || out.url;
          const top = mainDoc();
          out.url = top.url;
        }
        return out;
      }
      return null;
    },
    pickInfo(x, y) { return api.pickAt(x, y, true); },

    // screenshot --ref: the element's box in main page CSS pixels.
    async elementBox(ref) {
      const t = route(ref);
      if (t.doc.isMain) return refCall(t, 'elementBox', [t.ref]);
      const local = await refCall(t, 'elementRect', [t.ref]);
      await refresh();
      const { m } = await frameMap(t.doc);
      if (!local) return null;
      const r = applyRect(m, local);
      const page = await call(mainTarget(), 'pageSize', []);
      return { x: r.x + page.scrollX, y: r.y + page.scrollY, width: r.width, height: r.height };
    },
  };
  return api;
}

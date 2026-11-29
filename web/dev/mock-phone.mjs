// Device input/settings fixtures and Mac activity events.


const settings = { agentTools: true };
const state = {
  mode: 'ok', // "ok" | "denied"
  delayText: false, // delay text responses to expose unordered input
  holdTap: false, // hold a tap for 5 s so wheel events can pile up
  keyDelay: 0, // ms a key request takes on the "phone" before it is recorded
  holdKeys: false, // key requests do not finish until this is cleared (or the client aborts)
  aborted: 0, // requests whose client gave up before the response
  devices: [{ serial: 'R1', model: 'Pixel 9', state: 'device' }],
  inputs: [],
  takeovers: new Map(), // serial → { waiting } (PM-04); no 5-minute hand-back in the mock
  adbOpen: false,       // the adb channel /api/channels reports (PM-10)
  channelsError: '',
  disables: 0,          // POST /api/phone/disable calls
  takeoverPosts: [],    // every POST /api/phone/takeover body, focus reports included
  macSubs: new Set(),   // /api/mac/events pages (PM-03)
  macInflight: new Map(), // id → running macActivity start
  phoneControl: false,  // aggregate internal/phone user takeover state
};
// Other mock route modules read the same fixture; never mutate it through a copy.
export const _debug = state;



const takeoverEvent = (serial) => {
  const t = state.takeovers.get(serial);
  return { type: 'takeover', serial, active: !!t, agentWaiting: !!t?.waiting };
};
function take(serial) {
  if (state.takeovers.has(serial)) return;
  state.takeovers.set(serial, { waiting: false });
}
function release(serial) {
  if (!state.takeovers.delete(serial)) return;
}

// /api/mac/events: {type:"host"} first, then the calls still running.
export function macEventsWs(url, conn) {
  if (url.pathname !== '/api/mac/events') return false;
  state.macSubs.add(conn);
  conn.on('close', () => state.macSubs.delete(conn));
  conn.sendJSON({ type: 'host', connected: true });
  for (const a of state.macInflight.values()) conn.sendJSON(a);
  if (state.phoneControl) conn.sendJSON({ type: 'phoneControl', active: true });
  return true;
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

export function phoneHttp(req, res, url, { readBody, sendJSON, fail }) {
  const p = url.pathname, m = req.method;
  if (!p.startsWith('/api/phone/') && !p.startsWith('/__mock/phone/') && !p.startsWith('/__mock/mac/')) return false;
  if (p === '/api/phone/settings') {
    if (m === 'GET') { sendJSON(res, 200, { ...settings, defaults: { agentTools: true } }); return true; }
    return readBody(req).then((body) => {
      if (m !== 'PUT' || typeof body.agentTools !== 'boolean') { fail(400, '需要 agentTools'); return true; }
      settings.agentTools = body.agentTools;
      sendJSON(res, 200, { ...settings, defaults: { agentTools: true } });
      return true;
    });
  }
  if (p === '/api/phone/devices') {
    if (m !== 'POST') { fail(405, '不支持的方法'); return true; }
    sendJSON(res, 200, { devices: state.devices.map((d) => ({ ...d })) });
    return true;
  }
  if (p === '/api/phone/disable') {
    if (m !== 'POST') { fail(405, '不支持的方法'); return true; }
    state.disables++;
    state.adbOpen = false;
    sendJSON(res, 200, { ok: true });
    return true;
  }
  if (p === '/api/phone/takeover') {
    return readBody(req).then((body) => {
      const serial = typeof body?.serial === 'string' ? body.serial : '';
      state.takeoverPosts.push({ serial, action: body?.action, at: Date.now() });
      if (body?.action === 'take') take(serial);
      else if (body?.action === 'release') release(serial);
      else if (body?.action !== 'away' && body?.action !== 'back') { fail(400, 'action 应为 take、release、away 或 back'); return true; }
      const { type, ...out } = takeoverEvent(serial);
      sendJSON(res, 200, out);
      return true;
    });
  }
  if (p === '/api/phone/action') {
    return readBody(req).then(async (body) => {
      if (!body || typeof body.op !== 'string') { fail(400, '缺少 op'); return true; }
      if (body.op === 'text' && /[^\x00-\x7f]/.test(body.text || '')) {
        sendJSON(res, 400, { error: 'Android 的 input text 只支持 ASCII；中文等非 ASCII 文本请先用 phone_shell 安装并使用 ADBKeyboard 等输入法', exitCode: 2 });
        return true;
      }
      // Delaying text BEFORE recording lets an unserialized Enter overtake it;
      // a queued client sends Enter only after this response. The same trick
      // holds a tap so the client must merge wheel events behind it.
      if (state.delayText && body.op === 'text') await sleep(300);
      if (state.holdTap && body.op === 'tap') await sleep(5000);
      // A request the page aborts is cancelled on the way, like the real
      // handler (the adb service closes with the request): it is never recorded.
      let gone = false;
      res.on('close', () => { if (!res.writableEnded) { gone = true; state.aborted++; } });
      if (body.op === 'key') {
        if (state.holdKeys) while (state.holdKeys && !gone) await sleep(20);
        else if (state.keyDelay) await sleep(state.keyDelay);
      }
      if (gone) return true;
      take(typeof body.serial === 'string' ? body.serial : ''); // the user's input takes the phone over
      state.inputs.push({ ...body, at: Date.now() });
      // A ROM that refuses injected input prints, as the real server passes on (PM-08).
      if (state.inputOutput) sendJSON(res, 200, { ok: true, output: state.inputOutput, hint: '手机返回了输出，这次输入可能没有生效：部分国产 ROM（小米、OPPO、vivo 等）还要在「开发者选项」里打开「USB 调试（安全设置）」才允许点按和输入' });
      else sendJSON(res, 200, { ok: true, output: '' });
      return true;
    });
  }
  if (p === '/__mock/phone/log') {
    sendJSON(res, 200, {
      ...state, inputs: state.inputs.slice(),
      takeovers: Object.fromEntries(state.takeovers), takeoverPosts: state.takeoverPosts.slice(), macSubs: state.macSubs.size, macInflight: [...state.macInflight.values()],
      devices: state.devices.map((d) => ({ ...d })),
    });
    return true;
  }
  return readBody(req).then((body) => {
    if (p === '/__mock/phone/state') {
      if (typeof body.mode === 'string') state.mode = body.mode === 'denied' ? 'denied' : 'ok';
      if (typeof body.adbOpen === 'boolean') state.adbOpen = body.adbOpen;
      if (typeof body.channelsError === 'string') state.channelsError = body.channelsError;
      if (typeof body.inputOutput === 'string') state.inputOutput = body.inputOutput;
      if (typeof body.delayText === 'boolean') state.delayText = body.delayText;
      if (typeof body.holdTap === 'boolean') state.holdTap = body.holdTap;
      if (Number.isFinite(body.keyDelay)) state.keyDelay = body.keyDelay;
      if (typeof body.holdKeys === 'boolean') state.holdKeys = body.holdKeys;
      if (Array.isArray(body.devices)) state.devices = body.devices.map((d) => ({ ...d }));
      sendJSON(res, 200, { ok: true });
      return true;
    }
    if (p === '/__mock/phone/agent') {
      // An Agent input tool: refused while the user has the phone (the real
      // server's rule without its 5 idle minutes), which marks it waiting.
      const serial = typeof body.serial === 'string' ? body.serial : '';
      const keys = [...state.takeovers.keys()].filter((k) => !serial || !k || k === serial);
      for (const k of keys) {
        const t = state.takeovers.get(k);
        if (!t.waiting) t.waiting = true;
      }
      sendJSON(res, 200, keys.length ? { refused: true, error: '用户正在手动操作这台手机，稍后再试' } : { refused: false });
      return true;
    }
    if (p === '/__mock/mac/activity') {
      // One macActivity frame as loomd sends it ({id, run, op, done?}).
      const ev = { type: 'macActivity', at: new Date().toISOString(), ...body };
      if (ev.type === 'phoneControl') state.phoneControl = ev.active === true;
      else if (ev.done) state.macInflight.delete(ev.id); else state.macInflight.set(ev.id, ev);
      for (const c of state.macSubs) { try { c.sendJSON(ev); } catch { /* closed */ } }
      sendJSON(res, 200, { ok: true, pages: state.macSubs.size });
      return true;
    }
    if (p === '/__mock/phone/reset') {
      state.inputs.length = 0;
      state.takeovers.clear(); state.takeoverPosts.length = 0; state.macInflight.clear();
      state.phoneControl = false;
      state.inputOutput = '';
      state.aborted = 0;
      sendJSON(res, 200, { ok: true });
      return true;
    }
    fail(404, 'unknown phone fixture route');
    return true;
  }).catch((error) => { fail(400, error.message); return true; });
}

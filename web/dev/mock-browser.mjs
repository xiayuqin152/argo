// Protocol fixture for the browser catalog/events pane. It tests client
// behavior, not production Chromium or the native page engine.
const scopes = new Map(), subscriptions = new Set();
let nextTab = 1;
const records = [];
// Timeline fixtures only; production exposes no JSON audit writer.
export const browserAuditEvents = [];
const faults = new Map();
const hostDefault = () => ({ connected: true, ready: true, stale: false, available: false, leaseActive: false, leaseWorkspace: '', leaseExpiresAt: null, reason: 'denied' });
const directory = (ws) => {
  if (!scopes.has(ws)) scopes.set(ws, { revision: 1, tabs: [], active: null, current: null, host: hostDefault() });
  return scopes.get(ws);
};
const stateFor = (ws) => {
  const d = directory(ws);
  return { revision: d.revision, tabs: d.tabs, groups: d.groups, active: d.active, current: d.current, host: d.host };
};
const broadcast = (ws, message = { type: 'tabs', ...stateFor(ws) }) => {
  for (const s of subscriptions) if (s.ws === ws) s.conn.sendJSON({ ...message, ws });
};
const bump = (ws) => { directory(ws).revision += 1; };

const settings = { agentTools: true, agentTabLimit: 3 }; // internal/browser/settings.go defaults
const settingsDefaults = { agentTools: true, agentTabLimit: 3 };

export function browserHttp(req, res, url, { readBody, sendJSON, fail }) {
  const path = url.pathname, method = req.method, ws = url.searchParams.get('ws');
  if (!path.startsWith('/api/browser/') && !path.startsWith('/__mock/browser/')) return false;
  if (path === '/api/browser/settings') {
    if (method === 'GET') { sendJSON(res, 200, { ...settings, defaults: settingsDefaults }); return true; }
    return readBody(req).then((body) => {
      const sw = typeof body.agentTools === 'boolean', limit = Number.isInteger(body.agentTabLimit) && body.agentTabLimit >= 1 && body.agentTabLimit <= 20;
      if (method !== 'PUT' || (!sw && !limit) || (body.agentTools !== undefined && !sw) || (body.agentTabLimit !== undefined && !limit)) { fail(400, '需要 agentTools 或 agentTabLimit'); return true; }
      if (sw) settings.agentTools = body.agentTools;
      if (limit) settings.agentTabLimit = body.agentTabLimit;
      sendJSON(res, 200, { ...settings, defaults: settingsDefaults }); return true;
    });
  }
  if (!ws) { fail(400, 'ws 必填'); return true; }
  const d = directory(ws);
  if (path === '/api/browser/groups' && method === 'POST') {
    const group = { id: 'fixture-group-' + nextTab++, ws };
    d.groups = [...(d.groups || []), group];
    bump(ws); broadcast(ws); sendJSON(res, 200, group); return true;
  }
  if (path.startsWith('/api/browser/groups/') && (method === 'PATCH' || method === 'DELETE')) {
    return readBody(req).then((body) => {
      const id = decodeURIComponent(path.slice('/api/browser/groups/'.length));
      const group = d.groups?.find((g) => g.id === id);
      if (!group) { fail(404, 'browser group not found'); return true; }
      if (method === 'PATCH') {
        if (typeof body.name !== 'string' || body.name.length > 4096) { fail(400, 'invalid name'); return true; }
        group.name = body.name.trim();
      } else {
        d.groups = d.groups.filter((g) => g !== group);
        d.tabs = d.tabs.filter((t) => t.group !== id);
        if (!d.tabs.some((t) => t.id === d.active)) d.active = d.tabs[0]?.id || null;
      }
      bump(ws); broadcast(ws); sendJSON(res, 200, { ok: true }); return true;
    });
  }
  if (path === '/api/browser/tabs' && method === 'GET') {
    records.push({ type: 'tabsRead', ws });
    sendJSON(res, 200, stateFor(ws)); return true;
  }
  if (path === '/api/browser/command' && method === 'POST') {
    return readBody(req).then((body) => {
      records.push({ type: 'command', ws, body });
      if (body.op !== 'tabs') { sendJSON(res, 403, { error: 'HTTP 不能执行浏览器页面操作', code: 'control_required', exitCode: 3 }); return true; }
      sendJSON(res, 200, stateFor(ws)); return true;
    });
  }
  if (path === '/__mock/browser/records') { sendJSON(res, 200, records.filter((r) => r.ws === ws)); return true; }
  return readBody(req).then((body) => {
    records.push({ type: 'http', ws, path, body });
    if (path === '/__mock/browser/fault') {
      faults.set(ws, { remaining: Math.max(0, (body.count || 1) - 1), code: body.code || 1011 });
      for (const s of subscriptions) if (s.ws === ws) s.conn.close(body.code || 1011);
      sendJSON(res, 200, { armed: true }); return true;
    }
    if (path === '/__mock/browser/state') {
      if (Array.isArray(body.groups)) d.groups = body.groups.map((g) => ({ ...g, ws }));
      d.tabs = (body.tabs || []).map((t, order) => ({ ws, order, title: '', url: 'about:blank', owner: 'user', loading: false, canGoBack: false, canGoForward: false, takeover: false, name: '', ...t, ws }));
      d.active = body.active || d.tabs[0]?.id || null;
      if (body.host) d.host = { ...hostDefault(), ...body.host };
      for (const t of d.tabs) t.active = t.id === d.active;
      d.current = d.active;
      bump(ws);
      broadcast(ws); sendJSON(res, 200, stateFor(ws)); return true;
    }
    if (path === '/__mock/browser/audit') {
      browserAuditEvents.push(...body.items);
      sendJSON(res, 200, { ok: true }); return true;
    }
    fail(404, 'unknown browser fixture route');
    return true;
  }).catch((error) => { fail(400, error.message); return true; });
}

// The "browser" feed of the window socket (mock-events.mjs): the directory of
// the workspace first, then every change.
export function browserFeed(conn, { ws }) {
  const subscription = { ws, conn };
  subscriptions.add(subscription);
  conn.on('close', () => subscriptions.delete(subscription));
  records.push({ type: 'tabsRead', ws }); // the subscription's first message is the scoped catalog read
  conn.sendJSON({ type: 'tabs', ws, ...stateFor(ws) });
  const fault = faults.get(ws);
  if (fault?.remaining > 0) { fault.remaining -= 1; setImmediate(() => conn.close(fault.code)); }
}

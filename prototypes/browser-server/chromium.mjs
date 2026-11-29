import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { setTimeout as sleep } from 'node:timers/promises';
import { processStart, killStarted } from '../../web/dev/cdp.mjs';

// Official CDP on Node 22's built-in WebSocket; no browser/driver installation.
export class CDP {
  constructor(ws) {
    this.ws = ws;
    this.next = 0;
    this.pending = new Map();
    this.listeners = new Set();
    ws.addEventListener('message', ({ data }) => {
      const m = JSON.parse(data);
      if (m.id) {
        const p = this.pending.get(m.id);
        if (!p) return;
        this.pending.delete(m.id);
        clearTimeout(p.timer);
        m.error ? p.reject(new Error(`${p.method}: ${m.error.message}`)) : p.resolve(m.result);
      } else for (const f of this.listeners) f(m);
    });
    ws.addEventListener('close', () => {
      for (const p of this.pending.values()) {
        clearTimeout(p.timer);
        p.reject(new Error('Chromium CDP disconnected'));
      }
      this.pending.clear();
    });
  }
  static async connect(url) {
    const ws = new WebSocket(url);
    await new Promise((resolve, reject) => {
      ws.addEventListener('open', resolve, { once: true });
      ws.addEventListener('error', reject, { once: true });
    });
    return new CDP(ws);
  }
  send(method, params = {}, sessionId) {
    return new Promise((resolve, reject) => {
      const id = ++this.next;
      const timer = setTimeout(() => {
        this.pending.delete(id);
        reject(new Error(`CDP timeout: ${method}`));
      }, 15000);
      this.pending.set(id, { resolve, reject, timer, method });
      try { this.ws.send(JSON.stringify({ id, method, params, sessionId })); }
      catch (e) { clearTimeout(timer); this.pending.delete(id); reject(e); }
    });
  }
  on(f) { this.listeners.add(f); return () => this.listeners.delete(f); }
  close() { this.ws.close(); }
}

export async function evaluate(cdp, sessionId, expression) {
  const r = await cdp.send('Runtime.evaluate', { expression, awaitPromise: true, returnByValue: true }, sessionId);
  if (r.exceptionDetails) throw new Error(r.exceptionDetails.exception?.description || r.exceptionDetails.text);
  return r.result.value;
}

export function chromiumPath() {
  const candidates = [process.env.LOOM_PROTOTYPE_CHROME,
    path.join(os.homedir(), '.cache/ms-playwright/chromium-1248/chrome-linux64/chrome'),
    '/usr/bin/chromium', '/usr/bin/chromium-browser', '/usr/bin/google-chrome'];
  const found = candidates.find(p => p && fs.existsSync(p));
  if (!found) throw new Error('Set LOOM_PROTOTYPE_CHROME to an existing Chromium executable');
  return found;
}

export async function launchChromium({ profile, logDir, name }) {
  fs.mkdirSync(profile, { recursive: true, mode: 0o700 });
  const activePort = path.join(profile, 'DevToolsActivePort');
  fs.rmSync(activePort, { force: true });
  const args = ['--headless=new', '--remote-debugging-address=127.0.0.1', '--remote-debugging-port=0',
    '--remote-allow-origins=devtools://devtools',
    `--user-data-dir=${profile}`, '--no-first-run', '--no-default-browser-check', '--no-proxy-server',
    '--disable-background-timer-throttling', '--disable-renderer-backgrounding', 'about:blank'];
  const env = { ...process.env };
  for (const k of Object.keys(env)) if (/^(https?|all|no)_proxy$/i.test(k)) delete env[k];
  const fd = fs.openSync(path.join(logDir, `${name}-chromium.log`), 'a', 0o600);
  const proc = spawn(chromiumPath(), args, { env, stdio: ['ignore', fd, fd], detached: true });
  const start = processStart(proc.pid);
  fs.closeSync(fd);
  let spawnError;
  proc.on('error', e => { spawnError = e; });
  let cdp;
  const closed = new Promise(resolve => proc.once('close', (code, signal) => resolve({ code, signal })));
  const stop = async () => {
    if (proc.exitCode === null && proc.signalCode === null && !spawnError) {
      if (cdp) await cdp.send('Browser.close').catch(() => {});
      else killStarted(proc.pid, start, 'SIGTERM', { group: true });
      const exited = await Promise.race([closed.then(() => true), sleep(3000).then(() => false)]);
      if (!exited) { killStarted(proc.pid, start, 'SIGKILL', { group: true }); await closed; }
    }
    cdp?.close();
    return { pid: proc.pid, profile, ...await closed };
  };
  try {
    for (let i = 0; !fs.existsSync(activePort); i++) {
      if (spawnError) throw spawnError;
      if (proc.exitCode !== null || proc.signalCode !== null || i === 100)
        throw new Error(`Chromium failed; inspect ${name}-chromium.log (sandbox stays enabled by default)`);
      await sleep(100);
    }
    const [port, wsPath] = fs.readFileSync(activePort, 'utf8').trim().split('\n');
    cdp = await CDP.connect(`ws://127.0.0.1:${port}${wsPath}`);
    return { cdp, proc, port: Number(port), profile, args, stop };
  } catch (e) { await stop(); throw e; }
}

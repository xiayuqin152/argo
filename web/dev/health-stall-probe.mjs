// What a stalled ptyd does to GET /api/health, and so to the Mac's "waiting for loomd" step.
//
// The Mac decides loomd is open when /api/health answers 200 within 3 s (Health.wait polls for
// 20 s). handleHealth asks the terminal daemon (ptyd) for a hello while it answers, so a ptyd that
// accepts the connection but does not reply (stopped, swapping, swamped) holds every health
// request for the ptyd client's own limit (up to 5 s) while the gateway, the control stream and
// the HTTP server are all fine.
//
// Run inside tools/sandbox.sh (it needs its own PID namespace: it SIGSTOPs the ptyd it finds there):
//   sandbox.sh DIR -- env BIN=/path/loomd MACSIM=/path/macsim node web/dev/health-stall-probe.mjs
// Env: BIN MACSIM RTT(ms, 100) LOOMD_PORT(3432) GATEWAY_PORT(6791)
import { spawn, spawnSync } from 'child_process';
import fs from 'fs';
import os from 'os';
import path from 'path';

const env = (k, d) => (process.env[k] === undefined || process.env[k] === '' ? d : process.env[k]);
const BIN = env('BIN'), MACSIM = env('MACSIM'), RTT = +env('RTT', 100);
const PORT = +env('LOOMD_PORT', 3432), GWPORT = +env('GATEWAY_PORT', 6791);
const HOME = os.homedir();
const stateDir = process.env.XDG_STATE_HOME ? `${process.env.XDG_STATE_HOME}/loom` : `${HOME}/.local/state/loom`;
const configDir = process.env.XDG_CONFIG_HOME ? `${process.env.XDG_CONFIG_HOME}/loom` : `${HOME}/.config/loom`;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const t0 = Date.now();
const say = (m) => console.log(`[${((Date.now() - t0) / 1000).toFixed(1)}s] ${m}`);
if (!BIN || !MACSIM) { console.error('BIN and MACSIM are required'); process.exit(2); }

fs.mkdirSync(configDir, { recursive: true });
fs.writeFileSync(`${configDir}/config.json`, JSON.stringify({ gateway: { listen: `127.0.0.1:${GWPORT}` } }), { mode: 0o600 });
const tokenFile = `${stateDir}/token`;
// serve's output goes to a fresh directory: sandbox PIDs repeat, so a PID-named
// log would append to an earlier run's. It is kept only when the probe fails.
const logDir = fs.mkdtempSync(path.join(os.tmpdir(), 'health-stall-'));
const log = fs.openSync(path.join(logDir, 'serve.log'), 'w');
const children = [];
const serve = spawn(BIN, ['serve', '--port', String(PORT), '--token-file', tokenFile], { stdio: ['ignore', log, log] });
children.push(serve);
const stopped = new Set();
const cleanup = () => {
  for (const pid of stopped) { try { process.kill(pid, 'SIGCONT'); } catch { /* gone */ } }
  for (const c of children) { try { c.kill('SIGTERM'); } catch { /* gone */ } }
  if (process.exitCode) console.error('serve log: ' + path.join(logDir, 'serve.log'));
  else fs.rmSync(logDir, { recursive: true, force: true });
};
process.on('exit', cleanup);
const token = () => fs.readFileSync(tokenFile, 'utf8').trim();
const direct = `http://127.0.0.1:${PORT}`;
const timed = async (url, headers, ms = 15000) => {
  const start = Date.now();
  try {
    const r = await fetch(url, { headers, signal: AbortSignal.timeout(ms) });
    const body = await r.text();
    return { ms: Date.now() - start, status: r.status, body };
  } catch (e) { return { ms: Date.now() - start, error: String(e.name || e) }; }
};
for (let i = 0; i < 120; i++) {
  if (fs.existsSync(tokenFile)) { const r = await timed(direct + '/api/health', { Authorization: `Bearer ${token()}` }); if (r.status === 200) break; }
  await sleep(500);
}
say('argo up');

// The one ptyd of this sandbox: its PID namespace holds only what this run started.
const ptyds = fs.readdirSync('/proc').filter((p) => /^\d+$/.test(p)).filter((p) => {
  try { return fs.readFileSync(`/proc/${p}/cmdline`, 'utf8').split('\0').slice(1, 2)[0] === 'ptyd'; } catch { return false; }
});
if (ptyds.length !== 1) { console.error('expected exactly one ptyd in the sandbox, found ' + ptyds.length); process.exit(3); }
const ptyd = +ptyds[0];

const pairing = spawnSync(BIN, ['pair', '--no-qr', '--host', '127.0.0.1'], { encoding: 'utf8', timeout: 30000 });
const code = (pairing.stdout + pairing.stderr).match(/(?:argo1|loom1):\S+/)?.[0];
if (!code) { console.error('no pairing code: ' + pairing.stdout + pairing.stderr); process.exit(4); }
const mac = spawn(MACSIM, ['--code', code, '--rtt', `${RTT}ms`, '--jitter', `${Math.round(RTT / 5)}ms`], { stdio: ['ignore', 'pipe', 'inherit'] });
children.push(mac);
const ctl = await new Promise((resolve, reject) => {
  let buf = '';
  mac.stdout.on('data', (d) => { buf += d; const m = buf.match(/ctl=(\S+)/); if (m) resolve(`http://${m[1]}`); });
  setTimeout(() => reject(new Error('macsim did not start')), 30000);
});
await fetch(ctl + '/hello');

const health = async (label) => {
  const direct1 = await timed(direct + '/api/health', { Authorization: `Bearer ${token()}` });
  const body = direct1.body ? JSON.parse(direct1.body) : {};
  say(`${label}: direct GET /api/health -> ${direct1.status ?? direct1.error} in ${direct1.ms} ms (ptyd: ${body.ptyd})`);
  const h = await (await fetch(ctl + '/health?total=20&each=3')).json();
  say(`${label}: Mac health wait (3 s per probe, 20 s in all) -> ${h.ok ? 'OK' : 'FAILED'} after ${Math.round(h.ms)} ms, ${h.attempts.length} probes: ` +
    h.attempts.map((a) => (a.err ? `fail ${Math.round(a.ms)} ms (${a.err.replace(/^.*?: /, '').slice(0, 40)})` : `ok ${Math.round(a.ms)} ms`)).join('; '));
  return { direct: direct1, mac: h };
};
const out = { rtt: RTT, ptyd };
out.healthy = await health('ptyd answering');
process.kill(ptyd, 'SIGSTOP'); stopped.add(ptyd);
say(`ptyd ${ptyd} stopped (SIGSTOP): it still accepts connections, and says nothing`);
out.stalled = await health('ptyd stalled');
const ctlBefore = await (await fetch(ctl + '/stats')).json();
say(`while stalled the control stream stayed up: ${ctlBefore.tunnel.controlDowns} drops, ${ctlBefore.tunnel.controlUps} hello`);
process.kill(ptyd, 'SIGCONT'); stopped.delete(ptyd);
await sleep(500);
out.resumed = await health('ptyd resumed');
fs.writeFileSync(env('OUT', path.join(os.tmpdir(), 'health-stall.json')), JSON.stringify(out, null, 1));
process.exit(0);

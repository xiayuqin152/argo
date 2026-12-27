// In-tree hook relay for E2E fake Agent CLIs.
//
// VerifyAgentRunCaller requires hook invocations for a live managed run to
// originate from a descendant of the `_agent <run>` wrapper recorded in
// runtime.json. Fake CLIs spawn this helper as a direct child process so E2E
// assertions can trigger hook payloads from inside the managed process tree.
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';

const argoBin = process.argv[2];
const stateHome = process.env.XDG_STATE_HOME || '';
const runID = process.env.LOOM_RUN_ID || '';
if (!argoBin || !path.isAbsolute(argoBin) || !stateHome || !runID) {
  process.exit(0);
}

const initialPPID = process.ppid;
const sessionDir = path.join(stateHome, 'loom', 'sessions', runID);
const relayDir = path.join(stateHome, 'loom', '.e2e-hooks', runID);
fs.mkdirSync(relayDir, { recursive: true, mode: 0o700 });

function parentAlive() {
  if (process.ppid !== initialPPID || initialPPID <= 1) return false;
  try {
    process.kill(initialPPID, 0);
    return true;
  } catch {
    return false;
  }
}

for (const sig of ['SIGTERM', 'SIGINT', 'SIGHUP']) {
  process.on(sig, () => process.exit(0));
}

function runtimeReady() {
  try {
    const launchID = process.env.LOOM_LAUNCH_ID || '';
    if (launchID) {
      const mf = JSON.parse(fs.readFileSync(path.join(sessionDir, 'manifest.json'), 'utf8'));
      if (mf?.launch_id && mf.launch_id !== launchID) process.exit(0);
    }
    const raw = fs.readFileSync(path.join(sessionDir, 'runtime.json'), 'utf8');
    const rt = JSON.parse(raw);
    return Number.isInteger(rt?.pid) && rt.pid > 0 && rt.exited == null && (!launchID || !rt.launch_id || rt.launch_id === launchID);
  } catch {
    return false;
  }
}

function drainOnce() {
  if (!parentAlive()) process.exit(0);
  if (!runtimeReady()) return;
  let names;
  try {
    names = fs.readdirSync(relayDir).filter((n) => n.startsWith('req-') && n.endsWith('.json')).sort();
  } catch {
    return;
  }
  for (const name of names) {
    if (!parentAlive()) process.exit(0);
    const id = name.slice('req-'.length, -'.json'.length);
    const reqFile = path.join(relayDir, name);
    const claimFile = path.join(relayDir, `claim-${id}-${process.pid}.json`);
    try {
      fs.renameSync(reqFile, claimFile);
    } catch {
      continue;
    }
    let payload = '';
    try {
      const parsed = JSON.parse(fs.readFileSync(claimFile, 'utf8'));
      payload = typeof parsed.input === 'string' ? parsed.input : JSON.stringify(parsed.input ?? {});
    } catch (err) {
      writeReply(id, { status: 1, stdout: '', stderr: String(err) });
      safeUnlink(claimFile);
      continue;
    }
    safeUnlink(claimFile);
    const res = spawnSync(argoBin, ['hook'], {
      env: process.env,
      input: payload,
      encoding: 'utf8',
      timeout: 10000,
    });
    writeReply(id, {
      status: res.status ?? 1,
      stdout: res.stdout || '',
      stderr: res.stderr || (res.error ? String(res.error) : ''),
    });
  }
}

function writeReply(id, obj) {
  const tmp = path.join(relayDir, `res-${id}-${process.pid}.tmp`);
  const out = path.join(relayDir, `res-${id}.json`);
  try {
    fs.writeFileSync(tmp, JSON.stringify(obj), { mode: 0o600 });
    fs.renameSync(tmp, out);
  } catch {
    safeUnlink(tmp);
  }
}

function safeUnlink(file) {
  try { fs.unlinkSync(file); } catch { /* already gone */ }
}

setInterval(drainOnce, 15);
drainOnce();

// Private fake processes only: no installed browser, daemon or agent CLI.
import fs from 'node:fs';
import path from 'node:path';
import { spawn } from 'node:child_process';
const resources = await import(process.env.ARGO_RESOURCE_MODULE || new URL('../../test-resources.mjs', import.meta.url));
const { trackTestEnv, registerProcess, recordOwned, registerDisposer, processIdentity } = resources;
const dir = process.argv[3], mode = process.argv[2];
const base = path.join(dir, 'fixture');
fs.mkdirSync(base, { mode: 0o700 });
const env = { ...process.env, HOME: base, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'), XDG_DATA_HOME: path.join(base, 'data'), XDG_CACHE_HOME: path.join(base, 'cache'), XDG_RUNTIME_DIR: path.join(base, 'run') };
trackTestEnv(env, { root: base });
const child = spawn(process.execPath, ['-e', `
  const {spawn}=require('node:child_process');
  const child=spawn(process.execPath,['-e','setInterval(()=>{},1000)'],{env:process.env,detached:true,stdio:'ignore'});
  child.unref();setInterval(()=>{},1000);
`], { env, stdio: 'ignore', detached: true });
registerProcess(child, env); child.unref();
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));
let owned;
for (const deadline = Date.now() + 10000; ; await sleep(10)) {
  owned = recordOwned(env);
  if (owned.size >= 2) break;
  if (Date.now() > deadline) throw new Error('fake descendants did not initialize');
}
if (mode === 'registry-temp') fs.writeFileSync(path.join(env.ARGO_E2E_REGISTRY, 'watchers', `uncommitted-${process.pid}.json.tmp`), '{');
let profile;
if (mode === 'browser-init') {
  const { launchChrome } = await import('../../cdp.mjs');
  const chrome = await launchChrome();
  profile = chrome.profile;
  owned.set(chrome.proc.pid, processIdentity(chrome.proc.pid));
  const renderer = JSON.parse(fs.readFileSync(path.join(profile, 'renderer.json'), 'utf8'));
  owned.set(renderer.pid, renderer);
  for (const [pid, identity] of recordOwned({ XDG_STATE_HOME: path.join(profile, 'state') })) owned.set(pid, identity);
}
fs.writeFileSync(path.join(dir, 'ready.tmp'), JSON.stringify({ base, profile, tools: process.env.PATH.split(path.delimiter).at(-1), processes: [...owned.values()], phase: 'resources-ready' }));
fs.renameSync(path.join(dir, 'ready.tmp'), path.join(dir, 'ready.json'));
if (mode === 'initialization') throw new Error('injected initialization failure after resources ready');
if (mode === 'assertion') throw new Error('injected assertion failure after resources ready');
if (mode === 'browser-init') {
  const { connectPage } = await import('../../cdp.mjs');
  // This is the image-diff gap: CDP initialization fails after launchChrome
  // succeeded, before the caller could attach its own close callback.
  await connectPage(Number(fs.readFileSync(path.join(profile, 'port'), 'utf8')));
}
if (mode === 'close-error') {
  registerDisposer(() => { throw new Error('injected close failure'); });
  registerDisposer(() => fs.writeFileSync(path.join(dir, 'later-disposer'), 'closed'));
}
if (mode === 'hang') setInterval(() => {}, 1000);

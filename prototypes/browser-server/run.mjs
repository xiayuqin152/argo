import fs from 'node:fs';
import path from 'node:path';
import { startServer } from './server.mjs';
import { startFixture } from './fixture.mjs';

process.umask(0o077);
const arg=process.argv.indexOf('--state');
const root=path.resolve(new URL('.runs/',import.meta.url).pathname);
fs.mkdirSync(root,{recursive:true,mode:0o700});
const stateDir=arg === -1 ? fs.mkdtempSync(path.join(root,'demo-')) : path.resolve(process.argv[arg+1]);
fs.mkdirSync(stateDir,{recursive:true,mode:0o700});
const fixtureFile=path.join(stateDir,'fixture.json');
const fixture=await startFixture(fs.existsSync(fixtureFile)?JSON.parse(fs.readFileSync(fixtureFile)):{});
fs.writeFileSync(fixtureFile,JSON.stringify({port:fixture.port}),{mode:0o600});
let server;
try { server=await startServer({stateDir,fixtureURL:fixture.url}); }
catch(e) { await fixture.close(); throw e; }
console.log(`Private prototype state/logs: ${stateDir}`);
for (const [w,c] of Object.entries(server.credentials)) console.log(`${w}: ${server.origin}/w/${w}/?t=${c.viewer}`);
console.log('Loopback only. Remote use requires an authenticated tunnel; gateway integration is not implemented. Ctrl+C closes only this prototype Chromium; profiles/tabs remain in --state.');
let closing=false;
async function stop() { if (closing) return; closing=true; await server.close(); await fixture.close(); console.log('Own Chromium exited; cleanup.json recorded.'); }
for (const signal of ['SIGINT','SIGTERM']) process.on(signal,() => stop().catch(e => { console.error(e); process.exitCode=1; }));

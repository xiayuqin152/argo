import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawn, spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { processIdentity, signalIdentity, disposeAll } from '../test-resources.mjs';
import { removeFixtureTree } from './fixtures/resource-fix2-cleanup.mjs';
const dev = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const same = (a,b) => Boolean(a && b && a.pid===b.pid && a.start===b.start && a.uid===b.uid && a.boot===b.boot);
const sleep = ms => new Promise(r=>setTimeout(r,ms));
const exists = p => { try { fs.lstatSync(p); return true; } catch(error) { if(error.code==='ENOENT')return false; throw error; } };
const read = p => fs.existsSync(p) ? JSON.parse(fs.readFileSync(p,'utf8')) : null;
async function until(fn, message) { for(let end=Date.now()+30000;;await sleep(20)) { const x=fn(); if(x)return x; if(Date.now()>end)throw Error(message); } }
function start(args,env) {
  const child=spawn(args[0],args.slice(1),{env,stdio:['ignore','pipe','pipe']});
  const identity=processIdentity(child.pid); let output='';
  child.stdout.on('data',b=>output+=b);child.stderr.on('data',b=>output+=b);
  const wait=new Promise((resolve,reject)=>{child.once('error',reject);child.once('exit',(code,signal)=>resolve({code,signal}));});
  return {identity,wait,output:()=>output};
}
function descendants(owner) {
  const all=new Map(fs.readdirSync('/proc').map(name=>processIdentity(Number(name))).filter(Boolean).map(identity=>[identity.pid,identity]));
  const found=new Map([[owner.pid,owner]]);
  let added;
  do{
    added=false;
    for(const identity of all.values())if(!found.has(identity.pid)&&same(found.get(identity.ppid),all.get(identity.ppid))){found.set(identity.pid,identity);added=true;}
  }while(added);
  return [...found.values()];
}
function fixture(t) {
  const dir=fs.mkdtempSync(path.join(os.tmpdir(),'argo-fix2-'));
  const home=path.join(dir,'private');fs.mkdirSync(home,{mode:0o700});
  const env={...process.env,HOME:home,XDG_CONFIG_HOME:path.join(home,'config'),XDG_STATE_HOME:path.join(home,'state'),XDG_DATA_HOME:path.join(home,'data'),XDG_CACHE_HOME:path.join(home,'cache'),XDG_RUNTIME_DIR:path.join(home,'run'),TMPDIR:dir,E2E_LOGDIR:path.join(dir,'logs'),E2E_TIMEOUT:'20'};
  for(const key of Object.keys(env)) if(key.startsWith('ARGO_E2E_')||key==='NODE_TEST_CONTEXT'||key==='NODE_OPTIONS')delete env[key];
  const binary=path.join(dir,'caller-argo');fs.writeFileSync(binary,'#!/bin/sh\nexit 0\n',{mode:0o700});env.LOOM_CHROME=binary;
  const children=[],captured=new Map(),cancelErrors=[];
  const abort=()=>{
    for(const c of children)try{c.capture();}catch(error){cancelErrors.push(error);}
    for(const c of children)try{signalIdentity(c.identity,'SIGKILL');}catch(error){cancelErrors.push(error);}
  };
  t.signal.addEventListener('abort',abort,{once:true});
  let closing;
  t.after(()=>closing||=(async()=>{
    t.signal.removeEventListener('abort',abort);abort();
    const errors=[...cancelErrors];
    try{await disposeAll(children.map(c=>()=>c.wait));}catch(error){errors.push(error);}
    try{await until(()=>[...captured.values()].every(identity=>!same(identity,processIdentity(identity.pid))),'verification left its owned processes alive');}
    catch(error){
      errors.push(error);
      for(const identity of captured.values())try{signalIdentity(identity,'SIGKILL');}catch(failure){errors.push(failure);}
      try{await until(()=>[...captured.values()].every(identity=>!same(identity,processIdentity(identity.pid))),'emergency verification cleanup did not finish');}catch(failure){errors.push(failure);}
    }
    if(errors.length){t.diagnostic(`verification journal retained: ${dir}`);throw new AggregateError(errors,'verification cleanup failed');}
    removeFixtureTree(dir);
  })());
  return {dir,env,binary,start(args,extra={}) {
    if(t.signal.aborted)throw t.signal.reason;
    const c=start(args,{...env,...extra});
    c.capture=()=>{if(same(c.identity,processIdentity(c.identity.pid)))for(const identity of descendants(c.identity))captured.set(identity.pid,identity);};
    children.push(c);return c;
  }};
}
async function suiteRoot(c) {
  return until(()=>{if(!same(c.identity,processIdentity(c.identity.pid)))throw Error(c.output());
    const args=fs.readFileSync(`/proc/${c.identity.pid}/cmdline`,'utf8').split('\0');
    if(!args[1]?.endsWith('/runner.sh'))return null;
    const root=path.dirname(args[1]);const record=read(path.join(root,'watchers',`${c.identity.pid}-${c.identity.start}.json`));
    if(!record?.watcher)return null;
    c.capture();return {root,watcher:record.watcher};
  },'suite watcher not ready');
}
async function stopped(identity) {await until(()=>!same(identity,processIdentity(identity.pid)),`process remains ${JSON.stringify(identity)}`);}

test('fixture cleanup removes read-only module caches without following symlinks',t=>{
  const dir=fs.mkdtempSync(path.join(os.tmpdir(),'argo-fix2-cleanup-')),outside=fs.mkdtempSync(path.join(os.tmpdir(),'argo-fix2-outside-'));
  const moduleDir=path.join(dir,'private/go/pkg/mod/example.com/module@v1.0.0'),cacheDir=path.join(moduleDir,'.github'),kept=path.join(outside,'keep');
  fs.mkdirSync(cacheDir,{recursive:true});fs.writeFileSync(path.join(cacheDir,'cache'),'cache');fs.writeFileSync(kept,'keep');
  fs.chmodSync(cacheDir,0o555);fs.chmodSync(moduleDir,0o555);fs.chmodSync(outside,0o500);fs.symlinkSync(outside,path.join(dir,'outside'));
  t.after(()=>{if(exists(outside))fs.chmodSync(outside,0o700);fs.rmSync(outside,{recursive:true,force:true});});
  try{
    removeFixtureTree(dir);
    assert.equal(exists(dir),false);
    assert.equal(fs.readFileSync(kept,'utf8'),'keep');
    assert.equal(fs.statSync(outside).mode&0o777,0o500,'the symlink target mode must remain unchanged');
  }finally{if(exists(dir))removeFixtureTree(dir);}
});

test('the suite job limit excludes the watcher and serializes -j1 scenarios', {timeout:60000}, async t => {
  const f = fixture(t), marker = path.join(f.dir, 'active');
  const probes = ['first', 'second'].map(name => {
    const probe = path.join(f.dir, name + '.mjs');
    fs.writeFileSync(probe, `import fs from 'node:fs';
      const marker = ${JSON.stringify(marker)};
      fs.writeFileSync(marker, '', {flag: 'wx'});
      await new Promise(resolve => setTimeout(resolve, 1300));
      fs.unlinkSync(marker);
    `);
    return probe;
  });
  const c = f.start(['bash', path.join(dev, 'run-e2e.sh'), '--loomd', f.binary, '-j1', ...probes]);
  assert.equal((await c.wait).code, 0, c.output());
  assert.match(c.output(), /PASS=2 FAIL=0/);
});

test('script exit zero with detached residual fails the real Bash controller', {timeout:60000},async t=>{
  const f=fixture(t), probe=path.join(f.dir,'leak.mjs'),ready=path.join(f.dir,'child.json');
  fs.writeFileSync(probe,`import {spawn} from 'node:child_process';import fs from 'node:fs';import {processIdentity} from '${dev}/test-resources.mjs';
const child=spawn(process.execPath,['-e','setInterval(()=>{},1000)'],{env:process.env,detached:true,stdio:'ignore'});child.unref();fs.writeFileSync(${JSON.stringify(ready)},JSON.stringify(processIdentity(child.pid)));`);
  const c=f.start(['bash',path.join(dev,'run-e2e.sh'),'--loomd',f.binary,'-j1',probe]);
  const identity=await until(()=>read(ready),'leak fixture not initialized');
  const status=await c.wait;await stopped(identity);
  assert.notEqual(status.code,0,c.output());assert.match(c.output(),/FAIL=1/);
});

test('script exit zero with an observed envless descendant fails the real Bash controller',{timeout:60000},async t=>{
  const f=fixture(t),ready=path.join(f.dir,'envless.json'),observed=path.join(f.dir,'observed.json'),release=path.join(f.dir,'release');
  const leader=path.join(f.dir,'leader.mjs'),probe=path.join(f.dir,'envless.mjs'),preload=path.join(f.dir,'observe.cjs');
  fs.writeFileSync(preload,`const fs=require('node:fs');const read=fs.readFileSync;
if(process.argv[2]==='--watch'&&!JSON.parse(read(require('node:path').join(process.argv[3],'owner.json'),'utf8')).pollOwner){let scheduled=false;fs.readFileSync=function(file,...args){const result=read.call(this,file,...args);if(!scheduled&&fs.existsSync(${JSON.stringify(ready)})){const child=JSON.parse(read(${JSON.stringify(ready)},'utf8'));if(String(file)==='/proc/'+child.pid+'/environ'){scheduled=true;setTimeout(()=>fs.writeFileSync(${JSON.stringify(observed)},JSON.stringify(child)),0);}}return result;};}`);
  fs.writeFileSync(leader,`import fs from 'node:fs';import {spawn} from 'node:child_process';import {processIdentity} from '${dev}/test-resources.mjs';
const child=spawn(process.execPath,['-e','setInterval(()=>{},1000)'],{env:{},detached:true,stdio:'ignore'});child.unref();fs.writeFileSync(${JSON.stringify(ready)},JSON.stringify(processIdentity(child.pid)));
const timer=setInterval(()=>{if(fs.existsSync(${JSON.stringify(release)}))clearInterval(timer);},10);`);
  fs.writeFileSync(probe,`import fs from 'node:fs';import {spawn} from 'node:child_process';import {once} from 'node:events';
const leader=spawn(process.execPath,[${JSON.stringify(leader)}],{env:process.env,stdio:'inherit'});const exited=once(leader,'exit');
while(!fs.existsSync(${JSON.stringify(observed)}))await new Promise(r=>setTimeout(r,10));fs.writeFileSync(${JSON.stringify(release)},'');await exited;`);
  const c=f.start(['bash',path.join(dev,'run-e2e.sh'),'--loomd',f.binary,'-j1',probe],{NODE_OPTIONS:'--require='+preload});
  const identity=await until(()=>read(observed),'watcher never observed the envless child: '+c.output());
  try{
    assert.equal(fs.readFileSync(`/proc/${identity.pid}/environ`,'utf8'),'','the child has no run marker');
    const status=await c.wait;await stopped(identity);
    assert.notEqual(status.code,0,c.output());assert.match(c.output(),/FAIL=1/);
  }finally{signalIdentity(identity,'SIGKILL');await stopped(identity);}
});

test('ancestor cleanup preserves a watcher captured before its exec environment',{timeout:60000},async t=>{
  const f=fixture(t),target=path.join(f.dir,'target.json'),observed=path.join(f.dir,'observed.json');
  const receipt=path.join(f.dir,'receipt.json'),preload=path.join(f.dir,'watcher-env.cjs'),probe=path.join(f.dir,'nested.mjs');
  fs.writeFileSync(preload,`const fs=require('node:fs'),path=require('node:path'),read=fs.readFileSync;
if(process.argv[2]==='--watch'){
 const root=process.argv[3],owner=JSON.parse(read(path.join(root,'owner.json'),'utf8'));
 if(read('/proc/'+owner.pid+'/cmdline','utf8').split('\\0').includes('--run')){
  const marker=JSON.parse(read(path.join(root,'resources.json'),'utf8'))[0].marker;
  let reads=0;
  fs.readFileSync=function(file,...args){
   const value=read.call(this,file,...args);
   const child=fs.existsSync(${JSON.stringify(target)})?JSON.parse(read(${JSON.stringify(target)},'utf8')):null;
   if(child&&String(file)==='/proc/'+child.pid+'/environ'&&reads<2){
    reads++;
    const inherited=String(value).split('\\0').filter(x=>x&&!x.startsWith('ARGO_E2E_RESOURCE_WATCHER=')&&!x.startsWith('ARGO_E2E_RUN=')).concat(marker.key+'='+marker.value,'').join('\\0');
    if(reads===2)setTimeout(()=>fs.writeFileSync(${JSON.stringify(observed)},JSON.stringify(child)),0);
    return Buffer.isBuffer(value)?Buffer.from(inherited):inherited;
   }
   return value;
  };
 }
}`);
  fs.writeFileSync(probe,`import fs from 'node:fs';import path from 'node:path';import {spawn} from 'node:child_process';import {once} from 'node:events';
import {processIdentity} from '${dev}/test-resources.mjs';
const child=spawn(process.execPath,[${JSON.stringify(path.join(dev,'test/fixtures/resource-owner.mjs'))},'hang',${JSON.stringify(f.dir)}],{env:process.env,stdio:'inherit'}),exited=once(child,'exit');
while(!fs.existsSync(${JSON.stringify(path.join(f.dir,'ready.json'))}))await new Promise(r=>setTimeout(r,10));
const identity=processIdentity(child.pid),journal=path.join(process.env.ARGO_E2E_REGISTRY,'watchers',child.pid+'-'+identity.start+'.json');
fs.writeFileSync(${JSON.stringify(target)},JSON.stringify(JSON.parse(fs.readFileSync(journal,'utf8')).watcher));
await exited;`);
  const c=f.start([process.execPath,path.join(dev,'test-resources.mjs'),'--run','20',process.execPath,probe],{
    NODE_OPTIONS:'--require='+preload,ARGO_E2E_RESOURCE_RECEIPT:receipt,
  });
  const watcher=await until(()=>read(observed),'ancestor did not observe the controlled watcher handoff: '+c.output());
  c.capture();
  assert.ok(signalIdentity(c.identity,'SIGTERM'));
  assert.notEqual((await c.wait).code,0,c.output());
  const result=await until(()=>{const value=read(receipt);return value?.owner.pid===c.identity.pid&&value;},'ancestor did not finish its cleanup receipt');
  await stopped(watcher);
  assert.deepEqual(result.errors,[],c.output());
  assert.equal(fs.existsSync(path.join(f.dir,'fixture')),false,'the descendant watcher removes its private HOME before ancestor cleanup finishes');
});

test('verification teardown awaits its suite watcher before deleting the journal',{timeout:60000},async t=>{
  let cleanup,suite;
  const f=fixture({after(fn){cleanup=fn;},signal:t.signal,diagnostic:message=>t.diagnostic(message)});
  const hold=path.join(f.dir,'hold'),blocked=path.join(f.dir,'blocked'),preload=path.join(f.dir,'slow-watch.cjs'),probe=path.join(f.dir,'hang.mjs');
  t.after(async()=>{try{await cleanup();}finally{if(suite){signalIdentity(suite.watcher,'SIGKILL');await stopped(suite.watcher);}removeFixtureTree(f.dir);}});
  fs.writeFileSync(preload,`const fs=require('node:fs');const read=fs.readFileSync;
if(process.argv[2]==='--watch'&&JSON.parse(read(require('node:path').join(process.argv[3],'owner.json'),'utf8')).pollOwner){let held=false;fs.readFileSync=function(file,...args){if(!held&&String(file).endsWith('/owner.json')&&fs.existsSync(${JSON.stringify(hold)})){held=true;fs.writeFileSync(${JSON.stringify(blocked)},'');Atomics.wait(new Int32Array(new SharedArrayBuffer(4)),0,0,500);}return read.call(this,file,...args);};}`);
  fs.writeFileSync(probe,'setInterval(()=>{},1000);');
  const c=f.start(['bash',path.join(dev,'run-e2e.sh'),'--loomd',f.binary,'-j1',probe],{NODE_OPTIONS:'--require='+preload});
  suite=await suiteRoot(c);fs.writeFileSync(hold,'');await until(()=>fs.existsSync(blocked),'watcher did not reach the controlled wait');
  await cleanup();
  assert.equal(same(suite.watcher,processIdentity(suite.watcher.pid)),false,'teardown must await its exact watcher before removing the journal');
  assert.equal(fs.existsSync(f.dir),false);
});

test('the suite admits a fully idle host when top prints ni,100.0 id without a space', { timeout: 30000 }, async t => {
  const f = fixture(t);
  const probe = path.join(f.dir, 'idle.mjs');
  fs.writeFileSync(probe, '');
  fs.writeFileSync(path.join(f.dir, 'top'), `#!/bin/sh
echo top
echo Tasks
echo '%Cpu(s):  0.0 us,  0.0 sy,  0.0 ni,100.0 id,  0.0 wa'
`, { mode: 0o700 });
  fs.writeFileSync(path.join(f.dir, 'free'), "#!/bin/sh\necho 'Mem: 1000 500 500'\n", { mode: 0o700 });
  const c = f.start(['bash', path.join(dev, 'run-e2e.sh'), '--loomd', f.binary, '-j1', probe], { PATH: f.dir + ':' + f.env.PATH });
  await until(() => /waiting for CPU idle|PASS=/.test(c.output()), 'headroom check did not finish');
  assert.doesNotMatch(c.output(), /waiting for CPU idle/);
  assert.equal((await c.wait).code, 0, c.output());
  assert.match(c.output(), /PASS=1 FAIL=0/);
});

test('suite KILL reclaims the unpublished HOME and releases the port lease',{timeout:60000},async t=>{
  const f=fixture(t),ready=path.join(f.dir,'window.json');
  // Hold the actual binary-copy operation, after HOME exists and before controller startup.
  {
    const bin=path.join(f.dir,'tools');fs.mkdirSync(bin);const cp=path.join(bin,'cp');
    fs.writeFileSync(cp,`#!/bin/bash\nif [[ "$2" == */bin/argo ]]; then\n  printf '{"resource":"%s"}' "$(dirname "$(dirname "$2")")" > '${ready}'\n  exec /bin/sleep 60\nfi\nexec /bin/cp "$@"\n`,{mode:0o700});
    f.env.PATH=bin+':'+process.env.PATH;
  }
  const c=f.start(['bash',path.join(dev,'run-e2e.sh'),'--loomd',f.binary,'-j1','e2e-resource-lifecycle.mjs']);
  const suite=await suiteRoot(c),window=await until(()=>read(ready),'publication window not reached: '+c.output());
  assert.ok(fs.existsSync(window.resource),'the allocation must exist before cancellation');
  const dir = `/proc/${c.identity.pid}/fd`;
  const lock = fs.readdirSync(dir).map(fd => fs.readlinkSync(path.join(dir, fd)))
    .find(file => file.startsWith(`/tmp/loom-test-ports-${process.getuid()}/chunk-`));
  assert.ok(lock, 'the Bash suite holds the same port lease as Go, even with private TMPDIR');
  const acquire = () => f.start(['flock', '-n', '-E', '75', lock, 'true']).wait;
  assert.equal((await acquire()).code, 75);
  const waiter = f.start(['flock', '-w', '25', lock, 'true']);
  assert.ok(signalIdentity(c.identity,'SIGKILL'));await c.wait;await stopped(suite.watcher);
  assert.equal(exists(window.resource),false,`unpublished HOME leaked: ${window.resource}`);
  assert.equal((await waiter.wait).code, 0, 'the lease is available after cleanup');
  assert.equal(fs.existsSync(suite.root),false);
  assert.deepEqual(fs.readdirSync(f.dir).filter(name=>name.startsWith('argo-e2e-tools-')),[],'cancelled helper tool directories must remain inside the recoverable suite boundary');
});

test('concurrent suites isolate all artifacts under a shared caller LOGDIR',{timeout:120000},async t=>{
  for(const mode of ['given','build'])await t.test(mode,async st=>{
    const f=fixture(st);fs.mkdirSync(f.env.E2E_LOGDIR);const keep=path.join(f.env.E2E_LOGDIR,'caller.txt');fs.writeFileSync(keep,'keep');
    const original=fs.statSync(f.binary),tools=path.join(f.dir,'tools');fs.mkdirSync(tools);
    fs.writeFileSync(path.join(tools,'go'),`#!/bin/sh
while [ "$#" -gt 0 ]; do
  if [ "$1" = -o ]; then shift; out="$1"; break; fi
  shift
done
exec /bin/cp '${f.binary}' "$out"
`,{mode:0o700});
    f.env.PATH=tools+':'+process.env.PATH;
    const probe=path.join(f.dir,'artifact.mjs');fs.writeFileSync(probe,`import fs from 'node:fs';import path from 'node:path';const shots=process.argv[process.argv.indexOf('--shots')+1];fs.mkdirSync(shots,{recursive:true});fs.writeFileSync(path.join(shots,'owner'),process.env.ARGO_E2E_SUITE_RUN);console.log(process.env.ARGO_E2E_SUITE_RUN);`);
    const args=['bash',path.join(dev,'run-e2e.sh'),...(mode==='given'?['--loomd',f.binary]:[]),'-j1',probe];
    const a=f.start(args),b=f.start(args);const statuses=await Promise.all([a.wait,b.wait]);
    for(const status of statuses)assert.equal(status.code,0,a.output()+b.output());
    const logs=fs.readdirSync(f.env.E2E_LOGDIR,{recursive:true}).filter(p=>p.endsWith('artifact-0.log'));
    assert.equal(logs.length,2,'each suite must retain its own log');
    const contents=logs.map(p=>fs.readFileSync(path.join(f.env.E2E_LOGDIR,p),'utf8'));assert.notEqual(contents[0],contents[1]);
    const shots=fs.readdirSync(f.env.E2E_LOGDIR,{recursive:true}).filter(p=>p.endsWith('artifact.mjs/owner'));assert.equal(shots.length,2);
    const builds=fs.readdirSync(f.env.E2E_LOGDIR,{recursive:true}).filter(p=>p.endsWith('/argo'));assert.equal(builds.length,mode==='build'?2:0);
    assert.equal(fs.readFileSync(keep,'utf8'),'keep');assert.equal(fs.readFileSync(f.binary,'utf8'),'#!/bin/sh\nexit 0\n');
    assert.equal(fs.statSync(f.binary).mtimeMs,original.mtimeMs,'caller binary is read-only input');
  });
});

for(const mode of ['given','build','cancel'])test(`standalone binary resource ownership: ${mode}`,{timeout:60000},async t=>{
  const f=fixture(t),probe=path.join(f.dir,'binary.mjs'),ready=path.join(f.dir,'build.json'),preload=path.join(f.dir,'build.cjs');
  fs.writeFileSync(preload,`const cp=require('node:child_process'),fs=require('node:fs'),orig=cp.execFileSync;cp.execFileSync=function(file,args,opts){if(args[0]!=='build')return orig(file,args,opts);const script="const fs=require('node:fs');fs.writeFileSync(process.argv[1],JSON.stringify({pid:process.pid,env:process.env,binary:process.argv[2]}));"+${JSON.stringify(mode==='cancel'?"setInterval(()=>{},1000)":"fs.writeFileSync(process.argv[2],'fake-built');")};return orig(process.execPath,['-e',script,${JSON.stringify(ready)},args[args.indexOf('-o')+1]],opts);};require('node:module').syncBuiltinESMExports();`);
  fs.writeFileSync(probe,`import fs from 'node:fs';import {loomdBinary,finishResources} from '${dev}/e2e-args.mjs';const binary=loomdBinary(${JSON.stringify(mode==='given'?['--loomd',f.binary]:[])});console.log(binary);await finishResources();`);
  const c=f.start([process.execPath,probe],{NODE_OPTIONS:'--require='+preload});
  if(mode==='cancel'){
    const readyBuild=await until(()=>read(ready),'build never started: '+c.output());const identity=processIdentity(readyBuild.pid);
    c.capture();assert.ok(signalIdentity(c.identity,'SIGKILL'));await c.wait;
    try{await stopped(identity);await until(()=>!fs.existsSync(path.dirname(readyBuild.binary)),'cancelled build directory leaked');}
    finally{signalIdentity(identity,'SIGKILL');await stopped(identity);}
  }else{
    assert.equal((await c.wait).code,0,c.output());
    if(mode==='given')assert.deepEqual(fs.readdirSync(f.dir).filter(n=>n.startsWith('loom-e2e-bin-')),[],'given binary must not allocate a build directory');
    else{const b=read(ready);assert.ok(b.env.ARGO_E2E_RUN,'build must have an owner before spawn');assert.ok(b.env.XDG_STATE_HOME.startsWith(f.dir));assert.equal(fs.existsSync(path.dirname(b.binary)),false,'completed build directory leaked');}
  }
});

test('controller preserves the script failure and timeout codes in its cleanup receipt',{timeout:60000},async t=>{
  for(const mode of ['failure','timeout'])await t.test(mode,async st=>{
    const f=fixture(st),receipt=path.join(f.dir,'receipt.json');
    const code=mode==='failure'?"process.exitCode=37":"setInterval(()=>{},1000)";
    const c=f.start([process.execPath,path.join(dev,'test-resources.mjs'),'--run','2',process.execPath,'-e',code],{ARGO_E2E_RESOURCE_RECEIPT:receipt});
    assert.equal((await c.wait).code,mode==='failure'?37:124,c.output());
    const report=read(receipt);assert.deepEqual(report.errors,[]);assert.equal(report.completion.code,mode==='failure'?37:124);
    await stopped(report.watcher);
  });
});

test('a suite skips an occupied Go chunk without replacing its owner', {timeout:45000}, async t => {
  const f = fixture(t), probe = path.join(f.dir, 'chunk.mjs'), found = path.join(f.dir, 'port');
  fs.writeFileSync(probe, `import fs from 'node:fs'; fs.writeFileSync(${JSON.stringify(found)}, process.env.ARGO_E2E_PORT_BASE);`);
  const dir = `/tmp/loom-test-ports-${process.getuid()}`;
  fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  let fd, slot;
  for (let base = 9200; base >= 2000; base -= 400) {
    slot = path.join(dir, 'chunk-' + base);
    fd = fs.openSync(slot, 'a', 0o600);
    const lease = spawnSync('flock', ['-n', '-E', '75', '3'], { stdio: ['ignore', 'ignore', 'pipe', fd] });
    if (lease.status === 0) break;
    fs.closeSync(fd);
    fd = undefined;
    assert.equal(lease.status, 75, lease.stderr?.toString());
  }
  assert.ok(fd !== undefined, 'a free chunk for the simulated Go process');
  try {
    const c = f.start(['bash', path.join(dev,'run-e2e.sh'), '--loomd', f.binary, '-j1', probe]);
    assert.equal((await c.wait).code, 0, c.output());
    const base = Number(fs.readFileSync(found, 'utf8'));
    assert.ok(base >= 2000 && base <= 9200 && (base - 2000) % 400 === 0, `invalid base ${base}`);
    assert.notEqual(path.join(dir, 'chunk-' + base), slot);
    assert.equal((await f.start(['flock', '-n', '-E', '75', slot, 'true']).wait).code, 75);
  } finally {
    fs.closeSync(fd);
  }
});

for(const mode of ['watcher-start','journal-publish','owner-publish','resources-publish'])test(`binary startup fails before child creation on ${mode} failure`,{timeout:30000},async t=>{
  const f=fixture(t),probe=path.join(f.dir,'start.mjs'),preload=path.join(f.dir,'fail.cjs'),created=path.join(f.dir,'build-started');
  fs.writeFileSync(preload,`const fs=require('node:fs'),cp=require('node:child_process');
if(${JSON.stringify(mode)}==='watcher-start'&&process.argv[2]==='--watch')throw Error('controlled watcher initialization failure');
if(${JSON.stringify(mode)}==='journal-publish'&&process.argv[1]===${JSON.stringify(probe)}){const rename=fs.renameSync;fs.renameSync=function(a,b){if(String(b).includes('/watchers/'))throw Error('controlled journal publication failure');return rename(a,b);};}
if(process.argv[1]===${JSON.stringify(probe)}){const write=fs.writeFileSync,rename=fs.renameSync;fs.writeFileSync=function(file,...args){if(${JSON.stringify(mode)}==='owner-publish'&&String(file).endsWith('/owner.json'))throw Error('controlled owner publication failure');return write(file,...args);};fs.renameSync=function(a,b){if(${JSON.stringify(mode)}==='resources-publish'&&String(b).endsWith('/resources.json'))throw Error('controlled resources publication failure');return rename(a,b);};}
cp.execFileSync=function(){fs.writeFileSync(${JSON.stringify(created)},'unexpected');throw Error('build unexpectedly started');};require('node:module').syncBuiltinESMExports();`);
  fs.writeFileSync(probe,`import {loomdBinary} from '${dev}/e2e-args.mjs';loomdBinary([]);`);
  const c=f.start([process.execPath,probe],{NODE_OPTIONS:'--require='+preload});assert.notEqual((await c.wait).code,0,c.output());
  assert.equal(fs.existsSync(created),false,'no build may start without its ready watcher and published journal');
  assert.deepEqual(fs.readdirSync(f.dir).filter(n=>n.startsWith('argo-test-owner-')),[],'failed initialization must reclaim its exact owner root');
});

test('controller receipts retain the pre-fallback leak and independent cleanup errors',{timeout:45000},async t=>{
  for(const mode of ['residual','cleanup-error'])await t.test(mode,async st=>{
    const f=fixture(st),receipt=path.join(f.dir,'receipt.json'),preload=path.join(f.dir,'remove.cjs');
    fs.writeFileSync(preload,`if(process.argv[2]==='--watch'){const fs=require('node:fs'),rm=fs.rmSync;fs.rmSync=function(dir,...args){if(dir===${JSON.stringify(f.env.HOME)})throw Error('controlled disposer path error');return rm(dir,...args);};}`);
    const code=mode==='residual'?"const c=require('node:child_process').spawn(process.execPath,['-e','setInterval(()=>{},1000)'],{env:process.env,detached:true,stdio:'ignore'});c.unref()":"process.exitCode=37";
    const c=f.start([process.execPath,path.join(dev,'test-resources.mjs'),'--run','15',process.execPath,'-e',code],{ARGO_E2E_RESOURCE_RECEIPT:receipt,...(mode==='cleanup-error'?{NODE_OPTIONS:'--require='+preload}:{})});
    assert.equal((await c.wait).code,mode==='residual'?1:37,c.output());
    const report=read(receipt);assert.equal(report.completion.code,mode==='residual'?1:37);await stopped(report.watcher);
    if(mode==='residual'){
      assert.equal(report.completion.scriptCode,0);assert.equal(report.completion.residual.length,1);assert.deepEqual(report.errors,[]);
      for(const identity of report.completion.residual)assert.equal(same(identity,processIdentity(identity.pid)),false);
    }else{assert.match(report.errors.join(';'),/controlled disposer path error/);assert.ok(fs.existsSync(f.env.HOME));}
  });
});

test('completed legitimate disposers do not count as controller residuals',{timeout:30000},async t=>{
  const f=fixture(t),probe=path.join(f.dir,'disposed.mjs'),receipt=path.join(f.dir,'receipt.json');
  fs.writeFileSync(probe,`import {spawn} from 'node:child_process';import {trackTestEnv,registerProcess,registerDisposer,stopOwned} from '${dev}/test-resources.mjs';
trackTestEnv(process.env);const child=spawn(process.execPath,['-e','setInterval(()=>{},1000)'],{env:process.env,stdio:'ignore',detached:true});const identity=registerProcess(child,process.env);child.unref();registerDisposer(()=>stopOwned(new Map([[identity.pid,identity]]),process.env));`);
  const c=f.start([process.execPath,path.join(dev,'test-resources.mjs'),'--run','20',process.execPath,probe],{ARGO_E2E_RESOURCE_RECEIPT:receipt});
  assert.equal((await c.wait).code,0,c.output());const report=read(receipt);assert.deepEqual(report.completion.residual,[]);assert.deepEqual(report.errors,[]);await stopped(report.watcher);
});

test('suite watcher startup failure prevents allocations and preserves caller input',{timeout:30000},async t=>{
  const f=fixture(t),preload=path.join(f.dir,'watcher-fail.cjs');
  fs.writeFileSync(preload,"if(process.argv[2]==='--watch')throw Error('controlled suite watcher startup failure');");
  const c=f.start(['bash',path.join(dev,'run-e2e.sh'),'--loomd',f.binary,'-j1','e2e-resource-lifecycle.mjs'],{NODE_OPTIONS:'--require='+preload});
  assert.notEqual((await c.wait).code,0,c.output());assert.match(c.output(),/resource watcher exited before ready/);
  assert.deepEqual(fs.readdirSync(f.dir).filter(name=>name.startsWith('argo-e2e-harness-')),[]);
  assert.equal(fs.readFileSync(f.binary,'utf8'),'#!/bin/sh\nexit 0\n');
});

import test, {before, after} from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import os from 'node:os';
import {spawn, execFileSync} from 'node:child_process';
import {once} from 'node:events';

let runtime,home,config,file,mock,info,base,added,project,records;
const mkdir=p=>fs.mkdirSync(p,{recursive:true,mode:0o700});
const git=(cwd,...args)=>execFileSync('/usr/bin/git',['-c','user.name=fixture','-c','user.email=fixture@example.com',...args],{cwd,env:{PATH:'/usr/bin:/bin',HOME:home,GIT_CONFIG_NOSYSTEM:'1'},encoding:'utf8'}).trim();
const headers=()=>({Authorization:'Bearer '+info.token,'Content-Type':'application/json'});
async function request(method,p,body,status=200){const r=await fetch(base+p,{method,headers:headers(),body:body===undefined?undefined:JSON.stringify(body)});const value=await r.json();assert.equal(r.status,status,JSON.stringify(value));return value;}
const append=(p,status)=>request('POST','/api/projects/p/roots',{path:p},status);
const read=()=>JSON.parse(fs.readFileSync(file,'utf8'));
async function start(homePath=home){
 const env={PATH:'/usr/bin:/bin',HOME:homePath,LANG:'C.UTF-8',XDG_CONFIG_HOME:homePath+'/.config',XDG_STATE_HOME:homePath+'/.local/state',XDG_CACHE_HOME:homePath+'/.cache',XDG_DATA_HOME:homePath+'/.local/share',XDG_RUNTIME_DIR:runtime+'/run'};mkdir(env.XDG_RUNTIME_DIR);
 const child=spawn(process.execPath,[new URL('../mock.mjs',import.meta.url).pathname,'--home',homePath,'--port','0','--fast'],{env,stdio:['ignore','pipe','pipe']});
 const result=await new Promise((resolve,reject)=>{let output='',errors='';const timer=setTimeout(()=>reject(Error('startup timeout '+errors)),10000);child.stderr.on('data',b=>errors+=b);child.once('exit',code=>{clearTimeout(timer);reject(Error('exit '+code+' '+errors));});child.stdout.on('data',b=>{output+=b;const m=output.match(/LOOM_MOCK (.*)\n/);if(m){clearTimeout(timer);resolve(JSON.parse(m[1]));}});});
 return {child,info:result};
}
async function stop(){if(mock && mock.exitCode===null && mock.signalCode===null){const ended=once(mock,'exit');mock.kill('SIGTERM');await ended;}}
before(async()=>{
 runtime=fs.mkdtempSync(path.join(os.tmpdir(),'u083-mock-'));home=runtime+'/home';config=home+'/.config/loom';file=config+'/workspaces.json';mkdir(config);
 const selected=home+'/ordinary directory';mkdir(selected);
 const alias=home+'/saved alias';fs.symlinkSync(selected,alias);
 project={id:'p',name:'Project',path:selected,roots:[{path:selected,name:'saved',repo:'',kind:'folder'},{path:selected+'/./',name:'literal identity',repo:'',kind:'folder'},{path:alias+'/./',name:'saved alias',repo:'',kind:'folder'},{path:home+'/offline',name:'offline',repo:'same',kind:'worktree',worktree:'historic'}],hiddenTasks:['historic']};
 records=[{id:'a',projectId:'p',name:'需求 A',updated:'2026-01-01T00:00:00Z'},{id:'b',projectId:'p',name:'需求 B',updated:'2026-01-01T00:00:00Z'}];
 fs.writeFileSync(file,JSON.stringify({version:3,projects:[project],workspaces:records}));
 ({child:mock,info}=await start());base=`http://127.0.0.1:${info.port}`;
});
after(async()=>{if(config)fs.chmodSync(config,0o700);await stop();if(runtime)fs.rmSync(runtime,{recursive:true,force:true});assert.ok(!runtime||!fs.existsSync(runtime));});
test('Project POST has exact direct response; both Workspace views share roots and retain identity',async()=>{
 added=runtime+'/outside HOME, tail ';mkdir(added);mkdir(added+'/child repo');git(added+'/child repo','init','-q');
 const result=await append(added+'/./');assert.equal(result.selectedRoot,added);assert.equal(result.path,project.path);
 assert.deepEqual(Object.keys(result).sort(),['hiddenTasks','id','name','path','roots','selectedRoot']);
 assert.deepEqual(result.roots.slice(0,project.roots.length),project.roots);assert.equal(result.roots.length,project.roots.length+1);
 const views=await request('GET','/api/workspaces');assert.deepEqual(views[0].roots,views[1].roots);assert.equal(views[0].tasks[0].retired,true);
 assert.deepEqual(read().workspaces,records);assert.equal(read().projects[0].roots.at(-1).path,added);assert.ok(!fs.readFileSync(file,'utf8').includes('selectedRoot'));
});
test('exact, normalized, physical alias and offline members are no-write hits',async()=>{
 const alias=runtime+'/new alias';fs.symlinkSync(project.path,alias);
 const disk=fs.readFileSync(file,'utf8');fs.chmodSync(config,0o500);
 try{for(const [p,want] of [[added+'/./',added],[alias,project.path],...project.roots.map(r=>[r.path,r.path])])assert.equal((await append(p)).selectedRoot,want);assert.equal(fs.readFileSync(file,'utf8'),disk);}finally{fs.chmodSync(config,0o700);}
});
test('concurrent appends retain every directory exactly once',async()=>{
 const paths=Array.from({length:8},(_,i)=>runtime+'/concurrent '+i);paths.forEach(mkdir);await Promise.all(paths.flatMap(p=>[append(p),append(p)]));const roots=read().projects[0].roots;for(const p of paths)assert.equal(roots.filter(r=>r.path===p).length,1);
});
test('invalid, unauthorized and rejected saves preserve disk and views',async()=>{
 const disk=fs.readFileSync(file,'utf8'),views=await request('GET','/api/workspaces');
 for(const body of [null,[],{}, {path:3},{path:'relative'},{path:runtime+'/missing'}])await request('POST','/api/projects/p/roots',body,400);
 await request('POST','/api/projects/missing/roots',{path:added},404);
 assert.equal((await fetch(base+'/api/projects/p/roots',{method:'POST',body:JSON.stringify({path:added})})).status,401);
 assert.equal((await fetch(base+'/api/projects/p/roots',{method:'POST',headers:{...headers(),Origin:'http://foreign.invalid'},body:JSON.stringify({path:added})})).status,403);
 const retry=runtime+'/retry';mkdir(retry);assert.notEqual(process.getuid(),0);fs.chmodSync(config,0o500);
 try{assert.match((await append(retry,500)).error,/EACCES/);assert.equal(fs.readFileSync(file,'utf8'),disk);assert.deepEqual(await request('GET','/api/workspaces'),views);}finally{fs.chmodSync(config,0o700);}
 assert.equal((await append(retry)).selectedRoot,retry);
});
test('default changes retain members; unrelated Projects stay unauthorized; old overrides fail',async()=>{
 const other=await request('POST','/api/projects',{name:'Other',path:home});
 const sibling=await request('POST','/api/workspaces',{projectId:'p',name:'需求 C'});assert.equal(sibling.path,project.path);
 await request('PUT','/api/projects/p',{path:added});const views=await request('GET','/api/workspaces');assert.equal(views.find(w=>w.id==='a').path,added);assert.ok(views.find(w=>w.id==='b').roots.some(r=>r.path===project.path));
 await request('POST','/api/terminals',{ws:other.workspace.id,cwd:added},403);
 await request('PUT','/api/projects/p',{path:runtime+'/unregistered'},400);
 for(const [field,body] of [['roots',{name:'bad',roots:[]}],['container',{name:'bad',container:null}],['worktree',{name:'bad',worktree:{branch:'x'}}]]){for(const r of [await request('POST','/api/workspaces',{...body,projectId:'p'},400),await request('PUT','/api/workspaces/a',body,400)])assert.match(r.error,new RegExp('不支持的字段 '+field));}
});
test('task creation/append share Project roots; retirement preserves contexts and blocks activity APIs',async()=>{
 const a=runtime+'/git-a',b=runtime+'/git-b';for(const p of [a,b]){mkdir(p);fs.writeFileSync(p+'/f','x');git(p,'init','-qb','main');git(p,'add','.');git(p,'commit','-qm','fixture');await append(p);}
 const first=await request('POST','/api/workspaces/a/tasks',{name:'task-u083',repos:[a]});
 const second=await request('POST','/api/workspaces/b/tasks/task-u083/repos',{repo:b});assert.equal(second.workspace.tasks.find(t=>t.name==='task-u083').roots.length,2);
 const before=await request('GET','/api/workspaces');await request('GET','/api/workspaces/b/tasks/task-u083/changes');
 await request('DELETE','/api/workspaces/a/tasks/task-u083');const after=await request('GET','/api/workspaces');
 for(const id of ['a','b']){const w=after.find(w=>w.id===id);assert.deepEqual(w.roots,before.find(w=>w.id===id).roots);assert.equal(w.tasks.find(t=>t.name==='task-u083').retired,true);}
 await request('POST','/api/terminals',{ws:'b',cwd:first.repos[0].path,context:'task:task-u083'});
 await request('POST','/api/workspaces/b/tasks/task-u083/repos',{repo:b},404);await request('GET','/api/workspaces/b/tasks/task-u083/changes',undefined,404);await request('DELETE','/api/workspaces/b/tasks/task-u083',undefined,404);
 await request('POST','/api/workspaces/a/tasks',{name:'task-u083',repos:[a]},409);assert.ok(fs.existsSync(first.repos[0].path+'/f'));
});
test('unknown Project fails before Git; restart reads schema 3 without rewriting',async()=>{
 const a=runtime+'/git-a';const before=git(a,'worktree','list','--porcelain');await request('POST','/api/workspaces',{projectId:'missing',name:'bad'},404);assert.equal(git(a,'branch','--list','must-not-exist'),'');assert.equal(git(a,'worktree','list','--porcelain'),before);
 const disk=fs.readFileSync(file,'utf8'),views=await request('GET','/api/workspaces');await stop();({child:mock,info}=await start());base=`http://127.0.0.1:${info.port}`;assert.deepEqual(await request('GET','/api/workspaces'),views);assert.equal(fs.readFileSync(file,'utf8'),disk);
});

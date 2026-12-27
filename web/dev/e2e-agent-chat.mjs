#!/usr/bin/env node
// Real private loomd/ptyd and fake native Claude/Codex writers, on Chromium
// and WebKit. No real CLI configuration, terminal or daemon is touched.
import fs from 'node:fs';
import assert from 'node:assert/strict';
import path from 'node:path';
import { spawn, execFileSync } from 'node:child_process';
import { pathToFileURL } from 'node:url';
import { chromePath, disposeAll, finishResources, loomdBinary, opt, trackTestEnv, recordOwned, stopOwned } from './e2e-args.mjs';
import { registerDisposer } from './test-resources.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { freePort } from './cdp.mjs';
import { RawWebSocket } from './raw-ws.mjs';

const argv = process.argv.slice(2), engine = opt(argv, '--engine', 'chromium');
const sourceLinksOnly = argv.includes('--source-links-only');
const reviewOnly = argv.includes('--review-only');
const shots = opt(argv, '--shots', '/tmp/argo-agent-chat-shots'); fs.mkdirSync(shots, { recursive: true });
const base = fs.mkdtempSync('/tmp/argo-chat-e2e-'), env = { ...process.env };
for (const k of Object.keys(env)) if (/^(LOOM_|ORCA_|CODEX_HOME$|CLAUDE_CONFIG_DIR$|ARGO_CLI_COMMAND$|https?_proxy$|all_proxy$|HTTPS?_PROXY$|ALL_PROXY$)/.test(k)) delete env[k];
Object.assign(env, { HOME: `${base}/home`, XDG_CONFIG_HOME: `${base}/config`, XDG_STATE_HOME: `${base}/state`, XDG_CACHE_HOME: `${base}/cache`, XDG_DATA_HOME: `${base}/data`, XDG_RUNTIME_DIR: `${base}/runtime`, SHELL: '/bin/bash', LANG: 'C.UTF-8', PATH: `${base}/bin:${process.env.PATH}`, LOOM_CLI_PATH: `${base}/bin` });
for (const d of [env.HOME, env.XDG_CONFIG_HOME, env.XDG_STATE_HOME, env.XDG_CACHE_HOME, env.XDG_DATA_HOME, env.XDG_RUNTIME_DIR, `${base}/bin`, `${env.XDG_CONFIG_HOME}/loom`]) fs.mkdirSync(d, { recursive: true });
trackTestEnv(env);
const fixtureEnvs = [env];
let registration;
const fake = String.raw`#!/usr/bin/env python3
import os,sys,json,uuid,datetime,time,select,tty,re,subprocess,base64
if 'exec' in sys.argv and '--json' in sys.argv:
 with open(os.path.join(os.environ['HOME'],'answer-task.json'),'w') as out:
  json.dump({'args':sys.argv[1:], 'cwd':os.getcwd()}, out)
 print(json.dumps({'type':'thread.started','thread_id':str(uuid.uuid4())}))
 print(json.dumps({'type':'item.completed','item':{'type':'agent_message','text':'Fixture answer.'}}))
 print(json.dumps({'type':'turn.completed','usage':{'input_tokens':10,'output_tokens':2}}))
 sys.exit(0)
if '--version' in sys.argv or '--help' in sys.argv or not os.isatty(0):
 print('Native fixture 1.0');sys.exit(0)
engine='claude' if os.path.basename(sys.argv[0])=='fake-cc' else 'codex'
sid=sys.argv[sys.argv.index('--session-id')+1] if '--session-id' in sys.argv else str(uuid.uuid4())
home=os.environ['HOME'];cwd=os.getcwd();managed=os.environ.get('LOOM_RUN_ID','');label=engine+('-managed' if managed else '-manual')
if engine=='claude':
 d=home+'/.claude/projects/'+re.sub('[^A-Za-z0-9]','-',cwd)
else:d=home+'/.codex/sessions/2026/11/11'
os.makedirs(d,exist_ok=True)
f=open(d+'/'+(('rollout-' if engine=='codex' else '')+sid)+'.jsonl','a',buffering=1)
control=home+'/'+label+'-control';log=open(home+'/'+label+'-input','a',buffering=1)
open(home+'/'+label+'-path','w').write(f.name)
def now():return datetime.datetime.now(datetime.timezone.utc).isoformat().replace('+00:00','Z')
def record(o):
 o['timestamp']=now();f.write(json.dumps(o,ensure_ascii=False)+'\n');f.flush()
def user(text):
 if engine=='claude':record({'type':'user','uuid':str(uuid.uuid4()),'sessionId':sid,'cwd':cwd,'message':{'role':'user','content':text}})
 else:record({'type':'response_item','payload':{'type':'message','id':str(uuid.uuid4()),'role':'user','content':[{'type':'input_text','text':text}]}})
def user_with_images(imgs,text):
 blocks=[]
 for idx,p in enumerate(imgs,1):
  try:b64=base64.b64encode(open(p,'rb').read()).decode('ascii')
  except Exception:b64=''
  if engine=='claude':blocks.append({'type':'image','source':{'type':'base64','media_type':'image/png','data':b64}})
  else:
   blocks.append({'type':'input_text','text':'<image name=[Image #'+str(idx)+'] path="'+p+'">'})
   blocks.append({'type':'input_image','image_url':'data:image/png;base64,'+b64})
   blocks.append({'type':'input_text','text':'</image>'})
 if text:blocks.append({'type':'text' if engine=='claude' else 'input_text','text':text})
 if engine=='claude':record({'type':'user','uuid':str(uuid.uuid4()),'sessionId':sid,'cwd':cwd,'message':{'role':'user','content':blocks}})
 else:record({'type':'response_item','payload':{'type':'message','id':str(uuid.uuid4()),'role':'user','content':blocks}})
def assistant(text):
 if engine=='claude':record({'type':'assistant','uuid':str(uuid.uuid4()),'sessionId':sid,'message':{'role':'assistant','stop_reason':'end_turn','content':[{'type':'text','text':text}]}})
 else:record({'type':'response_item','payload':{'type':'message','id':str(uuid.uuid4()),'role':'assistant','content':[{'type':'output_text','text':text}]}});record({'type':'event_msg','payload':{'type':'task_complete','last_agent_message':text}})
def tool(cid,name,args,output='',failed=False):
 if engine=='claude':
  record({'type':'assistant','uuid':cid,'cwd':cwd,'message':{'content':[{'type':'tool_use','id':cid,'name':name,'input':args}]}})
  record({'type':'user','uuid':'result-'+cid,'message':{'content':[{'type':'tool_result','tool_use_id':cid,'content':output,'is_error':failed}]}})
 else:
  namespace,name=name.rsplit('.',1) if '.' in name else ('functions',name)
  record({'type':'response_item','payload':{'type':'function_call','call_id':cid,'namespace':namespace,'name':name,'arguments':json.dumps(args),'cwd':cwd}})
  record({'type':'response_item','payload':{'type':'function_call_output','call_id':cid,'output':json.dumps({'output':output,'metadata':{'exit_code':1 if failed else 0}})}})
def tools():
 if engine=='claude':
  record({'type':'assistant','uuid':'thinking-edit','cwd':cwd,'message':{'content':[{'type':'thinking','thinking':'Inspect the root cause first.'},{'type':'tool_use','id':'edit-1','name':'Edit','input':{'file_path':'example.go','old_string':'--old','new_string':'++new'}}]}})
  record({'type':'user','uuid':'result','message':{'content':[{'type':'tool_result','tool_use_id':'edit-1','content':'Edited example.go successfully'}]}})
 else:
  record({'type':'response_item','payload':{'type':'reasoning','id':'reason','summary':[{'type':'summary_text','text':'Inspect the root cause first.'}]}})
  record({'type':'response_item','payload':{'type':'function_call','call_id':'exec','name':'exec_command','arguments':json.dumps({'cmd':'cat example.go'}),'cwd':cwd}})
  record({'type':'response_item','payload':{'type':'function_call_output','call_id':'exec','output':'file body'}})
  record({'type':'response_item','payload':{'type':'custom_tool_call','call_id':'patch','name':'apply_patch','input':'*** Begin Patch\n*** Update File: example.go\n@@\n---old\n+++new\n*** End Patch','cwd':cwd}})
  record({'type':'response_item','payload':{'type':'custom_tool_call_output','call_id':'patch','output':'Success. Updated example.go'}})
 tool('test-command','Bash' if engine=='claude' else 'exec_command',{'command':'go test ./x'} if engine=='claude' else {'cmd':'go test ./x'},'\n'.join('test output '+str(i)+' '+('x'*100) for i in range(450))+'\nLAST-OUTPUT-LINE',True)
 for i in range(5):tool('read-'+str(i),'Read' if engine=='claude' else 'exec_command',{'file_path':'file'+str(i)+'.go'} if engine=='claude' else {'cmd':'cat file'+str(i)+'.go'},'package example')
 tool('plan','TodoWrite' if engine=='claude' else 'update_plan',{'todos':[{'content':'检查调用链','status':'completed'},{'content':'验证聊天呈现','status':'in_progress'}]} if engine=='claude' else {'plan':[{'step':'检查调用链','status':'completed'},{'step':'验证聊天呈现','status':'in_progress'}]},'Plan updated')
 tool('grep','Grep' if engine=='claude' else 'exec_command',{'pattern':'foo'} if engine=='claude' else {'cmd':'rg -n foo .'},'Found 12 matches')
 tool('web','WebSearch' if engine=='claude' else 'web.run',{'query':'Go test documentation'} if engine=='claude' else {'search_query':[{'search':'Go test documentation'}]},'Documentation found')
 tool('unknown','ExampleTool',{'target':'sample','nested':{'value':1}},'Example result')
 tool('user-notice','send_message_to_user_async',{'message':'USER-NOTICE-OUTSIDE-PROCESS'},json.dumps({'accepted':True}))
if engine=='codex':record({'type':'session_meta','payload':{'id':sid,'cwd':cwd}})
else:record({'type':'ai-title','sessionId':sid,'cwd':cwd,'aiTitle':'Chat fixture'})
for i in range(180 if label=='claude-managed' else 2):user('history '+str(i));assistant('History answer '+str(i))
user('native welcome '+label);tools();
if engine=='claude':record({'type':'assistant','uuid':'missing-cwd','message':{'content':[{'type':'tool_use','id':'missing-cwd','name':'Edit','input':{'file_path':'other.go','old_string':'a','new_string':'b'}}]}})
else:record({'type':'response_item','payload':{'type':'function_call','call_id':'missing-cwd','name':'apply_patch','arguments':'*** Begin Patch\n*** Update File: other.go\n@@\n-a\n+b\n*** End Patch'}})
assistant('## Native answer\n**Markdown works** and \u0060inline code\u0060.\n\n- Incremental\n- Safe <script>window.chatUnsafe=true</script>\n\n\u0060\u0060\u0060go\n// '+('wide-code '*40)+'\n\u0060\u0060\u0060')
mark='❯' if engine=='claude' else '›';busy=False;pasting=False
def draw(draft=''):
 shown=draft if len(draft)<60 and '\n' not in draft else '[Pasted text +'+str(draft.count('\n')+1)+' lines]'
 sys.stdout.write('\x1b[2J\x1b[HNative chat fixture '+label+'\r\nTERMINAL-RETAINED\r\n\r\n'+('✻ Working… (esc to interrupt)\r\n' if busy else '')+mark+' '+shown);sys.stdout.flush()
tty.setraw(0);sys.stdout.write('\x1b[?2004h');draw()
buf='';paste_buf='';pasted_images=[];esc_carry='';hold=[];lastcontrol='';question=False
rawlog=open(home+'/'+label+'-raw','a',buffering=1)
while True:
 if os.path.exists(control):
  content=open(control).read()
  if content!=lastcontrol:
   lastcontrol=content
   for cmd in json.loads(content):
    if cmd.get('type')=='flush':
     if hold:user(' '.join(hold));assistant('Acknowledged rapid sends');hold=[]
    elif cmd.get('type')=='record':
     record(cmd['record'])
     if 'AskUserQuestion' in json.dumps(cmd['record']):question=True
    elif cmd.get('type')=='approval':
     result=subprocess.run([os.environ['ARGO_CHAT_FIXTURE_BINARY'],'cli','api','PUT','/api/agents/lead-prompt','--data','{"text":"Chat approval fixture"}'],capture_output=True,text=True)
     open(home+'/'+label+'-approval','w').write(result.stdout)
    elif cmd.get('type')=='user':user(cmd['text'])
    elif cmd.get('type')=='assistant':assistant(cmd['text'])
    elif cmd.get('type')=='draft':buf=cmd['text'];draw(buf)
    elif cmd.get('type')=='draw':draw(cmd.get('text',''))
    elif cmd.get('type')=='terminal':sys.stdout.write('\r\nBACKGROUND-OUTPUT\r\n'+mark+' ');sys.stdout.flush()
    elif cmd.get('type')=='done' and busy:
     busy=False
     if engine=='claude':record({'type':'user','uuid':'busy-result','message':{'content':[{'type':'tool_result','tool_use_id':'busy-call','content':'ok'}]}})
     else:record({'type':'response_item','payload':{'type':'function_call_output','call_id':'busy-call','output':'Process exited with code 0\nok'}})
     assistant('Test complete');draw()
    elif cmd.get('type')=='busy':
     busy=True;user('请运行测试')
     if engine=='claude':record({'type':'assistant','uuid':'busy-call','message':{'content':[{'type':'tool_use','id':'busy-call','name':'Bash','input':{'command':'go test ./busy'}}]}})
     else:record({'type':'response_item','payload':{'type':'function_call','call_id':'busy-call','name':'exec_command','arguments':'{"cmd":"go test ./busy"}'}})
     draw()
 if not select.select([0],[],[],.04)[0]:continue
 data=os.read(0,65536).decode('utf-8','replace')
 rawlog.write(json.dumps(data,ensure_ascii=False)+'\n')
 data=esc_carry+data;esc_carry=''
 while data:
  if data.startswith('\x1b[200~'):pasting=True;paste_buf='';data=data[6:];continue
  if data.startswith('\x1b[201~'):
   pasting=False;data=data[6:]
   cand=paste_buf.strip()
   if re.search(r'\.(?:png|jpe?g|gif|webp)$',cand,re.I) and os.path.isfile(cand):
    pasted_images.append(cand);buf+='[Image #'+str(len(pasted_images))+'] '
   else:buf+=paste_buf
   paste_buf='';draw(buf);continue
  if len(data)<6 and data.startswith('\x1b[') and any(seq.startswith(data) for seq in ('\x1b[200~','\x1b[201~')):
   esc_carry=data;break
  c=data[0];data=data[1:]
  if c=='\x1b' and busy:
   busy=False;log.write(json.dumps('interrupt')+'\n')
   if engine=='claude':record({'type':'user','uuid':'busy-result','message':{'content':[{'type':'tool_result','tool_use_id':'busy-call','content':'Interrupted','is_error':True}]}})
   else:record({'type':'response_item','payload':{'type':'function_call_output','call_id':'busy-call','output':'Process exited with code 130\nInterrupted'}})
   assistant('Interrupted');draw();continue
  if pasting:paste_buf+=c;continue
  if question and c in ('1','2'):
   question=False;log.write(json.dumps('answer:'+c)+'\n')
   record({'type':'user','uuid':str(uuid.uuid4()),'message':{'content':[{'type':'tool_result','tool_use_id':'ask-ui','content':'Answered'}]}})
   assistant('Question answered');draw();continue
  if c in ('\r','\n'):
   imgs=pasted_images;pasted_images=[];raw_text=buf;buf=''
   text=re.sub(r'^(?:\[Image #\d+\]\s*)+','',raw_text).strip() if imgs else raw_text
   log.write(json.dumps({'images':imgs,'text':text} if imgs else text,ensure_ascii=False)+'\n')
   if imgs:user_with_images(imgs,text);assistant('Received: '+(text or '[images]'))
   elif text.startswith('rapid ') or text=='repeat':hold.append(text)
   elif text:user(text);assistant('Received: '+text)
   draw()
  elif c=='\x7f':buf=buf[:-1];draw(buf)
  else:buf+=c;draw(buf)
`;
for (const name of ['fake-cc', 'fake-cx']) fs.writeFileSync(`${base}/bin/${name}`, fake, { mode: 0o755 });
fs.writeFileSync(`${env.XDG_CONFIG_HOME}/loom/config.json`, JSON.stringify({ ext: false, gateway: { listen: '127.0.0.1:0' }, profiles: [{ name: 'FakeClaude', engine: 'claude', command: 'fake-cc' }, { name: 'FakeCodex', engine: 'codex', command: 'fake-cx' }] }));
const bin = loomdBinary(argv, base), port = await freePort(), root = `${base}/project`; fs.mkdirSync(root);
if (reviewOnly) {
 const git = (...args) => execFileSync('git', args, { cwd: root, env, stdio: 'pipe' });
 git('init', '-q');
 fs.writeFileSync(`${root}/example.go`, 'package example\n// old\n');
 git('add', 'example.go');
 git('-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.org', 'commit', '-qm', 'Initial');
 fs.writeFileSync(`${root}/tracked.txt`, 'MR revision\n');
 git('add', 'tracked.txt');
 git('-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.org', 'commit', '-qm', 'For review');
}
fs.writeFileSync(`${root}/example.go`, 'package example\n// ++new\n');
env.ARGO_CHAT_FIXTURE_BINARY = bin;
const log = fs.openSync(`${base}/daemon.log`, 'a');
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function until(fn, label, ms = 30000) { let last; const deadline = Date.now() + ms; while (Date.now() < deadline) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(80); } throw Error(`${label}: ${JSON.stringify(last)}`); }
let auth, browser;
const errors = [], diagnostics = [], checks = [], contrasts = [], queuedWrites = [], transcriptReads = [];
const dispose = registerDisposer(async () => {
 await disposeAll([
  () => registration?.close(),
  () => browser?.close(),
  ...fixtureEnvs.map((fixtureEnv) => async () => {
   const owned = recordOwned(fixtureEnv);
   try { execFileSync(bin, ['stop'], { env: fixtureEnv, stdio: 'ignore', timeout: 10000 }); } catch { /* stopOwned checks the exact owned identities */ }
   const left = await stopOwned(owned, fixtureEnv); if (left.length) throw Error(`private processes remain: ${left}`);
  }),
  () => { fs.closeSync(log); fs.copyFileSync(`${base}/daemon.log`, path.join(shots, `${engine}-daemon.log`)); },
 ]);
});
function ok(v, name) { assert.ok(v, name); checks.push(name); console.log('PASS', name); }
async function api(method, p, body) { const r = await fetch(`http://127.0.0.1:${port}${p}`, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) }); const text = await r.text(); if (!r.ok) throw Error(`${method} ${p}: ${r.status} ${text}`); return text ? JSON.parse(text) : null; }
const decodeRawLog = (s) => String(s || '').split('\n').filter(Boolean).map((line) => JSON.parse(line)).join('');
const command = (label, cmds) => {
 const file = `${env.HOME}/${label}-control`;
 fs.writeFileSync(file + '.next', JSON.stringify(cmds));
 fs.renameSync(file + '.next', file); // the fake CLI must never read partial JSON
};
const nativeResult = (label, call, text, failed = false) => label.startsWith('claude')
 ? { type: 'user', uuid: `update-${call}-${Date.now()}`, message: { content: [{ type: 'tool_result', tool_use_id: call, content: text, is_error: failed }] } }
 : { type: 'response_item', payload: { type: 'function_call_output', call_id: call, output: JSON.stringify({ output: text, metadata: { exit_code: failed ? 1 : 0 } }) } };
async function settleReceipts(pane, stage = '已投递') {
 await until(() => pane.locator('.chat-pending-item small').allTextContents().then((xs) => xs.length > 0 && xs.every((x) => stage instanceof RegExp ? stage.test(x) : x.includes(stage))), `local delivery receipt ${stage}`);
 await openReceipts(pane);
 const dismiss = pane.locator('.chat-pending-item').getByRole('button', { name: '移除提示', exact: true });
 while (await dismiss.count()) await dismiss.first().click();
}
async function openReceipts(pane) {
 const receipts = pane.locator('.chat-pending');
 if (!await receipts.evaluate((el) => el.open)) await receipts.locator(':scope > summary').click();
}
// A script can dispatch tasks without a matching command in the transcript.
// Exercise the real task feed, suppressing only the workspace list response.
async function exerciseTaskProgress(page, pane, id) {
 const group = pane.locator('.delegate-batch');
 await page.evaluate(async id => {
  const run = __loom.term.paneOf(id).agent.run;
  const raw = window.fetch, { refreshBgTasks } = await import('/js/bgtasks.js');
  const names = ['检查窗口恢复', '核对目录归属', '验证共享终端', '检查断线续传', '对比索引速度', '复现输入延迟', '测试回放边界', '复核未读状态',
   '检查批量取消', '比较安装包', '验证离线升级', '检查更新回退', '复测后台启动'];
  const created = new Date().toISOString();
  const rows = names.map((name, i) => ({ id: 'bulk-' + i, run, name, created, model: 'Codex', state: 'running' }));
  rows.push({ ...rows[0], id: 'sibling', run: 'other', name: '隔壁会话' });
  window.fetch = (url, init) => String(url).includes('/api/tasks?ws=') && !String(url).includes('history=')
   ? Promise.resolve(Response.json({ tasks: rows })) : raw(url, init);
  window.testTaskProgress = { async finish() {
   rows[0] = { ...rows[0], state: 'done', outcome: 'reported_done' };
   rows[1] = { ...rows[1], state: 'done', outcome: 'blocked', ask: '子任务内部提问' };
   rows[2] = { ...rows[2], progress: '已完成第 3 次重连' };
   return refreshBgTasks();
  }, async clear() { window.fetch = raw; delete window.testTaskProgress; return refreshBgTasks(); } };
  await refreshBgTasks();
 }, id);
 try {
  await until(() => group.count().then(n => n === 1), 'script task progress appears in the conversation');
  ok(await group.evaluate(el => !el.open && !el.querySelector('.delegate-line') &&
    el.querySelector('.delegate-fraction')?.textContent === '13 项进行中' && !el.querySelector('.delegate-count')?.textContent),
   'script tasks start collapsed with one running count and no per-task rendering');
  const summary = group.locator(':scope > summary');
  await summary.press('Enter');
  await until(() => group.locator('.delegate-line').count().then(n => n === 12), 'one screen of task summaries on keyboard expand');
  await group.locator(':scope > button.delegate-more').click();
  await page.evaluate(() => window.testTaskProgress.finish());
  await until(() => group.locator('.delegate-fraction').textContent().then(s => s.includes('1/13 完成')), 'task completion updates the open disclosure');
  ok(await group.evaluate(el => el.open && el.querySelectorAll('.delegate-line').length === 13 &&
    el.innerText.includes('1 受阻') && el.innerText.includes('已完成第 3 次重连') && !/子任务内部提问|隔壁会话/.test(el.innerText)), 'task updates keep the open state and exclude sibling jobs and worker questions');
  await summary.press('Space');
  await until(() => group.evaluate(el => !el.open), 'space collapses task progress');
  await exerciseTaskHistory(page, pane, id);
 } finally {
  await page.evaluate(() => window.testTaskProgress.clear());
 }
 await until(() => group.count().then(n => n === 0), 'retired tasks leave no empty group');
}

// Exercise actual provider metadata, session scoping and both page sizes.
async function exerciseTaskHistory(page, pane, id) {
 const { run, ws, panel } = await page.evaluate(async id => {
  const p = __loom.term.paneOf(id);
  return { run: p.agent.run, ws: p.ws, panel: (await import('/js/file-explorer.js')).rightPanel() };
 }, id);
 const dirs = [], roster = page.locator('.delegates-pane');
 const seed = (i, family, name, summary, owner = run) => {
  const key = 'archive-' + i, dir = path.join(env.XDG_STATE_HOME, 'loom', 'tasks', key);
  const stamp = Date.now() - 3 * 86400000 + 60000 * i;
  const created = new Date(stamp).toISOString(), finished = new Date(stamp + 12000).toISOString();
  fs.mkdirSync(dir, { recursive: true });
  dirs.push(dir);
  fs.writeFileSync(path.join(dir, 'meta.json'), JSON.stringify({
   id: key, task_id: family || key, protocol_version: 1, name, cli: 'codex', engine: 'codex', autonomy: 'full', run: owner,
   workdir: root, status: 'done', outcome: 'reported_done', created, started: created, finished,
   report: { status: 'done', summary, changed: [], commits: [], verified: [{ cmd: 'make test', ok: true }], assumptions: [], blockers: [] },
   coordination: { sequence: 0, acked_through: 0, messages: [], native_complete: true },
  }));
 };
 try {
  const entry = pane.locator('.pane-members');
  await until(() => entry.isVisible(), 'only script tasks still provide the header entry');
  await entry.click();
  await until(() => roster.getByText('已完成第 3 次重连').isVisible(), 'header selects the originating session');
  ok(!/子任务内部提问|隔壁会话/.test(await roster.innerText()), 'running roster excludes worker questions and siblings');
  for (let i = 0; i < 52; i++) seed(i, '', '检查构建 ' + i, '完成构建 ' + i);
  seed(52, 'archive-52', '早期检查', '旧版的首次验证通过');
  seed(53, 'archive-52', '二次检查', '最新版本通过');
  seed(54, '', '同目录其他会话', '其他结果', 'sibling-run');
  const scope = '/api/tasks?' + new URLSearchParams({ ws, history: '1', teamRun: run });
  const first = await api('GET', scope), next = await api('GET', scope + '&before=' + encodeURIComponent(first.next));
  const history = first.rows.concat(next.rows).filter(row => row.id.startsWith('archive-'));
  ok(first.scopeRun === run && first.rows.length === 50 && history.length === 53 && !next.next &&
    history.every(row => row.run === run) && history[0].rounds === 2 && history[0].id === 'archive-53', 'real history has one head per family across two pages in this run');
  await roster.locator('.delegates-filters button').last().click();
  const more = roster.locator('.delegates-more');
  await until(() => roster.getByText('二次检查', { exact: true }).isVisible(), 'live tasks and archive merge');
  await more.click();
  await until(() => more.innerText().then(t => t.includes('更早')), 'local render limit is independent of server cursor');
  await more.click();
  await until(() => roster.getByText('检查构建 0', { exact: true }).isVisible(), 'last item on the next server page');
  ok(!/同目录其他会话|子任务内部提问/.test(await roster.innerText()) && await roster.locator('.delegates-section').count() === 1,
    'all tasks have one divider for finished work and no unrelated text');
  const search = roster.locator('.delegates-search');
  await search.fill('首次验证');
  await until(() => roster.getByText('旧版的首次验证通过').isVisible(), 'matching older round survives a newer head');
  await roster.locator('.delegates-rounds').click();
  await until(() => roster.getByText('最新版本通过').isVisible(), 'family view contains both saved summaries');
  ok(await roster.getByText('旧版的首次验证通过').isVisible() && await roster.getByText('12 秒').count() === 2,
    'elapsed time is fixed for completed rounds');
  await roster.locator('.delegates-back').click();
  await until(() => search.isVisible(), 'return to filtered archive');
  ok(await search.inputValue() === '首次验证' && await roster.locator('.delegates-rounds').evaluate(el => el === document.activeElement),
    'the match retains keyboard focus and its query');
 } finally {
  await page.evaluate(async panel => (await import('/js/file-explorer.js')).setRightPanel(panel), panel);
  for (const dir of dirs) fs.rmSync(dir, { recursive: true, force: true });
 }
}

async function setProcess(pane, open) {
 for (const summary of await pane.locator('.chat-process > summary').all()) {
  if (await summary.evaluate((el) => el.parentElement.open) !== open) await summary.click();
 }
}
async function followLatest(pane) {
 await until(() => pane.evaluate((el) => {
  const chat = __loom.term.paneOf(el.dataset.term).chat;
  if (chat.mode !== 'latest') {
   if (!chat.loading) void chat.latest();
   return false;
  }
  if (chat.loading) return false;
  if (!chat.stuck || chat.scroller.scrollHeight - chat.scroller.clientHeight - chat.scroller.scrollTop >= 2) {
   chat.bottom();
   return false;
  }
  return true;
 }), 'tool result test follows the latest page');
}
async function pasteImage(pane) {
 await pane.locator('.chat-input, .start-input').evaluate((el) => {
  const dt = new DataTransfer();
  const data = Uint8Array.from(atob('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+/2ioAAAAASUVORK5CYII='), (c) => c.charCodeAt(0));
  dt.items.add(new File([data], 'sample.png', { type: 'image/png' }));
  const e = new Event('paste', { bubbles: true, cancelable: true }); Object.defineProperty(e, 'clipboardData', { value: dt }); el.dispatchEvent(e);
 });
 await until(() => pane.locator('.chat-attachment, .start-image').count().then((n) => n > 0), 'pasted image chip');
}
async function checkOpeningImages(page, ws) {
 await page.locator('.sb-mode[data-mode=session]').click();
 for (const [driver, profile, text] of [['codex', 'FakeCodex', '图里哪一步耗时最长？'], ['claude', 'FakeClaude', '']]) {
  const log = path.join(env.HOME, driver + '-managed-input');
  const before = fs.existsSync(log) ? fs.readFileSync(log, 'utf8').length : 0;
  await page.locator('.ws-card[data-active=true] .ws-compose').click();
  const box = page.locator('.start-box:visible').last();
  await box.locator('.start-cli').selectOption(profile);
  if (text) await box.locator('.start-input').fill(text);
  await pasteImage(box);
  const posted = page.waitForResponse(res => res.request().method() === 'POST' && new URL(res.url()).pathname === '/api/agents');
  await box.locator('.start-submit').click();
  const response = await posted;
  ok(response.ok(), driver + ' launch accepted ' + response.status());
  const req = response.request().postDataJSON();
  const created = await response.json();
  ok(req.images?.length === 1 && (req.prompt || '') === text && req.cwd === root && req.ws === ws.id, driver + ' opening message uses the current workspace');
  const host = page.locator(`.pane[data-term="${created.id}"]`);
  const logged = () => fs.readFileSync(log, 'utf8').slice(before).trim().split('\n').map(line => JSON.parse(line));
  const own = host.locator('.chat-message[data-role=user]:has(.chat-message-images img)').last();
  await until(() => own.locator('img').first().evaluate(img => img.complete && img.naturalWidth > 0), driver + ' native chat echoes the opening image');
  ok(await own.evaluate(node => Math.abs(node.getBoundingClientRect().right - node.closest('.chat-list').getBoundingClientRect().right) < 1), driver + ' actual image is on the right');
  assert.deepEqual(logged(), [{ images: req.images, text }]);
  ok(true, driver + ' CLI received one complete opening, including the picture');
 }
}
async function dropFile(pane) {
 await pane.locator('.chat-composer').evaluate((el) => {
  const dt = new DataTransfer(); dt.items.add(new File(['file attachment body'], 'notes.txt', { type: 'text/plain' }));
  const e = new Event('drop', { bubbles: true, cancelable: true }); Object.defineProperty(e, 'dataTransfer', { value: dt }); el.dispatchEvent(e);
 });
}
async function sourceLinksChecks(page, terms, ws) {
 const sourcePath = `${root}/source files/a (b).go`;
 fs.mkdirSync(path.dirname(sourcePath), { recursive: true });
 fs.writeFileSync(sourcePath, Array.from({ length: 12 }, (_, i) => `// source line ${i + 1}`).join('\n'));
 for (const t of terms) {
  await page.evaluate((id) => __loom.term.focusTerminal(id), t.id);
  const pane = page.locator(`.pane[data-term="${t.id}"]`);
  await until(() => pane.locator('.agent-chat-toggle').isVisible(), `${t.label} source chat toggle`);
  await pane.locator('.agent-chat-toggle button').nth(1).evaluate((el) => el.click());
  await until(() => pane.locator('.chat-message').count().then((n) => n > 0), `${t.label} source messages`);
  await followLatest(pane);
  const text = [
   `Source links ${t.label}`,
   `[Absolute](<${sourcePath}:3>)`,
   String.raw`[Escaped](source\ files/a\ \(b\).go:4)`,
   '[Encoded](source%20files/a%20%28b%29.go:5)',
   '[Bareline](example.go:2)',
   '[Fragment](source%20files/a%20%28b%29.go#L8-L9)',
   '`source files/a (b).go:6`',
   `\`${sourcePath}:7-9\``,
   '[Web docs](https://example.test/docs)',
   '[unsafe-file](file:///etc/passwd) [unsafe-script](javascript:alert(1)) [unsafe-host](//other.example/source.go)',
   '[unsafe-numeric](javascript:123.go:42) [unsafe-encoded](%66ile%3A123.go:42)',
   '```\n[Not a source link](/repo/chat.go:4)\n```',
  ].join('\n\n');
  const record = t.label.startsWith('claude')
   ? { type: 'assistant', uuid: `source-${t.label}`, cwd: root, message: { role: 'assistant', content: [{ type: 'text', text }] } }
   : { type: 'response_item', payload: { type: 'message', id: `source-${t.label}`, role: 'assistant', content: [{ type: 'output_text', text }] } };
  command(t.label, [{ type: 'record', record }]);
  const answer = pane.locator('.chat-message').filter({ hasText: `Source links ${t.label}` });
  await until(() => answer.count(), `${t.label} source answer`);
  const local = [['Absolute', sourcePath, 3], [sourcePath + ':7-9', sourcePath, 7]];
  local.push(['Escaped', sourcePath, 4], ['Encoded', sourcePath, 5], ['Bareline', `${root}/example.go`, 2], ['Fragment', sourcePath, 8], ['source files/a (b).go:6', sourcePath, 6]);
  await until(async () => (await answer.locator('a.chat-source-link').count()) === local.length, `${t.label}: relative and verified inline-code links resolve`);
  ok(await answer.locator('a.chat-source-link').count() === local.length, `${t.label}: relative links use the recorded or rendered session directory`);
  ok(await answer.locator('pre a, a[href^="file:"], a[href^="javascript:"], a[href^="//"]').count() === 0, `${t.label}: fences and unsafe URIs are never local source links`);
  ok(await answer.getByRole('link', { name: 'Web docs', exact: true }).getAttribute('href') === 'https://example.test/docs', `${t.label}: HTTP retains its external route`);
  for (const [label, file, line] of local) {
   await page.evaluate((id) => { __loom.term.paneOf(id).info.cwdNow = '/wrong-current-cwd'; }, t.id);
   await answer.getByRole('link', { name: label, exact: true }).click();
   await until(() => page.evaluate(({ file, line }) => {
     const doc = __loom.term.focusedPane()?.activeDocument;
     return doc?.file.path === file && doc.code?.location().line === line;
   }, { file, line }), `${t.label} opens ${label} at line ${line}`);
   ok(true, `${t.label}: ${label} opens the source file at line ${line}`);
   await page.locator('.reader-close').click();
   await page.evaluate((id) => __loom.term.focusTerminal(id), t.id);
  }
  await page.evaluate(({ id, root }) => { __loom.term.paneOf(id).info.cwdNow = root; }, { id: t.id, root });
  const inputLog = () => fs.readFileSync(`${env.HOME}/${t.label}-input`, 'utf8');
  const input = pane.locator('.chat-input');
  const original = fs.readFileSync(sourcePath, 'utf8');
  const quote = async (dirty = false) => {
   await answer.getByRole('link', { name: 'Absolute', exact: true }).click();
   await until(() => page.evaluate(() => __loom.term.focusedPane()?.activeDocument?.code?.view.hasFocus), 'source ready to quote');
   await page.evaluate((edit) => {
    const code = __loom.term.focusedPane().activeDocument.code;
    if (edit) code.view.dispatch({ changes: { from: 0, insert: '// private draft\n' } });
    const { from, to } = code.view.state.doc.line(edit ? 1 : 3);
    code.view.dispatch({ selection: { anchor: from, head: to } });
    code.quote();
   }, dirty);
   await until(() => input.evaluate(el => el === document.activeElement && el.offsetParent !== null), t.label + ' source quote returns to originating chat');
   await until(() => pane.locator('.chat-attachment').count().then(n => n === 1), 'chat owns one code reference');
   await page.locator('.reader-close').click();
   if (dirty) await page.getByRole('button', { name: '放弃修改', exact: true }).click();
   await until(() => page.locator('.file-group').count().then(n => n === 0), 'reader closed before send');
  };
  const before = inputLog();
  await quote();
  ok(inputLog() === before && (await pane.locator('.chat-attachment').innerText()).includes('#3'), t.label + ' source selection stages line 3 without sending');
  const message = 'Explain the quoted source ' + t.label;
  await input.fill(message);
  await input.press('Enter');
  await until(() => inputLog().slice(before.length).includes(message), t.label + ' received source quote');
  const received = JSON.parse(inputLog().slice(before.length).trim().split('\n').at(-1));
  ok(received.includes('a (b).go"#3') && (!t.label.startsWith('codex') || received.includes('// source line 3')), t.label + ' receives a quoted path, range and native code context');
  if (t.label === 'codex-managed') {
   await quote();
   const delivered = inputLog();
   fs.writeFileSync(sourcePath, '// moved\n' + original);
   await input.fill('STALE LINE');
   await input.press('Enter');
   await until(() => pane.innerText().then(s => s.includes('引用的文件已变化')), 'stale quote rejected at send time');
   ok(inputLog() === delivered && await input.inputValue() === 'STALE LINE', 'no stale range sent, user draft restored');
   await pane.locator('.chat-attachment button').click();
   await input.fill('');
   fs.writeFileSync(sourcePath, original);
   await quote(true);
   await input.fill('USE DRAFT');
   await input.press('Enter');
   await until(() => inputLog().includes('USE DRAFT'), 'unsaved quote received');
   const last = JSON.parse(inputLog().trim().split('\n').at(-1));
   ok(last.includes('未保存快照') && last.includes('// private draft') && fs.readFileSync(sourcePath, 'utf8') === original, 'unsaved quote carries the snapshot without touching the checkout');
  }
  await answer.locator('a.chat-source-link').first().evaluate((el) => { window.__staleSourceLink = el; });
 }
 const captured = await page.evaluate(async () => {
  const { renderMarkdown } = await import('/js/session-markdown.js');
  const source = { hostID: 'source-host', ws: 'source-ws', ctx: 'root:/source', terminal: 'source-terminal', cwd: '/source' };
  const box = document.createElement('div');
  box.append(...renderMarkdown('`file.go:12`', { source, openFile: (file) => { window.__sourceCaptured = file; } }));
  Object.assign(source, { hostID: 'other-host', ws: 'other-ws', ctx: 'root:/elsewhere', cwd: '/elsewhere' });
  box.querySelector('a').click();
  const history = document.createElement('div'); history.append(...renderMarkdown('[file](/source/file.go:12) `/source/file.go:12`'));
  return { file: window.__sourceCaptured, historyLinks: history.querySelectorAll('a').length };
 });
 ok(captured.file.hostID === 'source-host' && captured.file.ws === 'source-ws' && captured.file.ctx === 'root:/source' && captured.file.path === '/source/file.go' && captured.file.line === 12, 'real DOM click preserves original host/workspace/context and resolved target');
 ok(captured.historyLinks === 0, 'history without a reliable source retains its existing text behavior');
 const otherRoot = `${base}/other-source`; fs.mkdirSync(otherRoot);
 const other = await createProjectFixture((p, b, m) => api(m, p, b), 'Other source workspace', [otherRoot]);
 await page.evaluate((id) => __loom.switchWorkspace(id), other.id);
 await until(() => page.evaluate((id) => __loom.app.wsId === id, other.id), 'other workspace active');
 await page.evaluate(() => window.__staleSourceLink.click());
 await until(() => page.locator('body').innerText().then((text) => text.includes('来源工作区或上下文已关闭')), 'stale source reports its original workspace closed');
 ok(await page.locator('.file-view-pane').count() === 0, 'a stale Chat link never opens a file in the newly focused workspace');
}
try {
 spawn(bin, ['serve', '--daemon', '--local', '--port', String(port)], { env, stdio: ['ignore', log, log] });
 await until(() => fs.existsSync(`${env.XDG_STATE_HOME}/loom/token`), 'token');
 const token = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim(); auth = { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' };
 await until(() => api('GET', '/api/health'), 'daemon');
 const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'Chat fixture', [root]);
 const pwmod = await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href), pw = pwmod.default || pwmod;
 browser = engine === 'webkit' ? await pw.webkit.launch({ headless: true }) : await pw.chromium.launch({ executablePath: chromePath(), headless: true, args: ['--no-sandbox', '--disable-gpu'] });
 const page = await browser.newPage({ viewport: { width: 1600, height: 1000 } });
 page.on('response', async (response) => {
  const url = new URL(response.url());
  if (!/\/terminals\/[^/]+\/chat$/.test(url.pathname) || !response.ok()) return;
  try {
   const data = await response.json();
   transcriptReads.push({ path: url.pathname, query: url.search, start: data.start, end: data.end, items: data.items?.length, newer: data.newer, waiting: data.waiting });
   if (transcriptReads.length > 50) transcriptReads.shift();
  } catch { /* the browser may close before a response body is read */ }
 });
 // Layout interactions keep their own deadline. WebKit also waits for
 // document fonts on every capture, including immediately after a theme change.
 const capture = name => page.screenshot({ path: path.join(shots, name), timeout: 20000 });
 page.setDefaultTimeout(5000);
 page.setDefaultNavigationTimeout(40000);
 // Match page-engine.mjs / e2e-port-forward.mjs: WPE's pageerror stream
 // includes caught network diagnostics. Native events identify uncaught JS.
 page.on('pageerror', (e) => diagnostics.push(e.stack || e.message));
 page.on('console', (msg) => console.log('BROWSER_CONSOLE', msg.type(), msg.text(), JSON.stringify(msg.location())));
 page.on('crash', () => errors.push('browser page crashed'));
 await page.exposeFunction('__argoChatUncaught', (text) => errors.push(text));
 await page.addInitScript(() => {
  const NativeObserver = window.IntersectionObserver;
  window.__chatVisibilityTrace = [];
  window.IntersectionObserver = class extends NativeObserver {
   constructor(callback, options) {
    super((entries, observer) => {
     const panes = entries.filter((entry) => entry.target.matches('.pane-term'));
     if (panes.length) {
      window.__chatVisibilityTrace.push(panes.map((entry) => ({ id: entry.target.dataset.term, visible: entry.isIntersecting, at: entry.time, target: entry.boundingClientRect.toJSON(), intersection: entry.intersectionRect.toJSON() })));
      if (window.__chatVisibilityTrace.length > 30) window.__chatVisibilityTrace.shift();
     }
     callback(entries, observer);
    }, options);
    this.chatCallback = callback;
   }
  };
  window.addEventListener('error', (e) => { if (e.error || e.message) void window.__argoChatUncaught(e.error?.stack || e.message); });
  window.addEventListener('unhandledrejection', (e) => void window.__argoChatUncaught(e.reason?.stack || String(e.reason)));
 });
 await page.goto(`http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}`);
 await page.waitForFunction(() => document.documentElement.dataset.ready === '1', null, { timeout: 40000 });
 await page.evaluate((id) => __loom.switchWorkspace(id), ws.id);
 const terms = [];
 for (const [native, profile] of [['claude', 'FakeClaude'], ['codex', 'FakeCodex']]) {
  const managed = await page.evaluate(({ profile, root }) => __loom.term.newAgent(profile, root), { profile, root });
  terms.push({ ...managed, label: `${native}-managed` });
  const manual = await page.evaluate((root) => __loom.term.newTerminal(root), root);
  await api('POST', `/api/terminals/${manual.id}/input`, { data: `${base}/bin/${native === 'claude' ? 'fake-cc' : 'fake-cx'}\n` });
  await until(async () => (await api('GET', `/api/terminals/${manual.id}`)).unmanaged?.session, `${native} manual session bound`);
  terms.push({ ...manual, label: `${native}-manual` });
 }
 await until(async () => (await api('GET', `/api/terminals?ws=${ws.id}`)).length === 4, 'four terminals');
 await page.evaluate(() => __loom.term.refresh?.());
 await sleep(11000); // Let private fixture startup hints expire before review captures.
 if (reviewOnly) {
  const { verifyHandoff } = await import('./review-handoff-checks.mjs');
  await verifyHandoff({ page, terms, ws, root, env, api, ok, until });
 } else if (sourceLinksOnly) {
  await sourceLinksChecks(page, terms, ws);
 } else {
 for (const t of terms) {
  await page.evaluate((id) => __loom.term.focusTerminal(id), t.id);
  const pane = page.locator(`.pane[data-term="${t.id}"]`);
  await until(() => pane.locator('.agent-chat-toggle').isVisible(), `${t.label} toggle`);
  await page.evaluate((id) => { window.__chatTerminalBefore = __loom.term.paneOf(id).term; }, t.id);
  await pane.locator('.agent-chat-toggle button').nth(1).evaluate((el) => el.click());
  const note = pane.locator('.pane-note').getByRole('button', { name: '知道了', exact: true });
  if (await note.isVisible()) await note.click();
  await until(() => pane.locator('.chat-message').count().then((n) => n > 0), `${t.label} messages`);
  await until(() => pane.locator('.chat-message strong').allTextContents().then((s) => s.includes('Markdown works')), `${t.label} Markdown`);
  ok(await page.evaluate((id) => {
   const chat = __loom.term.paneOf(id).chat;
   chat.observer.chatCallback([{ isIntersecting: false }, { isIntersecting: true }]);
   return chat.visible && chat.canPoll();
  }, t.id), `${t.label}: batched visibility uses the final observation`);
  if (t.label === 'codex-managed') await exerciseTaskProgress(page, pane, t.id);
  const processEntries = pane.locator('.chat-process');
  const processEntry = processEntries.first();
  ok(await processEntries.count() === 3 && await pane.locator('.chat-activity').count() === 0, `${t.label}: contiguous activity runs fold into chronological process entries with no nested activity layer`);
  ok(await pane.locator('.chat-process .chat-message').count() === 0, `${t.label}: assistant prose never folds into .chat-process`);
  ok(await processEntry.locator(':scope > .chat-process-body > .chat-tool[data-type="thinking"]').count() > 0, `${t.label}: native thinking is folded into the process body`);
  ok(!await page.evaluate(() => window.chatUnsafe), `${t.label}: transcript HTML remains text`);
  ok(!(await pane.locator('.chat-tool > summary').allTextContents()).some((s) => /file_path|new_string|"questions"|"cmd"/.test(s)), `${t.label}: collapsed tools use semantic summaries`);
  ok(await pane.locator('.chat-tool[data-type="result"]').count() === 0, `${t.label}: tool results stay with their calls`);
  ok(await processEntries.evaluateAll((els) => els.every((el) => !el.open)), `${t.label}: processes start collapsed`);
  ok((await processEntry.locator('.chat-process-failure').innerText()).includes('失败'), `${t.label}: collapsed process exposes failure status`);
  const userNotice = pane.locator('.chat-user-notice').filter({ hasText: 'USER-NOTICE-OUTSIDE-PROCESS' });
  ok(await userNotice.count() === 1 && await userNotice.isVisible(), `${t.label}: async user notice stays visible while the process is collapsed`);
  ok(await userNotice.evaluate((el) => !el.closest('.chat-process')), `${t.label}: async user notice is primary content outside the process`);
  await userNotice.evaluate((el) => { window.__chatUserNotice = el; });
  const processSummary = processEntry.locator(':scope > summary');
  await processSummary.focus();
  await processSummary.press('ArrowRight');
  ok(await processEntry.evaluate((el) => el.open), `${t.label}: ArrowRight expands the process`);
  await processSummary.press('ArrowRight');
  ok(await processEntry.evaluate((el) => el.contains(document.activeElement) && document.activeElement.matches('.chat-process-body > .chat-tool > summary')), `${t.label}: keyboard enters a direct tool detail without an activity layer`);
  await page.keyboard.press('Escape');
  ok(await processEntry.evaluate((el) => !el.open) && await processSummary.evaluate((el) => document.activeElement === el), `${t.label}: Escape collapses the process and restores summary focus`);
  await setProcess(pane, true);
  ok(await processEntry.locator(':scope > .chat-process-body').evaluate((el) => parseFloat(getComputedStyle(el).borderLeftWidth) > 0), `${t.label}: expanded process shows its vertical detail rail`);
  const edit = pane.locator('.chat-tool[data-tool="edit"]').filter({ hasText: 'example.go' }).first();
  ok((await edit.locator('summary').innerText()).includes('+1') && (await edit.locator('summary').innerText()).includes('−1'), `${t.label}: edit summary counts changed lines`);
  await edit.locator('summary').click();
  await until(() => pane.locator('.chat-diff').count(), `${t.label} lazy diff`);
  ok(true, `${t.label}: tool call expands with diff`);
  const reads = pane.locator('.chat-tool[data-tool="reads"]');
  const readsSummary = reads.locator(':scope > summary');
  ok((await readsSummary.innerText()).includes('读取了 5 个文件'), `${t.label}: consecutive reads collapse`);
  await until(() => reads.evaluate((el) => el.open), `${t.label} first process expansion auto-opens reads`);
  ok(true, `${t.label}: first process expansion auto-opens reads`);
  ok(await reads.locator(':scope > .chat-read-run > .chat-tool').count() === 5, `${t.label}: automatic reads expansion mounts every read detail`);
  await readsSummary.click();
  ok(await reads.evaluate((el) => !el.open), `${t.label}: reads can be manually collapsed after automatic reveal`);
  await readsSummary.click();
  ok(await reads.evaluate((el) => el.open), `${t.label}: manually collapsed reads can be reopened`);
  const cmd = pane.locator('.chat-tool[data-tool="command"]').filter({ hasText: '运行 go test ./x' });
  ok((await cmd.locator('summary').innerText()).includes('失败'), `${t.label}: failed command visible on one row`);
  await cmd.locator('summary').click();
  ok(!(await cmd.locator('.chat-tool-text').allTextContents()).join('').includes('LAST-OUTPUT-LINE'), `${t.label}: long output starts truncated`);
  await cmd.getByRole('button', { name: /查看全部/ }).click();
  ok((await cmd.locator('.chat-tool-text').allTextContents()).join('').includes('LAST-OUTPUT-LINE'), `${t.label}: full bounded output can be viewed`);
  const fullOutput = await cmd.locator('.chat-output[data-output="output"] pre').textContent();
  await cmd.locator('.chat-output-all').focus();
  // History mode intentionally freezes the page; exercise result refresh while following latest.
  await followLatest(pane);
  command(t.label, [{ type: 'record', record: nativeResult(t.label, 'test-command', fullOutput + '\nUPDATED-OUTPUT-LINE', true) }]);
  await until(() => cmd.locator('.chat-tool-text').allTextContents().then((xs) => xs.join('').includes('UPDATED-OUTPUT-LINE')), `${t.label} updated command output`);
  ok(await cmd.locator('.chat-output-all').evaluate((el) => el.getAttribute('aria-expanded') === 'true' && document.activeElement === el), `${t.label}: latest command updates retain full output and keyboard focus`);
  ok(await userNotice.evaluate((el) => el === window.__chatUserNotice && el.isConnected && !el.closest('.chat-process')), `${t.label}: user notice DOM survives process toggles and native result updates`);
  await cmd.locator('summary').click();
  ok(await reads.evaluate((el) => el.open), `${t.label}: reads stay open for nested detail checks`);
  const read = reads.locator('.chat-tool').first();
  ok(await read.isVisible(), `${t.label}: nested read detail is visible before expansion`);
  await read.locator(':scope > summary').click();
  const longRead = 'read output\n'.repeat(500) + 'READ-OUTPUT-END';
  await followLatest(pane);
  command(t.label, [{ type: 'record', record: nativeResult(t.label, 'read-0', longRead) }]);
  await until(() => read.locator('.chat-output-all').count(), `${t.label} lazy nested read output`);
  await read.locator('.chat-output-all').click();
  await read.locator('.chat-output-all').focus();
  await followLatest(pane);
  command(t.label, [{ type: 'record', record: nativeResult(t.label, 'read-0', longRead + '\nREAD-OUTPUT-UPDATED') }]);
  await until(() => read.locator('.chat-tool-text').allTextContents().then((xs) => xs.join('').includes('READ-OUTPUT-UPDATED')), `${t.label} lazy nested output updated`);
  ok(await read.locator('.chat-output-all').evaluate((el) => el.getAttribute('aria-expanded') === 'true' && document.activeElement === el && el.closest('.chat-tool').open && el.closest('.chat-read-run').closest('.chat-tool').open), `${t.label}: nested lazy tool retains full output, disclosure and focus`);
  await reads.locator(':scope > summary').click();
  const plan = pane.locator('.chat-tool[data-tool="plan"]');
  await plan.locator('summary').click();
  await until(() => plan.locator('[data-status="completed"]').count().then((n) => n === 1), `${t.label} lazy plan details`);
  ok(await plan.locator('[data-status="completed"]').count() === 1, `${t.label}: plan steps render with completion state`);
  await plan.locator('summary').click();
  ok(await pane.locator('.chat-turn').last().locator('.chat-turn-head').count() === 1, `${t.label}: assistant heading appears once per turn`);
  ok((await pane.locator('.chat-tool[data-tool="web"] > summary').innerText()).includes('搜索网页 Go test documentation'), `${t.label}: native web search uses a semantic summary`);
  ok(await pane.locator('.chat-scroll').evaluate((el) => el.scrollWidth <= el.clientWidth + 1), `${t.label}: wide output and code never widen the pane`);
  if (t.label.endsWith('-managed')) {
   await setProcess(pane, false);
   await pane.locator('.chat-message[data-role="user"]').filter({ hasText: `native welcome ${t.label}` }).scrollIntoViewIfNeeded();
   for (const theme of ['light', 'dark']) {
    await page.emulateMedia({ colorScheme: theme }); await page.evaluate(async (v) => {
     __loom.app.settings.uiAppearance = v;
     (await import('/js/appearance.js')).applyAppearance(false);
    }, theme);
    await setProcess(pane, true);
    const contrast = await pane.locator('.agent-chat').evaluate((root) => {
     // Resolve color(srgb ...) and rgb(...) in the same 8-bit color space.
     const canvas = document.createElement('canvas');
     canvas.width = canvas.height = 1;
     const ctx = canvas.getContext('2d', { willReadFrequently: true });
     const rgb = (s) => {
      ctx.clearRect(0, 0, 1, 1);
      ctx.fillStyle = s;
      ctx.fillRect(0, 0, 1, 1);
      const [r, g, b, a] = ctx.getImageData(0, 0, 1, 1).data;
      return [r, g, b, a / 255];
     };
     const lum = (v) => v.slice(0, 3).map((x) => { x /= 255; return x <= 0.04045 ? x / 12.92 : ((x + .055) / 1.055) ** 2.4; }).reduce((s, x, i) => s + x * [.2126, .7152, .0722][i], 0);
     return ['.chat-turn-head', '.chat-process > summary', '.chat-process-failure', '.chat-user-notice', '.chat-tool > summary', '.chat-file', '.chat-tool-failure', '.chat-keyboard-hint', '.chat-added', '.chat-removed'].flatMap((selector) => {
      const el = root.querySelector(selector); if (!el || !el.getClientRects().length || !el.textContent) return [];
      let bg = el, color;
      while (bg) { color = rgb(getComputedStyle(bg).backgroundColor); if (color?.length === 3 || color?.[3] === 1) break; bg = bg.parentElement; }
      const fg = lum(rgb(getComputedStyle(el).color)), back = lum(color);
      return [{ selector, ratio: (Math.max(fg, back) + .05) / (Math.min(fg, back) + .05) }];
     });
    });
    contrasts.push({ pane: t.label, theme, values: contrast });
    if (contrast.some((v) => v.ratio < 4.5)) console.error('Low contrast', contrast);
    ok(['.chat-process > summary', '.chat-process-failure', '.chat-user-notice'].every((selector) => contrast.some((v) => v.selector === selector)) && contrast.every((v) => v.ratio >= 4.5), `${t.label}: ${theme} chat text contrast >= 4.5:1`);
    await setProcess(pane, false);
    await capture(`${engine}-${t.label}-${theme}.png`);
   }
   await setProcess(pane, true);
  }
  fs.mkdirSync(`${root}/b`, { recursive: true });
  fs.writeFileSync(`${root}/example.go`, 'ROOT-EXAMPLE\n');
  fs.writeFileSync(`${root}/b/example.go`, 'OTHER-EXAMPLE\n');
  await edit.locator('.chat-file').evaluate((el) => el.click());
  await until(() => page.locator('.file-view-pane').innerText().then((s) => s.includes('ROOT-EXAMPLE')), 'file view loads recorded cwd file');
  await page.evaluate((id) => __loom.term.focusTerminal(id), t.id);
  await page.evaluate((id) => { const p = __loom.term.paneOf(id); p.info = { ...p.info, cwdNow: p.info.cwd + '/b' }; }, t.id);
  await edit.locator('.chat-file').evaluate((el) => el.click());
  await until(() => page.locator('.file-view-pane').innerText().then((s) => s.includes('ROOT-EXAMPLE')), 'file view keeps recorded cwd after cd');
  await page.evaluate((id) => __loom.term.focusTerminal(id), t.id);
  await pane.locator('.agent-chat-toggle button').first().evaluate((el) => el.click());
  await pane.locator('.agent-chat-toggle button').nth(1).evaluate((el) => el.click());
  await edit.locator('.chat-file').evaluate((el) => el.click());
  await until(() => page.locator('.file-view-pane').innerText().then((s) => s.includes('ROOT-EXAMPLE')), 'reopened history keeps recorded cwd');
  await page.evaluate((id) => __loom.term.focusTerminal(id), t.id);
  const missingCwd = pane.locator('.chat-tool[data-tool="edit"]').filter({ hasText: 'other.go' });
  ok(await missingCwd.locator('.chat-file-unresolved').count() === 1 && await missingCwd.locator('.chat-file').count() === 0, 'missing cwd stays explicitly unresolved');
  await page.evaluate(() => { window.__copiedPath = ''; navigator.clipboard.writeText = async (text) => { window.__copiedPath = text; }; });
  await missingCwd.locator('.chat-file-copy').evaluate((el) => el.click());
  ok(await page.evaluate(() => window.__copiedPath) === 'other.go', 'missing cwd copies path without opening a guessed file');
  ok(await page.locator('.toasts .toast').evaluateAll(nodes => nodes.some(el => el.textContent === '已复制文件路径') && !nodes.some(el => el.textContent === 'undefined')), 'path copy has meaningful feedback');
  await page.evaluate((id) => __loom.term.focusTerminal(id), t.id);
  const answer = pane.locator('.chat-message').filter({ hasText: 'Markdown works' });
  await answer.locator('.chat-copy').focus();
  ok(await answer.locator('.chat-copy').evaluate((el) => getComputedStyle(el).opacity === '1'), `${t.label}: message copy is visible on keyboard focus`);
  await answer.locator('.chat-copy').click();
  ok((await page.evaluate(() => window.__copiedPath)).includes('**Markdown works**'), `${t.label}: message copy preserves source Markdown`);
  await answer.getByRole('button', { name: '复制代码', exact: true }).click();
  ok((await page.evaluate(() => window.__copiedPath)).startsWith('// wide-code '), `${t.label}: code copy excludes message prose`);
  const input = pane.locator('.chat-input');
  await input.fill('短消息');
  const shortHeight = await input.evaluate((el) => el.clientHeight);
  await input.fill(Array.from({ length: 18 }, (_, i) => `第 ${i + 1} 行，检查输入框自动增高`).join('\n'));
  await until(() => input.evaluate((el, h) => el.clientHeight > h, shortHeight), 'composer layout after multiline input');
  const tall = await input.evaluate((el) => ({ height: el.clientHeight, scroll: el.scrollHeight, resize: getComputedStyle(el).resize }));
  ok(tall.height > shortHeight && tall.height <= 216 && tall.scroll > tall.height && tall.resize === 'none', `${t.label}: composer grows to a bounded scrollable height`);
  await input.fill('');
  ok(await pane.locator('.chat-send').isDisabled(), `${t.label}: empty composer has no active send action`);
  await input.fill('IME 候选确认');
  const beforeIME = fs.readFileSync(`${env.HOME}/${t.label}-input`, 'utf8');
  await input.evaluate((el) => {
   el.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true }));
   el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', keyCode: 229, isComposing: true, bubbles: true, cancelable: true }));
   el.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true }));
   el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }));
  });
  await sleep(100);
  ok(await input.inputValue() === 'IME 候选确认' && fs.readFileSync(`${env.HOME}/${t.label}-input`, 'utf8') === beforeIME, `${t.label}: IME confirmation Enter does not send`);
  await input.fill('换行检查'); await input.press('Shift+Enter');
  ok((await input.inputValue()).includes('\n'), `${t.label}: Shift+Enter inserts a newline`);
  await input.fill('');

  const findKey = await page.evaluate(() => /Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent) ? 'Meta+f' : 'Control+f');
  await input.fill('导航草稿保留'); await input.evaluate(el => el.setSelectionRange(2, 6));
  await input.evaluate(el => {
   el.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true }));
   el.dispatchEvent(new KeyboardEvent('keydown', { key: 'f', code: 'KeyF', ctrlKey: true, keyCode: 229, isComposing: true, bubbles: true, cancelable: true }));
   el.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true }));
  });
  ok(await pane.locator('.chat-find-panel').isHidden(), `${t.label}: IME keys do not open conversation search`);
  await input.press(findKey);
  const find = pane.locator('.chat-find-query');
  await find.fill('Native answer');
  await until(() => pane.locator('.chat-find-result').count().then(n => n > 0), `${t.label} assistant search`);
  await find.evaluate(el => {
   el.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true }));
   for (const key of ['Enter', 'Escape']) el.dispatchEvent(new KeyboardEvent('keydown', { key, keyCode: 229, isComposing: true, bubbles: true, cancelable: true }));
   el.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true }));
   el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }));
  });
  ok(await pane.locator('.chat-find-panel').isVisible() && await pane.evaluate(el => !__loom.term.paneOf(el.dataset.term).chat.navigation.selected), `${t.label}: navigation IME confirmation neither jumps nor closes`);
  await find.press('Enter');
  await until(() => pane.locator('.chat-location .sv-text').textContent().then(text => text.includes('Native answer')), `${t.label} exact assistant location`);
  await find.press('Escape');
  ok(await input.evaluate(el => document.activeElement === el && el.value === '导航草稿保留' && el.selectionStart === 2 && el.selectionEnd === 6), `${t.label}: find/Escape preserves draft and restores focus/selection`);
  await pane.locator('.chat-scroll').focus(); await pane.locator('.chat-scroll').press(findKey);
  ok(await find.evaluate(el => document.activeElement === el), `${t.label}: Chat transcript shortcut opens conversation find`);
  await find.press('Escape');
  await input.focus();
  await pane.getByRole('button', { name: '提问目录', exact: true }).click();
  await until(() => pane.locator('.chat-find-result').count().then(n => n > 0), `${t.label} question directory`);
  ok(await pane.evaluate(el => __loom.term.paneOf(el.dataset.term).chat.navigation.window.items.every(it => it.role === 'user')), `${t.label}: directory contains user messages only`);
  await pane.locator('.chat-find-result').filter({ hasText: `native welcome ${t.label}` }).click();
  await until(() => pane.locator('.chat-location .sv-text').textContent().then(text => text === `native welcome ${t.label}`), `${t.label} exact user location`);
  await pane.getByRole('button', { name: '关闭会话导航', exact: true }).click();
  ok(await input.evaluate(el => document.activeElement === el && el.value === '导航草稿保留'), `${t.label}: directory click/close restores the composer`);
  await pane.locator('.chat-jump').click(); await input.fill('');

  await pane.locator('.chat-input').fill(`hello ${t.label}`);
  await pane.locator('.chat-send').click({ timeout: 15000 });
  await until(() => pane.locator('.chat-list').innerText().then((s) => s.includes(`Received: hello ${t.label}`)), `${t.label} guarded send`);
  await until(() => pane.locator('.chat-pending').isHidden(), `${t.label}: echoed direct send auto-clears delivery receipt`);
  ok(true, `${t.label}: composer -> protected delivery -> native echo auto-clears receipt`);
  // ChatRail is mounted inside .chat-stage for both managed and unmanaged Chat panes.
  await until(() => pane.locator('.chat-stage > .agent-rail.chat-rail[data-state="available"] .agent-rail-tick').count().then((n) => n > 0), `${t.label} ChatRail available`);
  await pane.locator('.chat-stage > .agent-rail.chat-rail .agent-rail-tick').first().hover();
  await until(() => pane.locator('.chat-stage > .agent-rail.chat-rail .agent-rail-preview').isVisible(), `${t.label} ChatRail preview`);
  await pane.locator('.chat-stage > .agent-rail.chat-rail .agent-rail-preview').getByRole('button', { name: '放进输入框', exact: true }).click();
  ok((await pane.locator('.chat-input').inputValue()).trim().length > 0, `${t.label}: ChatRail 放进输入框 inserts full prompt into chat input`);
  await pane.locator('.chat-input').fill('');
  await pane.locator('.chat-stage > .agent-rail.chat-rail .agent-rail-tick').first().click();
  await until(() => pane.locator('.chat-location').count().then((n) => n > 0), `${t.label} ChatRail click jumps and highlights user turn`);
  await followLatest(pane);
  command(t.label, [{ type: 'busy' }]);
  await until(() => pane.locator('.chat-run').isVisible(), `${t.label} live run footer`);
  await until(() => pane.locator('.chat-run').evaluate(el => el.querySelector('.chat-run-text').innerText.includes('go test ./busy') && /\d+ 秒/.test(el.querySelector('time').innerText)), `${t.label} active tool and elapsed time`);
  if (t.label.endsWith('-managed')) {
   await pane.locator('.chat-input').fill('working steer check');
   ok(await pane.locator('.chat-interject').isVisible() && await pane.locator('.chat-interject').isEnabled(), `${t.label}: managed working Chat exposes enabled 插话 button`);
   await pane.locator('.chat-input').fill('');
  } else {
   ok(await pane.locator('.chat-interject').isHidden(), `${t.label}: unmanaged working Chat keeps 插话 hidden`);
  }
  const runningProcess = pane.locator('.chat-process').last();
  ok(await runningProcess.evaluate((el) => !el.open && el.dataset.running === 'true'), `${t.label}: running process starts collapsed with live status`);
  await runningProcess.locator(':scope > summary').click();
  await runningProcess.locator(':scope > .chat-process-body > .chat-tool > summary').click();
  await runningProcess.evaluate((el) => { window.__runningProcess = el; });
  await capture(`${engine}-${t.label}-running.png`);
  await followLatest(pane);
  await pane.getByRole('button', { name: '打断当前回复', exact: true }).click();
  await until(() => fs.readFileSync(`${env.HOME}/${t.label}-input`, 'utf8').includes('"interrupt"'), `${t.label} CLI interrupt key`);
  ok(true, `${t.label}: running footer interrupts the owning managed or manual CLI`);
  await until(() => pane.locator('.chat-run').isHidden(), `${t.label} footer stops`);
  await until(() => runningProcess.locator('.chat-process-failure').innerText().then((s) => s.includes('失败')), `${t.label} interrupted process receives native failure`);
  ok(await runningProcess.evaluate((el) => el === window.__runningProcess && el.open && el.dataset.running === 'false' && el.querySelector('.chat-process-body > .chat-tool').open), `${t.label}: result updates preserve the expanded process and direct tool`);
  const beforeAttach = fs.readFileSync(`${env.HOME}/${t.label}-input`, 'utf8');
  const chooser = page.waitForEvent('filechooser');
  await pane.getByRole('button', { name: '添加附件', exact: true }).click();
  await (await chooser).setFiles({ name: 'picked-notes.txt', mimeType: 'text/plain', buffer: Buffer.from('File chosen from the attachment button') });
  await until(() => pane.locator('.chat-attachment').count().then((n) => n === 1), `${t.label} picked attachment uploaded`);
  ok(fs.readFileSync(`${env.HOME}/${t.label}-input`, 'utf8') === beforeAttach, `${t.label}: file picker adds an attachment without sending`);
  await pane.getByRole('button', { name: '移除附件 picked-notes.txt', exact: true }).click();
  await pasteImage(pane);
  await until(() => pane.locator('.chat-attachment.chat-attachment-image img').count().then((n) => n === 1), `${t.label} pasted image renders square preview thumbnail`);
  const imgAttachPath = await pane.locator('.chat-attachment.chat-attachment-image').first().getAttribute('title');
  await dropFile(pane);
  await until(() => pane.locator('.chat-attachment').count().then((n) => n === 2), `${t.label} attachments uploaded`);
  ok(await page.evaluate(async (id) => (await import('/js/delivery.js')).composerDraftTerminals().includes(id), t.id), `${t.label}: attachment-only drafts protect automatic delivery`);
  ok(fs.readFileSync(`${env.HOME}/${t.label}-input`, 'utf8') === beforeAttach, `${t.label}: uploads wait for explicit send`);
  await capture(`${engine}-${t.label}-attachments.png`);
  if (t.label === 'codex-manual') {
   await page.reload(); await page.waitForFunction(() => document.documentElement.dataset.ready === '1', null, { timeout: 40000 });
   await page.evaluate((id) => __loom.term.focusTerminal(id), t.id);
   await page.evaluate((id) => { window.__chatTerminalBefore = __loom.term.paneOf(id).term; }, t.id);
   await until(() => pane.locator('.chat-attachment').count().then((n) => n === 2), 'attachments restored with native session draft');
   ok(true, 'reload restores attachments in the original native session draft');
   await pane.locator('.chat-input').evaluate((el) => {
    const dt = new DataTransfer(); dt.items.add(new File(['<svg/>'], 'vector.svg', { type: 'image/svg+xml' }));
    const e = new Event('paste', { bubbles: true, cancelable: true }); Object.defineProperty(e, 'clipboardData', { value: dt }); el.dispatchEvent(e);
   });
   ok((await pane.locator('.chat-notice').innerText()).includes('请先转换格式'), 'unsupported clipboard image has an explicit message');
   await pane.locator('.chat-composer').evaluate((el) => {
    const dt = new DataTransfer(); dt.setData('text/uri-list', 'loom-file://11111111-1111-4111-8111-111111111111/33333333-3333-4333-8333-333333333333');
    const e = new Event('drop', { bubbles: true, cancelable: true }); Object.defineProperty(e, 'dataTransfer', { value: dt }); el.dispatchEvent(e);
   });
   ok((await pane.locator('.chat-notice').innerText()).includes('暂不支持跨主机'), 'unsupported cross-host path drop is held instead of injecting native input');
   command(t.label, [{ type: 'draft', text: 'terminal-unsent-draft' }]);
   await until(() => page.evaluate((id) => { const p = __loom.term.paneOf(id), b = p.term.buffer.active; return b.getLine(b.cursorY + b.baseY)?.translateToString(true).includes('terminal-unsent-draft'); }, t.id), 'private native draft painted');
   await pane.locator('.chat-input').fill('查看附件'); await pane.locator('.chat-send').click();
   await until(() => pane.locator('.chat-pending-item').innerText().then((s) => s.includes('终端输入框')), 'draft protection refusal retains its exact reason');
   await pane.locator('.chat-pending-item').getByRole('button', { name: '放回输入框', exact: true }).click();
   ok(await pane.locator('.chat-input').inputValue() === '查看附件' && await pane.locator('.chat-attachment').count() === 2, 'failed attachment send restores text and references without duplicating paths');
   await pane.locator('.chat-pending-item').getByRole('button', { name: '移除提示', exact: true }).click();
   command(t.label, [{ type: 'draft', text: '' }]);
   await until(() => page.evaluate((id) => { const p = __loom.term.paneOf(id), b = p.term.buffer.active; return !b.getLine(b.cursorY + b.baseY)?.translateToString(true).includes('terminal-unsent-draft'); }, t.id), 'private native draft cleared by fixture');
  }
  await pane.locator('.chat-input').fill('查看附件');
  await pane.locator('.chat-send').click();
  await until(() => fs.readFileSync(`${env.HOME}/${t.label}-input`, 'utf8').includes('查看附件'), `${t.label} attachment input`);
  await until(() => pane.locator('.chat-pending').isHidden(), `${t.label}: echoed attachment send auto-clears delivery receipt`);
  await until(() => pane.locator('.chat-message[data-role="user"] .chat-message-images img').last().evaluate((img) => img.complete && img.naturalWidth > 0 && img.src.includes('/chat/image')), `${t.label}: echoed image attachment renders loaded thumbnail via /chat/image`);
  const sent = pane.locator('.chat-message[data-role="user"]').last();
  const fileChip = sent.locator('.chat-message-file');
  ok((await fileChip.locator('span').textContent()) === 'notes.txt' && await fileChip.isVisible() && !(await sent.innerText()).includes('文件引用：'), `${t.label}: file reference shows a short name instead of an upload path`);
  await page.evaluate(() => { navigator.clipboard.writeText = async (text) => { window.__copiedPath = text; }; });
  await fileChip.click();
  const copiedFile = await page.evaluate(() => window.__copiedPath);
  ok(copiedFile.startsWith('/') && copiedFile.endsWith('/notes.txt') && fs.readFileSync(copiedFile, 'utf8') === 'file attachment body', `${t.label}: click copies the original file path`);
  await sent.locator('.chat-copy').click();
  ok((await page.evaluate(() => window.__copiedPath)).includes(copiedFile), `${t.label}: copying the whole message retains the attachment reference`);
  const rawAfterAttach = decodeRawLog(fs.readFileSync(`${env.HOME}/${t.label}-raw`, 'utf8'));
  const inputAfterAttach = fs.readFileSync(`${env.HOME}/${t.label}-input`, 'utf8');
  ok(imgAttachPath && rawAfterAttach.includes(`\x1b[200~${imgAttachPath} \x1b[201~`) && rawAfterAttach.includes('\x1b[200~查看附件'), `${t.label}: CLI receives separate native bracketed pastes for image path and text`);
  ok(!rawAfterAttach.includes('<attached_images>') && !inputAfterAttach.includes('<attached_images>') && !inputAfterAttach.includes('请用 Read') && !inputAfterAttach.includes('图片查看工具'), `${t.label}: zero <attached_images> or legacy Read boilerplate emitted`);
  ok(await pane.locator('.chat-attachment').count() === 0, `${t.label}: successful delivery clears attachment draft`);
  await pane.locator('.chat-input').fill('保留的草稿');
  command(t.label, [{ type: 'terminal' }]);
  await pane.locator('.agent-chat-toggle button').first().evaluate((el) => el.click());
  ok(await page.evaluate((id) => { const p = __loom.term.paneOf(id); return !!p.term && p.opened && p.term === window.__chatTerminalBefore; }, t.id), `${t.label}: terminal remains mounted`);
  await until(() => page.evaluate((id) => { const b = __loom.term.paneOf(id).term.buffer.active; return Array.from({ length: b.length }, (_, i) => b.getLine(i)?.translateToString(true) || '').join('\n').includes('BACKGROUND-OUTPUT'); }, t.id), `${t.label} background terminal output retained`);
  ok(true, `${t.label}: hidden terminal continues receiving output`);
  await page.evaluate(() => window.loom.command('find'));
  ok(await pane.locator('.term-search').isVisible() && await pane.locator('.chat-find-panel').isHidden(), `${t.label}: terminal find keeps its own search outside Chat`);
  ok(await pane.locator('.term-search input').evaluate(el => el.dispatchEvent(new KeyboardEvent('keydown', { key: 'f', code: 'KeyF', ctrlKey: true, isComposing: true, keyCode: 229, bubbles: true, cancelable: true }))), `${t.label}: non-Chat IME keys retain native ownership`);
  await pane.locator('.term-search input').press('Escape');
  await pane.locator('.agent-chat-toggle button').nth(1).evaluate((el) => el.click());
  ok(await pane.locator('.chat-input').inputValue() === '保留的草稿', `${t.label}: toggle preserves draft`);
  await pane.locator('.chat-input').fill('');
 }
 let target = terms[1], label = target.label;
 await page.evaluate((id) => __loom.term.focusTerminal(id), target.id);
 let pane = page.locator(`.pane[data-term="${target.id}"]`);
 await until(() => pane.isVisible(), 'managed target visible');
 for (const text of ['rapid one', 'rapid two']) { await pane.locator('.chat-input').fill(text); await pane.locator('.chat-input').press('Enter'); }
 await until(() => fs.readFileSync(`${env.HOME}/${label}-input`, 'utf8').includes('rapid two'), 'rapid sends reached CLI');
 await until(() => pane.locator('.chat-pending-item').count().then((n) => n === 2), 'two local delivery receipts');
 command(label, [{ type: 'flush' }]);
 await until(() => pane.locator('.chat-pending').isHidden(), 'merged rapid sends auto-clear both delivery receipts after flush');
 ok(true, 'rapid sends stay visible before flush and auto-clear after merged echo');
 for (let n = 0; n < 2; n++) {
  await pane.locator('.chat-input').fill('repeat'); await pane.locator('.chat-input').press('Enter');
  await until(() => pane.locator('.chat-pending-item').count().then((n) => n === 1), 'repeated bubble');
  await sleep(1600);
  ok(await pane.locator('.chat-pending-item').count() === 1, `repeated prompt ${n + 1} keeps its local receipt before flush despite earlier identical turns`);
  command(label, [{ type: 'flush' }, { type: 'assistant', text: `repeat completion ${n}` }]);
  await until(() => pane.locator('.chat-pending').isHidden(), `repeated prompt ${n + 1} auto-clears after post-boundary echo`);
 }
 // Direct echoed send auto-clears cleanly on its own post-boundary native row.
 await pane.locator('.chat-input').fill('other-direct');
 await pane.locator('.chat-send').click();
 await until(() => pane.locator('.chat-list').innerText().then((s) => s.includes('Received: other-direct')), 'direct send echoed');
 await until(() => pane.locator('.chat-pending').isHidden(), 'direct send receipt auto-clears after echo');
 const queuedTarget = terms[0];
 command(queuedTarget.label, [{ type: 'busy' }]);
 await page.evaluate((id) => __loom.term.focusTerminal(id), queuedTarget.id);
 const queuedPane = page.locator(`.pane[data-term="${queuedTarget.id}"]`);
 await until(() => queuedPane.locator('.chat-run').isVisible(), 'queued target working before send');
 await queuedPane.locator('.chat-input').fill('other-queued');
 await queuedPane.locator('.chat-interject[data-when=queue]').click();
 await until(() => queuedPane.locator('.chat-queue').isVisible() && queuedPane.locator('.chat-queue-row').innerText().then((s) => s.includes('other-queued')), 'queued send appears in inline .chat-queue strip');
 await queuedPane.locator('.agent-chat-toggle button').nth(1).evaluate((el) => el.click());
 await api('POST', `/api/terminals/${queuedTarget.id}/input`, { data: 'other-queued\n' });
 if (await queuedPane.locator('.chat-jump').isVisible()) await queuedPane.locator('.chat-jump').click();
 await until(() => queuedPane.locator('.chat-list').innerText().then((s) => s.includes('other-queued')), 'other queued writer native row');
 ok(await queuedPane.locator('.chat-queue').isVisible() && await queuedPane.locator('.chat-queue-row').count() === 1, 'another client same text does not acknowledge queued send in .chat-queue');
 await queuedPane.locator('.chat-queue-row .chat-queue-withdraw').click();
 await until(() => queuedPane.locator('.chat-queue').isHidden() && queuedPane.locator('.chat-pending').isHidden(), 'inline queue strip 撤回 withdraws queued item and clears local receipt');
 command(queuedTarget.label, [{ type: 'done' }]);
 await page.evaluate((id) => __loom.term.focusTerminal(id), target.id);
 command(label, [{ type: 'draft', text: 'terminal-unsent-draft' }]);
 await pane.locator('.chat-input').fill('other-fail');
 await pane.locator('.chat-send').click();
 await until(() => pane.locator('.chat-pending-item small').allTextContents().then((xs) => xs.some((x) => x.includes('终端输入框'))), 'failed receipt before other writer');
 await api('POST', `/api/terminals/${target.id}/input`, { data: 'other-fail\n' });
 await sleep(200);
 ok(await pane.locator('.chat-pending-item').count() === 1 && (await pane.locator('.chat-pending-item small').allTextContents()).some((x) => x.includes('终端输入框')), 'another client same text does not confirm failed send');
 await pane.locator('.chat-input').fill('new draft after failure');
 await pane.locator('.chat-pending-item').getByRole('button', { name: '放回输入框', exact: true }).click();
 ok(await pane.locator('.chat-input').inputValue() === 'new draft after failure' && (await pane.locator('.chat-notice').innerText()).includes('已有新草稿'), 'restoring a failed send preserves a newer draft');
 await pane.locator('.chat-pending-item').getByRole('button', { name: '移除提示', exact: true }).click();
 command(label, [{ type: 'draft', text: '' }]);
 command(label, [{ type: 'done' }]);
 // A rewritten native transcript must not acknowledge an older uncertain
 // send with a same-text row from the replacement byte window.
 await pane.locator('.chat-input').fill('repeat'); await pane.locator('.chat-input').press('Enter');
 await until(() => pane.locator('.chat-pending-item small').allTextContents().then((v) => v.some((s) => s.includes('已投递'))), 'send accepted before native reset');
 fs.truncateSync(fs.readFileSync(`${env.HOME}/${label}-path`, 'utf8'), 0);
 command(label, [{ type: 'flush' }, { type: 'assistant', text: 'replacement native window' }]);
 await until(() => pane.locator('.chat-pending-item').innerText().then((s) => s.includes('记录已变化')), 'native reset keeps uncertain send visible');
 await until(() => pane.locator('.chat-list').innerText().then((s) => s.includes('replacement native window')), 'read replacement native window');
 ok(await pane.locator('.chat-pending-item').count() === 1, 'native reset preserves an uncertain send across a same-text replacement row');
 await pane.locator('.chat-pending-item').getByRole('button', { name: '移除提示', exact: true }).click();
 target = terms[0]; label = target.label;
 await page.evaluate((id) => __loom.term.focusTerminal(id), target.id);
 pane = page.locator(`.pane[data-term="${target.id}"]`);
 await until(() => pane.isVisible(), 'long-session target visible');
 await until(() => pane.locator('.chat-list').innerText().then((s) => s.includes('native welcome claude-managed')), 'long-session page restored after reload');
 const scroll = pane.locator('.chat-scroll');
 await until(() => scroll.evaluate((el) => el.scrollHeight > el.clientHeight + 150), 'long-session viewport has scrollable history');
 await page.waitForFunction(id => !__loom.term.paneOf(id).chat.pinningLayout, target.id);
 const viewport = await scroll.boundingBox();
 await page.mouse.move(viewport.x + viewport.width / 2, viewport.y + viewport.height / 2);
 // Register before the gesture: WebKit can pause between wheel steps.
 await scroll.evaluate(el => {
  el.historyScrollDone = false;
  if ('onscrollend' in el) el.addEventListener('scrollend', () => { el.historyScrollDone = true; }, { once: true });
  else {
   const moved = () => {
    clearTimeout(el.historyScrollTimer);
    el.historyScrollTimer = setTimeout(() => {
     el.removeEventListener('scroll', moved);
     el.historyScrollDone = true;
    }, 150);
   };
   el.addEventListener('scroll', moved);
  }
 });
 await page.mouse.wheel(0, -400);
 await page.waitForFunction(id => {
  const chat = __loom.term.paneOf(id).chat;
  return !chat.stuck && chat.scroller.historyScrollDone;
 }, target.id);
 const before = await scroll.evaluate(el => el.scrollTop);
 command(label, [{ type: 'assistant', text: 'STREAM UPDATE while reading history' }]);
 // Scrolling alone reveals the jump button. Wait for the actual new row.
 await page.waitForFunction(id => {
  const chat = __loom.term.paneOf(id).chat;
  return chat.tailEnd > chat.end;
 }, target.id);
 ok(await pane.locator('.chat-jump').isVisible(), 'incremental update indicator while reading');
 ok(Math.abs(await scroll.evaluate((el) => el.scrollTop) - before) < 2, 'new messages preserve an upward-scrolled viewport');
 await pane.locator('.chat-jump').click();
 await until(() => pane.locator('.chat-list').innerText().then((s) => s.includes('STREAM UPDATE')), 'incremental append after jump');
 await until(() => scroll.evaluate((el) => el.scrollHeight - el.clientHeight - el.scrollTop < 50), 'latest scroll');
 ok(true, 'jump to latest resumes following');
 ok(await pane.locator('.chat-list > *').count() <= 300, 'long transcript mounts a bounded page');
 await pane.locator('.chat-earlier').click();
 await until(() => pane.locator('.chat-list').innerText().then((s) => s.includes('History answer 0')), 'older history page');
 ok(await pane.locator('.chat-list > *').count() <= 300, 'history paging remains bounded');
 await pane.locator('.chat-jump').click();
 await until(() => pane.locator('.chat-list').innerText().then((s) => s.includes('STREAM UPDATE')), 'return from history');
 await pane.locator('.chat-input').fill('重载后恢复的草稿');
 await page.reload(); await page.waitForFunction(() => document.documentElement.dataset.ready === '1', null, { timeout: 40000 });
 await until(() => page.locator(`.pane[data-term="${target.id}"] .agent-chat`).isVisible(), 'view selection survives reload');
 pane = page.locator(`.pane[data-term="${target.id}"]`);
 await until(() => pane.locator('.chat-input').inputValue().then((s) => s === '重载后恢复的草稿'), 'draft reload');
 ok(true, 'view selection and session-scoped draft survive page reload');
 await setProcess(pane, false);
 for (const width of [1600, 900]) {
  await page.setViewportSize({ width, height: 1000 });
  await pane.locator('.chat-input').fill(Array.from({ length: 7 }, () => '调整分栏宽度时，输入框保持自适应高度。').join('\n'));
  const layout = await pane.locator('.agent-chat').evaluate((el) => {
   const scroll = el.querySelector('.chat-scroll'), dock = el.querySelector('.chat-composer'), text = el.querySelector('.chat-input');
   return { width: el.clientWidth, scrollWidth: scroll.scrollWidth, viewport: scroll.clientWidth, dockWidth: dock.getBoundingClientRect().width, height: text.clientHeight, outer: el.getBoundingClientRect(), composer: dock.getBoundingClientRect() };
  });
  ok(layout.scrollWidth <= layout.viewport + 1 && layout.dockWidth <= Math.min(layout.width, 1362) && layout.composer.left >= layout.outer.left && layout.composer.right <= layout.outer.right + 1, `responsive ${width}px: transcript and composer fit the pane`);
  await pane.locator('.chat-input').fill('重载后恢复的草稿');
  await pane.locator('.chat-jump').isVisible().then(async (visible) => { if (visible) await pane.locator('.chat-jump').click(); });
  await capture(`${engine}-responsive-${width}.png`);
 }
 await page.setViewportSize({ width: 1600, height: 1000 });
 await pane.locator('.chat-input').evaluate((el) => { el.focus(); el.setSelectionRange(2, 7); });
 command(label, [{ type: 'record', record: { type: 'assistant', uuid: 'ask-ui-message', message: { role: 'assistant', content: [{ type: 'tool_use', id: 'ask-ui', name: 'AskUserQuestion', input: { questions: [{ question: '继续检查聊天视图吗？', options: [{ label: '继续检查' }, { label: '暂停' }] }] } }] } } }]);
 await until(() => pane.locator('.chat-question').innerText().then((s) => s.includes('继续检查聊天视图')), 'native question card');
 ok(await pane.locator('.chat-input').evaluate((el) => document.activeElement === el && el.value === '重载后恢复的草稿' && el.selectionStart === 2 && el.selectionEnd === 7), 'native question preserves composer focus, draft and selection');
 // Stress only local UI state alongside a real native question card.
 await page.evaluate((id) => {
  const chat = __loom.term.paneOf(id).chat;
  chat.pending.push({ id: 'short-height-fixture', text: '需要恢复的失败消息', draft: '需要恢复的失败消息', failed: '终端输入框里有未发送内容，请先检查终端' });
  chat.renderPending();
 }, target.id);
 for (const height of [600, 440]) {
  await page.setViewportSize({ width: 900, height });
  await pane.locator('.chat-input').fill(Array.from({ length: 18 }, () => '多行草稿、失败发送记录和待回答问题同时显示。').join('\n'));
  await sleep(150);
  const bounds = await pane.locator('.agent-chat').evaluate((el) => {
   const rect = (selector) => { const r = el.querySelector(selector).getBoundingClientRect(); return { top: r.top, bottom: r.bottom, height: r.height }; };
   const r = el.getBoundingClientRect(), dock = el.querySelector('.chat-dock');
   return { top: r.top, bottom: r.bottom, input: rect('.chat-input'), send: rect('.chat-send'), question: rect('.chat-attention'), dockHeight: dock.clientHeight, dockScroll: dock.scrollHeight, receipts: el.querySelector('.chat-pending').open };
  });
  ok(bounds.receipts && bounds.input.height >= 50 && bounds.input.top >= bounds.top && bounds.send.bottom <= bounds.bottom + 1 && bounds.question.height > 0 && bounds.dockScroll <= bounds.dockHeight + 1, `short ${height}px: multiline composer and send fit with failed receipts and a question`);
  ok(await pane.locator('.chat-input').isEditable(), `short ${height}px: composer remains editable`);
  await capture(`${engine}-short-${height}.png`);
 }
 await page.setViewportSize({ width: 720, height: 440 });
 await pane.locator('.chat-input').evaluate(el => { el.focus(); el.setSelectionRange(2, 7); });
 await pane.getByRole('button', { name: '提问目录', exact: true }).click();
 await until(() => pane.locator('.chat-find-result').count().then(n => n > 0), 'short-window navigation results');
 await sleep(150);
 const navigationBounds = await pane.locator('.agent-chat').evaluate(el => {
  const outer = el.getBoundingClientRect(), send = el.querySelector('.chat-send').getBoundingClientRect(), input = el.querySelector('.chat-input').getBoundingClientRect();
  const panel = el.querySelector('.chat-find-panel'), list = el.querySelector('.chat-find-results'), transcript = el.querySelector('.chat-scroll'), before = transcript.scrollTop;
  const scroll = list.scrollHeight > list.clientHeight ? list : panel; scroll.scrollTop = scroll.scrollHeight;
  const visible = list.getBoundingClientRect(), resultVisible = [...list.children].some(row => { const r = row.getBoundingClientRect(); return Math.min(r.bottom, visible.bottom) - Math.max(r.top, visible.top) >= 20; });
  return { reachable: input.top >= outer.top && send.bottom <= outer.bottom + 1, inputHeight: input.height, scrollIndependent: scroll.scrollTop > 0 && transcript.scrollTop === before, resultVisible };
 });
 ok(navigationBounds.reachable && navigationBounds.inputHeight >= 50 && navigationBounds.scrollIndependent && navigationBounds.resultVisible, `720x440: navigation results, composer/send and independent scrolling remain available with failed receipts/question ${JSON.stringify(navigationBounds)}`);
 await capture(`${engine}-navigation-short-440.png`);
 await pane.getByRole('button', { name: '关闭会话导航', exact: true }).click();
 ok(await pane.locator('.chat-input').evaluate(el => document.activeElement === el && el.selectionStart === 2 && el.selectionEnd === 7), '720x440: closing navigation restores composer focus/selection');
 await page.setViewportSize({ width: 1600, height: 1000 });
 await pane.locator('.chat-input').fill('重载后恢复的草稿');
 await page.evaluate((id) => {
  const chat = __loom.term.paneOf(id).chat;
  chat.pending = chat.pending.filter((it) => it.id !== 'short-height-fixture'); chat.renderPending();
 }, target.id);
 await pane.locator('.chat-question').getByRole('button', { name: '继续检查', exact: true }).click();
 await until(() => fs.readFileSync(`${env.HOME}/${label}-input`, 'utf8').includes('answer:1'), 'question reply absolute option key');
 await until(() => pane.locator('.chat-cards .chat-question').count().then((n) => n === 0), 'answered question stays dismissed');
 ok(true, 'question card answers through the existing exact-question reply endpoint');
 await pane.locator('.chat-input').fill('approval must stay pending');
 await pane.locator('.chat-input').evaluate((el) => el.setSelectionRange(3, 8));
 const approvalWrites = [], onApprovalWrite = (request) => { if (request.method() === 'POST' && /\/agent-approvals\/[^/]+\/(approve|reject)$/.test(new URL(request.url()).pathname)) approvalWrites.push(new URL(request.url()).pathname); };
 page.on('request', onApprovalWrite);
 command(label, [{ type: 'approval' }]);
 const approval = await until(() => { const file = `${env.HOME}/${label}-approval`; return fs.existsSync(file) && JSON.parse(fs.readFileSync(file, 'utf8')); }, 'approval request from real fake CLI');
 await until(() => pane.locator(`.chat-approvals [data-approval="${approval.id}"]`).count(), 'chat approval card');
 ok(await pane.locator('.chat-input').evaluate((el) => document.activeElement === el && el.value === 'approval must stay pending' && el.selectionStart === 3 && el.selectionEnd === 8), 'approval card preserves composer focus, draft and selection');
 await pane.locator('.chat-input').evaluate((el) => el.setSelectionRange(el.value.length, el.value.length));
 await pane.locator('.chat-input').press('Enter');
 await until(() => fs.readFileSync(`${env.HOME}/${label}-input`, 'utf8').includes('approval must stay pending'), 'composer Enter reaches native CLI while approval is pending');
 ok(approvalWrites.length === 0 && (await api('GET', `/api/agent-approvals/${approval.id}`)).status === 'pending', 'Enter in the composer never confirms an asynchronous approval');
 await pane.locator(`.chat-approvals [data-approval="${approval.id}"]`).getByRole('button', { name: '拒绝', exact: true }).click();
 await until(async () => (await api('GET', `/api/agent-approvals/${approval.id}`)).status === 'rejected', 'approval rejected');
 ok(true, 'chat approval card reuses the existing decision API and audit');
 ok(approvalWrites.length === 1 && approvalWrites[0].endsWith('/reject'), 'only the explicit approval-card click sends a decision');
 page.off('request', onApprovalWrite);
 await until(() => pane.locator('.chat-pending').isHidden(), 'echoed message during approval auto-clears receipt');
 for (const theme of ['light', 'dark']) {
  await page.emulateMedia({ colorScheme: theme });
  await page.evaluate(async (v) => {
     __loom.app.settings.uiAppearance = v;
     (await import('/js/appearance.js')).applyAppearance(false);
    }, theme);
  await capture(`${engine}-${theme}.png`);
 }
 // A second REAL daemon owns the remote transcript and receives the input.
 const remoteBase = `${base}/remote`, remoteEnv = { ...env };
 for (const [key, dir] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_CACHE_HOME: 'cache', XDG_RUNTIME_DIR: 'runtime' })) remoteEnv[key] = `${remoteBase}/${dir}`;
 remoteEnv.PATH = `${remoteBase}/bin:${process.env.PATH}`; remoteEnv.LOOM_CLI_PATH = `${remoteBase}/bin`;
 for (const d of [remoteEnv.HOME, remoteEnv.XDG_CONFIG_HOME, remoteEnv.XDG_STATE_HOME, remoteEnv.XDG_DATA_HOME, remoteEnv.XDG_CACHE_HOME, remoteEnv.XDG_RUNTIME_DIR, `${remoteBase}/bin`, `${remoteEnv.XDG_CONFIG_HOME}/loom`, `${remoteBase}/project`]) fs.mkdirSync(d, { recursive: true });
 fs.writeFileSync(`${remoteBase}/bin/fake-cc`, fake, { mode: 0o755 });
 fs.writeFileSync(`${remoteEnv.XDG_CONFIG_HOME}/loom/config.json`, JSON.stringify({ ext: false, gateway: { listen: '127.0.0.1:0' }, profiles: [{ name: 'FakeClaude', engine: 'claude', command: 'fake-cc' }] }));
 trackTestEnv(remoteEnv); fixtureEnvs.push(remoteEnv);
 const remotePort = await freePort();
 spawn(bin, ['serve', '--daemon', '--port', String(remotePort)], { env: remoteEnv, stdio: ['ignore', log, log] });
 await until(() => fs.existsSync(`${remoteEnv.XDG_STATE_HOME}/loom/token`), 'remote token');
 const remoteToken = execFileSync(bin, ['token'], { env: remoteEnv, encoding: 'utf8' }).trim();
 const remoteApi = async (method, p, body) => { const r = await fetch(`http://127.0.0.1:${remotePort}${p}`, { method, headers: { Authorization: `Bearer ${remoteToken}`, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body) }); if (!r.ok) throw Error(`${p}: ${r.status} ${await r.text()}`); return r.json(); };
 await until(() => remoteApi('GET', '/api/health'), 'remote daemon');
 const remoteWs = await createProjectFixture((p, b, m) => remoteApi(m, p, b), 'Remote chat fixture', [`${remoteBase}/project`]);
 const remoteTerm = await remoteApi('POST', '/api/terminals', { ws: remoteWs.id, cwd: `${remoteBase}/project`, context: `root:${remoteBase}/project` });
 await remoteApi('POST', `/api/terminals/${remoteTerm.id}/input`, { data: `${remoteBase}/bin/fake-cc\n` });
 await until(async () => (await remoteApi('GET', `/api/terminals/${remoteTerm.id}`)).unmanaged?.session, 'remote manual binding');
 registration = new RawWebSocket(`ws://127.0.0.1:${port}/api/hosts/register`, { headers: { Authorization: `Bearer ${token}`, Origin: `http://127.0.0.1:${port}` } });
 await until(() => registration.readyState === 1, 'host registration');
 async function registerHost(message) {
  const requestID = `chat-${message.hostID}`;
  await new Promise((resolve, reject) => { const timer = setTimeout(() => reject(Error('host registration timeout')), 5000); registration.onmessage = ({ data }) => { const r = JSON.parse(data); if (r.requestID !== requestID) return; clearTimeout(timer); r.ok ? resolve() : reject(Error(r.message)); }; registration.send(JSON.stringify({ op: 'register', requestID, ...message })); });
 }
 const remoteID = '22222222-2222-4222-8222-222222222222';
 await registerHost({ hostID: '11111111-1111-4111-8111-111111111111', name: 'Fixture local', kind: 'local', endpoint: `127.0.0.1:${port}`, bearer: token });
 await registerHost({ hostID: remoteID, name: 'Fixture remote', kind: 'remote', endpoint: `127.0.0.1:${remotePort}`, bearer: remoteToken, capabilities: ['projects', 'terminals.flow'] });
 const requests = []; page.on('request', (r) => requests.push({ method: r.method(), path: new URL(r.url()).pathname }));
 const localBefore = fs.readFileSync(`${env.HOME}/claude-manual-input`, 'utf8');
 await page.evaluate((id) => __loom.focusHost(id), remoteID);
 await until(() => page.locator(`.pane[data-term="${remoteTerm.id}"] .agent-chat-toggle`).isVisible(), 'remote pane');
 const remotePane = page.locator(`.pane[data-term="${remoteTerm.id}"]`);
 await remotePane.getByRole('button', { name: '聊天', exact: true }).click();
 await until(() => remotePane.locator('.chat-message').count().then((n) => n > 0), 'remote transcript');
 await remotePane.locator('.chat-input').fill('remote-only chat message'); await remotePane.locator('.chat-input').press('Enter');
 await until(() => fs.existsSync(`${remoteEnv.HOME}/claude-manual-input`) && fs.readFileSync(`${remoteEnv.HOME}/claude-manual-input`, 'utf8').includes('remote-only chat message'), 'remote protected delivery');
 await until(() => remotePane.locator('.chat-pending').isHidden(), 'remote echoed send auto-clears receipt');
 await remotePane.getByRole('button', { name: '查找', exact: true }).click();
 await remotePane.locator('.chat-find-query').fill('remote-only chat message');
 await until(() => remotePane.locator('.chat-find-result').count().then(n => n > 0), 'remote conversation search');
 ok(requests.some(r => r.method === 'GET' && r.path === `/api/hosts/${remoteID}/terminals/${remoteTerm.id}/chat/navigation`), 'remote conversation search carries the owning host prefix');
 await remotePane.locator('.chat-find-result').filter({ hasText: 'remote-only chat message' }).first().click();
 await until(() => remotePane.locator('.chat-location').count(), 'remote search locates its own message');
 await remotePane.getByRole('button', { name: '关闭会话导航', exact: true }).click();
 // A short transcript can already be at the latest turn after closing search.
 if (await remotePane.locator('.chat-jump').isVisible()) await remotePane.locator('.chat-jump').click();
 await until(() => remotePane.locator('.chat-scroll').evaluate(el => el.scrollHeight - el.clientHeight - el.scrollTop < 4), 'remote conversation returns to the latest turn');
 ok(requests.some((r) => r.method === 'GET' && r.path === `/api/hosts/${remoteID}/terminals/${remoteTerm.id}/chat`), 'remote chat reads carry the owning host prefix');
 ok(requests.some((r) => r.method === 'POST' && r.path === `/api/hosts/${remoteID}/terminals/${remoteTerm.id}/input`), 'remote chat sends carry the owning host prefix');
 await pasteImage(remotePane); await dropFile(remotePane);
 await until(() => remotePane.locator('.chat-attachment').count().then((n) => n === 2), 'remote attachments ready');
 const remotePaths = await remotePane.locator('.chat-attachment').evaluateAll((els) => els.map((el) => el.title));
 ok(remotePaths.every((p) => p.startsWith(remoteBase + '/') && fs.existsSync(p)), 'uploads are stored on the owning remote daemon');
 ok(fs.readFileSync(remotePaths[1], 'utf8') === 'file attachment body', 'remote upload retains file bytes');
 await remotePane.locator('.chat-input').fill('查看远程附件'); await remotePane.locator('.chat-send').click();
 await until(() => remotePane.locator('.chat-pending').isHidden(), 'remote echoed attachment send auto-clears receipt');
 await until(() => remotePane.locator('.chat-message[data-role="user"] .chat-message-images img').last().evaluate((img, hostId) => img.complete && img.naturalWidth > 0 && img.src.includes(`/api/hosts/${hostId}/terminals/`), remoteID), 'remote echoed image attachment loads through owning host /chat/image');
 const remoteRaw = decodeRawLog(fs.readFileSync(`${remoteEnv.HOME}/claude-manual-raw`, 'utf8'));
 ok(remoteRaw.includes(`\x1b[200~${remotePaths[0]} \x1b[201~`) && remoteRaw.includes('\x1b[200~查看远程附件') && !remoteRaw.includes('<attached_images>'), 'remote CLI receives separate native bracketed pastes without <attached_images>');
 ok(requests.some((r) => r.method === 'POST' && r.path === `/api/hosts/${remoteID}/paste-image`) && requests.some((r) => r.method === 'POST' && r.path === `/api/hosts/${remoteID}/upload`), 'image and file uploads carry the owning host prefix');
 ok(fs.readFileSync(`${env.HOME}/claude-manual-input`, 'utf8') === localBefore, 'remote send reaches the remote CLI and leaves the local terminal unchanged');
 // A deferred native EOF read must not become permission to write after its
 // owning pane or host has gone away. Count the actual input POST as well as bytes.
 const localHostID = await page.evaluate((remote) => __loom.hostDirectory().list().map((h) => h.id).find((id) => id !== remote), remoteID);
 const localChat = terms.find((t) => t.label === 'claude-manual');
 const localChatPage = await api('GET', `/api/terminals/${localChat.id}/chat`), localIdentity = localChatPage.identity;
 const localNavigationQuery = localChatPage.items.find(it => it.type === 'message' && it.text.trim())?.text.split('\n').find(line => line.trim()).trim().slice(0, 80);
 assert.ok(localNavigationQuery, 'held search has a real message to find after earlier transcript-reset tests');
 const localInputBefore = fs.readFileSync(`${env.HOME}/claude-manual-input`, 'utf8');
 const chatPath = (url) => url.pathname === `/api/terminals/${localChat.id}/chat`;
 const staleWrites = [];
 page.on('request', (r) => { if (r.method() === 'POST' && new URL(r.url()).pathname.endsWith(`/terminals/${localChat.id}/input`)) staleWrites.push(r.url()); });
 let releaseBoundary, boundarySeen = 0;
 const holdBoundary = async () => {
  const gate = new Promise((resolve) => { releaseBoundary = resolve; });
  await page.route(chatPath, async (route) => {
   boundarySeen++;
   await gate;
   await route.fulfill({ json: { identity: localIdentity, items: [], start: 0, end: 0, size: 0 } });
  });
 };
 await page.evaluate((id) => __loom.focusHost(id), localHostID);
 await page.evaluate((id) => __loom.term.focusTerminal(id), localChat.id);
 const stalePane = page.locator(`.pane[data-term="${localChat.id}"]`);
 await until(() => stalePane.isVisible(), 'local chat pane visible');
 await stalePane.getByRole('button', { name: '聊天', exact: true }).click();
 await until(() => stalePane.locator('.chat-message').count().then((n) => n > 0), 'chat identity ready before deferred send');
 const navigationPath = url => url.pathname === `/api/terminals/${localChat.id}/chat/navigation`;
 for (const change of ['terminal', 'host', 'tab', 'view']) {
  await page.evaluate(id => __loom.term.focusTerminal(id), localChat.id);
  await until(() => stalePane.isVisible(), 'navigation source pane visible');
  await until(() => stalePane.locator('.chat-message').count().then(n => n > 0), 'navigation source identity ready');
  let releaseNavigation, navigationSeen = false;
  const gate = new Promise(resolve => { releaseNavigation = resolve; });
  await page.route(navigationPath, async route => {
   const response = await route.fetch(); const json = await response.json(); navigationSeen = true; await gate;
   try { await route.fulfill({ json }); } catch { /* cancellation is the expected outcome */ }
  });
  await page.evaluate(({ id, query }) => {
   const n = __loom.term.paneOf(id).chat.navigation; n.query.value = query; n.open('search');
   window.__heldChatNavigation = n; window.__heldChatNavigationController = n.controller;
  }, { id: localChat.id, query: localNavigationQuery });
  await until(() => navigationSeen, 'real navigation response held');
  if (change === 'view') await stalePane.getByRole('button', { name: '终端', exact: true }).click();
  else if (change === 'tab') await page.evaluate(() => { Object.defineProperty(document, 'hidden', { configurable: true, get: () => true }); document.dispatchEvent(new Event('visibilitychange')); });
  else if (change === 'host') await page.evaluate(id => __loom.focusHost(id), remoteID);
  else await page.evaluate(id => __loom.term.focusTerminal(id), terms[0].id);
  await until(() => page.evaluate(() => window.__heldChatNavigationController.signal.aborted), `${change} switch aborts navigation`);
  releaseNavigation(); await sleep(150);
  ok(await page.evaluate(() => !window.__heldChatNavigation.loading && !window.__heldChatNavigation.window.items.length && !window.__heldChatNavigation.rows.children.length), `${change} switch aborts search and a late response cannot refill old results`);
  await page.unroute(navigationPath);
  if (change === 'tab') await page.evaluate(() => { delete document.hidden; document.dispatchEvent(new Event('visibilitychange')); });
  if (change === 'host') await page.evaluate(id => __loom.focusHost(id), localHostID);
  await page.evaluate(id => __loom.term.focusTerminal(id), localChat.id);
  if (change === 'view') await stalePane.getByRole('button', { name: '聊天', exact: true }).click();
  if (change === 'host' && !await page.evaluate(id => __loom.term.paneOf(id).chat.navigation === window.__heldChatNavigation, localChat.id)) {
   await until(() => stalePane.locator('.chat-message').count().then(n => n > 0), 'host return restores current chat');
   ok(await stalePane.locator('.chat-find-panel').isHidden(), 'host return clears disposed navigation instead of preserving a stale reading state');
   continue;
  }
  await until(() => stalePane.locator('.chat-find-result').count().then(n => n > 0), `${change} return resumes interrupted search`);
  ok(await stalePane.locator('.chat-navigation').evaluate(el => !el.querySelector('.chat-find-status').textContent.includes('读取') && [...el.querySelectorAll('.chat-find-controls .btn')].every(button => !button.disabled)), `${change} return resumes interrupted search with enabled navigation controls`);
 }
 await page.evaluate(id => __loom.term.focusTerminal(id), localChat.id);
 await until(() => stalePane.locator('.chat-message').count().then(n => n > 0), 'chat ready after navigation cancellation');
 await holdBoundary();
 await stalePane.locator('.chat-input').fill('stale-after-host-switch');
 await stalePane.locator('.chat-send').click();
 await until(() => boundarySeen === 1, 'chat boundary held for host switch');
 await page.evaluate((id) => __loom.focusHost(id), remoteID);
 releaseBoundary(); await sleep(300);
 ok(staleWrites.length === 0 && fs.readFileSync(`${env.HOME}/claude-manual-input`, 'utf8') === localInputBefore, 'host switch cancels a deferred manual chat send');
 await page.unroute(chatPath);
 await page.evaluate((id) => __loom.focusHost(id), localHostID);
 await page.evaluate((id) => __loom.term.focusTerminal(id), localChat.id);
 await until(() => stalePane.locator('.chat-message').count().then((n) => n > 0), 'chat identity ready before disposed send');
 await holdBoundary();
 await stalePane.locator('.chat-input').fill('stale-after-pane-dispose');
 await stalePane.locator('.chat-send').click();
 await until(() => boundarySeen === 2, 'chat boundary held for pane disposal');
 await page.evaluate((id) => __loom.term.paneOf(id).dispose(), localChat.id);
 releaseBoundary(); await sleep(300);
 ok(staleWrites.length === 0 && fs.readFileSync(`${env.HOME}/claude-manual-input`, 'utf8') === localInputBefore, 'pane disposal cancels a deferred manual chat send');
 await page.unroute(chatPath);
 // Hold the earlier HTTP input, after the native-chat boundary is available.
 // Observe the real pane queue accepting chat before changing its lifetime.
 const inputPath = (url) => url.pathname.endsWith(`/terminals/${localChat.id}/input`);
 for (const change of ['no change', 'host switch', 'pane disposal']) {
  await page.evaluate((id) => __loom.focusHost(id), remoteID);
  await page.evaluate((id) => __loom.focusHost(id), localHostID);
  await page.evaluate((id) => __loom.term.focusTerminal(id), localChat.id);
  const queuePane = page.locator(`.pane[data-term="${localChat.id}"]`);
  await until(() => queuePane.getByRole('button', { name: '聊天', exact: true }).isVisible(), 'queue fixture pane restored');
  await queuePane.getByRole('button', { name: '聊天', exact: true }).click();
  await until(() => queuePane.locator('.chat-message').count().then((n) => n > 0), 'chat ready before input queue wait');
  const message = `queued-chat-${change.replaceAll(' ', '-')}`;
  const beforeInput = fs.readFileSync(`${env.HOME}/claude-manual-input`, 'utf8');
  const beforeRaw = fs.readFileSync(`${env.HOME}/claude-manual-raw`, 'utf8');
  const writes = [];
  let releaseEarlier, earlierSeen = 0;
  const earlier = new Promise((resolve) => { releaseEarlier = resolve; });
  const intercept = async (route) => {
   const body = route.request().postDataJSON();
   if (body.program && body.data === '') {
    earlierSeen++;
    await earlier;
    await route.fulfill({ json: { ok: true } });
   } else {
    if (String(body.data).includes(message)) writes.push(body);
    await route.continue();
   }
  };
  await page.route(inputPath, intercept);
  try {
   await page.evaluate(({ id, hostID }) => {
    const queue = __loom.term.paneOf(id).inputQueue(), run = queue.run;
    const probe = window.__chatQueueProbe = { queue, run, calls: 0 };
    queue.run = (...args) => { probe.calls++; return run(...args); };
    probe.first = __loom.term.writeTo(id, '', hostID);
   }, { id: localChat.id, hostID: localHostID });
   await until(() => earlierSeen === 1, 'earlier real HTTP input held');
   await queuePane.locator('.chat-input').fill(message);
   await queuePane.locator('.chat-send').click();
   await until(() => page.evaluate(() => window.__chatQueueProbe.calls === 2), 'chat entered the real input queue');
   ok(writes.length === 0, `${change}: chat waits behind earlier HTTP input`);
   if (change === 'host switch') await page.evaluate((id) => __loom.focusHost(id), remoteID);
   if (change === 'pane disposal') await page.evaluate((id) => __loom.term.paneOf(id).dispose(), localChat.id);
   releaseEarlier();
   await page.evaluate(() => window.__chatQueueProbe.first);
   await until(() => page.evaluate(() => !window.__chatQueueProbe.queue.pending), 'queued write settled after release');
   if (change === 'no change') {
    await until(() => fs.readFileSync(`${env.HOME}/claude-manual-input`, 'utf8').slice(beforeInput.length).includes(message), 'valid queued chat reaches private CLI');
    const received = fs.readFileSync(`${env.HOME}/claude-manual-input`, 'utf8').slice(beforeInput.length).trim().split('\n').filter(Boolean).map((line) => JSON.parse(line));
    ok(writes.length === 1 && received.filter((line) => line === message).length === 1, 'valid queued chat sends exactly one HTTP request and one native message');
   } else {
    ok(writes.length === 0, `${change}: queued chat sends zero stale HTTP requests`);
    ok(fs.readFileSync(`${env.HOME}/claude-manual-input`, 'utf8') === beforeInput && fs.readFileSync(`${env.HOME}/claude-manual-raw`, 'utf8') === beforeRaw, `${change}: queued chat writes zero native bytes`);
   }
   queuedWrites.push({ change, earlierSeen, queueCalls: await page.evaluate(() => window.__chatQueueProbe.calls), inputPosts: writes.length });
  } finally {
   releaseEarlier();
   await page.evaluate(async () => {
    const probe = window.__chatQueueProbe;
    if (probe) { await probe.first; probe.queue.run = probe.run; }
   });
   await page.unroute(inputPath, intercept);
  }
 }
 await page.evaluate((id) => __loom.focusHost(id), remoteID);
 await capture(`${engine}-remote.png`);
 await page.evaluate(id => __loom.focusHost(id), localHostID);
 await page.evaluate(id => __loom.switchWorkspace(id), ws.id);
 await checkOpeningImages(page, ws);
 }
 ok(errors.length === 0, `no page errors: ${errors.join('; ')}`);
 fs.writeFileSync(`${shots}/${engine}-result.json`, JSON.stringify({ engine, base, checks, errors, diagnostics, contrasts, queuedWrites }, null, 2));
 console.log(`PASS ${checks.length} checks, screenshots ${shots}`);
} catch (e) {
 const p = browser?.contexts()[0]?.pages()[0];
 if (p && !p.isClosed() && !errors.includes('browser page crashed')) {
  await p.screenshot({ path: path.join(shots, `${engine}-failure.png`) }).catch(() => {});
  const chatState = await p.evaluate(() => [...document.querySelectorAll('.pane-term')].map((el) => {
   const pane = __loom.term.paneOf(el.dataset.term), chat = pane?.chat;
   return { id: el.dataset.term, notice: el.querySelector('.chat-notice')?.textContent, pending: el.querySelector('.chat-pending')?.textContent,
    visible: !!el.getClientRects().length, poll: chat && { active: chat.active, visible: chat.visible, loading: chat.loading, mode: chat.mode, stuck: chat.stuck, seq: chat.seq, start: chat.start, end: chat.end, count: chat.items.size, scroll: { top: chat.scroller.scrollTop, height: chat.scroller.clientHeight, total: chat.scroller.scrollHeight }, tail: [...chat.items.values()].slice(-4) } };
  }));
  const fixtureState = Object.fromEntries(['claude-managed', 'claude-manual', 'codex-managed', 'codex-manual'].map((label) => {
   const read = (file) => fs.existsSync(file) ? fs.readFileSync(file, 'utf8').slice(-8000) : '';
   const nativePath = read(`${env.HOME}/${label}-path`);
   return [label, { input: read(`${env.HOME}/${label}-input`), raw: read(`${env.HOME}/${label}-raw`), nativeTail: nativePath ? read(nativePath) : '' }];
  }));
  const visibilityTrace = await p.evaluate(() => window.__chatVisibilityTrace);
  fs.writeFileSync(path.join(shots, `${engine}-failure-state.json`), JSON.stringify({ chatState, fixtureState, transcriptReads, visibilityTrace, contrasts }, null, 2));
  console.error('Chat state', chatState);
 }
 throw e;
} finally {
 try { await dispose(); } finally { await finishResources(); }
 console.log('Private fixture cleaned:', base);
}

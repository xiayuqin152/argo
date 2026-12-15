// Render the real team pane with synthetic data. The resulting single HTML
// works in FilePane's empty sandbox: CSS, font and icons are inline, no script.
import { mkdir, readFile, writeFile } from 'node:fs/promises';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { teamFixture, sampleMembers, memberDetail, settle, serialize } from './team-workspace-fixture.mjs';

const root = fileURLToPath(new URL('../..', import.meta.url));
const target = resolve(process.argv[2] || 'research/ld-workspace/preview.html');
const baseWeb = process.env.ARGO_TEAM_BASE_WEB ? resolve(process.env.ARGO_TEAM_BASE_WEB) : resolve(root, 'web');
const members = sampleMembers(12, 140);
members[0].task.round = 2; members[0].task.rounds = 2;
members.push({ ...members[0], id: 'task:fixture-old', status: 'complete',
  task: { ...members[0].task, id: 'fixture-old', round: 1, state: 'done', outcome: 'reported_done' } });
const f = await teamFixture({ members });
f.state.member = async (id) => ({ ...memberDetail(members.find((m) => m.id === id)),
  process: [{ type: 'steps', steps: [{ Text: '核对4413与冻结293的会话加载链' }, { Text: '验证会话和产物挂起时仍可选择任务' }] }],
});
const p = f.createPane(); await settle(); await settle();
if (process.argv.includes('--running')) { p.openMember('task:fixture-0'); await settle(); }
let appCSS = await readFile(resolve(baseWeb, 'css/app.css'), 'utf8');
const font = await readFile(resolve(baseWeb, 'vendor/fonts/Geist-Variable.woff2'));
appCSS = appCSS.replaceAll("url('/vendor/fonts/Geist-Variable.woff2')", `url('data:font/woff2;base64,${font.toString('base64')}')`);
if (appCSS.includes('/css/argo-horizon.svg')) {
  const sail = await readFile(resolve(baseWeb, 'css/argo-horizon.svg'));
  appCSS = appCSS.replaceAll('/css/argo-horizon.svg', `data:image/svg+xml;base64,${sail.toString('base64')}`);
}
const teamCSS = await readFile(resolve(root, 'web/css/team.css'), 'utf8');
for (const img of p.el.querySelectorAll('img')) {
  const src = img.getAttribute('src');
  if (src?.startsWith('/vendor/')) img.setAttribute('src', 'data:image/svg+xml;base64,' + (await readFile(resolve(baseWeb, src.slice(1).split('?')[0]))).toString('base64'));
}
const html = `<!doctype html><html lang="zh-CN"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>方案预览 · 团队 · argo</title>
<style>${appCSS}\n${teamCSS}
body { display:flex; flex-direction:column; }
.preview-note { flex:none; padding:10px 16px; border-bottom:1px solid var(--border); background:var(--card); font-size:var(--fs-md); color:var(--muted-foreground); }
.preview-note strong { color:var(--foreground); margin-right:12px; }
.preview-frame { flex:1; min-height:0; padding:12px; }
.preview-frame > .pane { width:100%; height:100%; border:1px solid var(--border); border-radius:var(--radius-md); overflow:hidden; }
</style><body><div class="preview-note"><strong>方案预览</strong>示例数据 · 12 个执行中 / 1 个待回复 / 140 个历史任务 · 非实时团队</div><main class="preview-frame">${serialize(p.el)}</main></body></html>`;
await mkdir(dirname(target), { recursive: true });
await writeFile(target, html);
p.dispose();
console.log(JSON.stringify({ path: target, bytes: Buffer.byteLength(html), running: 12, waiting: 1, history: 140, scripts: 0 }));

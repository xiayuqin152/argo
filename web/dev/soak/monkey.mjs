#!/usr/bin/env node
// Soak-monkey orchestrator. Runs a plan of independent segments, each a fresh
// private world with its own seed and engine, then combines their evidence.
//
//   node web/dev/soak/monkey.mjs --bin /tmp/loomd --out /tmp/soak \
//     --plan "1101:32:webkit,1102:16:webkit,1103:16:chromium"
//
// The default plan is 64 minutes: a 32-minute WebKit segment (long enough for
// a 30-minute heap/DOM trend), a second WebKit seed, and a Chromium control.
// Normally started by web/dev/soak/run.sh inside web/dev/sandbox.sh.

import { spawn } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const has = (k) => argv.includes(k);

const bin = opt('--bin');
const out = path.resolve(opt('--out'));
if (!bin || !fs.existsSync(bin)) { console.error('需要 --bin <argo>'); process.exit(2); }
if (!out) { console.error('需要 --out <目录>'); process.exit(2); }
fs.mkdirSync(out, { recursive: true });

const planText = opt('--plan', '1101:20:webkit,1102:12:webkit,1103:32:chromium');
const plan = planText.split(',').map((part, i) => {
  const m = /^(\d+):(\d+):(webkit|chromium)$/.exec(part.trim());
  if (!m) throw new Error(`--plan 段 ${i + 1} 格式应为 seed:minutes:engine：${part}`);
  return { index: i + 1, seed: Number(m[1]), minutes: Number(m[2]), engine: m[3] };
});
const totalMinutes = plan.reduce((n, p) => n + p.minutes, 0);
if (totalMinutes < 60) console.warn(`注意：计划总时长 ${totalMinutes} 分钟，少于任务要求的 60 分钟`);

const summaries = [];
let failedSegments = 0;
fs.mkdirSync(path.join(out, 'segments'), { recursive: true });
for (const seg of plan) {
  const segOut = path.join(out, `seed-${seg.seed}-${seg.engine}`);
  fs.mkdirSync(segOut, { recursive: true });
  const args = [
    path.join(DIR, 'segment.mjs'),
    '--bin', bin, '--out', segOut,
    '--seed', String(seg.seed), '--minutes', String(seg.minutes), '--engine', seg.engine,
    '--sandbox-root', path.join(out, 'segments'),
  ];
  console.log(`\n=== 段 ${seg.index}/${plan.length}：seed ${seg.seed}，${seg.minutes} 分钟，${seg.engine} ===`);
  const started = Date.now();
  const code = await new Promise((resolve) => {
    const child = spawn(process.execPath, args, { stdio: 'inherit', env: { ...process.env } });
    const timer = setTimeout(() => {
      console.error(`段 ${seg.index} 超过 ${seg.minutes + 8} 分钟，终止`);
      try { child.kill('SIGTERM'); } catch { /* gone */ }
    }, (seg.minutes + 8) * 60 * 1000);
    child.on('exit', (c, s) => { clearTimeout(timer); resolve(c ?? (s ? 1 : 0)); });
    child.on('error', (e) => { clearTimeout(timer); console.error(e.message); resolve(1); });
  });
  const summaryFile = path.join(segOut, 'summary.json');
  let summary = null;
  try { summary = JSON.parse(fs.readFileSync(summaryFile, 'utf8')); } catch { /* startup failure */ }
  const durationMin = Math.round((Date.now() - started) / 6000) / 10;
  summaries.push({ ...seg, out: segOut, exitCode: code, durationMin, summary });
  if (code !== 0) failedSegments++;
  console.log(`段 ${seg.index} 退出码 ${code}，${durationMin} 分钟，问题 ${summary?.problems?.length ?? '未知'}`);
}

const allProblems = summaries.flatMap((s) => (s.summary?.problems || []).map((p) => ({ ...p, engine: s.engine, segmentSeed: s.seed })));
const rank = { invariant: 1, 'page-error': 1, 'console-error': 1, action: 2, daemon: 3, 'daemon-log': 3, bound: 4, feedback: 5, hover: 6, ui: 6, trend: 7 };
allProblems.sort((a, b) => (rank[a.kind] || 9) - (rank[b.kind] || 9) || String(a.seed).localeCompare(String(b.seed)) || a.step - b.step);

const combined = {
  plan, totalMinutes, startedAt: new Date().toISOString(), segments: summaries,
  problems: allProblems, failedSegments,
};
fs.writeFileSync(path.join(out, 'summary.json'), JSON.stringify(combined, null, 2));
fs.writeFileSync(path.join(out, 'report-data.md'), renderReport(combined));
console.log(`\n总结写入 ${path.join(out, 'summary.json')}`);
console.log(`报告数据 ${path.join(out, 'report-data.md')}`);
console.log(`总问题 ${allProblems.length}，失败段 ${failedSegments}`);
process.exit(allProblems.length || failedSegments ? 1 : 0);

function renderReport(c) {
  const lines = [];
  lines.push('# soak-monkey 数据摘要', '');
  lines.push(`计划总时长 **${c.totalMinutes} 分钟**（${c.plan.map((p) => `${p.seed}:${p.minutes}m:${p.engine}`).join('，')}）`, '');
  lines.push('## 分段', '');
  lines.push('| 段 | 种子 | 引擎 | 计划 | 实际 | 步骤 | 样本 | 问题 |');
  lines.push('|---|---|---|---|---|---|---|---|');
  for (const s of c.segments) {
    const sm = s.summary;
    lines.push(`| ${s.index} | ${s.seed} | ${s.engine} | ${s.minutes}m | ${s.durationMin}m | ${sm?.steps ?? '-'} | ${sm?.samples ?? '-'} | ${sm?.problems?.length ?? '启动失败'} |`);
  }
  lines.push('', '## 问题（按用户可感知程度）', '');
  if (!c.problems.length) lines.push('没有发现问题。');
  for (const [i, p] of c.problems.entries()) {
    lines.push(`### ${i + 1}. [${p.kind}] ${p.message}`, '');
    lines.push(`- 种子 ${p.seed}，步骤 ${p.step}，动作 ${p.action || '-'}，引擎 ${p.engine}`);
    if (p.screenshot) lines.push(`- 截图 ${p.screenshot}`);
    if (p.details && Object.keys(p.details).length) lines.push(`- 详情 ${JSON.stringify(p.details)}`);
    lines.push('');
  }
  lines.push('## 不变量曲线摘要', '');
  lines.push('| 段 | DOM 峰值 | heap 峰值 | WS 峰值 | argo goroutine | argo fd | argo RSS | 增长判定 |');
  lines.push('|---|---|---|---|---|---|---|---|');
  for (const s of c.segments) {
    const sm = s.summary;
    if (!sm) { lines.push(`| ${s.index} | 启动失败 | | | | | | |`); continue; }
    const peak = (key) => {
      const vals = (sm.trends || []).find((t) => t.key === key)?.peak;
      return vals == null ? '-' : String(Math.round(vals));
    };
    const rising = (sm.trends || []).filter((t) => t.rising).map((t) => t.key);
    lines.push(`| ${s.index} | ${peak('dom_nodes')} | ${peak('heap_bytes')} | ${sm.wsPeak} | ${peak('loomd_goroutines')} | ${peak('loomd_fds')} | ${peak('loomd_rss_kb')} | ${rising.length ? rising.join(', ') : '平稳'} |`);
  }
  lines.push('', '## 每段动作计数', '');
  for (const s of c.segments) {
    if (!s.summary) continue;
    lines.push(`- 段 ${s.index}（seed ${s.seed}）：${Object.entries(s.summary.actions || {}).map(([k, v]) => `${k}×${v}`).join('，')}`);
  }
  lines.push('', '## 日志 error= 行（未升级为问题）', '');
  for (const s of c.segments) {
    const warns = s.summary?.logWarnings || [];
    if (warns.length) for (const w of warns.slice(0, 20)) lines.push(`- 段 ${s.index} ${w.file}: ${w.line}`);
  }
  if (!c.segments.some((s) => (s.summary?.logWarnings || []).length)) lines.push('无。');
  return lines.join('\n') + '\n';
}

#!/usr/bin/env node
// 复用各功能自己的 E2E 场景与夹具，检查预算、浏览器授权、审批、会话、看板、
// Markdown、证据包、工作树、资源与用量等界面。页面的「界面外观」
// 设为亮色（LOOM_E2E_APPEARANCE=light，pw-appearance.mjs / cdp.mjs 注入），并让页面里的
// 扫描器在脚本走到的每个画面上量一遍：可见文字对比度低于 3:1、残留的深色大块。
// 脚本自己的截图落在 --shots/<脚本名>/，扫描结果汇总在最后。
//
//   node web/dev/e2e-appearance-features.mjs [--engine chromium|webkit|both] [--loomd PATH]
//        [--shots DIR] [--only 脚本名正则] [--mode light|dark]
//        [--vocab FILE] [--mock-from DIR]
//
// 不带 --engine 时只跑 Chromium；WebKit 要先 source /tmp/mac_perf-wk/wk-env.sh。
// --mode dark 不改任何设置（暗色是默认外观），不扫描。
// --vocab FILE 让页面把「每类元素出现过的颜色组合」记到 FILE；同一批脚本分别用基线 loomd
//   和本分支 loomd 各跑一次（--mode dark --loomd ...），再用 vocab-compare.mjs 比较，
//   暗色默认下两边必须一致。--mock-from DIR：脚本自带 mock 服务器的（页面来自脚本所在的
//   检出），通过同一份 mock 从 DIR/web（基线检出）提供页面。
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { loomdBinary, opt, shotsDir } from './e2e-args.mjs';
import { hostHerdrCore, hostRipgrep } from './safe-path.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const mode = opt(argv, '--mode', 'light');
if (!['light', 'dark'].includes(mode)) throw new Error(`--mode 需要 light|dark，收到 ${mode}`);
const engine = opt(argv, '--engine', 'chromium');
if (!['chromium', 'webkit', 'both'].includes(engine)) throw new Error(`--engine 需要 chromium|webkit|both，收到 ${engine}`);
const only = opt(argv, '--only', '');
const vocab = opt(argv, '--vocab', '');
const mockFrom = opt(argv, '--mock-from', '');
const SHOTS = shotsDir(argv, '/tmp/loom-appearance-features');
const loomd = loomdBinary(argv);
// Resolve before spawning a child whose safe-path import can only see the
// already isolated PATH. Nested wrappers keep this exact dependency too.
const ripgrep = process.env.LOOM_TEST_RG ?? hostRipgrep();
const herdrCore = process.env.LOOM_TEST_HERDR_CORE ?? hostHerdrCore();

// engines: false 表示脚本自己只跑一个引擎（没有 --engine 参数）。
const FEATURES = [
  { name: 'e2e-budget-guard.mjs', what: '预算弹层与窗格头 chip', engines: true },
  { name: 'e2e-readonly-consult.mjs', what: '只读会诊标签', engines: true },
  { name: 'e2e-skills-center.mjs', what: '技能中心', engines: true },
  { name: 'e2e-external-worktrees.mjs', what: '外部工作树视图', engines: true },
  { name: 'e2e-custom-shortcuts.mjs', what: '快捷键设置', engines: true, mock: true },
  { name: 'e2e-agent-recipes.mjs', what: 'Agent 配方', engines: true },
  { name: 'e2e-image-diff.mjs', what: '图片 diff', engines: true },
  { name: 'e2e-checkpoint-compare.mjs', what: '检查点对比', engines: true },
  { name: 'e2e-workspace-notes.mjs', what: '工作区详情弹层', engines: true },
  { name: 'e2e-keep-awake.mjs', what: '防休眠（状态栏）', engines: false },
  { name: 'e2e-agent-approvals.mjs', what: 'Agent 审批卡片与会话回收', engines: true, separate: true },
  { name: 'e2e-session-vault.mjs', what: '会话管理与回收站撤销', engines: true, separate: true },
  { name: 'e2e-browser-agent-claim.mjs', what: '浏览器标签上限、认领与授权撤销', engines: true, separate: true },
  { name: 'e2e-overview-hosts.mjs', what: '全部主机总览与看板', engines: true },
  { name: 'e2e-rich-markdown.mjs', what: '所见即所得 Markdown 编辑器', engines: true },
  { name: 'e2e-evidence-pack.mjs', what: '排障证据包', engines: true },
  { name: 'e2e-sparse-checkout.mjs', what: '稀疏检出预设', engines: true },
  { name: 'e2e-workspace-status.mjs', what: '工作区人工状态看板', engines: true },
  { name: 'e2e-resource-kill.mjs', what: '资源结束与孤儿清理', engines: true },
  { name: 'e2e-usage-stats.mjs', what: '用量弹层', engines: false },
  { name: 'e2e-worktree-setup.mjs', what: '共享路径与克隆复制', engines: false },
  { name: 'e2e-repo-import.mjs', what: '仓库克隆与批量发现', engines: true },
].filter((f) => new RegExp(only).test(f.name));
if (!FEATURES.length) throw new Error(`--only ${only} 没有匹配的脚本`);

// 扫描器报出、但属于被展示内容而不是 Argo 界面的元素（用户的图片、终端画布、色板）。
const ALLOWED = [/scheme-swatch/, /\bterm-/, /imgdiff-(?:divider|tag)/, /imgdiff-(?:pane|img|diff)\b/];

const out = path.join(SHOTS, `findings-${mode}.jsonl`);
if (vocab) fs.rmSync(path.resolve(vocab), { force: true });
fs.mkdirSync(SHOTS, { recursive: true });
fs.rmSync(out, { force: true });
const realPw = process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs';
const results = [];
for (const feature of FEATURES.flatMap((f) => f.separate && engine === 'both' ? ['chromium', 'webkit'].map((e) => ({ ...f, engine: e })) : [{ ...f, engine: f.engines ? engine : 'chromium' }])) {
  const args = [path.join(DIR, feature.name), '--loomd', loomd, '--shots', path.join(SHOTS, mode, feature.name.replace(/^e2e-|\.mjs$/g, ''))];
  if (feature.engines) args.push('--engine', feature.engine);
  console.log(`\n=== ${feature.what}（${feature.name}，${mode}）`);
  const started = Date.now();
  const code = await new Promise((resolve) => {
    const child = spawn(process.execPath, args, {
      stdio: 'inherit',
      env: { ...process.env, LOOM_TEST_RG: ripgrep, LOOM_TEST_HERDR_CORE: herdrCore, ...(feature.mock && mockFrom ? { LOOM_E2E_WEB_ROOT: path.join(path.resolve(mockFrom), 'web') } : {}), LOOM_E2E_APPEARANCE: mode, LOOM_E2E_PROBE_OUT: out, ...(vocab ? { LOOM_E2E_VOCAB_OUT: path.resolve(vocab) } : {}), LOOM_PLAYWRIGHT: path.join(DIR, 'pw-appearance.mjs'), LOOM_PLAYWRIGHT_REAL: realPw },
    });
    child.on('exit', (c, signal) => resolve(c ?? (signal ? 1 : 0)));
  });
  results.push({ ...feature, code, seconds: Math.round((Date.now() - started) / 1000) });
}

const findings = fs.existsSync(out) ? fs.readFileSync(out, 'utf8').split('\n').filter(Boolean).map((l) => JSON.parse(l)) : [];
const real = findings.filter((f) => !ALLOWED.some((re) => re.test(f.el)));
console.log('\n--- 结果');
for (const r of results) {
  const mine = real.filter((f) => f.script === r.name && (r.engine === 'both' || r.engine === f.engine));
  console.log(`${r.code === 0 && !mine.length ? '✓' : '✗'} ${r.what}（${r.name} ${r.engine}）退出码 ${r.code}，${r.seconds}s，亮色扫描问题 ${mine.length}`);
}
const unique = new Map();
for (const f of real) unique.set(`${f.script}|${f.engine}|${f.kind}|${f.el}`, f);
for (const f of unique.values()) {
  console.log(`  [${f.script} ${f.engine}] ${f.kind === 'faint' ? `文字对比度 ${f.ratio} ${f.fg} 在 ${f.bg} 上` : `残留深色块 ${f.bg} ${f.size}`}  ${f.el}  @${f.at}`);
}
if (findings.length !== real.length) console.log(`（另有 ${findings.length - real.length} 条是被展示的内容：色板、终端、图片叠加标记，不算问题）`);
const failed = results.some((r) => r.code !== 0) || unique.size > 0;
console.log(failed ? '\nFAIL' : `\nPASS（${mode}，${engine}，截图 ${SHOTS}）`);
process.exit(failed ? 1 : 0);

// Static guard: every web/dev e2e script, and every other runnable web/dev
// script (a .mjs/.sh file with a #! line), is either run by run-e2e.sh
// (MOCK_SCRIPTS, REAL_SCRIPTS or the --webkit additions) or named below with
// the reason it is not. A new e2e script that nobody adds to the suite turns
// this red instead of silently never running (e2e_audit found 21 such).
//
// Python TUI fixtures (*-tui.py, sandbox-init.py) are started by the scripts
// that use them and are out of scope.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const DEV = path.dirname(path.dirname(fileURLToPath(import.meta.url)));
const RUNNER = path.join(DEV, 'run-e2e.sh');

// Path relative to web/dev -> why run-e2e.sh does not run it.
const EXCLUDED = {
  'bench-ws-scale.mjs': '性能基准工具（工作树管理 373 规模），按需手动跑，不是回归测试',
  'gen-pinyin.mjs': '生成 web/js/pinyin-table.js 的工具（FT53-02），命令标题出现常用字表外的生僻字时手动跑；覆盖由 command-meta.test.mjs 守卫',
  'upgrade-keep.mjs': '升级前后状态一致验收（U161），属发包门槛，由 LD 用 run-upgrade-keep.sh 在发包前跑',
  'run-upgrade-keep.sh': '升级状态一致验收的驱动脚本（发包门槛），见 upgrade-keep.mjs',
  'program-status-dom.mjs': '由 Go 测试 cmd/loomd/e2e_program_status_browser_test.go 驱动（需要它准备的 base/token/home），不单独进 run-e2e.sh',
  // libraries and fixtures that happen to match e2e-*.mjs or carry a #! line
  'e2e-args.mjs': '共享参数/二进制解析库，不是测试',
  'e2e-browser.mjs': '浏览器窗格场景库，由 e2e.mjs import 执行',
  'mock.mjs': 'mock 后端，由 MOCK_SCRIPTS 各脚本启动',
  'webkit-cdp.mjs': 'run-e2e.sh 为 WebKit 的 CDP 场景启动的私有浏览器夹具，需要独立调试端口和 profile',
  'seed.mjs': '给 mock 生成私有 HOME 的工具',
  'fake-agent.mjs': 'fake Claude/Codex CLI 夹具',
  'perf-agent.sh': 'perf-probe 的 fake Agent 夹具',
  'agents-audit-dom.mjs': '由 cmd/loomd 的 TestAgentAuditSidebarStates 驱动（需 LOOM_CHROME）',
  'manual-agent-dom.mjs': '由 cmd/loomd 的 TestManualAgentBrowserDOM 驱动（需 LOOM_CHROME）',
  'review-notice-dom.mjs': '由 cmd/loomd 的 TestE2ECrossReviewWritesFindingsAndCapsTaskChains 在审阅轮次之后驱动（需 LOOM_CHROME）',
  // the harness and the machine guards
  'run-e2e.sh': '套件入口本身',
  'sandbox.sh': '命名空间沙箱工具',
  'live-guard.sh': '线上安装只读指纹工具',
  // measurement and diagnosis tools: no pass/fail contract for the suite
  'perf-probe.mjs': '性能探针，只输出测量结果',
  'idle-probe.mjs': '空闲诊断探针，只输出测量结果',
  'tunnel-probe.mjs': '隧道诊断探针，需要 macsim，只输出测量结果',
  'bench-layout-publish.mjs': '纯 V8 基准',
  'bench-terminal-decorations.mjs': '终端装饰层纯 V8/DOM 性能基准，按需手动跑，不是回归测试',
  'perf/run-perf.sh': '性能测量套件（perf/README：不进 e2e）',
  'perf/run-perf.mjs': '性能测量套件（perf/README：不进 e2e）',
  'perf/manual-terminals.mjs': '30 终端 / 10 手动 CLI 的私有 daemon 性能基准，按需输出 API 延时和 serve/ptyd CPU，不进 e2e',
  'perf/delay-proxy.mjs': '性能测量用的延迟代理',
  'shots.mjs': '截图工具',
  'vocab-compare.mjs': '暗色默认验收工具：比较基线 loomd 与本分支 loomd 各跑一遍 e2e-appearance-features.mjs --mode dark --vocab 的输出，需要基线构建，按需手动跑',
  // long or opt-in runs owned by LD
  'e2e-interaction-perf.mjs': 'F5 私有四 Agent / 24 终端 / 240 会话的双引擎交互验收与延迟报告；需独占测量窗口，按需手动跑，保留原始样本和功能断言',
  'e2e-scroll-performance.mjs': '终端与 Chat 的私有滚动性能基准；需独占窗口，按需记录帧、解析字节和行为断言，不进默认回归或 CI 性能阈值',
  'soak.mjs': '长时 soak，由 LD 按 soak 流程跑',
  'soak/run.sh': '长时 soak，由 LD 按 soak 流程跑',
  'soak/monkey.mjs': '长时 soak 的一部分',
  'soak/segment.mjs': '长时 soak 的一部分',
  'e2e-soak.mjs': '200 轮 UI 生命周期 soak，由 LD 按 soak 流程跑（参数是 --bin 不是 --loomd）',
  'run-browser-dogfood.sh': 'opt-in，需要仓库外的 npm 依赖',
  'run-upgrade-rehearsal.sh': '升级演练，自带沙箱，发布前由 LD 单独跑',
  'upgrade-rehearsal.mjs': '升级演练（run-upgrade-rehearsal.sh 驱动）',
  'run-rename-rehearsal.sh': '从 1.0.9（loomd 名）升级到 argo 的改名演练，自带私有 HOME 沙箱，发布前由 LD 单独跑',
  'rehearse-argo-rename.mjs': '改名演练（run-rename-rehearsal.sh 驱动）',
};

// suiteLists reads the script names run-e2e.sh runs: the two bash arrays and
// the scripts --webkit appends (SCRIPTS+=("…")).
function suiteLists(source) {
  const array = (name) => {
    const m = new RegExp(`^${name}=\\(\\n([\\s\\S]*?)^\\)`, 'm').exec(source);
    assert.ok(m, `run-e2e.sh 里找不到 ${name}=( … )`);
    return m[1].split('\n').map((l) => l.trim()).filter((l) => l && !l.startsWith('#'));
  };
  const webkit = [...source.matchAll(/SCRIPTS\+=\("([^"]+)"\)/g)].map((m) => m[1]);
  return { MOCK: array('MOCK_SCRIPTS'), REAL: array('REAL_SCRIPTS'), WEBKIT: webkit };
}

// runnable lists the scripts the guard covers, relative to web/dev.
function runnable(dev = DEV) {
  const out = [];
  const walk = (dir) => {
    for (const ent of fs.readdirSync(dir, { withFileTypes: true })) {
      const full = path.join(dir, ent.name);
      const rel = path.relative(dev, full);
      if (ent.isDirectory()) {
        if (ent.name !== 'test' && ent.name !== 'node_modules') walk(full);
        continue;
      }
      if (/^e2e.*\.mjs$/.test(ent.name) && !rel.includes(path.sep)) { out.push(rel); continue; }
      if (!/\.(mjs|sh)$/.test(ent.name)) continue;
      if (fs.readFileSync(full, 'utf8').startsWith('#!')) out.push(rel);
    }
  };
  walk(dev);
  return out.sort();
}

test('every e2e and runnable web/dev script is in a run-e2e.sh list or excluded with a reason', () => {
  const lists = suiteLists(fs.readFileSync(RUNNER, 'utf8'));
  const listed = new Set([...lists.MOCK, ...lists.REAL, ...lists.WEBKIT]);
  const missing = runnable().filter((rel) => !listed.has(rel) && !(rel in EXCLUDED));
  assert.deepEqual(missing, [],
    '这些脚本既不在 run-e2e.sh 的 MOCK/REAL/--webkit 列表里，也不在 EXCLUDED（附理由）里：' + missing.join(', '));
});

test('the lists and the exclusions name existing scripts, once each', () => {
  const lists = suiteLists(fs.readFileSync(RUNNER, 'utf8'));
  const all = [...lists.MOCK, ...lists.REAL, ...lists.WEBKIT];
  const dupes = all.filter((n, i) => all.indexOf(n) !== i);
  assert.deepEqual(dupes, [], 'run-e2e.sh 列表里重复的脚本：' + dupes.join(', '));
  const gone = [...all, ...Object.keys(EXCLUDED)].filter((rel) => !fs.existsSync(path.join(DEV, rel)));
  assert.deepEqual(gone, [], '列表或 EXCLUDED 里的脚本不存在：' + gone.join(', '));
  const both = Object.keys(EXCLUDED).filter((rel) => all.includes(rel));
  assert.deepEqual(both, [], '已进 run-e2e.sh 列表的脚本要从 EXCLUDED 删掉：' + both.join(', '));
  const bare = Object.entries(EXCLUDED).filter(([, why]) => !why.trim()).map(([rel]) => rel);
  assert.deepEqual(bare, [], 'EXCLUDED 条目缺理由：' + bare.join(', '));
});

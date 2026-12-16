import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { teamFixture, settle } from '../team-workspace-fixture.mjs';
import {
  normalizeTeamLayout,
  parseTimelineMs,
  firstTimelineMs,
  formatTimelineSpan,
  formatTimelineTick,
  usageTokenTotal,
  formatCompactTokens,
  classifyStep,
  extractMemberTimelineSteps,
  buildTeamTimeline,
} from '../../js/team-timeline-model.js';
import { darkRoot, lightRoot, reader as tokenReader, mix as colorMix, ratio as contrastRatio } from './contrast-helpers.mjs';

const readWeb = (rel) => fs.readFileSync(new URL(`../../${rel}`, import.meta.url), 'utf8');

test('team-timeline-model normalizes layout, formats spans/ticks/tokens, and parses timestamps safely', () => {
  assert.equal(normalizeTeamLayout(undefined), 'timeline');
  assert.equal(normalizeTeamLayout('timeline'), 'timeline');
  assert.equal(normalizeTeamLayout('board'), 'board');
  assert.equal(normalizeTeamLayout('list'), 'list');
  assert.equal(normalizeTeamLayout('unknown'), 'timeline');

  assert.equal(Number.isNaN(parseTimelineMs('')), true);
  assert.equal(Number.isNaN(parseTimelineMs('0001-01-01T00:00:00Z')), true);
  assert.equal(parseTimelineMs('2026-12-09T12:00:00Z'), Date.UTC(2026, 11, 9, 12, 0, 0));

  assert.equal(formatTimelineSpan(400), '<1s');
  assert.equal(formatTimelineSpan(42_000), '42s');
  assert.equal(formatTimelineSpan(78_000), '1m 18s');
  assert.equal(formatTimelineSpan(3_720_000), '1h 2m');

  assert.equal(formatTimelineTick(0), '0:00');
  assert.equal(formatTimelineTick(65_000), '1:05');
  assert.equal(formatTimelineTick(3_665_000), '1:01:05');

  assert.equal(formatCompactTokens({ total: 128_400 }), '128k');
  assert.equal(formatCompactTokens({ total: 1_840_000 }), '1.84M');
  assert.equal(formatCompactTokens({ input: 500, output: 200 }), '700');
  assert.equal(formatCompactTokens({ telemetry: { inputTokens: 80_000, outputTokens: 12_000, cacheReadTokens: 300_000, cacheCreationTokens: 8_000 } }), '400k');
  assert.equal(formatCompactTokens({ context: 64_000 }), '64k');
  assert.equal(usageTokenTotal({ telemetry: { inputTokens: 1000, outputTokens: 200 } }), 1200);
  assert.equal(formatCompactTokens(null), '');

  // Go zero-date strings never short-circuit firstTimelineMs fallback chains.
  assert.equal(firstTimelineMs('0001-01-01T00:00:00Z', '', '2026-12-09T12:00:00Z'), Date.UTC(2026, 11, 9, 12, 0, 0));
});

test('extractMemberTimelineSteps handles Go PascalCase Entry steps, messages, consecutive collapse, and live tail', () => {
  const t0 = '2026-12-09T12:00:00Z';
  const t1 = '2026-12-09T12:00:05Z';
  const t2 = '2026-12-09T12:00:12Z';
  const t3 = '2026-12-09T12:00:30Z';
  const now = Date.parse('2026-12-09T12:00:45Z');
  const rec = {
    status: 'working',
    activity: 'Running make check-js',
    busy: { tool: 'Bash', since: t3 },
    process: [
      { type: 'message', role: 'user', at: t0, text: 'Audit team.css contrast' },
      {
        type: 'steps',
        at: t1,
        steps: [
          { Time: t1, Text: 'Read web/css/team.css' },
          { Time: t1, Text: 'Read web/css/team.css' },
          { Time: t2, Text: 'Edit web/js/team-workspace.js' },
          { Time: t3, Text: 'Bash npm test', failed: true },
        ],
      },
    ],
  };

  const steps = extractMemberTimelineSteps(rec, { now });
  assert.equal(steps.length, 5, 'user message + collapsed Read + Edit + failed Bash + live tail');
  assert.equal(steps[0].badge, '指令');
  assert.equal(steps[1].badge, 'Read');
  assert.equal(steps[1].count, 2, 'identical consecutive Read steps collapse');
  assert.equal(steps[1].summary, 'web/css/team.css');
  assert.equal(steps[2].badge, 'Edit');
  assert.equal(steps[2].tone, 'edit');
  assert.equal(steps[3].badge, '失败');
  assert.equal(steps[3].failed, true);
  assert.equal(steps[4].live, true);
  assert.equal(steps[4].badge, 'Bash');
  assert.match(steps[4].durationText, /进行中 · 15s/);

  assert.equal(classifyStep('Grep foo web/js').badge, 'Search');
  assert.equal(classifyStep('CustomTool: inspect').badge, 'CustomTool');
  // Native Go claudeToolActivity Chinese prefixes classify accurately (no CJK \b bug).
  assert.equal(classifyStep('读 team.css').badge, 'Read');
  assert.equal(classifyStep('读 team.css').summary, 'team.css');
  assert.equal(classifyStep('改 team-workspace.js').badge, 'Edit');
  assert.equal(classifyStep('搜 timeline').badge, 'Search');
  assert.equal(classifyStep('派出 reviewer').badge, 'Agent');
  assert.equal(classifyStep('读网页 example.com').badge, 'Web');
  // Long messages are clipped and failed tasks never emit a spinning live tail.
  const endedSteps = extractMemberTimelineSteps({
    status: 'active',
    ended: '0001-01-01T00:00:00Z',
    task: { state: 'failed' },
    process: [
      { type: 'message', role: 'error', at: '0001-01-01T00:00:00Z', text: 'x'.repeat(500) },
      { type: 'steps', at: t1, steps: [{ Time: '0001-01-01T00:00:00Z', Text: '读 a.js' }, { Time: t2, Text: '读 a.js' }] },
    ],
  }, { now });
  assert.equal(endedSteps.some((s) => s.live), false, 'failed task must not show live tail');
  assert.equal(endedSteps[0].failed, true);
  assert.ok(endedSteps[0].summary.length <= 220, 'long message clipped cleanly');
  assert.equal(endedSteps[1].atMs, Date.parse(t1), 'collapsed step keeps first valid start timestamp');
});

test('buildTeamTimeline groups by Workflow phases chronologically and handles timestamp-less fallback cleanly', () => {
  const base = Date.UTC(2026, 11, 9, 12, 0, 0);
  const iso = (sec) => new Date(base + sec * 1000).toISOString();
  const now = base + 240_000;

  const tl = buildTeamTimeline({
    run: 'lead',
    name: 'spcc',
    detail: {
      started: iso(0),
      status: 'working',
      workflows: [{ id: 'wf-1', name: 'implement', status: 'running', phases: ['Scout', 'Build'], started: iso(5) }],
    },
    rows: [
      { id: 'm1', name: 'scout:api', status: 'complete', workflow: 'wf-1', phase: 'Scout', started: iso(10), ended: iso(70), usage: { total: 40_000 }, changes: 0 },
      { id: 'm2', name: 'build:ui', status: 'working', workflow: 'wf-1', phase: 'Build', started: iso(80), activity: 'Editing team.css', usage: { total: 120_000 }, changes: 3 },
      { id: 'm3', name: 'solo-check', status: 'error', started: iso(90), ended: iso(130) },
    ],
    lifeById: new Map([['m1', ''], ['m2', 'running'], ['m3', '']]),
    stateOf: (m) => ({
      text: m.status === 'complete' ? '已完成' : m.status === 'working' ? '运行中' : '失败',
      tone: m.status === 'complete' ? 'complete' : m.status === 'working' ? 'running' : 'bad',
    }),
    modelOf: () => 'gemini-4-neon',
    ownerOf: () => 'Claude',
    now,
  });

  assert.equal(tl.range.hasRange, true);
  assert.equal(tl.range.hasLive, true);
  assert.equal(tl.range.ticks.length, 5);
  assert.equal(tl.range.ticks.at(-1).label, 'now');
  assert.deepEqual(tl.groups.map((g) => g.title), ['implement · Scout', 'implement · Build', '直属子 Agent / 团队任务']);
  assert.equal(tl.groups[0].items[0].durationText, '1m');
  assert.equal(tl.groups[1].items[0].live, true);
  assert.ok(tl.groups[1].items[0].leftPct > tl.groups[0].items[0].leftPct);
  assert.equal(tl.stats.totalTokensText, '160k');
  assert.equal(tl.stats.totalChanges, 3);
  assert.equal(tl.stats.doneCount, 1);
  assert.equal(tl.stats.failedCount, 1);

  // Timestamp-less minimal members render cleanly without NaN geometry.
  const minimal = buildTeamTimeline({
    run: 'lead',
    name: 'Lead',
    rows: [{ id: 'a', name: 'worker-a', status: 'active' }],
    lifeById: new Map([['a', 'running']]),
    stateOf: () => ({ text: '运行中', tone: 'running' }),
    now,
  });
  assert.equal(minimal.range.hasRange, false);
  assert.equal(minimal.groups.length, 1);
  assert.equal(minimal.groups[0].items[0].hasTime, false);
  assert.equal(minimal.groups[0].items[0].leftPct, 0);
  assert.equal(minimal.groups[0].items[0].widthPct, 100);
});

test('Team workspace Timeline view renders Gantt waterfall, switches layouts preserving outline DOM, and shows KPI + vertical step timeline on click', async () => {
  const base = Date.UTC(2026, 11, 9, 12, 0, 0);
  const iso = (sec) => new Date(base + sec * 1000).toISOString();
  const members = [
    { id: 'm-scout', name: 'scout:css', status: 'complete', workflow: 'wf-1', phase: 'Scout', started: iso(5), ended: iso(55), model: 'sonnet-4-6', changes: 0, usage: { total: 35_000 } },
    { id: 'm-impl', name: 'impl:timeline', status: 'working', workflow: 'wf-1', phase: 'Implement', started: iso(60), model: 'gemini-4-neon', changes: 2, activity: 'Editing team.css', usage: { total: 110_000 } },
  ];
  const f = await teamFixture({ members });
  f.state.agent = () => ({
    id: 'root', leader: true, title: 'argo', status: 'working', started: iso(0),
    workflows: [{ id: 'wf-1', name: 'build-ui', status: 'running', phases: ['Scout', 'Implement'], started: iso(2) }],
    members, changes: [],
  });
  f.state.member = (id) => ({
    id, name: id === 'm-impl' ? 'impl:timeline' : 'scout:css', status: id === 'm-impl' ? 'working' : 'complete',
    started: id === 'm-impl' ? iso(60) : iso(5), ended: id === 'm-impl' ? undefined : iso(55),
    workflow: 'wf-1', phase: id === 'm-impl' ? 'Implement' : 'Scout',
    usage: { total: 110_000 },
    changes: [{ path: '/repo/web/css/team.css', rel: 'web/css/team.css', kind: 'modified', added: 40, removed: 2 }],
    process: [
      { type: 'steps', at: iso(65), steps: [{ Time: iso(65), Text: 'Read web/js/team-workspace.js' }, { Time: iso(80), Text: 'Edit web/css/team.css' }] },
    ],
  });

  // Explicitly create pane in production default ('timeline').
  const p = f.createPane({ teamLayout: 'timeline' });
  await settle();

  const outline = p.body.querySelector('[data-key="team-outline"]');
  assert.equal(outline.dataset.layout, 'timeline');
  assert.equal(outline.getAttribute('role'), 'region');
  assert.equal(p.body.querySelector('[data-key="team-layout-timeline"]').getAttribute('aria-pressed'), 'true');
  assert.equal(p.body.querySelector('[data-key="team-timeline"]') !== null, true);

  // Two workflow phases rendered; clicking phase header collapses its member row.
  const phases = outline.querySelectorAll('.team-tl-phase');
  assert.equal(phases.length, 2);
  assert.ok(outline.querySelector('[data-key="member:m-scout"]'));
  phases[0].click();
  assert.equal(outline.querySelector('[data-key="member:m-scout"]'), null, 'collapsing phase hides its Gantt rows');
  phases[0].click();
  assert.ok(outline.querySelector('[data-key="member:m-scout"]'));

  // Collapsing the selected member's phase keeps Lead focusable (tabindex="0") so Tab order never breaks.
  const implRow = outline.querySelector('[data-key="member:m-impl"]');
  implRow.click();
  await settle();
  assert.equal(outline.querySelector('[data-key="member:m-impl"]').getAttribute('aria-current'), 'true');
  phases[1].click();
  assert.equal(outline.querySelector('[data-key="member:m-impl"]'), null);
  assert.equal(outline.querySelector('[data-key="team-lead"]').getAttribute('tabindex'), '0', 'Lead row receives tabindex=0 when selected worker phase is collapsed');
  phases[1].click();
  assert.equal(outline.querySelector('[data-key="member:m-impl"]').getAttribute('aria-current'), 'true');

  const kpis = [...p.body.querySelectorAll('.team-detail-kpi')].map((el) => el.textContent);
  assert.ok(kpis.some((t) => t.includes('wf-1 · Implement')), 'KPI strip surfaces workflow phase');
  assert.ok(kpis.some((t) => t.includes('110k tok')), 'KPI strip surfaces token count');
  assert.ok(kpis.some((t) => t.includes('改 1 文件')), 'KPI strip surfaces modified file count');

  const processDetails = p.body.querySelector('.team-member-process');
  assert.ok(processDetails, 'member process disclosure rendered');
  assert.equal(processDetails.open, true, 'vertical step timeline is expanded by default');
  const vtlSteps = processDetails.querySelectorAll('.team-agent-step');
  assert.ok(vtlSteps.length >= 2, 'vertical timeline lists step nodes');

  // Switching timeline -> unvisited board resets scroll to (0,0) and preserves outline DOM node identity.
  outline.scrollTop = 240;
  p.body.querySelector('[data-key="team-layout-board"]').click();
  assert.equal(p.body.querySelector('[data-key="team-outline"]'), outline);
  assert.equal(outline.dataset.layout, 'board');
  assert.equal(outline.scrollTop, 0, 'unvisited board starts at top instead of leaking timeline scrollTop');
  p.body.querySelector('[data-key="team-layout-list"]').click();
  assert.equal(p.body.querySelector('[data-key="team-outline"]'), outline);
  assert.equal(outline.dataset.layout, 'list');
  p.body.querySelector('[data-key="team-layout-timeline"]').click();
  assert.equal(p.body.querySelector('[data-key="team-outline"]'), outline);
  assert.equal(outline.dataset.layout, 'timeline');
  assert.equal(outline.scrollTop, 240, 'returning to timeline restores saved scrollTop');

  p.dispose();
});

test('Team timeline CSS meets WCAG AA contrast in dark & light themes, footer uses distinct icons, and pane-head orders moreBtn after acts', () => {
  const dark = tokenReader(darkRoot);
  const light = tokenReader(lightRoot, dark);
  for (const [mode, tok] of [['dark', dark], ['light', light]]) {
    const card = tok('card');
    const pane = tok('pane');
    const sec = tok('secondary');
    const fg = tok('foreground');
    const mf = tok('muted-foreground');
    const accHalf = tok('accent-half');
    const pairs = [
      ['phase header text on secondary', fg, sec],
      ['phase meta on secondary', mf, sec],
      ['selected row label on accent-half', fg, accHalf],
      ['selected row model on accent-half', mf, accHalf],
      ['complete bar text on 12% done/card', tok('agent-done'), colorMix(tok('agent-done'), 0.12, card)],
      ['running bar text on 12% working/card', tok('agent-working'), colorMix(tok('agent-working'), 0.12, card)],
      ['waiting bar text on 12% question/card', tok('agent-question-text'), colorMix(tok('agent-question'), 0.12, card)],
      ['error bar text on 12% error/card', tok('agent-error-text'), colorMix(tok('agent-error'), 0.12, card)],
      ['lead bar text on 12% data-1/card', fg, colorMix(tok('data-1'), 0.12, card)],
      ['step text on live card', fg, colorMix(tok('agent-working'), 0.08, card)],
      ['step text on failed card', fg, colorMix(tok('agent-error'), 0.08, card)],
      ['step edit badge on secondary', tok('team-edit-fg'), sec],
      ['step bash badge on secondary', tok('status-ok'), sec],
      ['step error badge on secondary', tok('status-bad'), sec],
      ['row label on hover pane', fg, colorMix(fg, 0.04, pane)],
    ];
    for (const [label, a, b] of pairs) {
      const r = contrastRatio(a, b);
      assert.ok(r >= 4.5, `${mode} ${label}: ${r.toFixed(2)} < 4.5`);
    }
  }

  // The sidebar manages directories. File browsing belongs to the pane tools.
  const sidebarJs = readWeb('js/sidebar.js');
  assert.match(sidebarJs, /label: '新建工作区…', icon: 'plus'/);
  assert.match(sidebarJs, /label: '选择工作目录', icon: 'folderOpen'/);

  // Pane-head orders moreBtn after .acts (before closeBtn) and hides terminal-only .dq-toggle in chat mode.
  const terminalsJs = readWeb('js/terminals.js');
  assert.match(terminalsJs, /label: '工作区文件', icon: 'listTree'/);
  assert.match(terminalsJs, /this\._actsEl\s*=\s*h\('div\.acts'/);
  assert.match(terminalsJs, /(?:h\('div\.acts',[^\n]+\)|this\._actsEl),\s*this\.moreBtn,\s*this\.closeBtn\)/);
  const chatCss = readWeb('css/agent-chat.css');
  assert.match(chatCss, /\.pane-term\.chat-active \.pane-head \.dq-toggle\s*\{\s*display:\s*none;\s*\}/);
});

test('B29: buildTeamTimeline handles real Go active/done Lead payloads and live waiting worker spans', () => {
  const base = Date.UTC(2026, 11, 9, 12, 0, 0);
  const iso = (sec) => new Date(base + sec * 1000).toISOString();
  const now = base + 300_000;

  // 1. Real Go active Lead (status: 'active', zero ended) extends to now as 编排中.
  const activeLead = buildTeamTimeline({
    run: 'lead',
    name: 'Lead',
    detail: { status: 'active', started: iso(0), ended: '0001-01-01T00:00:00Z' },
    agent: { state: '' },
    rows: [],
    now,
  });
  assert.equal(activeLead.leadBar.live, true);
  assert.equal(activeLead.leadBar.stateText, '编排中');
  assert.equal(activeLead.leadBar.durationText, '5m');
  assert.equal(activeLead.range.hasLive, true);

  // 2. Lead finished dispatching (status: 'done', non-zero ended) while worker or workflow runs stays live to now.
  const dispatching = buildTeamTimeline({
    run: 'lead',
    name: 'Lead',
    detail: {
      status: 'done',
      started: iso(0),
      ended: iso(30),
      workflows: [{ id: 'wf-1', name: 'build', status: 'running', phases: ['Run'], started: iso(5) }],
    },
    rows: [
      { id: 'w1', name: 'worker-run', status: 'active', workflow: 'wf-1', phase: 'Run', started: iso(30), ended: '0001-01-01T00:00:00Z' },
      { id: 'w2', name: 'worker-wait', status: 'active', workflow: 'wf-1', phase: 'Run', started: iso(60), ended: '0001-01-01T00:00:00Z', ask: true },
      { id: 'w3', name: 'worker-blocked-done', status: 'done', workflow: 'wf-1', phase: 'Run', started: iso(60), ended: iso(120), task: { state: 'done', outcome: 'blocked', ended: iso(120) } },
    ],
    lifeById: new Map([['w1', 'running'], ['w2', 'waiting'], ['w3', 'waiting']]),
    stateOf: (m) => ({
      text: m.id === 'w1' ? '运行中' : '等待回复',
      tone: m.id === 'w1' ? 'running' : 'waiting',
    }),
    now,
  });
  assert.equal(dispatching.leadBar.live, true);
  assert.equal(dispatching.leadBar.stateText, '编排中');
  assert.equal(dispatching.leadBar.widthPct, 100);
  const runGroup = dispatching.groups.find((g) => g.title === 'build · Run');
  const waitLive = runGroup.items.find((it) => it.id === 'w2');
  const waitDone = runGroup.items.find((it) => it.id === 'w3');
  assert.equal(waitLive.barState, 'waiting');
  assert.equal(waitLive.live, false, 'waiting bar keeps waiting semantics and does not inflate runningCount');
  assert.equal(waitLive.openSpan, true);
  assert.equal(waitLive.durationText, '4m');
  assert.equal(waitLive.widthPct, 80, 'live waiting worker spans to now instead of collapsing to 3%');
  assert.equal(waitDone.openSpan, false);
  assert.equal(waitDone.durationText, '1m');
  assert.equal(waitDone.widthPct, 20, 'finished blocked task stays bounded at its finish time');
  assert.equal(runGroup.runningCount, 1);

  // 3. Only a live waiting worker (no running worker) still advances range to now and renders full bar.
  const onlyWaiting = buildTeamTimeline({
    run: 'lead',
    name: 'Lead',
    detail: { status: 'done', started: iso(0), ended: iso(30) },
    rows: [{ id: 'w-wait', name: 'ask-worker', status: 'active', started: iso(60), ended: '0001-01-01T00:00:00Z', ask: true }],
    lifeById: new Map([['w-wait', 'waiting']]),
    stateOf: () => ({ text: '待回复', tone: 'waiting' }),
    now,
  });
  assert.equal(onlyWaiting.range.hasLive, true);
  assert.equal(onlyWaiting.range.ticks.at(-1).label, 'now');
  assert.equal(onlyWaiting.groups[0].items[0].widthPct, 80);
  assert.equal(onlyWaiting.groups[0].items[0].durationText, '4m');

  // 4. Terminated Lead (stopped/complete/error) and user-reset Lead (state: 'done') stay non-live.
  for (const status of ['stopped', 'complete', 'error']) {
    const term = buildTeamTimeline({
      run: 'lead',
      name: 'Lead',
      detail: { status, started: iso(0), ended: iso(90), workflows: [{ id: 'wf-1', name: 'w', status: 'running', phases: ['P'], started: iso(5) }] },
      rows: [{ id: 'stale', name: 'stale', status: 'active', started: iso(10), ended: '0001-01-01T00:00:00Z' }],
      lifeById: new Map([['stale', 'running']]),
      stateOf: () => ({ text: '运行中', tone: 'running' }),
      now,
    });
    assert.equal(term.leadBar.live, false, `${status} lead stays non-live`);
    assert.equal(term.leadBar.stateText, 'Lead');
    assert.equal(term.leadBar.durationText, '1m 30s');
  }

  const resetLead = buildTeamTimeline({
    run: 'lead',
    name: 'Lead',
    detail: { status: 'active', started: iso(0), ended: '0001-01-01T00:00:00Z', updated: iso(45) },
    agent: { state: 'done', updated: iso(45) },
    rows: [],
    now,
  });
  assert.equal(resetLead.leadBar.live, false, 'user-reset Lead does not stay falsely live');
  assert.equal(resetLead.leadBar.stateText, 'Lead');
});

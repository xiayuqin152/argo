// Team orchestration model (docs/api.md v1.23). node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import * as T from '../../js/team-model.js';

const role = (name, cli = 'Codex', autonomy = 'full', desc = '') => ({ name, cli, autonomy, desc });

test('member summaries omit shadowed reports while preserving blocker consumers and report-only fallbacks', () => {
  const blockers = ['权威阻塞原文。'.repeat(200), 'another task blocker'];
  const report = { status: 'blocked', summary: '完整报告结论', blockers: ['report-only blocker'] };
  for (const question of [undefined, { question: { text: '优先待答问题' } }]) {
    const task = { state: 'done', outcome: 'blocked', blockers, report, question };
    const full = { status: 'complete', task };
    const summary = { ...full, task: { ...task, report: null } };
    assert.equal(T.taskAsk(summary.task), question ? question.question.text : blockers.join('；'));
    assert.equal(T.taskAsk(summary.task), T.taskAsk(full.task));
    assert.equal(T.memberLifecycle(summary), T.memberLifecycle(full));
    assert.equal(T.memberLifecycle(summary), 'waiting');
    assert.deepEqual(T.compactLine(summary.task), T.compactLine(full.task));
    assert.deepEqual(T.reportBadge(summary.task), T.reportBadge(full.task));
    assert.equal(full.task.report, report, 'full detail keeps its report');
  }
  for (const blockers of [undefined, []]) {
    for (const fallback of [report, { status: 'blocked', summary: '必要回退原文。'.repeat(200) }]) {
      const task = { state: 'done', outcome: 'blocked', blockers, report: fallback };
      assert.equal(T.taskAsk(task), fallback.blockers?.join('；') || fallback.summary);
      assert.equal(T.memberLifecycle({ status: 'complete', task }), 'waiting');
      const pts = [...fallback.summary];
      const clipped = pts.length > 240 ? pts.slice(0, 240).join('') + '…' : fallback.summary;
      assert.deepEqual(T.compactLine(task), { text: 'worker 汇报：' + clipped, tone: '' });
    }
  }
});

test('role problems mirror the server rules', () => {
  assert.equal(T.roleProblem([role('coder'), role('reviewer', 'Claude Code', 'readonly')]), null);
  const cases = [
    [[role('')], 'name'], [[role('a b')], 'name'], [[role('-x')], 'name'], [[role('a"b')], 'name'],
    [[role('x'.repeat(33))], 'name'], [[role('Coder'), role('coder')], 'name'],
    [[role('a', '')], 'cli'], [[role('a', 'Codex', 'root')], 'autonomy'], [[role('a', 'Codex', 'full', 'two\nlines')], 'desc'],
    [[{ ...role('a'), check: 'go test\n./...' }], 'check'], [[{ ...role('a'), check: 'x'.repeat(501) }], 'check'],
  ];
  for (const [roles, field] of cases) {
    const p = T.roleProblem(roles);
    assert.ok(p, JSON.stringify(roles));
    assert.equal(p.field, field);
    assert.equal(p.index, roles.length - 1);
  }
  assert.equal(T.roleProblem([role('a', 'Gone CC')], new Set(['Codex', 'codex'])).field, 'cli');
  assert.equal(T.roleProblem([role('a', 'codex')], new Set(['Codex', 'codex'])), null);
  assert.equal([...'测试员'].length <= 32 && T.roleProblem([role('测试员')]), null);
});

test('cleanRoles trims, defaults autonomy and keeps the check', () => {
  assert.deepEqual(T.cleanRoles([{ name: ' coder ', cli: 'Codex', desc: ' 写 ' }]), [{ name: 'coder', cli: 'Codex', desc: '写', autonomy: 'full', check: '' }]);
  assert.equal(T.cleanRoles([{ name: 'a', cli: 'Codex', check: ' go vet ./... ' }])[0].check, 'go vet ./...');
});

test('role suggestions keep configured names, skip conflicts and require explicit adoption', () => {
  const views = [{ ...role('coder', 'Claude Code'), profile: 'Claude Code', available: true, suggest: [] },
    { ...role('reviewer', 'codex', 'readonly'), profile: 'Codex', available: true, suggest: [{ cli: 'Other CLI' }] },
    { ...role('researcher', 'Missing', 'readonly'), available: false, suggest: [{ cli: 'Fixed wrapper', engine: 'claude', problem: 'bypass' }, { cli: 'Codex', engine: 'codex' }] }];
  const edits = T.editRoles(views);
  assert.equal(edits[0].cli, 'Claude Code');
  assert.equal(edits[1].cli, 'codex', 'already-resolved command is preserved');
  assert.equal(edits[2].cli, 'Missing', 'reading never adopts a suggestion');
  const adopted = T.adoptRoleSuggestions(edits);
  assert.equal(adopted[2].cli, 'Codex');
  assert.equal(adopted[2].autonomy, 'readonly');
  assert.equal(adopted[1].cli, 'codex', 'adoption leaves available roles alone');
  assert.equal(edits[2].cli, 'Missing', 'adoption creates a new draft');
  const blocked = T.adoptRoleSuggestions([{ ...views[2], suggest: [{ cli: 'Fixed wrapper', problem: 'bypass' }] }]);
  assert.equal(blocked[0].cli, 'Missing', 'all-conflicting candidates require user action');
  assert.equal(blocked[0].autonomy, 'readonly');
  for (const r of T.cleanRoles(adopted)) {
    assert.equal('suggest' in r, false);
    assert.equal('profile' in r, false);
    assert.equal('problem' in r, false);
    assert.equal('available' in r, false);
  }
});

// FT29-01: nothing while there is no result to show; the worker's done
// claim is flagged only when Argo's own check failed or timed out.
test('Argo check badge and disagreement', () => {
  for (const state of ['none', 'waiting', 'skipped', undefined]) assert.equal(T.checkBadge({ check: state && { state } }), null, String(state));
  assert.deepEqual(['checking', 'passed', 'failed', 'timeout', 'error'].map((state) => T.checkBadge({ check: { state, command: 'make test' } }).tone), ['active', 'ok', 'bad', 'bad', 'warn']);
  const failed = { outcome: 'reported_done', checkSource: 'repo', check: { state: 'failed', command: 'make test', exitCode: 2 } };
  assert.equal(T.checkBadge(failed).text, 'Argo 复核：失败');
  assert.equal(T.checkBadge(failed).title, 'make test · 退出码 2 · 仓库默认');
  assert.equal(T.checkDisagrees(failed), true);
  assert.equal(T.checkDisagrees({ ...failed, check: { state: 'timeout' } }), true);
  assert.equal(T.checkDisagrees({ ...failed, check: { state: 'passed' } }), false);
  assert.equal(T.checkDisagrees({ ...failed, outcome: 'partial' }), false);
  // D76: an unconfirmed default asks to be confirmed and is no disagreement.
  const ask = { outcome: 'reported_done', checkSource: 'role', check: { state: 'unconfirmed', command: 'make test' } };
  assert.deepEqual([T.checkBadge(ask).text, T.checkBadge(ask).confirm, T.checkDisagrees(ask)], ['未复核（这一档不允许执行命令）', true, false]);
  assert.equal(T.checkBadge(failed).confirm, false);
});

// FT29-02: one note per found value; unknown entries never read as a problem.
test('crosscheck notes', () => {
  assert.deepEqual(['ok', 'failed', 'missing', 'unknown'].map((found) => [T.crosscheckNote({ found }).text, T.crosscheckNote({ found }).tone]),
    [['过程里找到 · 成功', 'ok'], ['过程里找到 · 失败', 'bad'], ['过程里没有这条命令', 'warn'], ['无法核对', 'dim']]);
  assert.equal(T.crosscheckNote({ found: 'failed', exitCode: 3 }).text, '过程里找到 · 失败（退出码 3）');
  assert.equal(T.crosscheckNote(undefined), null);
  assert.equal(T.mismatchText(0), '');
  assert.equal(T.mismatchText(2), '自报与过程不一致 2 条');
});

test('coder and reviewer on one CLI is warned about', () => {
  assert.match(T.sameCliWarning([role('coder', 'Codex'), role('reviewer', 'Codex')]), /同一个 CLI/);
  assert.equal(T.sameCliWarning([role('coder', 'Claude Code'), role('reviewer', 'Codex')]), '');
  assert.equal(T.sameCliWarning([role('coder')]), '');
});

test('process state and semantic outcome are separate badges', () => {
  assert.equal(T.stateLabel('queued'), '排队中');
  assert.equal(T.stateLabel('starting'), '启动中');
  assert.equal(T.stateLabel('crashed'), '崩溃');
  assert.equal(T.stateTone('failed'), 'error');
  assert.equal(T.reportBadge({ state: 'running', outcome: 'running' }), null);
  assert.equal(T.reportBadge({ state: 'done', outcome: 'partial', report: { status: 'done' } }).text, 'worker 部分完成');
  assert.equal(T.reportBadge({ state: 'running', outcome: 'blocked' }).text, 'worker 受阻');
  assert.equal(T.reportBadge({ state: 'done', outcome: 'unreported' }).text, '缺少完整汇报');
  assert.equal(T.reportBadge({ state: 'done', outcome: 'unsupported' }).text, '历史协议不支持');
  assert.equal(T.reportBadge({ state: 'done', outcome: 'protocol_error', protocolError: 'bad frame' }).title, 'bad frame');
  assert.match(T.reportBadge({ state: 'done', outcome: 'reported_done' }).title, /收件确认不代表审查/);
});

test('failures require checking executed operations before continuation', () => {
  assert.match(T.failureHint({ state: 'failed', gateway: true }), /检查过程和已执行操作/);
  assert.equal(T.failureHint({ state: 'failed', gateway: false }), '');
  assert.match(T.failureHint({ state: 'crashed' }), /先检查过程/);
});

test('chain links in order: origin first, then followers', () => {
  assert.deepEqual(T.chainLinks({ prev: 't1', again: '', next: ['t3'], retries: ['t4'] }).map((l) => [l.rel, l.id]), [['prev', 't1'], ['next', 't3'], ['retry', 't4']]);
  assert.deepEqual(T.chainLinks(null), []);
});

test('changed paths resolve against the task directory', () => {
  assert.equal(T.changedPath('be/export.go', '/repo/'), '/repo/be/export.go');
  assert.equal(T.changedPath('./a/../b.go', '/repo'), '/repo/b.go');
  assert.equal(T.changedPath('/abs/x.go', '/repo'), '/abs/x.go');
});

test('role CLIs: Claude and Codex engines only, grouped', () => {
  const g = T.roleClis([
    { name: 'Codex', engine: 'codex' }, { name: 'Claude Code', engine: 'claude' }, { name: 'Gemini', engine: 'other' }, { name: 'Old', engine: 'claude', hidden: true },
  ]);
  assert.deepEqual(g.map((x) => [x.label, x.items.map((p) => p.name)]), [['Claude 系', ['Claude Code']], ['Codex 系', ['Codex']]]);
});

test('transcript text uses CRLF for xterm; ping text', () => {
  assert.equal(T.termText('a\nb\r\nc'), 'a\r\nb\r\nc');
  assert.equal(T.pingText({ ok: true, ms: 14200, reply: 'pong' }), '✓ 14.2 秒 → pong');
});

// The four things a check tells apart, and the status a CLI reported.
test('ping text names what failed: CLI, credentials, service, request', () => {
  assert.equal(T.pingText({ ok: false, ms: 900, kind: 'start', error: 'wrapper: key file missing；exit status 3' }), '✗ 0.9 秒 CLI 没有起来：wrapper: key file missing；exit status 3');
  assert.equal(T.pingText({ ok: false, ms: 1500, kind: 'auth', status: 401, error: 'authentication_failed；CLI 重试 2 次仍失败' }), '✗ 1.5 秒 鉴权失败（HTTP 401）：authentication_failed；CLI 重试 2 次仍失败');
  assert.equal(T.pingText({ ok: false, ms: 1500, kind: 'upstream', status: 503, error: 'server_error' }), '✗ 1.5 秒 上游不可用（HTTP 503）：server_error');
  assert.equal(T.pingText({ ok: false, ms: 30000, kind: 'timeout', error: '超时没有回复' }), '✗ 30.0 秒 没有回复：超时没有回复');
  assert.equal(T.pingText({ ok: false, ms: 400, kind: 'failed', status: 404, error: 'selected model' }), '✗ 0.4 秒 模型服务拒绝了请求（HTTP 404）：selected model');
  assert.equal(T.pingText({ ok: false, ms: 0, error: '网络断开' }), '✗ 0.0 秒 失败：网络断开'); // the request itself failed: no kind
});

// Real task-card DOM builder with in-memory adapters; no browser/model/network.
import { execFileSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
test('task cards keep protocol text inert and reset growing retry streams', () => {
  execFileSync(process.execPath, ['--experimental-vm-modules', fileURLToPath(new URL('../check-team-ui.mjs', import.meta.url))], { timeout: 10000, stdio: 'pipe' });
});

test('compact sidebar and team entry execute against real production DOM builders', () => {
  execFileSync(process.execPath, ['--experimental-vm-modules', fileURLToPath(new URL('../check-team-tree-dom.mjs', import.meta.url))], { timeout: 10000, stdio: 'pipe' });
});

test('a task family is one line: its latest round, at its first round\'s place', () => {
  const lead = { id: 0 };
  const card = (id, round, rounds, latest, family = 'f1') => ({ id: 'task:' + id, task: { id, taskID: family, round, rounds, latest } });
  const f1 = [card('a', 1, 3, 'c'), { ...card('b', 2, 3, 'c'), depth: 2 }, card('c', 3, 3, 'c')];
  const solo = card('s', 1, 1, 's', 's');
  const plain = { id: 'sub-agent' };
  const records = [lead, f1[1], solo, f1[0], plain, f1[2]]; // the snapshot's order is not the rounds' order
  assert.deepEqual(T.groupFamilies(records, 'run', new Set()).map((r) => r.id), [0, 'task:c', 'task:s', 'sub-agent']);
  const open = T.groupFamilies(records, 'run', new Set([T.familyKey('run', f1[2])]));
  assert.deepEqual(open.map((r) => r.id), [0, 'task:c', 'task:b', 'task:a', 'task:s', 'sub-agent']);
  assert.deepEqual(open.map((r) => !!r.history), [false, false, true, true, false, false]);
  assert.equal(open[2].depth, 3, 'a finite recorded depth gains one display level');
  assert.equal(Object.hasOwn(open[3], 'depth'), false, 'an unrecorded depth stays absent');
  const nonFinite = T.groupFamilies([lead, { ...f1[0], depth: NaN }, f1[2]], 'run', new Set([T.familyKey('run', f1[2])]));
  assert.ok(Number.isNaN(nonFinite[2].depth), 'a non-finite depth is retained rather than incremented');
  assert.equal(f1[1].history, undefined, 'the input records are not changed');
  // another run's expansion does not apply
  assert.equal(T.groupFamilies(records, 'other', new Set([T.familyKey('run', f1[2])])).length, 4);
  assert.equal(T.roundText(f1[1].task), '第 2 轮');
  assert.equal(T.roundText(solo.task), '');
});

test('family titles come from the latest execution and the first round, not snapshot order', () => {
  const lead = { id: 0 };
  const round = (id, n, name, cli, family = 'a') => ({ id: 'task:' + id, name, cli, parentId: 'root', depth: 1,
    task: { id, taskID: family, round: n, rounds: 3, latest: 'c', cli, state: n === 3 ? 'running' : 'done' } });
  const a = round('a', 1, '首轮修复目标', 'Claude'), b = round('b', 2, '第二轮审查目标', 'Codex'), c = round('c', 3, '当轮整合目标', 'Kimi');
  const other = { ...round('x', 1, '相同标题', 'Codex', 'x'), task: { ...round('x', 1, '相同标题', 'Codex', 'x').task, rounds: 1, latest: 'x' } };
  const same = { ...round('y', 1, '相同标题', 'Kimi', 'y'), task: { ...round('y', 1, '相同标题', 'Kimi', 'y').task, rounds: 1, latest: 'y' } };
  const records = [lead, b, other, a, same, c]; // snapshot order is not round order
  const open = T.groupFamilies(records, 'run', new Set([T.familyKey('run', c)]));
  assert.deepEqual(open.map((r) => r.id), [0, 'task:c', 'task:b', 'task:a', 'task:x', 'task:y']);
  assert.equal(open[1].name, '当轮整合目标');
  assert.equal(open[1].familyName, '首轮修复目标');
  assert.equal(open[1].parentId, 'root');
  assert.deepEqual(open.slice(1, 4).map((r) => [r.name, r.familyName, r.task.cli]), [
    ['当轮整合目标', '首轮修复目标', 'Kimi'],
    ['第二轮审查目标', '首轮修复目标', 'Codex'],
    ['首轮修复目标', '首轮修复目标', 'Claude'],
  ]);
  assert.deepEqual(open.slice(1, 4).map((r) => r.depth), [1, 2, 2]);
  assert.equal(c.familyName, undefined, 'the input execution is not mutated');
  const separate = T.groupFamilies([lead, other, same], 'run', new Set());
  assert.deepEqual(separate.map((r) => r.id), [0, 'task:x', 'task:y'], 'same names in different families stay separate');
  assert.deepEqual(separate.slice(1).map((r) => r.familyName), ['相同标题', '相同标题']);
});

test('missing first execution leaves familyName unknown, including renumbered visible rounds', () => {
  const lead = { id: 0 };
  for (const renumbered of [false, true]) {
    const middle = { id: 'task:middle', name: '中轮独审', task: { id: 'middle', taskID: 'first', round: renumbered ? 1 : 2, rounds: renumbered ? 2 : 3, latest: 'latest' } };
    const latest = { id: 'task:latest', name: '本轮整合', task: { id: 'latest', taskID: 'first', round: renumbered ? 2 : 3, rounds: renumbered ? 2 : 3, latest: 'latest' } };
    const rows = T.groupFamilies([lead, latest, middle], 'run', new Set(['run:first']));
    assert.equal(rows[1].name, '本轮整合');
    assert.equal(rows[1].familyName, '', 'a successor is not evidence of the missing first execution name');
    assert.equal(rows[1].id, 'task:latest');
    assert.equal(rows.filter((r) => !r.history && r.task).length, 1);
    assert.deepEqual(rows.filter((r) => r.history).map((r) => [r.id, r.name, r.familyName]), [['task:middle', '中轮独审', '']]);
  }
});

test('workspace-shell is a role level (UT-05)', () => {
  assert.equal(T.roleProblem([role('tester', 'Claude Code', 'workspace-shell')]), null);
});

test('task card auto-continue line (UT-02)', () => {
  assert.equal(T.autoLine({}), '');
  assert.equal(T.autoLine({ autoRound: 1, autoLimit: 2 }), '自动续跑第 1/2 次');
  assert.equal(T.autoLine({ autoPending: true, autoRound: 1, autoLimit: 2 }), '本轮未完成，即将在同一会话自动续跑');
  assert.equal(T.autoLine({ autoNext: 't2' }), '已自动续跑 → t2');
  assert.equal(T.autoLine({ autoError: '已取消自动续跑' }), '已取消自动续跑');
});

test('a member\'s one line shows the most urgent thing first (UT-13)', () => {
  const base = { state: 'done', report: { summary: '做完了' } };
  for (const [card, pre, want] of [
    [{ ...base, question: { question: { text: 'Q' } }, blockers: ['B'] }, [], ['待答复：Q', 'warn']],
    [{ ...base, blockers: ['B1', 'B2'] }, [], ['阻塞：B1；B2', 'warn']],
    [{ ...base, state: 'failed', error: '503' }, [], ['503', 'bad']],
    [{ ...base, state: 'failed', error: 'exit status 1: 503', errorSummary: '模型服务暂时不可用' }, [], ['模型服务暂时不可用', 'bad']],
    [{ ...base, state: 'queued', queueMessage: '等名额' }, [], ['排队：等名额', '']],
    [{ ...base, autoRound: 1, autoLimit: 2 }, [], ['自动续跑第 1/2 次', '']],
    [base, [{ text: '合并预检：冲突', tone: 'bad' }], ['合并预检：冲突', 'bad']],
    [base, [{ text: '合并预检：可以干净合并到 next', tone: 'ok' }], ['worker 汇报：做完了', '']],
    [{ state: 'running', progress: '写到一半', report: null }, [], ['进展：写到一半', '']],
    [{ state: 'crashed', report: null }, [], ['进程没起来或中途消失，先检查过程和已执行操作', 'warn']],
    [{ state: 'cancelled', report: null }, [], ['', '']],
  ]) {
    const got = T.compactLine(card, pre);
    assert.deepEqual([got.text, got.tone], want, JSON.stringify(card));
  }
});

test('compact summary is bounded at complete code points without changing short text', () => {
  const points = (text) => [...text];
  const summary = (text) => T.compactLine({ state: 'done', report: { summary: text } }).text;
  assert.equal(summary('做完了'), 'worker 汇报：做完了');
  const exact = '甲'.repeat(239) + '🙂';
  assert.equal(summary(exact), 'worker 汇报：' + exact, '240 code points stay verbatim');
  const long = '🙂'.repeat(240) + '尾';
  assert.equal(summary(long), 'worker 汇报：' + '🙂'.repeat(240) + '…', 'the 241st code point becomes an explicit ellipsis');
  const chinese = '结果'.repeat(200);
  assert.equal(summary(chinese), 'worker 汇报：' + points(chinese).slice(0, 240).join('') + '…');
  const prefix = 'worker 汇报：';
  for (const text of [exact, long, chinese]) {
    const shown = summary(text);
    assert.ok(points(shown).length <= prefix.length + 241, 'bounded output includes at most 240 content code points and one ellipsis');
    assert.equal([...shown].some((ch, i, all) => ch === '\ud83d' && all[i + 1] === undefined), false, 'no trailing high surrogate');
  }
});

// FT115-02: a failed check shows its last lines on the card; only the
// family's latest round whose check contradicts the worker's done offers
// 「让它按复核结果接着修」.
test('check failure lines and the fix button', () => {
  const tail = ['ok  a', '', '--- FAIL: TestX', '    x_test.go:9: want 2', 'FAIL', 'FAIL\tloom/x\t0.1s', 'exit status 1', ''];
  const card = { id: 'b', latest: 'b', state: 'done', outcome: 'reported_done', check: { state: 'failed', tail } };
  assert.deepEqual(T.checkFailLines(card), ['--- FAIL: TestX', '    x_test.go:9: want 2', 'FAIL', 'FAIL\tloom/x\t0.1s', 'exit status 1']);
  assert.deepEqual(T.checkFailLines({ ...card, check: { state: 'timeout', tail: ['slow'] } }), ['slow']);
  assert.deepEqual(T.checkFailLines({ ...card, check: { state: 'passed', tail } }), []);
  assert.deepEqual(T.checkFailLines({ ...card, check: undefined }), []);
  assert.equal(T.canFixFromCheck(card), true);
  for (const [why, c] of [
    ['an older round', { ...card, latest: 'c' }],
    ['the worker did not claim done', { ...card, outcome: 'blocked' }],
    ['the check passed', { ...card, check: { state: 'passed' } }],
  ]) assert.equal(T.canFixFromCheck(c), false, why);
});

// FT29-04: nothing without findings; the summary after 「需要你看一眼」.
test('guard badge', () => {
  assert.equal(T.guardBadge({}), null);
  assert.equal(T.guardBadge({ guard: { summary: '', hits: [] } }), null);
  assert.equal(T.guardBadge({ guard: { summary: '新增 2 处跳过测试', hits: [{}, {}] } }).text, '累计工作树：待复核文本匹配');
  assert.equal(T.guardBadge({ guard: { error: 'git: bad' } }).text, '没能检查改动');
  assert.deepEqual([T.guardRowText({ path: 'a_test.go', line: 7 }), T.guardRowText({ path: 'old_test.go', line: 0 })], ['a_test.go:7', 'old_test.go']);
});

test('guard badge preserves the visible budget-only warning without claiming text matches', () => {
  const summary = '1 个未跟踪文件超出扫描预算，未读取';
  for (const hits of [null, []]) {
    const guard = { summary, hits };
    assert.deepEqual(T.guardBadge({ guard }), { text: `累计工作树：${summary}`, tone: 'warn', title: summary });
    assert.equal(T.guardBadge({ guard: { ...guard, summary: '' } }), null);
    assert.deepEqual(T.guardBadge({ guard: { ...guard, error: 'git: bad' } }),
      { text: '没能检查改动', tone: 'warn', title: 'git: bad' });
  }
  assert.equal(T.guardBadge({ guard: { summary, hits: [{}] } }).text, '累计工作树：待复核文本匹配');
});

test('guard counts distinguish retained samples from all matches without inventing missing counts', () => {
  const hits = Array.from({ length: 100 }, () => ({}));
  assert.equal(T.guardCounts({ hits, more: 87 }), '共 187 条命中 · 已展示 100 条 · 未展示 87 条');
  assert.equal(T.guardCounts({ hits, total: 187 }), '共 187 条命中 · 已展示 100 条 · 未展示 87 条');
  assert.equal(T.guardCounts({ hits, total: 187, more: 87 }), '共 187 条命中 · 已展示 100 条 · 未展示 87 条');
  assert.equal(T.guardCounts({ hits: [], more: 0 }), '共 0 条命中 · 已展示 0 条 · 未展示 0 条');
  assert.equal(T.guardCounts({ hits }), '已展示 100 条命中；总数及未展示数未提供');
  assert.equal(T.guardCounts({ hits, more: -1, total: 99 }), '已展示 100 条命中；总数及未展示数未提供');
  assert.equal(T.guardCounts({ hits, more: '87' }), '已展示 100 条命中；总数及未展示数未提供');
  assert.equal(T.guardCounts({ total: 187, more: 87 }), '计数未提供');
});

test('FT136-03: 任务进度 复核 cell from the newest task in the worktree', () => {
  const root = '/w/a';
  const row = (id, workdir, check) => ({ id, workdir, ...(check ? { check } : {}) });
  for (const [tasks, want] of [
    [[row('t2', root, { state: 'failed', exitCode: 3 }), row('t1', root, { state: 'passed' })], ['复核失败', 'bad', '复核', 't2']],
    [[row('t1', root + '/sub', { state: 'passed' })], ['复核通过', 'ok', '', 't1']],
    [[row('t1', root, { state: 'unconfirmed' })], ['未复核（这一档不允许执行命令）', 'warn', '复核', 't1']],
    [[row('t1', root, { state: 'timeout' })], ['复核超时', 'bad', '复核', 't1']],
    [[row('t1', root, { state: 'error' })], ['复核出错', 'bad', '复核', 't1']],
    [[row('t1', root, { state: 'checking' })], ['复核中', 'warn', '', 't1']],
    [[row('t1', root, { state: 'skipped' })], ['复核未跑', 'none', '', 't1']],
    [[row('t1', root, { state: 'cancelled' })], ['复核已取消', 'warn', '复核', 't1']],
  ]) {
    const c = T.progressCheckCell(tasks, root);
    assert.deepEqual([c.text, c.tone, c.need, c.task], want, JSON.stringify(tasks));
    assert.equal(c.key, 'check');
  }
  assert.ok(T.progressCheckCell([row('t2', root, { state: 'failed', exitCode: 3 })], root).title.includes('退出码 3'));
  // Nothing ran here (a sibling prefix is not inside), or the newest has no check.
  for (const tasks of [[], [row('t1', '/w/ab', { state: 'failed' })], [row('t2', root), row('t1', root, { state: 'failed' })]]) {
    assert.equal(T.progressCheckCell(tasks, root), null, JSON.stringify(tasks));
  }
});

test('FT30-03 base distance line and the Lead message', () => {
  const w = (distance) => ({ base: 'integrate/argo-next', branch: 'fix/x', distance });
  for (const [d, want] of [
    [undefined, ''],
    [{ behind: 20, ahead: 5 }, '落后 integrate/argo-next 20 · 领先 5'],
    [{ behind: 0, ahead: 2 }, '已包含 integrate/argo-next 最新 · 领先 2'],
    [{ behind: 3, ahead: 0 }, '落后 integrate/argo-next 3'],
    [{ error: 'unknown revision' }, '无法与 integrate/argo-next 比较：unknown revision'],
  ]) assert.equal(T.baseLine(w(d)), want);
  const commit = 'a7c4b625'.repeat(5);
  const pin = { base: commit, baseCommit: commit, distance: { behind: 0, ahead: 0 } };
  assert.equal(T.baseLine(pin), '基于提交 a7c4b625');
  assert.equal(T.baseLine(pin, { compact: true }), '');
  assert.equal(T.baseLine(w({ behind: 0, ahead: 0 }), { compact: true }), '');
  assert.equal(T.baseLine({ ...pin, distance: { ahead: 2 } }, { compact: true }), '领先 2');
  assert.equal(T.baseLine({ ...pin, distance: { behind: 1, ahead: 2 } }, { compact: true }), '落后 1 · 领先 2');
  assert.equal(T.baseLine(w({ behind: 2 }), { compact: true }), '落后 integrate/argo-next 2');
  assert.equal(T.syncText({ id: 't1', worktree: w({ behind: 20, ahead: 5 }) }),
    '后台任务 t1 的分支 fix/x 落后 integrate/argo-next 20 个提交。请用 argo task send t1 让它把分支 rebase 到 integrate/argo-next 最新，解决冲突后重跑检查并汇报。');
});

test('D75: a restricted task without its own scope says it is not isolated', () => {
  const why = '没有 systemd-run';
  assert.equal(T.unisolated({ autonomy: 'readonly', scopeError: why }), true);
  assert.equal(T.unisolated({ autonomy: 'full', scopeError: why }), false);
  assert.equal(T.unisolated({ autonomy: 'readonly' }), false);
  assert.equal(T.autonomyTitle({ autonomy: 'workspace', scopeError: why }), '权限级别；未隔离：' + why);
  assert.match(T.isolationNote(why), /这台主机无法隔离受限任务（没有 systemd-run）/);
});

test('FT115-01/FT109-01: a waiting check says why; a role keeps its priority', () => {
  const card = { check: { state: 'checking', queue: '前面 1 个 · 等复核名额（已运行 2/2）', command: 'go test ./...' } };
  assert.equal(T.checkBadge(card).text, 'Argo 复核：排队中（前面 1 个 · 等复核名额（已运行 2/2））');
  assert.equal(T.checkBadge({ check: { state: 'checking' } }).text, 'Argo 复核：运行中');
  assert.equal(T.cleanRoles([{ name: 'ci', cli: 'fake-cc', priority: 'high' }])[0].priority, 'high');
  assert.equal('priority' in T.cleanRoles([{ name: 'x', cli: 'fake-cc' }])[0], false);
});

test('BG192-01: a cancelled check has its own badge', () => {
  assert.equal(T.checkBadge({ check: { state: 'cancelled', command: 'go test', error: '已取消：没有运行' } }).text, 'Argo 复核：已取消');
});

// FT150-02: running Leaders are told about a new role table or lead prompt;
// an ended Leader or an ordinary agent is not.
test('leaders to tell and what they are sent', () => {
  const agents = [
    { run: 'a', leader: true, state: 'working' },
    { run: 'b', leader: true, exitCode: 0, endReason: 'exit' },
    { run: 'c', leader: false },
    { run: 'd', leader: true, state: 'done' },
  ];
  assert.deepEqual(T.liveLeaders(agents).map((a) => a.run), ['a', 'd']);
  assert.equal(T.rolesNotice(2), '2 个主 Agent 还在用旧的角色表');
  assert.match(T.rolesMessage('  - coder → X'), /^团队角色表已更新，以下面这份为准（之前的作废）：\n  - coder → X$/);
  assert.match(T.leadPromptMessage('新版全文'), /^Argo 的主 Agent 提示词已更新（你这个会话启动时用的是旧版，续接不会换成新版）。以下面的新版为准：\n\n新版全文$/);
});

test('FT150-01 fallback field: ASCII and full-width commas, blanks dropped', () => {
  for (const [text, want] of [['', []], [' sonnet ', ['sonnet']], ['a/sonnet, haiku', ['a/sonnet', 'haiku']], ['a，b,,', ['a', 'b']]]) {
    assert.deepEqual(T.fallbackList(text), want, text);
  }
});

test('FT29-05 mutation line and menu row', () => {
  assert.equal(T.mutationLine({}), null);
  const line = (mutation) => T.mutationLine({ mutation });
  assert.deepEqual([line({ state: 'red', command: 'make test', exit_code: 1, reverted_total: 2 })].map((v) => [v.text, v.tone, v.title]),
    [['变异验证：去掉修复后测试失败 ✓（测试有效）', 'ok', 'make test · 退出码 1 · 恢复了 2 个非测试文件']]);
  assert.deepEqual(['green', 'timeout', 'error', 'unknown'].map((state) => line({ state }).tone), ['bad', 'warn', 'warn', 'warn']);
  assert.equal(line({ state: 'error', error: '分支相对 base 只改了测试文件' }).text, '变异验证：没能完成：分支相对 base 只改了测试文件');
  assert.equal(line({ state: 'running', queue_message: '等重活名额 heavy：占用 2/2，前面 0 个' }).text, '变异验证：排队中（等重活名额 heavy：占用 2/2，前面 0 个）');
  assert.equal(line({ state: 'running', started: 't' }).text, '变异验证：运行中');
  // BG496-01: no verdict is never 「测试有效」, and says why.
  const none = line({ state: 'inconclusive', error: '保留修复时 check 也没有通过（退出码 127）' });
  assert.deepEqual([none.text, none.tone], ['变异验证：没有结论：保留修复时 check 也没有通过（退出码 127）', 'warn']);
  assert.deepEqual([T.mutationItem({ mutationOff: '没有 check' })].map((v) => [v.disabled, v.sub]), [[true, '没有 check']]);
  assert.equal(T.mutationItem({}).disabled, false);
});

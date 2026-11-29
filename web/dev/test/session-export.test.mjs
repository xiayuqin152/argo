// 导出会话 (FT17-02) pure rules: range, Markdown shape, file name.
import test from 'node:test';
import assert from 'node:assert/strict';
import { pickTurns, exportMarkdown, exportFilename, turnChoices } from '../../js/session-export-model.js';

const at = (h, m) => new Date(2026, 10, 6, h, m).toISOString(); // local 2026-11-06 h:m
const view = {
  engine: 'claude',
  turns: [
    { offset: 0, prompt: '', items: [{ role: 'assistant', text: '会话开头的提示' }] },
    { offset: 10, at: at(9, 0), prompt: '查一下 429\n顺便看日志', items: [
      { role: 'assistant', text: '先跑测试' },
      { tool: true, text: '跑测试', command: 'go test ./...', ended: true, failed: true },
      { tool: true, text: '读 rate.go', ended: true },
      { role: 'assistant', text: '# 结论\n根因是 **限流**' },
    ] },
    { offset: 20, at: at(9, 30), prompt: '继续', by: 'argo', reason: 'error_resume', error: '503', items: [{ tool: true, text: '$ rg 429' }] },
    { offset: 30, at: at(10, 0), prompt: '好的', items: [{ role: 'assistant', text: '完成' }] },
  ],
};

test('the range picks every turn, the last N prompts or from one prompt on', () => {
  const offsets = (r) => { const p = pickTurns(view, r); return [p.turns.map((t) => t.offset), p.first, p.total]; };
  for (const [range, want] of [
    [{ id: 'all' }, [[0, 10, 20, 30], 1, 3]],
    [{ id: 'last', n: 2 }, [[20, 30], 2, 3]],
    [{ id: 'last', n: 9 }, [[10, 20, 30], 1, 3]],
    [{ id: 'last', n: '' }, [[10, 20, 30], 1, 3]],
    [{ id: 'since', offset: 20 }, [[20, 30], 2, 3]],
    [{ id: 'since', offset: 15 }, [[], 0, 3]],
  ]) assert.deepEqual(offsets(range), want, JSON.stringify(range));
  assert.deepEqual(turnChoices(view).map((c) => c.label), ['第 1 轮 · 查一下 429 顺便看日志', '第 2 轮 · Argo 自动续跑 · 因 503', '第 3 轮 · 好的']);
});

test('the Markdown quotes the user, keeps the Agent text, folds each tool call into one line, summary first', () => {
  const summary = '# 修复限流\n\n## 目标\n\n> 查 429\n';
  const md = exportMarkdown({ title: '修复限流', view: { ...view, earlier: 2 }, range: { id: 'since', offset: 10 }, summary, now: new Date(2026, 10, 6, 11, 5) });
  assert.equal(md, [
    '# 修复限流', '',
    '> 导出于 2026-11-06 11:05 · Claude · 第 1–3 轮，共 3 轮',
    '> 会话太长，更早的 2 轮没有包含在这份导出里', '',
    '## 工作摘要', '', '### 目标', '', '> 查 429', '',
    '---', '', '## 第 1 轮 · 2026-11-06 09:00', '', '**你**：', '', '> 查一下 429', '> 顺便看日志', '',
    '**Agent**：', '', '先跑测试', '',
    '- 跑测试 `go test ./...` — 失败', '- 读 rate.go — 成功', '',
    '**Agent**：', '', '# 结论\n根因是 **限流**', '',
    '---', '', '## 第 2 轮 · 2026-11-06 09:30', '', '**Argo 自动续跑 · 因 503**：继续', '', '- $ rg 429', '',
    '---', '', '## 第 3 轮 · 2026-11-06 10:00', '', '**你**：', '', '> 好的', '', '**Agent**：', '', '完成', '',
    '---', '', '（没写成败的工具调用：还在运行，或这个 CLI 不记录结果）', ''].join('\n'));
  const all = exportMarkdown({ title: 'x', view, range: { id: 'all' }, now: new Date(2026, 10, 6, 11, 5) });
  assert.match(all, /## 第一条消息之前\n\n\*\*Agent\*\*：\n\n会话开头的提示/);
  assert.ok(!all.includes('工作摘要'), 'no summary: no section');
});

test('the file name is the title without path characters, dated', () => {
  assert.equal(exportFilename('修复/限流: a*b', new Date(2026, 10, 6)), '修复 限流 a b 会话 2026-11-06.md');
  assert.equal(exportFilename('', new Date(2026, 10, 6)), '会话 2026-11-06.md');
  assert.equal(exportFilename('长'.repeat(80), new Date(2026, 10, 6)), '长'.repeat(60) + ' 会话 2026-11-06.md');
});

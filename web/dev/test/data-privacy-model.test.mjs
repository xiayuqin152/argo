// node --test web/dev/test/  — data-privacy-model.js (FT14-02): how
// Settings › 数据与隐私 words GET /api/storage and what leaves the machine.
import test from 'node:test';
import assert from 'node:assert/strict';
import { keepText, rows, outbound, cleanedText, urlHost } from '../../js/data-privacy-model.js';

test('keepText: every rule shape the server sends', () => {
  for (const [id, keep, want] of [
    ['uploads', { days: 7, maxBytes: 2 * 1024 ** 3 }, '7 天后自动删除；总共最多 2.0 GB'],
    ['downloads', { days: 7, maxBytes: 1 << 30, per: 'workspace' }, '7 天后自动删除；每个工作区总共最多 1.0 GB'],
    ['notes', { limit: 5000, per: 'repo' }, '每个仓库最多 5000 条，满了不再写入'],
    ['diag', { newest: 30 }, '只保留最近 30 个'],
    ['layouts', { newest: 8, per: 'workspace' }, '每个工作区只保留最近 8 个'],
    ['usage', { days: 31 }, '31 天后自动删除'],
    ['logs', { maxBytes: 10 << 20, files: 3, per: 'log' }, '每个日志最多 3 个文件 × 10 MB，写满后轮换'],
    ['checkpoints', { newest: 12, per: 'kind' }, '手动、自动检查点各保留最近 12 个'],
    ['checkpoints', { per: 'kind' }, '按检查点设置保留'],
    ['programs', { newest: 2, per: 'version' }, '升级时只保留当前和上一个版本（还在运行的版本也保留）'],
    ['sessions', {}, '一直保留，直到你删除'],
    ['sessions', undefined, '一直保留，直到你删除'],
  ]) assert.equal(keepText(id, keep), want, `${id} ${JSON.stringify(keep)}`);
});

test('rows: grouped in display order, unknown ids kept, empty legacy item and unmeasured sizes left out', () => {
  const it = (id, over = {}) => ({ id, path: '/s/' + id, bytes: 2048, files: 2, keep: {}, ...over });
  const view = { items: [it('other'), it('future'), it('uploads', { clean: 'expired', keep: { days: 7 }, also: ['/run/loom/uploads'] }),
    it('legacyBrowser', { bytes: 0, files: 0 }), it('worktrees', { bytes: 0, files: 0, unmeasured: true }), it('logs', { error: 'permission denied' }), it('layouts')] };
  const out = rows(view);
  assert.deepEqual(out.map((g) => [g.title, g.items.map((r) => r.id)]), [
    ['你产生的内容', ['uploads', 'worktrees']], ['缓存与日志', ['layouts', 'logs']], ['程序与设置', ['other', 'future']]]);
  assert.equal(out[1].items[0].label, '各台 Mac 的布局快照'); // FT28-03 / BG281-01
  const [up, wt] = out[0].items;
  assert.equal(up.size, '2.0 KB');
  assert.equal(up.clean, 'expired');
  assert.deepEqual([up.path, ...up.also], ['/s/uploads', '/run/loom/uploads（旧版本的位置）']);
  assert.deepEqual(wt.also, []);
  assert.match(up.keep, /^7 天后自动删除$/);
  assert.equal(wt.size, '');
  assert.equal(wt.keep, '');
  assert.equal(out[1].items[1].error, 'permission denied');
  assert.equal(out[1].items[1].path, '/s/logs/*.log*');
  assert.equal(out[2].items[1].label, 'future');
  assert.equal(rows({ items: [it('legacyBrowser', { files: 3 })] })[0].items[0].id, 'legacyBrowser');
  assert.deepEqual(rows(null), []);
});

test('urlHost: only the host of a webhook, never its token path', () => {
  assert.equal(urlHost('https://open.example.com/open-apis/bot/v2/hook/SECRET-TOKEN'), 'open.example.com');
  assert.equal(urlHost('http://127.0.0.1:9/hook?key=x'), '127.0.0.1:9');
  assert.equal(urlHost('not a url'), '');
});

test('outbound: targets, digest and the two features not live yet', () => {
  const targets = { targets: [
    { id: 't1', name: '研发群', kind: 'lark', url: 'https://open.example.com/hook/TOKEN', events: ['agent.question', 'task.done'], includeBody: false, onlyWhenAway: true, enabled: true },
    { id: 't2', name: '', kind: 'json', url: 'bad', events: [], includeBody: true, enabled: false },
  ] };
  const read = (value) => ({ status: 'fulfilled', value });
  const [a, b, dg, pre, bot] = outbound(targets, read({ enabled: true, time: '18:30', targets: ['t1', 'gone'], onlyWhenContent: true }));
  assert.equal(a.label, '研发群（飞书机器人 · open.example.com）');
  assert.ok(!JSON.stringify([a, b]).includes('TOKEN'));
  assert.equal(a.state, '已开启');
  assert.equal(a.detail, 'Agent 等你回答、后台任务完成；只发标题（工作区名、Agent 名和状态）和链接；仅在你离开时');
  assert.equal(b.label, 't2（通用 Webhook）');
  assert.equal(b.state, '已关闭');
  assert.match(b.detail, /^不发送任何事件；.*附带摘要/);
  assert.equal(dg.state, '已开启');
  assert.match(dg.detail, /^每天 18:30 把当天的完整回顾.*发到 研发群、gone；没有内容时不发$/);
  // BG316-01: the send carries each Agent's push/MR/deploy counts (FT4-05), never the commands.
  assert.match(dg.detail, /对外操作次数（不含命令原文）/);
  assert.deepEqual([pre.state, bot.state], ['未启用', '未启用']);

  for (const digest of [{ enabled: true, targets: [] }, { enabled: false, targets: ['t1'] }]) {
    assert.equal(outbound(targets, read(digest)).find((r) => r.id === 'digest').state, '未开启');
  }
  const bare = outbound({ targets: [] }, read({ enabled: false, targets: [] }));
  assert.deepEqual(bare.map((r) => [r.id, r.state]), [['targets', '未配置'], ['digest', '未开启'], ['preview', '未启用'], ['chatBot', '未启用']]);
});

// BG260-01: a failed /api/digest/settings read still lists the digest, with the reason.
test('outbound: digest settings that could not be read are listed as 未能读取', () => {
  for (const [reason, detail] of [[new Error('HTTP 500'), 'HTTP 500'], ['offline', 'offline']]) {
    const dg = outbound({ targets: [] }, { status: 'rejected', reason }).find((r) => r.id === 'digest');
    assert.deepEqual([dg.label, dg.state, dg.detail], ['每日回顾', '未能读取', '读取每日回顾设置失败：' + detail]);
  }
});

test('cleanedText: freed files and bytes, or nothing past the retention', () => {
  assert.equal(cleanedText({ bytes: 3072, files: 3 }, { bytes: 1024, files: 1 }), '已清理 2 个文件，释放 2.0 KB');
  assert.equal(cleanedText({ bytes: 10, files: 1 }, { bytes: 10, files: 1 }, { days: 7 }), '没有超过 7 天的文件');
  assert.equal(cleanedText(undefined, { bytes: 0, files: 0 }), '没有可清理的文件');
});

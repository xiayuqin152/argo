// UD-02: the short word and tooltip of an Agent's end reason.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { endReason, earlyEnd, memoryText, resumeAllText, resumeAllNames, resumeMemory, lostRuns, resumeCost, resumeCostTotal } from '../../js/end-reason-model.js';

test('each recorded reason has its own short word', () => {
  const short = (x) => endReason(x)?.short;
  assert.equal(short({ endReason: 'user_close', exitCode: 129 }), '你关闭的');
  assert.equal(short({ endReason: 'user_restart', exitCode: 129 }), '你重启的');
  assert.equal(short({ endReason: 'ptyd_restart', exitCode: 129 }), 'ptyd 重启');
  assert.equal(short({ endReason: 'ptyd_lost' }), 'ptyd 失联');
  assert.equal(short({ endReason: 'hangup', exitCode: 0 }), '终端挂断');
  assert.equal(short({ endReason: 'signal:6', exitCode: 134 }), '信号 6');
  assert.equal(short({ endReason: 'exit', exitCode: 0 }), '正常退出');
  assert.equal(short({ endReason: 'exit', exitCode: 3 }), '退出码 3');
  assert.match(endReason({ endReason: 'signal:11' }).long, /SIGSEGV/);
});

test('a running Agent shows nothing', () => {
  assert.equal(endReason({}), null);
  assert.equal(endReason(null), null);
});

test('FT47-04: oom says 内存不足 with the reading; signal:9 shows its reading too', () => {
  const mem = { fullAvg60: 12.345, availablePercent: 3.21 };
  assert.equal(memoryText(mem), '内存压力 12%（近 60 秒 full avg60），可用内存 3.2%');
  assert.equal(memoryText({ availablePercent: 40 }), '可用内存 40%');
  assert.equal(memoryText(null), '');
  const oom = endReason({ endReason: 'oom', exitCode: 137, endMemory: mem });
  assert.equal(oom.short, '内存不足');
  assert.equal(oom.long, '内存不足，被系统结束（信号 9）；当时内存压力 12%（近 60 秒 full avg60），可用内存 3.2%');
  assert.equal(endReason({ endReason: 'oom' }).long, '内存不足，被系统结束（信号 9）');
  assert.equal(endReason({ endReason: 'signal:9', endMemory: { fullAvg60: 0, availablePercent: 80 } }).long, 'Agent 进程被信号 9（SIGKILL）结束；当时内存压力 0%（近 60 秒 full avg60），可用内存 80%');
});

test('UD-09: a fork that never started says so, how long it ran and why', () => {
  const card = { fork: { run: 'src' }, earlyEnd: { seconds: 4 }, endReason: 'exit', exitCode: 0 };
  assert.deepEqual(earlyEnd(card), { key: 'early', short: '没开始就结束', long: '分叉没开始就结束了：运行 4 秒，还没有回复。原因：Agent 自己退出（退出码 0）' });
  assert.equal(earlyEnd({ ...card, earlyEnd: { seconds: 0 }, endReason: '' }).long, '分叉没开始就结束了：运行不到 1 秒，还没有回复');
  assert.equal(earlyEnd({ ...card, earlyEnd: undefined }), null);
  assert.equal(earlyEnd({ ...card, fork: undefined }), null); // nothing to retry from
});

test('FT47-04: the memory note before 「全部续接」 advises below 10%, never without a reading', () => {
  assert.deepEqual(resumeMemory({ memory: { availablePercent: 9.96 } }), { low: true, text: '当前可用内存只剩 10%，建议先停掉一些再续接' });
  assert.deepEqual(resumeMemory({ memory: { availablePercent: 10 } }), { low: false, text: '当前可用内存 10%' });
  assert.equal(resumeMemory({ memory: {} }), null);
  assert.equal(resumeMemory({}), null);
});

test('the resume-all line names the cause and the Agents', () => {
  assert.equal(resumeAllText({ count: 0, agents: [] }), '');
  assert.equal(resumeAllText(null), '');
  assert.equal(resumeAllText({ count: 2, agents: [{ reason: 'ptyd_restart' }, { reason: 'ptyd_restart' }] }), '2 个 Agent 因 ptyd 重启结束');
  assert.equal(resumeAllText({ count: 1, agents: [{ reason: 'ptyd_lost' }] }), '1 个 Agent 与 ptyd 失联');
  assert.equal(resumeAllText({ count: 2, agents: [{ reason: 'ptyd_lost' }, { reason: 'ptyd_restart' }] }), '2 个 Agent 因 ptyd 重启结束或失联');
  assert.equal(resumeAllText({ count: 2, agents: [{ reason: 'oom' }, { reason: 'signal:9' }] }), '2 个 Agent 被系统结束（疑似内存不足）');
  assert.equal(resumeAllText({ count: 1, agents: [{ reason: 'signal:9' }] }), '1 个 Agent 被系统强制结束（信号 9）');
  assert.equal(resumeAllText({ count: 2, agents: [{ reason: 'signal:9' }, { reason: 'ptyd_restart' }] }), '2 个 Agent 因 ptyd 重启、失联或被系统结束');
  assert.equal(resumeAllNames({ agents: [{ title: '修复 | 登录' }, { profile: 'Codex' }, { run: 'r3' }] }), '修复 | 登录、Codex、r3');
});

test('UD02-6: no recorded reason shows nothing, whatever the exit code', () => {
  assert.equal(endReason({ exitCode: 129 }), null);
  assert.equal(endReason({ endReason: '', exitCode: 0 }), null);
});

test('FT74-01: the sentence is the one argo quotes in the shell notice (shared fixture)', () => {
  const { cases } = JSON.parse(fs.readFileSync(new URL('../../../mac/Tests/LoomKitTests/Fixtures/end-texts.json', import.meta.url), 'utf8'));
  assert.ok(cases.length > 0);
  for (const c of cases) assert.equal(endReason(c)?.long || '', c.long, `${c.endReason}/${c.exitCode}`);
});

test('BG105-02: the lost Agents the library lists are the ones it marks seen', () => {
  assert.deepEqual(lostRuns({ agents: [{ run: 'a', reason: 'ptyd_lost' }, { run: 'b', reason: 'ptyd_restart' }, { run: 'c', reason: 'ptyd_lost' }, { reason: 'ptyd_lost' }] }), ['a', 'c']);
  assert.deepEqual(lostRuns(null), []);
});

// FT149-03: 「全部续接」 lists what each resume re-reads: the hook's number,
// else (Codex, an older CLI, a session that grew since) the context.
test('FT149-03 resume cost per Agent and the total of the checked ones', () => {
  const hook = { at: '2026-11-06T08:00:00Z', tokens: 480_000, usd: 1.8 };
  assert.deepEqual(resumeCost({ context: 480_000, recache: hook }), { tokens: 480_000, text: '约 48万 token（约 $1.80）' });
  assert.deepEqual(resumeCost({ context: 520_000, recache: hook }), { tokens: 520_000, text: '约 52万 token（按上下文估算）' }, 'grew after that resume');
  assert.deepEqual(resumeCost({ context: 90_000 }), { tokens: 90_000, text: '约 9万 token（按上下文估算）' });
  assert.deepEqual(resumeCost({ recache: { tokens: 3000 } }), { tokens: 3000, text: '约 3000 token' });
  assert.deepEqual(resumeCost({}), { tokens: 0, text: '大小未知' });
  const list = [{ run: 'a', context: 480_000 }, { run: 'b', context: 90_000 }, { run: 'c' }];
  assert.equal(resumeCostTotal(list, new Set(['a', 'b', 'c'])), '合计约 57万 token，1 个大小未知');
  assert.equal(resumeCostTotal(list, new Set(['a'])), '合计约 48万 token');
  assert.equal(resumeCostTotal(list, new Set()), '');
});

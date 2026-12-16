// OR-004 / FT112-01: one set of state words. Every surface that names an
// Agent or task state takes it from status-words.js; the digest, background
// sessions and team members used to write their own (等你 / 完成 / 已停止 /
// 已结束). The digest's own categories 「看结果」「卡住」 stay.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { statusText, statusShape } from '../../js/status-words.js';

const JS = path.join(path.dirname(fileURLToPath(import.meta.url)), '..', '..', 'js');
const code = (f) => fs.readFileSync(path.join(JS, f), 'utf8').replace(/\/\*[\s\S]*?\*\//g, '').replace(/^\s*\/\/.*$/gm, '');

test('the table names each state once', () => {
  assert.deepEqual(['waiting', 'error', 'working', 'done', 'complete', 'interrupted', 'idle', 'unknown'].map(statusText),
    ['等你回答', '出错', '运行中', '已完成', '已完成', '已中断', '空闲', '状态未知']);
});

test('the digest, background sessions and team members use the shared words', () => {
  const banned = /'等你'|'完成'|'已停止'|'已结束'|`等你 \$|`完成 \$|'需要你'/;
  for (const f of ['digest.js', 'background.js', 'team-model.js']) {
    const src = code(f);
    assert.match(src, /from '\.\/status-words\.js'/, `${f} imports the shared table`);
    assert.doesNotMatch(src, banned, `${f} writes its own state word: ${src.match(banned)?.[0]}`);
  }
});

test('no page code writes a second name for a state', () => {
  // 「需要你时通知（提问、出错）」 is the notification switch's name (OR-018), not a state;
  // 「需要你看一眼」 is the task guard's prompt to look at its findings (FT29-04).
  const allowed = /需要你时通知|需要你回答或出错|需要你看一眼/;
  // The history end filter and team's generic terminal fallback are accepted
  // categories, not alternate names for one shared state. Keep their allowances
  // file-and-line specific so another 「已结束」 still fails this guard.
  const accepted = {
    // This filter combines waiting and error. Each row keeps its own state word.
    'sidebar.js': /^\s*attention: makeFilterBtn\('attention', '需要你', '等你'\),$/,
    'agent-history.js': /^\s*\.\.\.\[\['', '全部结束状态'\], \['any', '已结束'\], \['exit', '正常退出（exit 0）'\]\]\.map/,
    'team-search-model.js': /^\s*return \{ text: m\.status === 'error' \? '失败' : m\.status === 'complete' \? '已完成' : '已结束',/,
  };
  const hits = [];
  for (const f of fs.readdirSync(JS, { recursive: true }).filter((x) => x.endsWith('.js') && x !== 'status-words.js')) {
    for (const line of code(f).split('\n')) {
      if (/['"`](需要你|已结束|个等待|需要我处理)/.test(line) && !allowed.test(line) && !accepted[f]?.test(line)) hits.push(`${f}: ${line.trim().slice(0, 100)}`);
    }
  }
  assert.deepEqual(hits, []);
});

// FT112-02: 「已中断」 and 「已完成」 must differ by shape, not only by grey vs
// green: a 10 px check reads as 「做完了」. Done is Orca's circled check and
// waiting its speech-bubble question mark; idle is a CSS dot (no glyph) and
// error a warning triangle (R-04); interrupted is its own glyph, never a dot.
test('each status class has its own shape; interrupted is not a check', () => {
  const shapes = {
    complete: statusShape('complete'),
    unreadDone: statusShape('complete', 'unread-done'),
    seen: statusShape('seen'),
    interrupted: statusShape('interrupted'),
    waiting: statusShape('waiting'),
    error: statusShape('error'),
    background: statusShape('complete', 'background'),
  };
  assert.deepEqual(shapes, {
    complete: 'circleCheck',
    unreadDone: 'circleCheckFilled',
    seen: 'circleCheckSoft',
    interrupted: 'pause',
    waiting: 'messageQuestion',
    error: 'warn',
    background: 'clock',
  });
  for (const dot of ['idle', 'active', 'unknown']) assert.equal(statusShape(dot), '', dot + ' is drawn by CSS');
  assert.equal(new Set(Object.values(shapes)).size, Object.keys(shapes).length);
});

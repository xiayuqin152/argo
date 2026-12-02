// node --test web/dev/test/ — command palette search words and the one-line
// reasons for commands that cannot run (IA-01, command-meta.js).
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { KEYWORDS, WHY, whyText, matchEntry, idWords, pinyinKeys } from '../../js/command-meta.js';
import { PINYIN } from '../../js/pinyin-table.js';

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../../..');

// The text of the call whose `(` is at `open` (quote-aware).
function callBody(src, open) {
  let depth = 0;
  let quote = null;
  for (let i = open; i < src.length; i++) {
    const c = src[i];
    if (quote) { if (c === '\\') i++; else if (c === quote) quote = null; continue; }
    if (c === "'" || c === '"' || c === '`') quote = c;
    else if (c === '(') depth++;
    else if (c === ')' && --depth === 0) return src.slice(open, i + 1);
  }
  return src.slice(open);
}

// Every page command id with the text of its registration call, enough to
// tell whether it declares `enabled`.
function registrations() {
  const out = new Map();
  const walk = (dir) => {
    for (const e of fs.readdirSync(dir, { withFileTypes: true })) {
      const p = path.join(dir, e.name);
      if (e.isDirectory()) walk(p);
      else if (e.name.endsWith('.js')) {
        const src = fs.readFileSync(p, 'utf8');
        const hits = [...src.matchAll(/(?:^|[^\w$.])(?:env\.)?(?:register|C)\(\s*(['`])([\w${}]+)\1/g)];
        hits.forEach((m) => {
          const body = callBody(src, src.indexOf('(', m.index + (m[0].length - m[0].trimStart().length)));
          const ids = m[2].includes('${n}') ? Array.from({ length: 9 }, (_, n) => m[2].replace('${n}', String(n + 1))) : [m[2]];
          for (const id of ids) out.set(id, { file: path.relative(REPO, p), body });
        });
      }
    }
  };
  walk(path.join(REPO, 'web/js'));
  return out;
}

test('关键词和不可用原因只写给已注册的页面命令', () => {
  const regs = registrations();
  assert.ok(regs.has('newAgent') && regs.has('dailyDigest') && regs.has('taskAddRepo'), '扫描器没有找到页面命令');
  for (const id of [...Object.keys(KEYWORDS), ...Object.keys(WHY)]) assert.ok(regs.has(id), `command-meta.js 里的 ${id} 不是页面命令`);
});

test('每条带 enabled 条件的命令都有自己的一行原因（表里或自己的 why）', () => {
  // Commands gated only through ext gate() are hidden whenever they are
  // unavailable, and the number-key tabs 2…9 are hidden from the palette.
  const missing = [];
  for (const [id, { body }] of registrations()) {
    if (!/\benabled:/.test(body) || /^focusTab[2-9]$/.test(id)) continue;
    if (!WHY[id] && !/\bwhy:/.test(body)) missing.push(id);
  }
  assert.deepEqual(missing, [], `这些命令不可用时只会显示兜底文案：${missing.join('、')}`);
  assert.equal(whyText('no-such-command'), '现在用不了这条命令');
  assert.equal(whyText('taskAddRepo'), '先在侧栏选中一个任务');
  assert.equal(whyText('taskAddRepo', { why: () => '自己的原因' }), '自己的原因', '命令自己的 why 优先');
});

test('> 模式按关键词也能找到命令，标题命中排在关键词命中前面', () => {
  const token = matchEntry('token', '用量统计…', KEYWORDS.usageStats);
  assert.ok(token, '「token」找到用量统计');
  assert.equal(token.via, 'token');
  assert.ok(matchEntry('日报', '每日回顾…', KEYWORDS.dailyDigest), '「日报」找到每日回顾');
  assert.ok(matchEntry('leader', '新建团队 Leader…', KEYWORDS.newLeader).score > 100, '标题命中');
  assert.ok(matchEntry('设置', '设置…', KEYWORDS.settingsPanel).score > matchEntry('设置', '用量统计…', '设置 token').score, '标题命中排在关键词命中之前');
  // A keyword must contain the whole query: no scattered letters.
  assert.equal(matchEntry('tkn', '用量统计…', 'token'), null);
  assert.equal(matchEntry('通知', '用量统计…', KEYWORDS.usageStats), null);
  // A module's keywords may also be a list (presentation.js): each entry is a word.
  assert.equal(matchEntry('共享', '开始或结束演示', ['演示', '共享屏幕', '会议'])?.via, '共享屏幕');
});

// FT53-02: an English-IME user finds a Chinese command by its id's words
// (splitTerminal → split terminal) or by pinyin, initials or full.
test('> 模式按命令 id 的英文词和拼音找到中文命令', () => {
  assert.equal(idWords('splitTerminal'), 'split terminal');
  assert.equal(idWords('focusTab1'), 'focus tab 1');
  assert.ok(matchEntry('split', '向右拆分终端', '', 'splitTerminal'), 'split → 向右拆分终端');
  assert.ok(matchEntry('terminal', '新建终端', '', 'newTerminal'));
  assert.deepEqual(pinyinKeys('新建 Agent…'), { initials: 'xjagent', full: 'xinjianagent' });
  assert.deepEqual(pinyinKeys('重新打开关闭的终端').initials, 'cxdkgbdzd', '多音字按命令里的读法');
  for (const [q, title] of [['xjzd', '新建终端'], ['zhongduan', '新建终端'], ['cxdk', '重新打开关闭的终端'], ['xjagent', '新建 Agent…']]) {
    const m = matchEntry(q, title, '', '');
    assert.ok(m && m.score < 100, `${q} → ${title}，排在标题命中之后`);
  }
  assert.ok(matchEntry('zdhj', '终端行距', '', '') && matchEntry('zxfh', '运行复核', '', '') === null && matchEntry('yxfh', '运行复核', '', ''), '多音字两种读法都认（行距 háng、运行 xíng）');
  assert.equal(matchEntry('xz', '新建终端', '', ''), null, '首字母要连续命中，不做散配');
  assert.equal(matchEntry('新z', '新建终端', '', ''), null, '中文查询不走拼音');
});

test('新常用字标题无需重新生成即可按首字母和全拼匹配', () => {
  for (const [title, initials, full] of [
    ['部署日志', 'bsrz', 'bushurizhi'],
    ['回滚', 'hg', 'huigun'],
    ['堡垒', 'bl', 'baolei'],
  ]) {
    assert.deepEqual(pinyinKeys(title), { initials, full }, `「${title}」的每个字都有读音`);
    for (const q of [initials, full]) assert.ok(matchEntry(q, title, ''), `${q} → ${title}`);
  }
});

// FT53-02 ②: the pinyin table is generated (web/dev/gen-pinyin.mjs); a title
// with a character it lacks must fail here instead of silently not matching.
test('拼音表覆盖所有命令标题和设置项名称里的汉字', () => {
  const titles = [];
  for (const { body } of registrations().values()) {
    const m = body.match(/^\((['`])[\w${}]+\1\s*,\s*(?:\{[^]*?\btitle:\s*)?'([^']+)'/);
    if (m) titles.push(m[2]);
  }
  const settings = fs.readFileSync(path.join(REPO, 'web/js/settings.js'), 'utf8');
  for (const m of settings.matchAll(/\{ cat: '[\w-]+', sel: '[^']*', label: '([^']+)'/g)) titles.push(m[1]);
  assert.ok(titles.length > 100, `读到的标题太少（${titles.length}），扫描规则失效`);
  const missing = new Set();
  for (const t of titles) for (const ch of t) if (/\p{Script=Han}/u.test(ch) && !PINYIN[ch]) missing.add(ch);
  assert.deepEqual([...missing], [], `拼音表缺这些字，运行 node web/dev/gen-pinyin.mjs：${[...missing].join('')}`);
});

test('PINYIN 惰性代理保留全部 3756 条目与多音字并隔离原型/Symbol 键', () => {
  assert.equal(Object.keys(PINYIN).length, 3756);
  assert.equal('一' in PINYIN, true);
  assert.equal(Object.hasOwn(PINYIN, '一'), true);
  assert.equal(PINYIN['一'], 'yi');
  const spread = { ...PINYIN };
  assert.equal(Object.keys(spread).length, 3756);
  assert.equal(spread['一'], 'yi');
  assert.equal(PINYIN['重'], 'chong|zhong');
  assert.equal(PINYIN['行'], 'xing|hang');
  assert.equal(PINYIN['长'], 'chang|zhang');
  assert.equal(PINYIN['调'], 'diao|tiao');
  assert.equal(PINYIN['还'], 'hai|huan');
  assert.equal(PINYIN['toString'], undefined);
  assert.equal('toString' in PINYIN, false);
  assert.equal(PINYIN['__proto__'], undefined);
  assert.equal(PINYIN['a'], undefined);
  assert.equal(PINYIN[Symbol.toStringTag], undefined);
  assert.equal(Symbol.toStringTag in PINYIN, false);
  assert.equal(Object.getOwnPropertyDescriptor(PINYIN, '一')?.writable, true);
});


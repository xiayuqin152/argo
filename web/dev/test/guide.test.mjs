// node --test web/dev/test/ — the built-in 使用说明 (FT8-05) only names
// things that exist: every command id and shortcut it shows is in the page
// command table, every Mac menu item is in Commands.swift, every quoted UI
// label is a string in the sources, and no shortcut or 「远程」 (U160) is
// written out by hand. The last test is the repository's U160 terminology
// guard: shipped copy says 「远程」/「本地」, never 开发机/本机/远程主机.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { pageRegistrations } from './support/page-commands.mjs';
import { scan, unusedAllowances, ALLOWED, goSpans, swiftSpans, jsSpans, filesUnder as sourcesUnder } from './support/brand-scan.mjs';
import { SECTIONS, FIGURE, tokens } from '../../js/guide-content.js';

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../../..');
const read = (rel) => fs.readFileSync(path.join(REPO, rel), 'utf8');

// Every text of the page, with where it came from.
const texts = [
  ...FIGURE.map((t) => ['figure', t]),
  ...SECTIONS.flatMap((s) => [
    [s.id + '.title', s.title],
    ...(s.terms || []).flatMap(([term, t]) => [[s.id + '.term', term], [`${s.id}.${term}`, t]]),
    ...(s.items || []).map((t, i) => [`${s.id}.items[${i}]`, t]),
    ...(s.otherPlatforms ? [[s.id + '.otherPlatforms', s.otherPlatforms]] : []),
  ]),
];
const all = texts.flatMap(([where, t]) => tokens(t).map((tok) => ({ where, ...tok })));

test('tokens: keys, commands, menus and code; anything else stays text', () => {
  const cases = [
    ['纯文本', [{ text: '纯文本' }]],
    ['按 {key:newTerminal} 新建', [{ text: '按 ' }, { key: 'newTerminal' }, { text: ' 新建' }]],
    ['{cmd:overview}{key:overview}', [{ cmd: 'overview' }, { key: 'overview' }]],
    ['菜单{menu:Argo › 体检…}', [{ text: '菜单' }, { menu: ['Argo', '体检…'] }]],
    ['运行 `argo doctor`', [{ text: '运行 ' }, { code: 'argo doctor' }]],
    ['{foo:x} 与 {key:x', [{ text: '{foo:x} 与 {key:x' }]],
  ];
  for (const [input, want] of cases) assert.deepEqual(tokens(input), want, input);
});

test('every command and shortcut the guide shows is in the command table', () => {
  const regs = pageRegistrations();
  const ids = new Set(regs.map((r) => r.id));
  const keyed = new Set(regs.filter((r) => r.specs.length).map((r) => r.id));
  assert.ok(ids.has('userGuide'), 'the guide has its own command (palette, Mac help menu)');
  const named = all.filter((t) => t.cmd || t.key).map((t) => [t.where, t.cmd || t.key]);
  const shortcuts = [
    ...all.filter((t) => t.key).map((t) => [t.where, t.key]),
    ...SECTIONS.flatMap((s) => (s.keys || []).map((id) => [s.id + '.keys', id])),
  ];
  assert.ok(shortcuts.length >= 10, 'the shortcut list is there');
  assert.deepEqual([...named, ...shortcuts].filter(([, id]) => !ids.has(id)), [], 'unknown command ids');
  assert.deepEqual(shortcuts.filter(([, id]) => !keyed.has(id)), [], 'commands shown as a shortcut but without one');
});

test('every Mac menu item the guide names is in that menu', () => {
  const swift = read('mac/Sources/Loom/Commands.swift');
  const menus = all.filter((t) => t.menu);
  assert.ok(menus.length, 'the guide points at 体检');
  for (const { where, menu: [title, item] } of menus) {
    const v = swift.match(new RegExp(`let (\\w+) = NSMenu\\(title: "${title}"\\)`))?.[1];
    assert.ok(v, `${where}: menu 「${title}」`);
    assert.ok(swift.includes(`${v}.addItem(withTitle: "${item}"`), `${where}: 「${title} › ${item}」`);
  }
});

// Each 「label」 the guide quotes, and the file that shows it to the user.
const LABEL_FILES = {
  '项目目录…': 'web/js/sidebar.js',
  '选择工作目录…': 'web/js/sidebar.js',
  '恢复': 'web/js/session-view.js',
  '分叉': 'web/js/session-view.js',
  '体检': 'mac/Sources/Loom/Commands.swift',
  '需留意': 'mac/Sources/LoomKit/Doctor.swift',
  '错误': 'mac/Sources/LoomKit/Doctor.swift',
  '复制报告': 'mac/Sources/Loom/DoctorView.swift',
  '完全自主': 'web/js/autonomy.js',
};

test('quoted UI labels exist where the user sees them; no hand-written shortcut and no 远程', () => {
  const plain = all.filter((t) => t.text !== undefined);
  const quoted = new Set();
  for (const { where, text } of plain) {
    for (const [, label] of text.matchAll(/「([^」]+)」/g)) {
      quoted.add(label);
      const file = LABEL_FILES[label];
      assert.ok(file, `${where}: say which file shows 「${label}」`);
      const lit = label.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
      assert.match(read(file), new RegExp(`['"\`(]${lit}…?['"\`)]`), `${where}: 「${label}」 is not a string in ${file}`);
    }
    assert.doesNotMatch(text, /[⌘⌃⌥⇧]|\b(?:Mod|Cmd|Ctrl|Alt|Shift|Option)\+[A-Za-z0-9`,.[\]\\/=-]/, `${where}: write shortcuts as {key:id}`);
  }
  assert.deepEqual(Object.keys(LABEL_FILES).filter((l) => !quoted.has(l)), [], 'labels the guide no longer quotes');
  for (const [where, t] of texts) assert.doesNotMatch(t, /远程主机|开发机/, `${where}: U160 says 「远程」`);
});

// ---- U160 terminology guard ------------------------------------------------
// The copy users see says 「远程」/「本地」. Go literals are read with a small
// lexer so comments and identifiers never trip the guard; the shipped Swift,
// plist and web sources are read whole, since a Chinese term there is copy.
const BANNED = ['开发机', '本机', '远程主机'];

function filesUnder(rel, exts, { skipTest = false, out = [] } = {}) {
  const abs = path.join(REPO, rel);
  if (!fs.existsSync(abs)) return out;
  for (const d of fs.readdirSync(abs, { withFileTypes: true })) {
    const child = path.join(rel, d.name);
    if (d.isDirectory()) {
      if (!['node_modules', 'testdata', 'vendor', '.git'].includes(d.name)) filesUnder(child, exts, { skipTest, out });
    } else if (exts.includes(path.extname(d.name)) && !(skipTest && d.name.endsWith('_test.go'))) {
      out.push(child);
    }
  }
  return out;
}

// String literal contents of a Go file: // and /* */ comments, identifiers
// and rune literals are skipped, so only strings the program can show count.
function goStrings(src) {
  const out = [];
  for (let i = 0; i < src.length; i++) {
    const c = src[i];
    if (c === '/' && src[i + 1] === '/') { const n = src.indexOf('\n', i + 2); if (n < 0) break; i = n; continue; }
    if (c === '/' && src[i + 1] === '*') { const e = src.indexOf('*/', i + 2); i = e < 0 ? src.length : e + 1; continue; }
    if (c === '"' || c === '`') {
      let j = i + 1;
      for (; j < src.length; j++) {
        if (c === '"' && src[j] === '\\') { j++; continue; }
        if (src[j] === c) break;
      }
      out.push(src.slice(i + 1, j));
      i = j;
      continue;
    }
    if (c === "'") {
      let j = i + 1;
      for (; j < src.length; j++) { if (src[j] === '\\') { j++; continue; } if (src[j] === "'") break; }
      i = j;
    }
  }
  return out;
}

test('terminology: shipped copy says 「远程」/「本地」, never 开发机/本机/远程主机', () => {
  const bad = [];
  for (const file of [...filesUnder('internal', ['.go'], { skipTest: true }), ...filesUnder('cmd', ['.go'], { skipTest: true })]) {
    for (const s of goStrings(read(file))) {
      for (const term of BANNED) if (s.includes(term)) bad.push(`${file}: 「${term}」 in ${JSON.stringify(s.slice(0, 120))}`);
    }
  }
  const ui = [
    'mac/Resources/Info.plist',
    ...filesUnder('mac/Sources', ['.swift']),
    ...filesUnder('web/js', ['.js']),
    ...filesUnder('web/css', ['.css']),
    ...filesUnder('skills', ['.md']),
    'web/index.html',
  ];
  for (const file of ui) {
    const src = read(file);
    for (const term of BANNED) if (src.includes(term)) bad.push(`${file}: contains 「${term}」`);
  }
  assert.deepEqual(bad, [], 'user-visible copy uses 「远程」/「本地」 (U160)');
});

// ---- the daemon is argo, the product is Argo ---------------------------------
// What a user can read says argo / Argo, never loomd / Loom. The scan lives in
// support/brand-scan.mjs (run it by hand after merging integ to list what a
// merge brought back); the names that have to stay, each with its reason, are
// its ALLOWED list.
test('brand: no shipped copy says loomd or Loom outside the allowed places', () => {
  const found = scan();
  assert.deepEqual(found.map((f) => `${f.file}:${f.line}: ${f.word} …${f.context}…`), [],
    'user-visible copy says argo / Argo. A name that has to stay is added to ALLOWED in support/brand-scan.mjs, with its reason.');
});

test('brand: every allowance is still needed and says why', () => {
  const used = new Set();
  scan(used);
  assert.deepEqual(unusedAllowances(used).map((e) => `${e.files} ${e.re}`), [], 'allowances that allow nothing are removed');
  for (const e of ALLOWED) assert.ok(typeof e.why === 'string' && e.why.length > 30, `allowance ${e.re} has no reason`);
});

test('brand: the scan reads string literals, not comments or identifiers', () => {
  const lits = (spans, src) => spans(src).map(([a, b]) => src.slice(a, b));
  assert.deepEqual(lits(goSpans, 'x := "loomd a" // loomd\nvar loomd = 1\n/* loomd */ y := `raw loomd`\nr := \'"\'\nz := "b"'), ['loomd a', 'raw loomd', 'b']);
  assert.deepEqual(lits(swiftSpans, 'let a = "hi \\(n + "loomd") end" // loomd\nlet loomd = 1\nlet r = #"raw \\#(x) loomd"#'), ['hi ', 'loomd', ' end', 'raw ', ' loomd']);
  assert.deepEqual(lits(jsSpans, "const a = 'loomd', b = `t ${ x + \"loomd\" } u`; // loomd\nconst loomd = /loomd\\//.test(a); /* loomd */"), ['loomd', 't ', 'loomd', ' u']);
});

// The old pairing prefix is read in exactly two places (the parsers); the Go
// and Swift tests that cover it live next to them.
test('brand: loom1: is only read by the two pairing parsers', () => {
  const holders = [];
  for (const dir of ['internal', 'cmd', 'tools', 'mac/Sources', 'web/js']) {
    for (const file of sourcesUnder(dir, ['.go', '.swift', '.js'])) if (read(file).includes('loom1:')) holders.push(file);
  }
  assert.deepEqual(holders.sort(), ['internal/gateway/pairing.go', 'mac/Sources/LoomKit/PairingCode.swift']);
});

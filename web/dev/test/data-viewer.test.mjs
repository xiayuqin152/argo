// node --test web/dev/test/ — read-only data viewer (FT41-02/03), the pure
// part: JSON out of a terminal selection, jq paths (checked against the real
// jq binary), key search, log levels and the line filter.
import test from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import {
  MAX_PARSE_BYTES, utf8Bytes, parseJSON, extractJSON, jqPath, parsePath, segsOf, routeOf, childAt, childCount,
  toJSONText, valueText, findKeys, logLevel, splitLines, filterLines, filterNote, firstJSON, looksJSON, innerJSON, pathText, parseRecords,
} from '../../js/data-viewer-model.js';

const plain = (n) => JSON.parse(toJSONText(n)); // for comparing shapes (not for big numbers)
const API = '{"code":0,"data":{"ads":[{"style_id":7301234567890123456,"title":"春季 sale"}]}}';

test('extractJSON: selections around and inside the JSON', () => {
  // A 100-column Claude-style rendering: 「⏺」 line, two-space indent, the
  // minified line hard-wrapped mid-string and mid-number.
  const wrapped = '⏺ 接口返回：\n  ' + API.match(/.{1,38}/g).join('\n  ') + '\n\n> ';
  const cases = [
    ['bare', API, false],
    ['shell prompt and trailing prompt', `$ curl -s localhost:8080/ads\n${API}\n$ `, true],
    ['TUI indent + hard wrap', wrapped, true],
    ['pretty, CRLF', JSON.stringify(JSON.parse(API.replace(/\d{19}/, '1')), null, 2).replace(/\n/g, '\r\n'), false],
    ['log prefix with brackets', `[INFO] 2026-11-06 resp=${API}`, true],
  ];
  for (const [name, text, trimmed] of cases) {
    const r = extractJSON(text);
    assert.ok(r.ok, name);
    assert.equal(r.trimmed, trimmed, name);
    assert.deepEqual(Object.keys(plain(r.root)), ['code', 'data'], name);
  }
  // The longest value wins over a short array before it.
  assert.deepEqual(plain(extractJSON('[1] done: {"a":[1,2]}').root), { a: [1, 2] });
  for (const bad of ['no json here', '{"a": 1', '{"a": tru}', '']) assert.deepEqual(extractJSON(bad), { ok: false, reason: 'invalid' }, bad);
});

// BG59-01: a newline inside a string is a TUI wrap. The widest line is the
// wrap width: a shorter line ended at a space the TUI dropped (put it back),
// a full one broke mid-word (join as is). Indentation is the first line's;
// spaces beyond it are content. Joined strings are marked.
test('extractJSON: strings joined across TUI wraps keep their spaces', () => {
  const cases = [
    // width 24, indent 2: dropped space (msg), mid-number (id), mid-word (s), CJK break with room left (cn)
    [['⏺ resp:', '  {"msg":"hello wide', '  world","id":123456789', '  0123,"s":"abcdefghijkl', '  mnop","cn":"春季', '  广告 sale","w":"ab春', '  季"}'],
      { msg: 'hello wide world', id: '1234567890123', s: 'abcdefghijklmnop', cn: '春季广告 sale', w: 'ab春季' }, ['msg', 's', 'cn', 'w']],
    // a space kept at the line end (Claude) or after the indent: no second space;
    // spaces beyond the first line's indent are content
    [['  {"a":"x ', '  y","b":"p', '   q","c":"m', '    n","pad":"0123456789"}'], { a: 'x y', b: 'p q', c: 'm  n', pad: '0123456789' }, ['a', 'b', 'c']],
    // Codex-style breaks after URL punctuation with room left: no space
    [['  {"u":"https://e.com/a?', '  x=1&y=-', '  2&z=/', '  q","pad":"0123456789abcdefghijk"}'], { u: 'https://e.com/a?x=1&y=-2&z=/q', pad: '0123456789abcdefghijk' }, ['u']],
    // a break inside an escape never gets a space
    [['  {"e":"caf\\u00', '  e9 x","n":"a\\', '  nb","pad":"0123456789abcdef"}'], { e: 'café x', n: 'a\nb', pad: '0123456789abcdef' }, ['e', 'n']],
    // no wrap inside strings: nothing marked
    [['{"a": "x y",', '  "b": 1}'], { a: 'x y', b: '1' }, []],
  ];
  for (const [lines, want, joined] of cases) {
    const r = extractJSON(lines.join('\n'));
    assert.ok(r.ok, lines[0]);
    const got = Object.fromEntries(r.root.entries.map(([k, n]) => [k, n.type === 'number' ? n.raw : n.value]));
    assert.deepEqual(got, want, lines[0]);
    assert.deepEqual(r.root.entries.filter(([, n]) => n.joined).map(([k]) => k), joined, lines[0]);
    assert.equal(r.joined, joined.length, lines[0]);
  }
});

test('numbers keep their digits, duplicate keys stay, nesting is bounded', () => {
  const r = extractJSON(API);
  const id = childAt(childAt(childAt(childAt(r.root, 1), 0), 0), 0);
  assert.equal(valueText(id), '7301234567890123456');
  assert.match(toJSONText(r.root), /"style_id": 7301234567890123456/);
  assert.equal(extractJSON('{"a":1,"a":2}').root.entries.length, 2);
  assert.equal(extractJSON('['.repeat(600) + ']'.repeat(600)).ok, false);
  assert.equal(extractJSON('['.repeat(100) + ']'.repeat(100)).ok, true);
});

test('size limit is 2 MB of UTF-8, before any parsing', () => {
  assert.equal(MAX_PARSE_BYTES, 2 * 1024 * 1024);
  const cjk = '"' + '值'.repeat(Math.floor(MAX_PARSE_BYTES / 3) - 1) + '"'; // 3 bytes each
  assert.ok(utf8Bytes(cjk) <= MAX_PARSE_BYTES);
  assert.equal(parseJSON(cjk).ok, true);
  assert.deepEqual(extractJSON('[' + cjk + ',"值"]'), { ok: false, reason: 'too-big' });
  assert.deepEqual(parseJSON(' '.repeat(MAX_PARSE_BYTES + 1)), { ok: false, reason: 'too-big' });
  // A surrogate pair is 4 bytes; a pair cut at a chunk edge counts as 3.
  assert.equal(utf8Bytes('a😀'), 5);
  assert.equal(utf8Bytes('a\ud83d'), 4);
});

test('parseJSON takes the whole text only', () => {
  assert.equal(parseJSON(' \n{"a":[true,false,null,-1.5e3,"x\\n"]}\n').ok, true);
  assert.deepEqual(parseJSON('{"a":1} trailing'), { ok: false, reason: 'invalid' });
  assert.deepEqual(parseJSON('"raw\nnewline"'), { ok: false, reason: 'invalid' });
});

const DOC = { data: { ads: [{ style_id: 5, 'a-b': 1, 'k*?[': 2, 中文: 3, end: 4 }] }, '': { x: 1 } };
const routes = (n, at = []) => (n.type === 'object' ? n.entries.flatMap(([, c], i) => [[...at, i], ...routes(c, [...at, i])])
  : n.type === 'array' ? n.items.flatMap((c, i) => [[...at, i], ...routes(c, [...at, i])]) : []);

test('jqPath: jq notation, and real jq finds every node by it', { skip: !hasJq() && 'jq is not installed' }, () => {
  const root = parseJSON(JSON.stringify(DOC)).root;
  assert.equal(jqPath([]), '.');
  assert.equal(jqPath(['data', 'ads', 0, 'style_id']), '.data.ads[0].style_id');
  assert.equal(jqPath([0, 'a-b']), '.[0]["a-b"]');
  assert.equal(jqPath(['end']), '.["end"]');
  const all = routes(root);
  assert.equal(all.length, 10);
  for (const route of all) {
    const p = jqPath(segsOf(root, route));
    const got = execFileSync('jq', ['-c', p], { input: JSON.stringify(DOC) }).toString().trim();
    let n = root;
    for (const i of route) n = childAt(n, i);
    assert.equal(got, JSON.stringify(plain(n)), p);
    assert.deepEqual(routeOf(root, parsePath(p)), route, 'round trip ' + p);
  }
});

// FT114-01: a string holding JSON opens only when asked; paths go through fromjson.
test('string JSON: candidate cheaply, parsed on demand, searched and addressed via fromjson', { skip: !hasJq() && 'jq is not installed' }, () => {
  const doc = JSON.stringify({ key: 'ad_style', value: JSON.stringify({ style: { skip_time: 5, extra: JSON.stringify({ 'it\'s': [1, 2] }) } }), note: '{not json', brace: '{x}' });
  const root = extractJSON(doc).root, value = childAt(root, 1);
  assert.deepEqual([value, childAt(root, 2), childAt(root, 3), childAt(root, 0)].map(looksJSON), [true, false, true, false]);
  assert.equal(childCount(value), 0, 'nothing parsed at open');
  assert.deepEqual(findKeys(root, 'skip_time').routes, [], 'search does not enter an unopened string');
  assert.equal(innerJSON(childAt(root, 3)), null, 'looks like JSON but is not');
  assert.equal(innerJSON(value).type, 'object');
  assert.deepEqual(findKeys(root, 'skip_time').routes, [[1, 0, 0]]);
  const extra = childAt(childAt(innerJSON(value), 0), 1);
  innerJSON(extra);
  for (const [route, want] of [[[1, 0, 0], '5'], [[1, 0, 1, 0, 1], '2'], [[1], JSON.stringify(JSON.parse(doc).value)]]) {
    const { copy } = pathText(root, route);
    assert.equal(execFileSync('jq', ['-c', copy], { input: doc }).toString().trim(), want, copy);
    assert.deepEqual(routeOf(root, parsePath(copy)), route, 'round trip ' + copy);
  }
  assert.equal(pathText(root, [1, 0, 1, 0]).copy, '.value | fromjson | .style.extra | fromjson | .["it\'s"]');
  assert.equal(pathText(root, [1, 0]).copy, '.value | fromjson | .style');
  // A path query opens the strings on its way.
  const fresh = extractJSON(doc).root;
  assert.deepEqual(findKeys(fresh, '.value | fromjson | .style.skip_time').routes, [[1, 0, 0]]);
  // Over the size bound a string is not offered.
  assert.equal(looksJSON({ type: 'string', value: '[' + ' '.repeat(MAX_PARSE_BYTES) + ']' }), false);
});

// FT114-02: one JSON object/array per line is a list of records.
test('JSONL: selections and files become records; paths are jq -s', { skip: !hasJq() && 'jq is not installed' }, () => {
  const recs = ['{"id":1,"it\'s":"a"}', '{"id":2,"data":{"x":[7]}}', '[3]'];
  const r = extractJSON(['$ argo task status --json', ...recs.map((l) => '  ' + l), '$ '].join('\n'));
  assert.ok(r.ok && r.trimmed && r.root.records, 'records');
  assert.equal(r.root.items.length, 3);
  for (const [route, show, want] of [[[1, 1, 0, 0], '第 2 条 .data.x[0]', '7'], [[0, 1], '第 1 条 .["it\'s"]', '"a"'], [[2], '第 3 条', '[3]']]) {
    const t = pathText(r.root, route);
    assert.equal(t.show, show);
    assert.equal(execFileSync('bash', ['-c', `printf '%s\\n' "$@" | ${t.copy} -c`, 'sh', ...recs]).toString().trim(), want, t.copy);
  }
  // Not records: one line, a pretty object, scalars per line, a non-JSON line between records.
  for (const text of [recs[0], '{\n  "a": 1\n}', '1\n2\n3', `${recs[0]}\nnot json\n${recs[1]}`]) assert.ok(!extractJSON(text).root?.records, text);
  // Files: a bad line stays as it is, a tail addresses records from the end.
  const f = parseRecords([recs[0], '{"id": oops', '', recs[1]], { partial: true });
  assert.deepEqual(f.root.items.map((n) => n.type), ['object', 'bad', 'object']);
  assert.equal(f.bad, 1);
  assert.equal(valueText(f.root.items[1]), '{"id": oops');
  assert.equal(pathText(f.root, [2, 0]).copy, "jq -s '.[-1].id'");
  assert.equal(parseRecords(['x', 'y'], {}).root.items.length, 2, 'all bad still lists the lines');
});

// BG166-01: CLI tool output puts a mark before the first line (Claude 「⎿ 」,
// Codex 「└ 」) and may wrap or cut a record. Every record keeps its place,
// so record N and the copied jq -s path are the file's line N.
test('JSONL in CLI tool output: marks stripped, wrapped records joined, cut ones kept as incomplete', { skip: !hasJq() && 'jq is not installed' }, () => {
  const file = ['{"id":1,"ok":true}', '{"id":2,"ok":false}', '{"id":3,"ok":true}'];
  const cases = [
    // bughunt_loop166's sample (Claude tool output)
    ['● Bash(cat out.jsonl)\n  ⎿  {"id":1,"ok":true}\n     {"id":2,"ok":false}\n     {"id":3,"ok":true}\n', []],
    // Codex 0.163 (measured): the long first record cut with 「…」, a hidden-lines note after
    ['• Ran cat out.jsonl\n  └ {"id":1,"ok":true,"msg":"first record is long enough to wr…\n    {"id":2,"ok":false}\n    {"id":3,"ok":true}\n    + 1 line (^t to expand)', [1]],
    // a wrapped first record (space kept at the line end) is joined back
    ['  ⎿  {"id":1,"ok":true,"msg":"alpha beta \n     gamma"}\n     {"id":2,"ok":false}\n     {"id":3,"ok":true}', []],
    // Claude 2.1.289 expanded transcript (measured): NBSP after 「⎿」, each record pretty-printed
    ['  ⎿  {\n      "id": 1,\n      "ok": true\n    }\n    {\n      "id": 2,\n      "ok": false\n    }\n    {\n      "id": 3,\n      "ok": true\n    }', []],
  ];
  for (const [text, cut] of cases) {
    const r = extractJSON(text);
    assert.ok(r.ok && r.root.records, text);
    assert.equal(r.root.items.length, 3, text);
    assert.deepEqual(r.incomplete, cut, text);
    for (const i of [0, 1, 2]) {
      const n = r.root.items[i];
      if (cut.includes(i + 1)) { assert.ok(n.type === 'bad' && n.incomplete, text); continue; }
      const t = pathText(r.root, [i, 0]);
      assert.equal(t.show, `第 ${i + 1} 条 .id`);
      assert.equal(execFileSync('bash', ['-c', `printf '%s\\n' "$@" | ${t.copy}`, 'sh', ...file]).toString().trim(), valueText(childAt(n, 0)), t.copy);
    }
  }
  assert.equal(childAt(extractJSON(cases[2][0]).root.items[0], 2).value, 'alpha beta gamma');
  // A cut record between complete ones, or log lines in brackets, are not records.
  for (const text of [`${file[0]}\n{"id": oo\n${file[2]}`, '[INFO] a\n[WARN] b\n[INFO] c', '[INFO] a\n[WARN] b']) assert.ok(!extractJSON(text).root?.records, text);
});

test('parsePath / routeOf: what a user types, duplicate key resolves like jq', () => {
  assert.deepEqual(parsePath('.data."a-b"[2]'), ['data', 'a-b', 2]);
  for (const bad of ['data.x', '.a..b', '.[x]', '']) assert.equal(parsePath(bad), null, bad);
  const dup = parseJSON('{"a":1,"a":{"b":2}}').root;
  assert.deepEqual(routeOf(dup, ['a', 'b']), [1, 0]);
  assert.equal(routeOf(dup, ['a', 'c']), null);
});

test('findKeys: case-insensitive key matches in document order, a limit, jq paths', () => {
  const root = parseJSON('{"Style":1,"ads":[{"style_id":2,"x":{"style":3}},{"style_id":4}],"zstyle":5}').root;
  assert.deepEqual(findKeys(root, 'STYLE').routes, [[0], [1, 0, 0], [1, 0, 1, 0], [1, 1, 0], [2]]);
  assert.deepEqual(findKeys(root, 'style', 2), { routes: [[0], [1, 0, 0]], more: true });
  assert.deepEqual(findKeys(root, '.ads[1].style_id').routes, [[1, 1, 0]]);
  assert.deepEqual(findKeys(root, '.ads[9]').routes, []);
  assert.deepEqual(findKeys(root, '  ').routes, []);
});

test('copy texts: a string without quotes, containers as pretty JSON', () => {
  const r = parseJSON('{"s":"a\\"b","o":{"n":[1,{}]},"e":[]}').root;
  assert.equal(valueText(childAt(r, 0)), 'a"b');
  assert.equal(valueText(childAt(r, 1)), '{\n  "n": [\n    1,\n    {}\n  ]\n}');
  assert.equal(valueText(childAt(r, 2)), '[]');
});

test('logLevel: common log shapes, most severe word wins', () => {
  const cases = [
    ['Error 2026-11-06 12:00:00,123 v1(7) ads.go:12 timeout', 'error'],
    ['812:Warn 2026-11-06 12:00:01 retry', 'warn'],
    ['2026-11-06T12:00:01Z INFO started', 'info'],
    ['[2026-11-06 12:00:01] Debug cache hit', 'debug'],
    ['ts=1 level=error msg=boom', 'error'],
    ['{"level":"warning","msg":"slow"}', 'warn'],
    ['E1106 12:00:01.000 1 main.go:9] failed', 'error'],
    ['W1106 12:00:01.000 1 main.go:9] slow', 'warn'],
    ['[warn] disk', 'warn'],
    ['INFO retrying after ERROR', 'error'],
    ['FATAL: out of memory', 'error'],
    ['no error here, error_count=0, ERROR_CODE=3', ''],
    ['the Error line is not at the start', ''],
    ['', ''],
  ];
  for (const [line, want] of cases) assert.equal(logLevel(line), want, line);
});

test('filterLines: substring (any case) and the ERROR / WARN switches combine', () => {
  const lines = splitLines('INFO a style_id=1\r\nERROR b\nWARN c STYLE_ID\nplain');
  assert.deepEqual(lines, ['INFO a style_id=1', 'ERROR b', 'WARN c STYLE_ID', 'plain']);
  const levels = lines.map(logLevel);
  assert.deepEqual(filterLines(lines, levels), [0, 1, 2, 3]);
  assert.deepEqual(filterLines(lines, levels, { query: 'Style_Id' }), [0, 2]);
  assert.deepEqual(filterLines(lines, levels, { error: true }), [1]);
  assert.deepEqual(filterLines(lines, levels, { error: true, warn: true }), [1, 2]);
  assert.deepEqual(filterLines(lines, levels, { warn: true, query: 'style' }), [2]);
});

// FT145-02: what a copy / send of the shown lines says about the filter.
test('filterNote: names the switches and the substring, nothing when unfiltered', () => {
  for (const [f, want] of [
    [{}, ''],
    [{ error: true }, '共 3000 行，已按 ERROR 过滤出 14 行'],
    [{ error: true, warn: true }, '共 3000 行，已按 ERROR / WARN 过滤出 14 行'],
    [{ query: ' timeout ' }, '共 3000 行，已按「timeout」过滤出 14 行'],
    [{ warn: true, query: 'ads.go' }, '共 3000 行，已按 WARN 与「ads.go」过滤出 14 行'],
  ]) assert.equal(filterNote(3000, 14, f), want, JSON.stringify(f));
});

// FT143-01: a log line's JSON is its first object or array that parses (not the longest).
test('firstJSON: the first {…}/[…] in a line, or null', () => {
  const cases = [
    ['resp={"code":0} req={"a":[1,2,3],"b":"long"}', { code: 0 }],
    ['[INFO] 2026-11-06 ads.go:12 {"ads":[{"style":"endcard"}]} done', { ads: [{ style: 'endcard' }] }],
    ['[1/3] retry [7,8]', [7, 8]],
    ['{"a":{"b":1}}', { a: { b: 1 } }],
  ];
  for (const [line, want] of cases) assert.deepEqual(plain(firstJSON(line)), want, line);
  for (const line of ['INFO plain text', 'value=3', '{"a": 1', '']) assert.equal(firstJSON(line), null, line);
});

function hasJq() { try { execFileSync('jq', ['--version']); return true; } catch { return false; } }

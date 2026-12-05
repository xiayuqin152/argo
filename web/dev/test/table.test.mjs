// Read-only table view rules (FT41-01 answer tables, FT3-04 csv/tsv).
import test from 'node:test';
import assert from 'node:assert/strict';
import { tableTSV, numericColumns, sortRows, cellText, parseCSV } from '../../js/table-model.js';

const plain = (t) => ({ head: t.head.map(cellText), rows: t.rows.map((r) => r.map(cellText)), more: t.more });

test('TSV: a tab or line break inside a cell becomes a space', () => {
  assert.equal(tableTSV({ head: [[{ type: 'text', text: 'a\tb\nc' }]], rows: [] }), 'a b c');
});

test('a column is numeric when every filled cell is a number; sorting is per column type', () => {
  const t = parseCSV('名,值,比例\n乙,10,3%\n甲,9.5,—\n丙,"1,200",+12.5%\n丁,,-1%\n');
  assert.deepEqual(numericColumns(t), [false, true, true]);
  const names = (rows) => rows.map((r) => cellText(r[0]));
  assert.deepEqual(names(sortRows(t, 1, 1)), ['甲', '乙', '丙', '丁'], 'numbers ascending, an empty cell last');
  assert.deepEqual(names(sortRows(t, 2, -1)), ['丙', '乙', '丁', '甲'], 'descending; a placeholder counts as empty');
  assert.deepEqual(names(sortRows(t, 0, 1)), ['丙', '丁', '甲', '乙'].sort((a, b) => a.localeCompare(b, 'zh')));
});

test('CSV records: quotes, doubled quotes, line breaks inside quotes, CRLF, ragged rows, TSV', () => {
  assert.deepEqual(plain(parseCSV('a,b,c\r\n"x, y","say ""hi""","多\n行"\r\n1,2\r\n')),
    { head: ['a', 'b', 'c'], rows: [['x, y', 'say "hi"', '多\n行'], ['1', '2', '']], more: false });
  assert.deepEqual(plain(parseCSV('a\tb\n"1\t2"\t3', { sep: '\t' })), { head: ['a', 'b'], rows: [['1\t2', '3']], more: false }, 'a last line without a break counts');
});

test('a head cut from a longer file drops its partial last record, even inside quotes or a character', () => {
  const cut = (text) => plain(parseCSV(text, { complete: false }));
  assert.deepEqual(cut('h1,h2\n1,完整\n2,半'), { head: ['h1', 'h2'], rows: [['1', '完整']], more: true });
  assert.deepEqual(cut('h1,h2\n1,"跨\n行未完'), { head: ['h1', 'h2'], rows: [], more: true });
  assert.deepEqual(cut('h1,h2\n1,ok\n2,�'), { head: ['h1', 'h2'], rows: [['1', 'ok']], more: true }, 'a character split by the byte cut sits in the dropped record');
  assert.deepEqual(plain(parseCSV('h\n1\n2\n3\n', { maxRows: 2 })), { head: ['h'], rows: [['1'], ['2']], more: true });
});

// BG50-02: units are converted before sorting; a column whose units cannot
// be converted to one another sorts as text.
test('a mixed-unit column sorts by converted value, or as text when units do not convert', () => {
  const col = (cells) => parseCSV('v\n' + cells.join('\n') + '\n');
  const sorted = (t) => sortRows(t, 0, 1).map((r) => cellText(r[0]));
  assert.deepEqual(sorted(col(['1.2 s', '850 ms', '2min', '90ms'])), ['90ms', '850 ms', '1.2 s', '2min']);
  assert.deepEqual(sorted(col(['1.5 GB', '900MB', '2 KB'])), ['2 KB', '900MB', '1.5 GB']);
  assert.deepEqual(sorted(col(['3万', '1.2亿', '9000'])), ['9000', '3万', '1.2亿'], '万/亿 multiply a count');
  assert.deepEqual(sorted(col(['90s', '5m'])), ['5m', '90s'], 'a lone m (minutes? million? metres?) converts to nothing: text, not 90 s < 5 min');
  assert.deepEqual(sorted(col(['10%', '850 ms', '2'])), ['10%', '2', '850 ms'].sort((a, b) => a.localeCompare(b, 'zh')), '% and ms do not convert: text');
  assert.deepEqual(sorted(col(['12%', '9%', '100%'])), ['9%', '12%', '100%'], 'one unit: by value');
  assert.deepEqual(numericColumns(col(['10%', '850 ms'])), [true], 'still numbers to the eye: right-aligned');
});

// BG50-02: a cell a spreadsheet would read as a formula is pasted as text.
test('TSV quotes cells that start a formula; plain signed numbers stay numbers', () => {
  const cell = (text) => [{ type: 'text', text }];
  const t = { head: [cell('值')], rows: ['=HYPERLINK("http://x","点")', '@SUM(A1)', '+cmd|x', '-2+3+cmd|x', '-0.5', '+3.2%', '-1,200', '-', '普通'].map((v) => [cell(v)]) };
  assert.deepEqual(tableTSV(t).split('\n').slice(1), ["'=HYPERLINK(\"http://x\",\"点\")", "'@SUM(A1)", "'+cmd|x", "'-2+3+cmd|x", '-0.5', '+3.2%', '-1,200', '-', '普通'], 'a placeholder - is no formula');
});

test('parseCSV handles >100k rows without stack overflow and stops early at maxRows', () => {
  const large = 'id,label\n' + Array.from({ length: 100000 }, (_, i) => `${i},"row_${i}"`).join('\n');
  const parsed = parseCSV(large, { maxRows: 500 });
  assert.equal(parsed.rows.length, 500);
  assert.equal(parsed.more, true);
  assert.deepEqual(parsed.rows[0].map(cellText), ['0', 'row_0']);
  assert.deepEqual(parsed.rows[499].map(cellText), ['499', 'row_499']);
  assert.deepEqual(plain(parseCSV('a\n1\n"', { maxRows: 1 })), { head: ['a'], rows: [['1']], more: false });
  assert.deepEqual(plain(parseCSV('a\n1\n""', { maxRows: 1 })), { head: ['a'], rows: [['1']], more: false });
});

import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { parseRichMarkdown, richSchema, safeDestination } from '../../js/rich-markdown-model.js';
import { EditorState, Fragment, setBlockType, wrapInList, addRowAfter, addColumnAfter, deleteRow, deleteColumn, TextSelection } from '../../vendor/rich-markdown/rich-markdown.mjs';

const repo = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../../..');
const fixtures = [
  '', '\ufeff# BOM\r\n\r\n最后一行没有换行', '# ATX ##\n\nSetext\n======\n\n',
  '* first\n  + nested\n    3) ordered\n    7) next\n* [X] done\n* [ ] todo\n',
  '| left    | right | center |\r\n| :------ | ----: | :----: |\r\n| a\\|b | `x|y` | **bold** |\r\n',
  '~~~~~js\nconst str = "```";\n\n~~~~~\n\n````mermaid\ngraph LR\n A --> B\n````\n',
  '$$\n\\frac{a}{b}\n$$\n\nMath $x^2$ and **__marked__** text.\n',
  '---\ntitle: "Do not touch"\nvalue: [a, b]\n---\n\n<div class="x">\n<script>alert(1)</script>\n</div>\n\n[ref]: ./a.md "title"\n\nA [reference][ref], ![img](./image.png "x"), <span>HTML</span>.\n',
  '+++\ntitle = "toml"\n+++\n\n- paragraph\n\n  wrapped paragraph\n  continuation\n\n> quoted\n> continuation\n',
  '```go no-serialize=1\ncode\n```\n\n    indented code\n\n```open\nnot closed\n',
  '| short | ragged |\n| --- | --- |\n| one |\n',
  '# a\n\nText  \nwith break and &amp; entity, [link](a.md), ~~strike~~ and ``a`b``.\n',
];

function replaceText(model, needle, value) {
  let at, marks;
  model.doc.descendants((n, pos) => { if (at === undefined && n.isText && n.text.includes(needle)) { at = pos + n.text.indexOf(needle); marks = n.marks; } });
  assert.notEqual(at, undefined, `missing rich text: ${needle}`);
  return EditorState.create({ doc: model.doc }).tr.replaceWith(at, at + needle.length, richSchema.text(value, marks)).doc;
}
test('Markdown round trips and local editing', async (t) => {
  await t.test('adversarial syntax is byte-exact, including BOM/CRLF/trailing whitespace', () => {
    for (const source of fixtures) {
      const model = parseRichMarkdown(source);
      assert.equal(model.serialize(), source);
      const copy = richSchema.nodeFromJSON(model.doc.toJSON());
      assert.equal(model.serialize(copy), source, 'a recreated PM document retains provenance');
    }
  });
  await t.test('real docs/*.md parse, serialize, and retain the untouched suffix after a heading edit', () => {
    const files = fs.readdirSync(path.join(repo, 'docs')).filter((n) => n.endsWith('.md'));
    assert.ok(files.length >= 9, 'use real repository documentation');
    for (const file of files) {
      const source = fs.readFileSync(path.join(repo, 'docs', file), 'utf8'), model = parseRichMarkdown(source);
      assert.equal(model.serialize(), source, file);
      let heading;
      model.doc.forEach((n, pos) => { if (!heading && n.type.name === 'heading' && n.content.size) heading = { n, pos }; });
      if (!heading) continue;
      const r = model.records.get(heading.n.attrs.origin), at = heading.pos + heading.n.nodeSize - 1;
      const state = EditorState.create({ doc: model.doc });
      const output = model.serialize(state.tr.insertText(' edited', at).doc);
      assert.equal(output, source.slice(0, r.inlineEnd) + ' edited' + source.slice(r.inlineEnd), file + ' untouched bytes');
      assert.equal(parseRichMarkdown(output).doc.firstChild.type.name, model.doc.firstChild.type.name, file + ' reparses');
    }
  });
  await t.test('nested bullets, original numbering, task case, table alignment and code fences survive a text edit', () => {
    const source = '# Title ##\r\n\r\n* one\r\n  + nested\r\n  + [X] done\r\n* two\r\n\r\n7) seven\r\n9) nine\r\n\r\n| A   | B |\r\n|:----|--:|\r\n| x | y |\r\n\r\n~~~~js\r\nconst n = 1;\r\n~~~~\r\n';
    for (const [from, to] of [['Title', 'Title!'], ['nested', 'nested!'], ['nine', 'nine!'], ['x', 'x!'], ['const n = 1;', 'const n = 2;']]) {
      const model = parseRichMarkdown(source);
      assert.equal(model.serialize(replaceText(model, from, to)), source.replace(from, to), from);
    }
  });
  await t.test('a BOM is outside every editable source range, including fences and HTML', () => {
    const source = '\ufeff---\r\na: 1\r\n---\r\n\r\n# Title\r\n\r\n```mermaid\r\ngraph LR\r\n A --> B\r\n```\r\n\r\n<div>complete</div>\r\n';
    const model = parseRichMarkdown(source);
    assert.deepEqual(model.doc.content.content.map((n) => n.type.name), ['source_block', 'heading', 'code_block', 'source_block']);
    assert.equal(model.doc.lastChild.textContent, '<div>complete</div>');
    assert.equal(model.doc.firstChild.textContent, '---\r\na: 1\r\n---');
    assert.equal(model.serialize(replaceText(model, 'Title', 'Title!')), source.replace('Title', 'Title!'));
    assert.equal(model.serialize(replaceText(model, 'A --> B', 'A --> C')), source.replace('A --> B', 'A --> C'));
  });
  await t.test('document BOM survives empty input, first-block deletion and full replacement', () => {
    const BOM = String.fromCharCode(0xfeff), bomCount = (text) => text.split(BOM).length - 1;
    for (const source of [BOM, BOM + '\r\n\r\n', '\r\n\r\n']) {
      const model = parseRichMarkdown(source), state = EditorState.create({ doc: model.doc });
      assert.equal(model.serialize(), source, 'no-edit bytes');
      const output = model.serialize(state.tr.insertText('x', 1).doc);
      const bom = source.startsWith(BOM) ? BOM : '';
      assert.equal(output, bom + 'x' + source.slice(bom.length), 'first input keeps document affixes');
      assert.equal(bomCount(output), bom ? 1 : 0);
    }
    const first = parseRichMarkdown(BOM + '# Title\r\n\r\nlast');
    let state = EditorState.create({ doc: first.doc });
    const withoutFirst = first.serialize(state.tr.delete(0, state.doc.firstChild.nodeSize).doc);
    assert.equal(withoutFirst, BOM + 'last');
    assert.equal(bomCount(withoutFirst), 1);

    const all = parseRichMarkdown(BOM + '# Title\r\n');
    state = EditorState.create({ doc: all.doc });
    state = state.apply(state.tr.delete(0, state.doc.content.size));
    state = state.apply(state.tr.insertText('new', 1));
    const refilled = all.serialize(state.doc);
    assert.equal(refilled, BOM + 'new\r\n');
    assert.equal(bomCount(refilled), 1);

    const inline = parseRichMarkdown('A' + BOM + 'B\r\n');
    assert.equal(inline.serialize(replaceText(inline, 'B', 'C')), 'A' + BOM + 'C\r\n', 'non-leading U+FEFF stays inline content');
  });
  await t.test('unchanged inline delimiters and link destinations survive edits in the same paragraph', () => {
    const source = 'Hello __bold__ and *em*, [link](<a.md> "title"), trailing word.\n\nKeep this.\n';
    for (const [from, to] of [['word', 'word!'], ['bold', 'bold!'], ['em', 'em!'], ['link', 'link!']]) {
      const model = parseRichMarkdown(source);
      assert.equal(model.serialize(replaceText(model, from, to)), source.replace(from, to), from);
    }
  });
  await t.test('HTML, front matter, references and unsupported container continuations remain source blocks', () => {
    const source = '---\na: 1\n---\n\n<div onclick="evil()">raw</div>\n\nText [x][r].\n\n[r]: /x\n';
    const model = parseRichMarkdown(source);
    assert.deepEqual(model.doc.content.content.map((n) => n.type.name), ['source_block', 'source_block', 'source_block', 'source_block']);
    assert.equal(model.serialize(replaceText(model, 'a: 1', 'a: 2')), source.replace('a: 1', 'a: 2'));
    const wrapped = parseRichMarkdown('- hello\n  continuation\n');
    assert.equal(wrapped.doc.firstChild.type.name, 'source_block');
  });
  await t.test('task toggles preserve markers, spacing and unrelated bytes', () => {
    const source = '+ [X] Done\n+ [ ] Todo\n', model = parseRichMarkdown(source);
    let pos, attrs;
    model.doc.descendants((n, p) => { if (n.type.name === 'list_item' && n.attrs.checked === false) { pos = p; attrs = n.attrs; } });
    const state = EditorState.create({ doc: model.doc });
    assert.equal(model.serialize(state.tr.setNodeMarkup(pos, null, { ...attrs, checked: true }).doc), source.replace('[ ]', '[x]'));
    const simple = parseRichMarkdown('*   item\n'), item = simple.doc.firstChild.firstChild;
    const add = EditorState.create({ doc: simple.doc }).tr.setNodeMarkup(1, null, { ...item.attrs, checked: false }).doc;
    assert.equal(simple.serialize(add), '*   [ ] item\n');
    const remove = state.tr.setNodeMarkup(pos, null, { ...attrs, checked: null }).doc;
    assert.equal(model.serialize(remove), source.replace('[ ] ', ''));
  });
  await t.test('a fence collision grows the edited fence and reparses as one code block', () => {
    const model = parseRichMarkdown('```js\na\n```\n\n# Keep\n');
    const output = model.serialize(replaceText(model, 'a', 'a\n```\nb'));
    assert.match(output, /^````js/);
    const after = parseRichMarkdown(output);
    assert.equal(after.doc.firstChild.textContent, 'a\n```\nb');
    assert.ok(output.endsWith('\n\n# Keep\n'));
  });
  await t.test('editing a code line retains the untouched mixed line endings inside its fence', () => {
    const source = '# CRLF\r\n\r\n~~~~js\nfirst\nsecond\r\nthird\n~~~~\r\n';
    const model = parseRichMarkdown(source);
    assert.equal(model.serialize(replaceText(model, 'second', 'second!')), source.replace('second', 'second!'));
  });
  await t.test('new headings, nested list serialization and editable GFM table commands produce Markdown', () => {
    let model = parseRichMarkdown('Hello\n'), state = EditorState.create({ doc: model.doc });
    setBlockType(richSchema.nodes.heading, { level: 2 })(state, (tr) => { state = state.apply(tr); });
    assert.equal(model.serialize(state.doc), '## Hello\n');
    model = parseRichMarkdown('Hello\n'); state = EditorState.create({ doc: model.doc });
    wrapInList(richSchema.nodes.bullet_list)(state, (tr) => { state = state.apply(tr); });
    assert.equal(parseRichMarkdown(model.serialize(state.doc)).doc.firstChild.type.name, 'bullet_list');
    model = parseRichMarkdown('| A | B | C |\n|:---|---:|:---:|\n| 1 | 2 | 3 |\n| 4 | 5 | 6 |\n');
    state = EditorState.create({ doc: model.doc });
    state = state.apply(state.tr.setSelection(TextSelection.create(state.doc, 4)));
    for (const command of [addRowAfter, addColumnAfter, deleteRow, deleteColumn]) {
      assert.equal(command(state, (tr) => { state = state.apply(tr); }), true);
      const parsed = parseRichMarkdown(model.serialize(state.doc));
      assert.equal(parsed.doc.firstChild.type.name, 'table');
    }
    assert.equal(state.doc.firstChild.childCount, 3);
    assert.equal(state.doc.firstChild.firstChild.childCount, 3);
  });
  await t.test('unsafe destinations remain inert source, while workspace/https/mail links are accepted', () => {
    for (const s of ['javascript:alert(1)', 'data:text/html,x', '//evil/x', 'a\u0000b', 'https://x/\nevil']) assert.equal(safeDestination(s), false, s);
    for (const s of ['../img/x.png', '#anchor', '/docs/x.md', 'https://example.com/x', 'mailto:a@b.com']) assert.equal(safeDestination(s), true, s);
    assert.equal(parseRichMarkdown('[x](javascript:alert%281%29)').doc.firstChild.type.name, 'source_block');
  });
  await t.test('inserting list items preserves existing bullet symbols and intentional numbering', () => {
    for (const [source, expected] of [['* one\n* two\n', '* one\n* new\n* two\n'], ['7) one\n9) two\n', '7) one\n8) new\n9) two\n']]) {
      const model = parseRichMarkdown(source), list = model.doc.firstChild;
      const added = richSchema.node('list_item', null, richSchema.node('paragraph', null, richSchema.text('new')));
      const next = list.copy(Fragment.fromArray([list.firstChild, added, list.lastChild]));
      assert.equal(model.serialize(model.doc.copy(Fragment.from(next))), expected);
    }
  });
  await t.test('table row/column edits keep surviving cell padding and delimiter alignment bytes', () => {
    const source = '| A   | B |\r\n|:----|--:|\r\n| x | y |\r\n';
    const model = parseRichMarkdown(source); let state = EditorState.create({ doc: model.doc });
    state = state.apply(state.tr.setSelection(TextSelection.create(state.doc, 4)));
    addRowAfter(state, (tr) => { state = state.apply(tr); });
    let text = model.serialize(state.doc);
    assert.ok(text.startsWith('| A   | B |\r\n|:----|--:|\r\n'), text);
    assert.ok(text.endsWith('| x | y |\r\n'), text);
    addColumnAfter(state, (tr) => { state = state.apply(tr); });
    text = model.serialize(state.doc);
    assert.match(text, /\|:----\|---\|--:\|\r\n/);
    assert.match(text, /\| A   \|  \| B \|/);
    assert.match(text, /\| x \|  \| y \|/);
    assert.equal(parseRichMarkdown(text).doc.firstChild.firstChild.childCount, 3);
  });
  await t.test('memoized patch/canonical stay exact across multi-block edits, undo/redo, duplicate origins, colwidth arrays, CRLF fences, and nested source blocks', () => {
    // 1. Repeated multi-block edits + undo/redo preserve untouched blocks and exact bytes.
    const multi = '# First ##\n\n* alpha\n* beta\n\nSecond paragraph.\n\n```js\nconst x = 1;\n```\n';
    const model = parseRichMarkdown(multi);
    const s0 = EditorState.create({ doc: model.doc });
    const d1 = replaceText({ doc: s0.doc }, 'First', 'First!');
    const d2 = replaceText({ doc: d1 }, 'Second', 'Second!');
    const d3 = replaceText({ doc: d2 }, 'const x = 1;', 'const x = 2;');
    const out1 = model.serialize(d1);
    const out2 = model.serialize(d2);
    const out3 = model.serialize(d3);
    assert.equal(out1, multi.replace('First', 'First!'));
    assert.equal(out2, multi.replace('First', 'First!').replace('Second', 'Second!'));
    assert.equal(out3, multi.replace('First', 'First!').replace('Second', 'Second!').replace('const x = 1;', 'const x = 2;'));
    // Undo back to d2, d1, s0.doc and redo to d3 (exercising WeakMap cache hits).
    assert.equal(model.serialize(d2), out2);
    assert.equal(model.serialize(d1), out1);
    assert.equal(model.serialize(s0.doc), multi);
    assert.equal(model.serialize(d3), out3);

    // 2. Duplicate-origin blocks and list items keep separate patch vs canonical caches.
    const dupBlockSource = '# Title ##\n\nBody\n';
    const dupBlockModel = parseRichMarkdown(dupBlockSource);
    const headingNode = dupBlockModel.doc.firstChild;
    const dupBlockDoc = dupBlockModel.doc.copy(Fragment.fromArray([headingNode, headingNode, dupBlockModel.doc.lastChild]));
    assert.equal(dupBlockModel.serialize(dupBlockDoc), '# Title ##\n\n# Title\n\nBody\n');
    // Second serialize hits both _patchCache (first occurrence) and _canonicalCache (second occurrence).
    assert.equal(dupBlockModel.serialize(dupBlockDoc), '# Title ##\n\n# Title\n\nBody\n');

    const dupListSource = '7) one\n9) two\n';
    const dupListModel = parseRichMarkdown(dupListSource);
    const listNode = dupListModel.doc.firstChild;
    const dupList = listNode.copy(Fragment.fromArray([listNode.firstChild, listNode.firstChild, listNode.lastChild]));
    const dupListDoc = dupListModel.doc.copy(Fragment.from(dupList));
    assert.equal(dupListModel.serialize(dupListDoc), '7) one\n8) one\n9) two\n');
    assert.equal(dupListModel.serialize(dupListDoc), '7) one\n8) one\n9) two\n');

    // 3. Distinct equal/unequal colwidth arrays on table cells.
    const tblSource = '| A   | B |\n|:----|--:|\n| x | y |\n';
    const tblModel = parseRichMarkdown(tblSource);
    const origCell = tblModel.doc.firstChild.child(1).child(0);
    const r = tblModel.records.get(origCell.attrs.origin);
    // Simulate a table cell whose original record had colwidth [120], comparing distinct equal array [120] vs [200].
    r.node = origCell.type.create({ ...origCell.attrs, colwidth: [120] }, origCell.content);
    const sameWidthEdited = origCell.type.create({ ...origCell.attrs, colwidth: [120] }, richSchema.node('paragraph', null, richSchema.text('x!')));
    const diffWidthEdited = origCell.type.create({ ...origCell.attrs, colwidth: [200] }, richSchema.node('paragraph', null, richSchema.text('x!')));
    const patchedSame = tblModel.patch(sameWidthEdited);
    assert.equal(patchedSame, '| x! ', 'distinct equal colwidth arrays take the sameAttrs inline patch path');
    const patchedDiff = tblModel.patch(diffWidthEdited);
    assert.notEqual(patchedDiff, patchedSame, 'different colwidth arrays fall back to canonical serialization');

    // 4. CRLF fence collision grows the fence and reparses cleanly.
    const crlfCode = '```js\r\na\r\n```\r\n\r\n# Keep\r\n';
    const crlfModel = parseRichMarkdown(crlfCode);
    const crlfOut = crlfModel.serialize(replaceText(crlfModel, 'a', 'a\r\n```\r\nb'));
    assert.match(crlfOut, /^````js/);
    const crlfReparsed = parseRichMarkdown(crlfOut);
    assert.equal(crlfReparsed.doc.firstChild.type.name, 'code_block');
    assert.equal(crlfReparsed.doc.firstChild.textContent, 'a\r\n```\r\nb');
    assert.ok(crlfOut.endsWith('\r\n\r\n# Keep\r\n'));

    // 5. Nested lists containing a source_block collapse the outer list into a source_block.
    const nestedSource = '- outer\n  - inner\n    - <div>raw html</div>\n';
    const nestedModel = parseRichMarkdown(nestedSource);
    assert.equal(nestedModel.doc.firstChild.type.name, 'source_block');
    assert.equal(nestedModel.serialize(), nestedSource);
    const deepQuoteSource = '- outer\n  > - item\n  >   - <script>x</script>\n';
    const deepQuoteModel = parseRichMarkdown(deepQuoteSource);
    assert.equal(deepQuoteModel.doc.firstChild.type.name, 'source_block');
    assert.equal(deepQuoteModel.serialize(), deepQuoteSource);
  });
  await t.test('patchInline preserves repeated-character/word deletions and escaped pipes in table cells', () => {
    for (const [source, needle, replacement, expected] of [
      ['hello world\n', 'hello', 'helo', 'helo world\n'],
      ['1000\n', '1000', '100', '100\n'],
      ['aaa\n', 'aaa', 'aa', 'aa\n'],
      ['foo foo\n', 'foo foo', 'foo', 'foo\n'],
      ['**aa** bb\n', 'aa', 'a', '**a** bb\n'],
    ]) {
      const model = parseRichMarkdown(source);
      const nextDoc = replaceText(model, needle, replacement);
      assert.equal(model.serialize(nextDoc), expected, `${source.trim()} -> ${expected.trim()}`);
    }

    // Editing a table cell containing an escaped pipe (`a\|b` -> `a\|bc`) or inserting `|` after `\` keeps a 2-column table.
    const tableSrc = '| col1 | col2 |\n| --- | --- |\n| a\\|b | ok |\n';
    const tableModel = parseRichMarkdown(tableSrc);
    const editedPipe = tableModel.serialize(replaceText(tableModel, 'a|b', 'a|bc'));
    const reparsedPipe = parseRichMarkdown(editedPipe);
    assert.equal(reparsedPipe.doc.firstChild.type.name, 'table');
    assert.equal(reparsedPipe.doc.firstChild.child(1).childCount, 2, `escaped pipe must stay 2 columns: ${editedPipe}`);
    assert.equal(reparsedPipe.doc.firstChild.child(1).child(0).textContent, 'a|bc');

    const slashSrc = '| col1 | col2 |\n| --- | --- |\n| a\\\\b | ok |\n';
    const slashModel = parseRichMarkdown(slashSrc);
    const editedSlash = slashModel.serialize(replaceText(slashModel, 'a\\b', 'a\\|b'));
    const reparsedSlash = parseRichMarkdown(editedSlash);
    assert.equal(reparsedSlash.doc.firstChild.child(1).childCount, 2, `pipe inserted after literal backslash must stay 2 columns: ${editedSlash}`);
    assert.equal(reparsedSlash.doc.firstChild.child(1).child(0).textContent, 'a\\|b');

    // Typing into empty GFM table cells (`| |` or `||`) or empty ATX headings (`## `) preserves valid syntax without eating characters or adding columns.
    const emptyTblSrc = '| A | B |\n| --- | --- |\n|  |  |\n';
    const emptyTblModel = parseRichMarkdown(emptyTblSrc);
    const tblNode = emptyTblModel.doc.firstChild;
    const dataRow = tblNode.child(1);
    const filledCell0 = dataRow.child(0).type.create(dataRow.child(0).attrs, richSchema.node('paragraph', null, richSchema.text('hello')));
    const filledCell1 = dataRow.child(1).type.create(dataRow.child(1).attrs, richSchema.node('paragraph', null, richSchema.text('world')));
    const filledRow = dataRow.copy(Fragment.fromArray([filledCell0, filledCell1]));
    const filledDoc = emptyTblModel.doc.copy(Fragment.from(tblNode.copy(Fragment.fromArray([tblNode.child(0), filledRow]))));
    const serializedTbl = emptyTblModel.serialize(filledDoc);
    const reparsedTbl = parseRichMarkdown(serializedTbl);
    assert.equal(reparsedTbl.doc.firstChild.child(1).childCount, 2, `empty cells filled must stay 2 columns: ${serializedTbl}`);
    assert.equal(reparsedTbl.doc.firstChild.child(1).child(0).textContent, 'hello');
    assert.equal(reparsedTbl.doc.firstChild.child(1).child(1).textContent, 'world');

    const emptyHeadingSrc = '## \n\nParagraph\n';
    const emptyHeadingModel = parseRichMarkdown(emptyHeadingSrc);
    const h0 = emptyHeadingModel.doc.firstChild;
    const filledHeading = h0.type.create(h0.attrs, richSchema.text('Section Title'));
    const filledHeadingDoc = emptyHeadingModel.doc.copy(Fragment.fromArray([filledHeading, emptyHeadingModel.doc.lastChild]));
    const serializedHeading = emptyHeadingModel.serialize(filledHeadingDoc);
    assert.equal(serializedHeading, '## Section Title\n\nParagraph\n');

    // Container-prefixed multi-line code blocks, tables, math blocks, and blockquoted lists collapse the enclosing blockquote into a source_block so edits never double `> > `.
    for (const src of [
      '> ```js\n> const a = 1;\n> ```\n',
      '> | A | B |\n> | - | - |\n> | 1 | 2 |\n',
      '> - quoted a\n> - quoted b\n',
    ]) {
      const m = parseRichMarkdown(src);
      assert.equal(m.doc.firstChild.type.name, 'source_block');
      assert.equal(m.serialize(), src);
    }
    const bqWithFollowing = '> intro\n>\n> ```js\n> const a = 1;\n> ```\n\nAfter\n';
    const bqModel = parseRichMarkdown(bqWithFollowing);
    assert.equal(bqModel.doc.firstChild.type.name, 'source_block');
    const editedAfter = bqModel.serialize(replaceText(bqModel, 'After', 'After edited'));
    assert.equal(editedAfter, '> intro\n>\n> ```js\n> const a = 1;\n> ```\n\nAfter edited\n');

    // Clearing a Setext heading (`Title\n=====` or `Sub\n-----`) serializes as an empty ATX heading rather than orphaned `=====` or `-----`.
    for (const [src, want] of [['Title\n=====\n\nBody\n', '#\n\nBody\n'], ['Sub\n-----\n\nBody\n', '##\n\nBody\n']]) {
      const sm = parseRichMarkdown(src);
      const hNode = sm.doc.firstChild;
      const clearedDoc = sm.doc.copy(Fragment.fromArray([hNode.type.create(hNode.attrs, null), sm.doc.lastChild]));
      assert.equal(sm.serialize(clearedDoc), want);
    }

    // Structural child edits inside a nested blockquote (`> > a\n> > b` adding a paragraph) preserve outer `> ` prefixes across all lines.
    const nestedBqSrc = '> > line1\n>\n> tail\n';
    const nestedBqModel = parseRichMarkdown(nestedBqSrc);
    const outerBq = nestedBqModel.doc.firstChild;
    const innerBq = outerBq.firstChild;
    const expandedInner = innerBq.copy(Fragment.fromArray([innerBq.firstChild, richSchema.node('paragraph', null, richSchema.text('line2'))]));
    const expandedOuter = outerBq.copy(Fragment.fromArray([expandedInner, outerBq.lastChild]));
    const nestedOut = nestedBqModel.serialize(nestedBqModel.doc.copy(Fragment.from(expandedOuter)));
    const reparsedNested = parseRichMarkdown(nestedOut);
    assert.equal(reparsedNested.doc.childCount, 1, `all lines must remain inside outer blockquote: ${nestedOut}`);
    assert.equal(reparsedNested.doc.firstChild.type.name, 'blockquote');

    // Emptying a marked text span (`**bold**` -> ``) removes the mark cleanly instead of leaving orphaned `****`, and typing `]` inside `[link](url)` escapes `\]`.
    const boldModel = parseRichMarkdown('keep **drop** end\n');
    const boldState = EditorState.create({ doc: boldModel.doc });
    const boldDeleted = boldState.tr.delete(6, 10).doc;
    assert.equal(boldModel.serialize(boldDeleted), 'keep  end\n');
    const linkModel = parseRichMarkdown('see [label](https://example.com) now\n');
    const linkEdited = linkModel.serialize(replaceText(linkModel, 'label', 'a]b'));
    assert.equal(parseRichMarkdown(linkEdited).doc.firstChild.textContent, 'see a]b now');

    // New multi-paragraph item in ordered list (`10. `) widens continuation lines so the second paragraph stays inside the item.
    const ordModel = parseRichMarkdown('9. nine\n');
    const ordList = ordModel.doc.firstChild;
    const newItem = richSchema.node('list_item', { checked: null }, [
      richSchema.node('paragraph', null, richSchema.text('ten first')),
      richSchema.node('paragraph', null, richSchema.text('ten second')),
    ]);
    const ordOut = ordModel.serialize(ordModel.doc.copy(Fragment.from(ordList.copy(Fragment.fromArray([ordList.firstChild, newItem])))));
    const ordReparsed = parseRichMarkdown(ordOut);
    assert.equal(ordReparsed.doc.childCount, 1, `second paragraph must stay inside item 10: ${ordOut}`);
    assert.equal(ordReparsed.doc.firstChild.childCount, 2);

    // Tab-delimited list marker (`-\tfirst`), mid-line block triggers (`#foo` -> `# foo`, `hello\n--x` -> `hello\n--`), and mark edge whitespace (`**a bold**` -> ` **bold**`) all preserve structure.
    const tabModel = parseRichMarkdown('-\tfirst\n');
    const tabList = tabModel.doc.firstChild;
    const tabOut = tabModel.serialize(tabModel.doc.copy(Fragment.from(tabList.copy(Fragment.fromArray([tabList.firstChild, newItem])))));
    assert.equal(parseRichMarkdown(tabOut).doc.childCount, 1, `tab-marker continuation stays inside item: ${tabOut}`);

    for (const [src, needle, rep] of [['#foo\n', '#foo', '# foo'], ['-foo\n', '-foo', '- foo'], ['hello\n--x\n', '--x', '--']]) {
      const m = parseRichMarkdown(src);
      const out = m.serialize(replaceText(m, needle, rep));
      assert.equal(parseRichMarkdown(out).doc.firstChild.type.name, 'paragraph', `${src.trim()} must remain paragraph: ${out}`);
    }
    const edgeBold = parseRichMarkdown('keep **a bold** end\n');
    const edgeDeleted = EditorState.create({ doc: edgeBold.doc }).tr.delete(6, 7).doc;
    const edgeOut = edgeBold.serialize(edgeDeleted);
    assert.doesNotMatch(edgeOut, /\*\* bold\*\*/);
  });
});

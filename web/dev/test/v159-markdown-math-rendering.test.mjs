import test from 'node:test';
import assert from 'node:assert/strict';
import { createDOM } from './support/overlay-dom.mjs';

const bootDOM = createDOM();
bootDOM.document.compatMode = 'CSS1Compat';
bootDOM.document.createElementNS = (_ns, tag) => bootDOM.document.createElement(tag);
globalThis.document ??= bootDOM.document;
globalThis.window ??= bootDOM.window;
globalThis.localStorage ??= bootDOM.storage;
globalThis.Element ??= bootDOM.Element;
globalThis.Node ??= bootDOM.Node;

const { parseMarkdown, parseInline } = await import('../../js/markdown-model.js');
const {
  MATHML_NS,
  buildKaTeXDOM,
  buildMathMLDOM,
  estimateMathEmWidth,
  isDocumentLevelLaTeX,
  isMathLanguage,
  parseAndSanitizeKaTeXHTML,
  parseAndSanitizeMathML,
  sanitizeMathSource,
  stripOuterMathDelimiters,
} = await import('../../js/chat-math-model.js');
const {
  compileMathTree,
  loadKatexLibrary,
  renderMathBlockNode,
  setKatexForTesting,
  tryRenderFencedMathBlock,
} = await import('../../js/chat-math.js');

test('parseMarkdown & parseInline support $$, \\[, $, \\(, list continuations, CJK adjacency, and streaming reuse', () => {
  // 1. Numbered list item with continuation-line $$...$$ and inline $...$ adjacent to CJK punctuation
  const doc = [
    '1. 参数范围满足 $0 \\le k \\le 1$。',
    '2. 闭环二阶微分方程推导如下：',
    '   $$(\\tau_0 + c \\Delta t)\\ddot{x} + (1 + k_p)\\dot{x} + \\frac{k_i}{\\Delta t}x = 0$$',
    '   其中惯性项 $\\tau_0$（白天约 $15000\\text{s}$）：当 $c \\Delta t \\approx 0.5\\text{s}$ 时阻尼稳定。',
  ].join('\n');

  const ast = parseMarkdown(doc);
  assert.equal(ast.length, 1);
  assert.equal(ast[0].type, 'list');
  assert.equal(ast[0].ordered, true);
  assert.equal(ast[0].items.length, 2);

  const item1Math = ast[0].items[0].filter((n) => n.type === 'math');
  assert.deepEqual(item1Math, [{ type: 'math', text: '0 \\le k \\le 1', display: false }]);

  const item2Math = ast[0].items[1].filter((n) => n.type === 'math');
  assert.deepEqual(item2Math, [
    {
      type: 'math',
      text: '(\\tau_0 + c \\Delta t)\\ddot{x} + (1 + k_p)\\dot{x} + \\frac{k_i}{\\Delta t}x = 0',
      display: true,
    },
    { type: 'math', text: '\\tau_0', display: false },
    { type: 'math', text: '15000\\text{s}', display: false },
    { type: 'math', text: 'c \\Delta t \\approx 0.5\\text{s}', display: false },
  ]);

  // 2. Top-level single-line and multi-line $$...$$ and \[...\] blocks (including internal blank lines)
  const blockDoc = [
    '$$E = mc^2$$',
    '',
    '\\[',
    '\\begin{aligned}',
    'a &= b + c \\\\',
    '',
    'd &= e + f',
    '\\end{aligned}',
    '\\]',
    '',
    'Inline paren \\(x^2 + y^2 = r^2\\) and bracket \\[z = 1\\] in one paragraph.',
  ].join('\n');

  const blocks = parseMarkdown(blockDoc);
  assert.equal(blocks.length, 3);
  assert.deepEqual(blocks[0], { type: 'math', text: 'E = mc^2' });
  assert.equal(blocks[1].type, 'math');
  assert.match(blocks[1].text, /\\begin\{aligned\}[\s\S]*d &= e \+ f[\s\S]*\\end\{aligned\}/);
  const pMath = blocks[2].inline.filter((n) => n.type === 'math');
  assert.deepEqual(pMath, [
    { type: 'math', text: 'x^2 + y^2 = r^2', display: false },
    { type: 'math', text: 'z = 1', display: true },
  ]);

  // 3. Streaming unclosed -> closed display math block with sealedEnd reuse
  const stream1 = 'Intro\n\n$$\nx_1 + x_2';
  const r1 = parseMarkdown(stream1, { includeRaw: true });
  assert.equal(r1.length, 2);
  assert.equal(r1[1].type, 'math');
  assert.equal(r1[1].unclosed, true);
  assert.equal(r1[1].sealedEnd, 0, 'unclosed streaming math block must not seal');

  const stream2 = 'Intro\n\n$$\nx_1 + x_2\n$$\n\nTail';
  const r2 = parseMarkdown(stream2, { reuse: r1, prevText: stream1 });
  assert.equal(r2[0].type, 'reused');
  assert.equal(r2[1].type, 'math');
  assert.equal(r2[1].unclosed, undefined);
  assert.equal(r2[1].text, 'x_1 + x_2');
  assert.ok(r2[1].sealedEnd > 0, 'closed non-final math block seals for subsequent streaming ticks');

  const stream3 = stream2 + ' more';
  const r3 = parseMarkdown(stream3, { reuse: r2, prevText: stream2 });
  assert.equal(r3[1].type, 'reused', 'sealed math block is reused on later streaming ticks');
  assert.equal(r3[1].blockType, 'math');
});

test('currency, shell variables, escapes, tables, emphasis, and O(n) adversarial inputs stay exact', () => {
  // Non-math currency & shell strings must produce zero math tokens, while preserving adjacent real formulas
  const nonMathSamples = [
    'Cost rose from $50 to $100 per month.',
    'Range $50-$100 or $50/$100 or $50~$100 or $50,$100.',
    'Price is $5.00 + $3.00 today.',
    'Export $HOME/$PATH and PATH=$HOME/bin:$PATH.',
    'Call fn($a,$b) and Foo$Bar$Baz and ${HOME}/${USER} and $(FOO)/$(BAR).',
    'Escaped \\$100 and \\$200 stay literal.',
    'Multi-dollar $$$ and $$$$ and empty $$ $$ stay literal.',
    'Double-escaped \\\\(x\\\\) stays literal.',
  ];
  for (const sample of nonMathSamples) {
    const tokens = parseInline(sample);
    assert.equal(tokens.some((t) => t.type === 'math'), false, `unexpected math token in: ${sample}`);
  }

  // Escaped dollar turns into literal '$' without backslashes
  assert.deepEqual(parseInline('Price \\$100, formula $x+1$'), [
    { type: 'text', text: 'Price $100, formula ' },
    { type: 'math', text: 'x+1', display: false },
  ]);

  // Mixed currency + real formula on the same line (English & Chinese)
  const mixedCases = [
    ['Spend $50, then $x = 1$', ['x = 1']],
    ['预算$100，公式$\\frac{a}{b}$', ['\\frac{a}{b}']],
    ['价格$100（$\\approx 700$元）', ['\\approx 700']],
    ['预算$50：$$E = mc^2$$', ['E = mc^2']],
    ['Compare ($100) vs ($x + 1$)', ['x + 1']],
    ['Double backslash \\\\$x$ keeps backslash then math', ['x']],
  ];
  for (const [input, expectedMath] of mixedCases) {
    const got = parseInline(input).filter((t) => t.type === 'math').map((t) => t.text);
    assert.deepEqual(got, expectedMath, `failed mixed case: ${input}`);
  }

  // Emphasis and links wrapping math containing * and []
  const emTokens = parseInline('*where $a * b = c$* and **note $x^{**}$** and [set $[0, 1]$](https://example.com)');
  assert.equal(emTokens[0].type, 'em');
  assert.equal(emTokens[0].children.find((c) => c.type === 'math')?.text, 'a * b = c');
  assert.equal(emTokens[2].type, 'strong');
  assert.equal(emTokens[2].children.find((c) => c.type === 'math')?.text, 'x^{**}');
  assert.equal(emTokens[4].type, 'link');
  assert.equal(emTokens[4].children.find((c) => c.type === 'math')?.text, '[0, 1]');

  // Table with pipes and norms inside math + escaped pipe outside math
  const tableMd = [
    '| Cond | Abs | Norm | Escaped |',
    '| --- | --- | --- | --- |',
    '| $P(A|B)$ | $|x| + |y|$ | $\\|v\\|_2$ | B\\|C |',
  ].join('\n');
  const tBlocks = parseMarkdown(tableMd);
  assert.equal(tBlocks.length, 1);
  assert.equal(tBlocks[0].type, 'table');
  assert.equal(tBlocks[0].rows[0].length, 4);
  assert.equal(tBlocks[0].rows[0][0][0].text, 'P(A|B)');
  assert.equal(tBlocks[0].rows[0][1][0].text, '|x| + |y|');
  assert.equal(tBlocks[0].rows[0][2][0].text, '\\|v\\|_2', 'norm backslashes inside math must stay intact');
  assert.equal(tBlocks[0].rows[0][3][0].text, 'B|C', 'escaped pipe outside math unescapes to |');

  // Paragraph with $|x|$ followed by --- must NOT be misdetected as a 1-column table
  const notTable = parseMarkdown('We compute $|x|$\n---');
  assert.notEqual(notTable[0].type, 'table');
  assert.equal(notTable.length, 2);
  assert.equal(notTable[1].type, 'rule');

  // Linear-time O(n) adversarial check
  const start = performance.now();
  for (const pat of ['$', '$$', '\\(', '\\[', '${', '*a ']) {
    parseInline(pat.repeat(5000) + '}');
  }
  assert.ok(performance.now() - start < 1000, 'adversarial unmatched math delimiters must stay linear-time');
});

test('vendored KaTeX 0.19.1 + Computer Modern HTML/SVG sanitizer render clean .katex DOM, preserve viewBox, and block XSS', async () => {
  const katex = await loadKatexLibrary();
  assert.ok(katex && typeof katex.renderToString === 'function', 'vendored KaTeX 0.19.1 loads cleanly');

  // Compile formula with calligraphic, derivatives, radicals, fractions, Greek letters, and Chinese \text{...}
  const res = compileMathTree('\\mathcal{L}(\\theta) + (\\tau_0 + c \\Delta t)\\ddot{x} + \\sqrt{\\frac{k_i}{\\Delta t}}x = 0,\\quad \\text{单位：秒}', true);
  assert.equal(res.ok, true);
  const katexEl = buildKaTeXDOM(res.tree, bootDOM.document);
  assert.equal(katexEl.tagName.toLowerCase(), 'span');
  assert.ok(katexEl.classList.contains('katex-display'));
  assert.ok(katexEl.querySelector('.katex-html'), 'renders Computer Modern .katex-html tree');
  assert.equal(katexEl.querySelector('annotation'), null, 'no <annotation> duplication');
  const radicalSvg = katexEl.querySelector('svg');
  assert.ok(radicalSvg, 'radical renders inline <svg>');
  assert.ok(radicalSvg.getAttribute('viewBox'), 'SVG viewBox preserves exact camelCase');
  assert.ok(radicalSvg.querySelector('path'), 'SVG radical renders <path>');
  assert.match(katexEl.textContent, /单位：秒/);

  // Invalid TeX produces a clean error fallback instead of throwing
  const badBlock = renderMathBlockNode('\\frac{1}{');
  assert.equal(badBlock.dataset.mathError, 'true');
  assert.ok(badBlock.querySelector('.sv-math-fallback'));

  // Fenced ```math and ```latex handling
  assert.equal(isMathLanguage('math'), true);
  assert.equal(isMathLanguage('LaTeX'), true);
  assert.equal(isDocumentLevelLaTeX('\\documentclass{article}\\begin{document}hi\\end{document}'), true);
  assert.equal(stripOuterMathDelimiters('$$ x^2 + 1 $$'), 'x^2 + 1');
  assert.equal(tryRenderFencedMathBlock({ lang: 'latex', text: '\\documentclass{article}' }), null);
  const fencedMath = tryRenderFencedMathBlock({ lang: 'math', text: '\\sum_{i=1}^n i = \\frac{n(n+1)}{2}' });
  assert.ok(fencedMath?.querySelector('.katex'));
  assert.equal(fencedMath?.querySelector('button'), null, 'display math uses span copy hint so drag-selection & quoting never trip button exclusion');
  assert.ok(fencedMath?.querySelector('.sv-math-copy-hint'));

  // XSS & hostile markup rejection in both parseAndSanitizeKaTeXHTML and parseAndSanitizeMathML
  assert.equal(parseAndSanitizeKaTeXHTML('<span class="katex"><script>alert(1)</script></span>'), null);
  assert.equal(parseAndSanitizeKaTeXHTML('<span class="katex"><img src=x onerror=alert(1)></span>'), null);
  assert.equal(parseAndSanitizeKaTeXHTML('<span class="katex"><svg><foreignObject><iframe/></foreignObject></svg></span>'), null);
  const cleanHtml = parseAndSanitizeKaTeXHTML(
    '<span class="katex" onclick="evil()" style="background:url(https://evil.example)"><span class="mord" style="top:-3em;height:0.5em">x</span></span>'
  );
  assert.ok(cleanHtml);
  assert.deepEqual(cleanHtml.attrs, [['class', 'katex']], 'onclick and url() style must be stripped from KaTeX HTML');

  assert.equal(parseAndSanitizeMathML('<math><mtext><script>alert(1)</script></mtext></math>'), null);
  assert.equal(parseAndSanitizeMathML('<math><mi><img src=x onerror=alert(1)></mi></math>'), null);
  assert.equal(parseAndSanitizeMathML('<math><mglyph src="https://evil.example/x.png"/></math>'), null);
  const cleaned = parseAndSanitizeMathML(
    '<math xmlns="http://www.w3.org/1998/Math/MathML"><semantics><mrow href="javascript:alert(1)" onclick="evil()" style="background:url(https://evil.example)"><mi>x</mi></mrow><annotation encoding="application/x-tex">RAW</annotation><annotation-xml encoding="text/html"><svg onload="evil()"/></annotation-xml></semantics></math>'
  );
  assert.ok(cleaned);
  assert.equal(buildMathMLDOM(cleaned, bootDOM.document).getAttribute('xmlns'), MATHML_NS);

  // Augmented array vertical separators, \rule, \angl, and \begin{CD} preserve full inline styles
  for (const adv of [
    '\\left[\\begin{array}{cc|c} 1 & 2 & 3 \\\\ 4 & 5 & 6 \\end{array}\\right]',
    '\\rule[0.2em]{2em}{0.1em}',
    '\\angl{n}',
    '\\begin{CD} A @>f>> B \\\\ @VgVV @VVhV \\\\ C @>>k> D \\end{CD}',
  ]) {
    const c = compileMathTree(adv, true);
    assert.equal(c.ok, true, `expected ${adv} to compile`);
    const el = buildKaTeXDOM(c.tree, bootDOM.document);
    assert.ok(el.querySelector('[style]'), `expected inline positioning styles preserved for ${adv}`);
  }
  const arrayEl = buildKaTeXDOM(compileMathTree('\\left[\\begin{array}{c|c} 1 & 2 \\end{array}\\right]', true).tree, bootDOM.document);
  const sep = arrayEl.querySelector('.vertical-separator');
  assert.ok(sep && sep.getAttribute('style')?.includes('border-right-width'), 'array vertical separator retains border-right-width');
  assert.equal(estimateMathEmWidth('x^2', false) < 5, true);
  assert.equal(estimateMathEmWidth('a \\\\ b', false), Infinity);
  setKatexForTesting(katex);
});

test('session-markdown and file-markdown render borderless aligned formulas, preserve TSV LaTeX, and generate math heading slugs', async () => {
  await loadKatexLibrary();
  const { renderMarkdown } = await import('../../js/session-markdown.js');
  const { renderFileMarkdown } = await import('../../js/file-markdown.js');

  const copied = [];
  Object.defineProperty(globalThis, 'navigator', {
    value: { clipboard: { writeText: async (t) => { copied.push(t); } } },
    configurable: true,
    writable: true,
  });

  const nodes = renderMarkdown([
    '| 名称 | 表达式 |',
    '| --- | --- |',
    '| 闭环极点 | $\\frac{a}{b}$ |',
    '',
    '1. 列表内块级公式：',
    '   $$(\\tau_c + G K_D \\Delta t)\\ddot{e} = 0$$',
    '',
    '$$\\int_0^\\infty e^{-t}\\,dt = 1$$',
  ].join('\n'), {});

  assert.equal(nodes.length, 3);
  const tableWrap = nodes[0];
  const inlineMath = tableWrap.querySelector('.sv-math-inline');
  assert.ok(inlineMath?.querySelector('.katex'), 'table cell inline math renders .katex');
  assert.equal(inlineMath.dataset.tex, '\\frac{a}{b}');

  // Verify TSV copy preserves raw LaTeX `\frac{a}{b}` via extractCellTSVText (never scrambled denominator-first vlist text!)
  const copyBtn = tableWrap.querySelector('.sv-table-copy');
  copyBtn.click();
  await new Promise((r) => setImmediate(r));
  assert.equal(copied[0], '名称\t表达式\n闭环极点\t\\frac{a}{b}');

  // Both list inline-display math and top-level block math share `.sv-math-scroll` + `.sv-math-copy-hint` and zero <button>
  const listInlineDisplay = nodes[1].querySelector('.sv-math-inline-display');
  assert.ok(listInlineDisplay?.querySelector('.sv-math-scroll .katex-display'));
  assert.ok(listInlineDisplay?.querySelector('.sv-math-copy-hint'));
  assert.equal(listInlineDisplay?.querySelector('button'), null);

  const displayBlock = nodes[2];
  assert.ok(displayBlock.classList.contains('sv-math-block'));
  assert.ok(displayBlock.querySelector('.sv-math-scroll .katex-display'));
  assert.ok(displayBlock.querySelector('.sv-math-copy-hint'));
  assert.equal(displayBlock.querySelector('button'), null);

  // File markdown heading anchor slug + fenced math
  const fileNodes = renderFileMarkdown('# Energy $E = mc^2$\n\n```math\na^2 + b^2 = c^2\n```\n');
  assert.equal(fileNodes[0].getAttribute('id'), 'energy-e-mc2');
  assert.ok(fileNodes[0].querySelector('.katex'));
  assert.ok(fileNodes[1].querySelector('.katex'));
});

test('adversarial parser & sanitizer edge cases: backtracking lookahead, digit-leading algebra, list boundaries, code spans, and linear time', () => {
  // 1. Failed *, **, or [ lookaheads must NEVER poison valid math or code spans earlier in the string
  assert.deepEqual(
    parseInline('Match *.js: $x = 1$ and budget $50').filter((t) => t.type === 'math').map((t) => t.text),
    ['x = 1'],
  );
  assert.deepEqual(
    parseInline('Match *.js: `code` and stray `').filter((t) => t.type === 'code').map((t) => t.text),
    ['code'],
  );
  assert.deepEqual(
    parseInline('**bold $x = 1$ and $50\nnext').filter((t) => t.type === 'math').map((t) => t.text),
    ['x = 1'],
  );
  assert.deepEqual(
    parseInline('[note: `code` and $x = 1$ and stray ` and $50').filter((t) => t.type === 'math' || t.type === 'code').map((t) => t.text),
    ['code', 'x = 1'],
  );

  // 2. Digit-leading algebraic/physics/unit expressions MUST parse as math
  for (const expr of [
    '$2k$', '$2k + 1$', '$2k_p + k_i$', '$4b^2 - 4ac$', '$2b = a + c$',
    '$2m\\ddot{x} + c\\dot{x} + kx = 0$', '$2m_1 m_2 / r^2$', '$3M + 1$',
    '$100 ms$', '$2 log n$', '$[0, 1)$',
  ]) {
    const math = parseInline(expr).filter((t) => t.type === 'math');
    assert.equal(math.length, 1, `expected math for ${expr}`);
  }

  // 3. Currency followed by symbol-prefixed formula must reject currency and preserve formula
  assert.deepEqual(
    parseInline('Cost is $50, and ($|x| = 1$)').filter((t) => t.type === 'math').map((t) => t.text),
    ['|x| = 1'],
  );
  assert.deepEqual(
    parseInline('价格$50（$-1$）').filter((t) => t.type === 'math').map((t) => t.text),
    ['-1'],
  );

  // 4. Unclosed math openers must NOT steal delimiters inside inline backtick code spans
  const withCode1 = parseInline("Export $FOO, then check `grep 'end$'` in log.");
  assert.equal(withCode1.some((t) => t.type === 'math'), false);
  assert.equal(withCode1.find((t) => t.type === 'code')?.text, "grep 'end$'");

  const withCode2 = parseInline('In bash $$ is PID; run `echo $$`.');
  assert.equal(withCode2.some((t) => t.type === 'math'), false);
  assert.equal(withCode2.find((t) => t.type === 'code')?.text, 'echo $$');

  const withCode3 = parseInline("Regex \\( starts group: `sed 's/\\(a\\)/\\1/'`.");
  assert.equal(withCode3.some((t) => t.type === 'math'), false);

  // 5. List items with inline-closed $$...$$ or trailing punctuation must NOT swallow subsequent items/headings
  const listA = parseMarkdown('- $$E = mc^2$$ is famous.\n- Second item\n\n## Heading\n\nPara');
  assert.equal(listA.length, 3);
  assert.equal(listA[0].items.length, 2);
  assert.equal(listA[1].type, 'heading');

  const listB = parseMarkdown('1. 公式：\n   $$a + b = c$$。\n2. 下一步');
  assert.equal(listB.length, 1);
  assert.equal(listB[0].items.length, 2);

  // 6. Streaming multi-line display math with content on opener line + internal blank line must NOT prematurely seal
  const s1 = 'Intro\n\n$$ \\begin{aligned}\na &= b\n\nc &= d';
  const r1 = parseMarkdown(s1, { includeRaw: true });
  const s2 = s1 + '\n\\end{aligned}\n$$';
  const r2 = parseMarkdown(s2, { reuse: r1, prevText: s1 });
  assert.equal(r2.length, 2);
  assert.equal(r2[1].type, 'math');
  assert.match(r2[1].text, /\\begin\{aligned\}[\s\S]*c &= d[\s\S]*\\end\{aligned\}/);

  // 7. Table pipe inside \(...\) before --- must NOT be misparsed as table; $$$ and escaped closers stay exact
  assert.equal(parseMarkdown('We compute \\(|x|\\)\n---')[0].type, 'para');
  assert.equal(parseMarkdown('$$x$$$')[0].type, 'para');
  assert.equal(parseMarkdown('$$\n$$')[0].type, 'para');
  assert.equal(parseMarkdown('$$\na \\$$\nb\n$$')[0].text, 'a \\$$\nb');

  // 8. Link label with unclosed $$ or `` advances full run cleanly
  const linkToks = parseInline('[see $$x]y$](https://example.com)');
  assert.equal(linkToks.some((t) => t.type === 'link' && t.children[0]?.text === 'see $$x]y$'), false);

  // 9. Stateless control-char sanitization across consecutive attributes + linear-time DOC_LATEX_RE & block lookahead
  const attrClean = parseAndSanitizeMathML('<math><mi width="aaaaaaaaaaaa\x01" style="color:\x0cred">x</mi></math>');
  assert.ok(attrClean);
  assert.deepEqual(attrClean.children[0].attrs, [], 'control chars in second attribute must still be rejected');

  const t0 = performance.now();
  assert.equal(isDocumentLevelLaTeX('\\section' + ' '.repeat(50000) + 'x'), false);
  parseMarkdown('$$ a\n'.repeat(4000));
  parseInline('\\('.repeat(4000) + '\n\n\\)');
  parseMarkdown('[' + '\\('.repeat(4000) + '\n\\)');
  assert.ok(performance.now() - t0 < 1000, 'all adversarial regex and lookahead paths stay linear-time');
});

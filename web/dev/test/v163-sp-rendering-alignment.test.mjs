import test from 'node:test';
import assert from 'node:assert/strict';
import { parseRichMarkdown } from '../../js/rich-markdown-model.js';
import { createDOM } from './support/overlay-dom.mjs';

const bootDOM = createDOM();
bootDOM.document.compatMode = 'CSS1Compat';
bootDOM.document.createElementNS = (_ns, tag) => bootDOM.document.createElement(tag);
globalThis.document ??= bootDOM.document;
globalThis.window ??= bootDOM.window;
globalThis.localStorage ??= bootDOM.storage;
globalThis.Element ??= bootDOM.Element;
globalThis.Node ??= bootDOM.Node;

const { parseMarkdown, parseInline, repairStreamingTail, plainMarkdownExcerpt, extractMarkdownHeadings } = await import('../../js/markdown-model.js');
const { buildKaTeXDOM, parseAndSanitizeKaTeXHTML, sanitizeMathSource, MAX_MATH_TEX_LENGTH, getKaTeXRenderOptions } = await import('../../js/chat-math-model.js');
const { renderMathBlockNode, renderMathInlineNode } = await import('../../js/chat-math.js');
const { safeAutoHref, scanUrlBoundary, trimBareUrl, safeCodeHttpUrl } = await import('../../js/url-tokens.js');
const { findPathTokens } = await import('../../js/path-tokens.js');
const { resolveDocPath } = await import('../../js/file-markdown-model.js');
const { chatSourceFile, findProsePathCandidates, settledPathScanText } = await import('../../js/chat-source-links-model.js');
const { parseNotebook, stripNotebookAnsi, sanitizeNotebookSvg } = await import('../../js/notebook-model.js');
const { renderNotebookPreview } = await import('../../js/notebook-view.js');
const { renderMarkdown, renderInlineRichText } = await import('../../js/session-markdown.js');
const { previewKind } = await import('../../js/images-model.js');
const { extractAnswerPathCandidates, answerTables, conclusionPreview } = await import('../../js/agent-answer-model.js');
const { toolPresentation, thinkingSummaryText } = await import('../../js/agent-chat-tools-model.js');
const { askChoices } = await import('../../js/ask-model.js');

test('Dimension 1: bare LaTeX environments, trailing punctuation, mid-line $$ / \\[, currency lookahead, suffixes, and KaTeX calc(width) + lenient macros', () => {
  // Bare environments without $$ wrapper
  const bareAlign = parseMarkdown('推导如下：\n\\begin{align*}\na &= b + c \\\\\nd &= e\n\\end{align*}\n结论成立。');
  assert.deepEqual(bareAlign.map((b) => b.type), ['para', 'math', 'para']);
  assert.match(bareAlign[1].text, /^\\begin\{align\*\}/);

  const bareCases = parseMarkdown('\\begin{cases}\nx, & x > 0 \\\\\n0, & x \\le 0\n\\end{cases}');
  assert.equal(bareCases.length, 1);
  assert.equal(bareCases[0].type, 'math');

  // Multi-line $$ with trailing punctuation / explanatory clause
  const trailingClause = parseMarkdown('$$\nE = mc^2\n$$，其中 $m$ 为质量。');
  assert.equal(trailingClause[0].type, 'math');
  assert.equal(trailingClause[0].text, 'E = mc^2');
  assert.equal(trailingClause[1].type, 'para');

  // Mid-line multi-line $$ and \[
  const midLine = parseMarkdown('损失函数定义为 $$\nL(\\theta) = \\sum_i \\ell_i\n$$ 如上所示。');
  assert.ok(midLine.some((b) => b.type === 'math' && b.text.includes('L(\\theta)'))
    || midLine.some((b) => b.type === 'para' && b.inline.some((n) => n.type === 'math' && n.display)));

  // Currency / shell $ hijack lookahead
  const hijacked = parseInline('预算 $100 - $(a+b)$ 元，且 $PATH 满足 $(x+y)>0$。');
  const mathSpans = hijacked.filter((n) => n.type === 'math').map((n) => n.text);
  assert.deepEqual(mathSpans, ['(a+b)', '(x+y)>0']);

  // Ordinal/plural suffixes, _$x$_, $x$\\\n, LaTeX backtick quotes
  const collectMath = (list) => list.flatMap((n) => (n.type === 'math' ? [n.text] : (n.children ? collectMath(n.children) : [])));
  const parsedMath = collectMath(parseInline("The $i$th item and $x_i$s in _$k$_ with $\\text{``hello''}$"));
  assert.deepEqual(parsedMath, ['i', 'x_i', 'k', "\\text{``hello''}"]);
  assert.equal(sanitizeMathSource("\\text{``hello''}"), '\\text{“hello”}');

  // KaTeX skewed wide accent calc(100% - ...em) width preservation
  const accentHtml = '<span class="katex"><span class="katex-html"><span class="accent-body" style="width:calc(100% - 0.22em);left:0.11em;">^</span></span></span>';
  const tree = parseAndSanitizeKaTeXHTML(accentHtml);
  assert.ok(tree, 'KaTeX HTML with calc(100% - 0.22em) width parses cleanly');
  const katexEl = buildKaTeXDOM(tree, bootDOM.document);
  assert.match(katexEl.querySelector('.accent-body')?.getAttribute('style') || '', /width:\s*calc\(100% - 0\.22em\)/);

  // KaTeX options & lenient macro fallback (\label inside equation)
  assert.equal(MAX_MATH_TEX_LENGTH, 10000);
  const strictOpts = getKaTeXRenderOptions(true);
  assert.equal(strictOpts.maxExpand, 1000);
  assert.equal(strictOpts.maxSize, 100);
  const labeledMath = renderMathBlockNode('E = mc^2 \\label{eq:einstein}');
  assert.ok(labeledMath, 'equation with \\label renders without throwing');
  const inlineMath = renderMathInlineNode('\\widehat{x} + \\widetilde{\\theta}');
  assert.ok(inlineMath);
});

test('Dimension 2: streaming tail repair, nested multi-block lists, CommonMark fences, single-dash tables + <br>, Callouts, tight ordered lists, and CJK emphasis', () => {
  // Streaming tail repair
  const repaired = repairStreamingTail('正在输出 **加粗文本 与 `inline_code');
  assert.equal(repaired.mutated, true);
  const streamOut = { repaired: false };
  const streamBlocks = parseMarkdown('正在输出 **加粗** 与未闭合：\n```js\nconst a = 1;', { streaming: true, streamingOut: streamOut });
  assert.equal(streamOut.repaired, true);
  assert.equal(streamBlocks[1].type, 'code');
  assert.equal(streamBlocks[1].lang, 'js');

  // Nested lists & multi-block list items
  const nestedMd = [
    '1. 第一步：',
    '   - 子项 A',
    '   - 子项 B',
    '',
    '   ```go',
    '   fmt.Println("ok")',
    '   ```',
    '2. 第二步',
  ].join('\n');
  const listBlocks = parseMarkdown(nestedMd);
  assert.equal(listBlocks.length, 1);
  assert.equal(listBlocks[0].type, 'list');
  assert.equal(listBlocks[0].items.length, 2);
  const firstItem = listBlocks[0].items[0];
  assert.equal(firstItem.type, 'item');
  assert.ok(firstItem.blocks.some((b) => b.type === 'list'));
  assert.ok(firstItem.blocks.some((b) => b.type === 'code' && b.lang === 'go'));

  // 4-space indented code block vs 4-backtick outer fence containing 3-backtick inner fence
  const outerFence = parseMarkdown('````md\n```js\nconsole.log(1);\n```\n````');
  assert.equal(outerFence.length, 1);
  assert.equal(outerFence[0].type, 'code');
  assert.match(outerFence[0].text, /```js/);

  // Single-dash GFM table + <br> + escaped pipe inside inline code + column mismatch guard
  const tbl = parseMarkdown('| 指标 | 说明 |\n| :-: | - |\n| `a\\|b` | 第一行<br>第二行 |');
  assert.equal(tbl.length, 1);
  assert.equal(tbl[0].type, 'table');
  assert.equal(tbl[0].rows[0][0][0].type, 'code');
  assert.equal(tbl[0].rows[0][0][0].text, 'a|b');
  assert.ok(tbl[0].rows[0][1].some((n) => n.type === 'br'));

  const mismatchedTbl = parseMarkdown('| A | B |\n| --- | --- | --- |\n| 1 | 2 |');
  assert.notEqual(mismatchedTbl[0]?.type, 'table');

  // GFM Callout
  const callout = parseMarkdown('> [!WARNING]\n> 请先备份配置文件');
  assert.equal(callout.length, 1);
  assert.equal(callout[0].type, 'callout');
  assert.equal(callout[0].kind, 'warning');

  // Ordered list interrupting CJK paragraph vs English prose year guard
  const tightOl = parseMarkdown('步骤如下：\n1. 检查配置\n2. 运行测试');
  assert.deepEqual(tightOl.map((b) => b.type), ['para', 'list']);
  const proseYear = parseMarkdown('The library was released in\n2019. It remains stable.');
  assert.deepEqual(proseYear.map((b) => b.type), ['para']);

  // CJK adjacency emphasis + strikethrough + intraword underscore guard
  const inline = parseInline('支持**中文加粗**与~~删除线~~，保留 snake_case_var 和 *.js');
  assert.ok(inline.some((n) => n.type === 'strong'));
  assert.ok(inline.some((n) => n.type === 'del'));
  assert.equal(inline.some((n) => n.type === 'em'), false);
});

test('Dimension 3: Thinking summary, ExitPlanMode plan-doc, Ask optionPreviews, Jupyter Notebook model, MDX/Mermaid preview kinds, TOC headings, and RichMarkdown math', () => {
  // Thinking summary & ExitPlanMode presentation
  assert.equal(thinkingSummaryText('## 分析根因\n首先检查 `markdown-model.js` 的公式状态机。\n\n第二步……'), '分析根因 首先检查 markdown-model.js 的公式状态机。');
  const planTool = toolPresentation({
    id: 't-plan',
    type: 'tool',
    name: 'ExitPlanMode',
    text: JSON.stringify({ plan: '# 升级方案\n\n1. 对齐公式解析\n2. 补齐单测' }),
  });
  assert.equal(planTool.kind, 'plan-doc');
  assert.match(planTool.planText, /# 升级方案/);

  // AskUserQuestion optionPreviews
  const choices = askChoices({
    kind: 'question',
    options: ['方案 A', '方案 B'],
    optionNotes: ['最小改动', '完整重构'],
    optionPreviews: ['+if (ok) return;', ''],
  });
  assert.equal(choices.options[0].preview, '+if (ok) return;');
  assert.equal(choices.options[1].preview, undefined);

  // Preview kinds (.mdx, .ipynb, .mmd, .mermaid) & TOC heading extraction
  assert.equal(previewKind('docs/guide.mdx'), 'markdown');
  assert.equal(previewKind('notebooks/eval.ipynb'), 'notebook');
  assert.equal(previewKind('arch/flow.mmd'), 'mermaid');
  assert.equal(previewKind('arch/seq.mermaid'), 'mermaid');

  const headings = extractMarkdownHeadings('---\ntitle: Demo\n---\n# 概览\n## 损失函数 $L(\\theta)$\n## 概览');
  assert.equal(headings.length, 3);
  assert.equal(headings[0].id, '概览');
  assert.equal(headings[2].id, '概览-1');
  assert.ok(headings[1].inline.some((n) => n.type === 'math'));

  // Jupyter Notebook model: ANSI \r overwrite, SVG sanitization, attachments, rich outputs
  assert.equal(stripNotebookAnsi('10%|#         |\r100%|##########|\x1b[32m done\x1b[0m\n'), '100%|##########| done\n');
  const dirtySvg = '<svg viewBox="0 0 10 10" onload="alert(1)"><script>evil()</script><circle cx="5" cy="5" r="4"/><a href="javascript:evil()">x</a></svg>';
  const cleanSvg = sanitizeNotebookSvg(dirtySvg);
  assert.doesNotMatch(cleanSvg, /script|onload|javascript:/i);
  assert.match(cleanSvg, /<circle/);

  const nb = parseNotebook(JSON.stringify({
    nbformat: 4,
    metadata: { kernelspec: { language: 'python', display_name: 'Python 3' } },
    cells: [
      { cell_type: 'markdown', source: ['# 结果\n', '公式 $E=mc^2$'] },
      {
        cell_type: 'code',
        execution_count: 1,
        source: ['print("hi")'],
        outputs: [
          { output_type: 'stream', name: 'stdout', text: ['step 1\rstep 2\n'] },
          { output_type: 'execute_result', execution_count: 1, data: { 'text/latex': ['$$\\alpha + \\beta$$'] } },
          { output_type: 'error', ename: 'ValueError', evalue: 'bad', traceback: ['\x1b[31mValueError\x1b[0m: bad'] },
        ],
      },
    ],
  }));
  assert.equal(nb.ok, true);
  assert.equal(nb.cells.length, 2);
  assert.equal(nb.cells[1].outputs[0].text, 'step 2\n');
  assert.equal(nb.cells[1].outputs[1].kind, 'latex');
  assert.equal(nb.cells[1].outputs[2].text, 'ValueError: bad');

  // RichMarkdown WYSIWYG currency-safe math, \(...\), \[...\], and quoted $$
  const rmdSource = '价格 $50-$100，但 $(a+b)$ 与 \\(x^2\\) 是公式。\n\n\\[\nE = mc^2\n\\]\n\n> $$\n> F = ma\n> $$\n';
  const rmd = parseRichMarkdown(rmdSource);
  assert.equal(rmd.serialize(), rmdSource, 'RichMarkdown round-trips byte-for-byte');
  const nodeTypes = [];
  rmd.doc.descendants((n) => { nodeTypes.push(n.type.name); });
  assert.equal(nodeTypes.filter((t) => t === 'inline_math').length, 2);
  assert.equal(nodeTypes.filter((t) => t === 'math_block').length, 2);
  assert.ok(nodeTypes.includes('blockquote'), 'quoted $$ stays inside rich blockquote');

  // AgentAnswer AST path extraction skips fenced code blocks & answerTables walks callouts/lists
  const ansMd = [
    '修改了 `src/real.go:15`。',
    '```go',
    '// Fake paths inside code fence must not consume probe budget:',
    ...Array.from({ length: 70 }, (_, i) => `// pkg/fake_${i}.go:1`),
    '```',
    '> [!NOTE]',
    '> | 阶段 | 耗时 |',
    '> | :-: | :-: |',
    '> | 1 | 2ms |',
  ].join('\n');
  const ansPaths = extractAnswerPathCandidates(ansMd, '/repo', '/home/dev');
  assert.deepEqual(ansPaths, ['/repo/src/real.go']);
  assert.equal(answerTables(ansMd).length, 1);
  assert.equal(conclusionPreview('## 结论\n已修复 ~~旧逻辑~~ 并更新 [文档](https://example.com)'), '结论 已修复 旧逻辑 并更新 文档');
  assert.equal(plainMarkdownExcerpt('> [!TIP]\n> 使用 `make test` 验证 **全部** 模块', 100), '使用 make test 验证 全部 模块');
});

test('Dimension 4: strict inline-code source-file grammar, prose path scanning, CJK prefix splitting, line-range formats, and URL token hardening', () => {
  const source = { hostID: 'h1', ws: 'ws1', ctx: 'root:/repo', terminal: 't1', cwd: '/repo', home: '/home/dev' };

  // Reject non-file slash tokens in inline code (!markdown)
  for (const nonFile of [
    'CI/CD', 'I/O', 'TCP/IP', 'MB/s', 'req/s', '1/n', 'dy/dx', '2026/12/24',
    '@types/node', '@babel/core', 'github.com/owner/repo', 'example.com/docs/api',
    'openai/gpt-5', 'modelhub/gemini-4', '/api/stats', '/v1/messages',
    '/compact', '/model', '/foo/g', '/a\\/b/i', 'origin/master', 'refs/tags/v1.0.163',
    'cat src/main.go', 'git checkout main',
  ]) {
    assert.equal(chatSourceFile(nonFile, source, false), null, `must reject non-file token: ${nonFile}`);
  }

  // Accept real workspace file paths and rich line/column suffixes
  const ghAnchor = chatSourceFile('web/js/markdown-model.js#L42C5-L50', source, false);
  assert.deepEqual([ghAnchor?.path, ghAnchor?.line, ghAnchor?.column], ['/repo/web/js/markdown-model.js', 42, 5]);

  const enDash = chatSourceFile('internal/server/files.go:120–135', source, false);
  assert.deepEqual([enDash?.path, enDash?.line], ['/repo/internal/server/files.go', 120]);

  const colRange = chatSourceFile('src/index.tsx:18:3-12', source, false);
  assert.deepEqual([colRange?.path, colRange?.line, colRange?.column], ['/repo/src/index.tsx', 18, 3]);

  // Doc-relative path resolution with :line and #Lline
  const docResolved = resolveDocPath('/repo/docs/guide.md', '../src/app.go:88', ['/repo']);
  assert.deepEqual([docResolved?.path, docResolved?.line], ['/repo/src/app.go', 88]);

  // CJK-glued path token splitting & prose candidate extraction
  const cjkTokens = findPathTokens('详情见src/main.go:12以及internal/app.go#L30。');
  const asciiCjkPaths = cjkTokens.filter((t) => /^[a-z]/i.test(t.path)).map((t) => [t.path, t.line]);
  assert.deepEqual(asciiCjkPaths, [['src/main.go', 12], ['internal/app.go', 30]]);

  const proseCands = findProsePathCandidates('请查看 web/js/session-markdown.js:45 与 CI/CD 流水线。', source);
  assert.equal(proseCands.length, 1);
  assert.equal(proseCands[0].file.path, '/repo/web/js/session-markdown.js');
  assert.equal(proseCands[0].file.line, 45);
  assert.equal(settledPathScanText('正在读取 web/js/session'), '正在读取 ');

  // URL tokenizer: credential rejection, comma-separated multi-URL splitting, CJK stop, balanced parens
  assert.equal(safeAutoHref('https://user:secret@example.com/private'), '');
  assert.equal(safeCodeHttpUrl('https://user:secret@example.com/private'), '');
  const sampleUrls = 'https://example.com/a(1),https://docs.example.org/b。';
  const b1 = scanUrlBoundary(sampleUrls, 0);
  assert.equal(b1.rawValid, true);
  assert.equal(b1.splitBeforeNextUrl, true);
  assert.equal(trimBareUrl(sampleUrls.slice(0, b1.end)), 'https://example.com/a(1)');
  const b2 = scanUrlBoundary(sampleUrls, b1.end + 1);
  assert.equal(b2.rawValid, true);
  assert.equal(trimBareUrl(sampleUrls.slice(b1.end + 1, b2.end)), 'https://docs.example.org/b');
});

test('DOM integration: inert-until-verified promoteToLink, verified prose path linking, GFM Callout DOM, renderInlineRichText, and renderNotebookPreview', () => {
  const source = { hostID: 'h1', ws: 'ws1', ctx: 'root:/repo', terminal: 't1', cwd: '/repo', home: '/home/dev' };
  const opened = [];
  const codePromoters = [];
  const prosePromoters = [];

  const blocks = renderMarkdown(
    '请看 `src/app.js:12`、`CI/CD` 以及正文中的 src/util.js:8。\n\n> [!IMPORTANT]\n> 关键说明',
    {
      source,
      openFile: (f) => opened.push(f),
      checkSourceFile: () => undefined,
      onCodeSourceCandidate: (file, codeEl, actions) => codePromoters.push({ file, codeEl, actions }),
      checkProseSourceFile: () => undefined,
      onProseSourceCandidate: (cands, textNode, seg, upgradeFn) => prosePromoters.push({ cands, textNode, seg, upgradeFn }),
    },
  );
  assert.equal(blocks.length, 2);
  const [paraEl, calloutEl] = blocks;
  assert.equal(calloutEl.tagName, 'ASIDE');
  assert.equal(calloutEl.dataset.callout, 'important');

  // Initially inert: zero premature a.chat-source-link before verification!
  assert.equal(paraEl.querySelectorAll('a.chat-source-link').length, 0);
  assert.equal(codePromoters.length, 1, 'only src/app.js:12 queued; CI/CD rejected');
  assert.equal(prosePromoters.length, 1);

  // Promote verified inline-code & prose paths in place
  codePromoters[0].actions.promoteToLink({ ...codePromoters[0].file, path: '/repo/src/app.js' });
  prosePromoters[0].upgradeFn(new Map([[0, { ...prosePromoters[0].cands[0].file, path: '/repo/src/util.js' }]]));

  const links = paraEl.querySelectorAll('a.chat-source-link');
  assert.equal(links.length, 2);
  links[0].click();
  links[1].click();
  assert.deepEqual(opened.map((f) => [f.path, f.line]), [['/repo/src/app.js', 12], ['/repo/src/util.js', 8]]);

  // Inert renderInlineRichText for buttons
  const richBtnKids = renderInlineRichText('选择 **方案 A** (`fast`)', { interactive: false });
  assert.equal(richBtnKids.some((n) => n?.tagName === 'A'), false);

  // Notebook DOM preview (including inline cell attachment: image rendering)
  const nbRes = renderNotebookPreview(JSON.stringify({
    nbformat: 4,
    metadata: { kernelspec: { language: 'python', display_name: 'Python 3' } },
    cells: [
      {
        cell_type: 'markdown',
        source: ['## 实验结果\n\n![plot](attachment:plot.png)'],
        attachments: { 'plot.png': { 'image/png': 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=' } },
      },
      { cell_type: 'code', execution_count: 2, source: ['x = 42'], outputs: [{ output_type: 'stream', name: 'stdout', text: ['42\n'] }] },
    ],
  }));
  assert.equal(nbRes.ok, true);
  assert.equal(nbRes.root.querySelectorAll('.nb-cell').length, 2);
  const attImg = nbRes.root.querySelector('img.fmd-img');
  assert.ok(attImg && attImg.getAttribute('src')?.startsWith('data:image/png;base64,'), 'renders notebook cell attachment image');
});

test('Adversarial hardening regressions: O(N) emphasis/LaTeX/tail/pasted-content, URL & path invariants, SVG/HTML sanitizers, TOC slugs, and Mermaid block args', async () => {
  const { findUrls } = await import('../../js/linkage.js');
  const { buildNotebookHtmlSrcdoc } = await import('../../js/notebook-model.js');
  const { unwrapPastedContent } = await import('../../js/images-model.js');
  const { renderFileMarkdown, renderFileInlineNodes } = await import('../../js/file-markdown.js');
  const { renderChatMermaidBlock } = await import('../../js/chat-mermaid.js');

  // 1. MMS-01..09: O(N) emphasis Pass 2, sticky LATEX_ENV_TOKEN_RE, fence/heading env barriers, scanMarkdownLink deadLimit, bare list fence, list barrierCache, streaming container taint
  const t0 = performance.now();
  const bigEm = parseInline('*a* '.repeat(12000));
  assert.ok(bigEm.length > 10000);
  const bigBeta = parseInline('\\beta '.repeat(12000) + '\\begin{align}x\\end{align}');
  assert.equal(bigBeta.at(-1)?.type, 'math');
  const bigUnclosedEnv = parseMarkdown('\\begin{align}\n'.repeat(8000) + '# Heading');
  assert.equal(bigUnclosedEnv.at(-1)?.type, 'heading');
  assert.ok(performance.now() - t0 < 1500, 'all linear-time parsers finish well under 1.5s');

  // Unclosed \begin{align} before code fence must not swallow the code fence into a later \end{align}
  const barrierDoc = parseMarkdown('\\begin{align}\nx = 1\n\n```js\nconst a = 1;\n```\n\n# Title\n\n\\end{align}');
  assert.ok(barrierDoc.some((b) => b.type === 'code') && barrierDoc.some((b) => b.type === 'heading'));

  // Multiline math after an unclosed `[` on line 1 (`scanMarkdownLink` deadLimit)
  const afterBracket = parseInline('Interval [0, 1) has $$a +\nb$$ and \\[c +\nd\\] and \\(e +\nf\\)');
  assert.equal(afterBracket.filter((t) => t.type === 'math').length, 3);

  // Bare fenced code block on list item line 0 & stale barrierCache across list items
  const bareListFence = parseMarkdown('- ```\n  line 1\n- not a list item\n  ```');
  assert.equal(bareListFence.length, 1);
  assert.equal(bareListFence[0].items.length, 1);
  const sibMathList = parseMarkdown('- item 1 \\[a\n- item 2 $$b\n\nc$$\n- item 3 \\]');
  assert.equal(sibMathList.length, 1);
  assert.equal(sibMathList[0].items.length, 3);

  // Streaming repair Guard 0 preserves bare \begin{align}, and streaming container blocks taint `raw`
  assert.equal(repairStreamingTail('\\begin{align}\nx &= a*b + c').text, '\\begin{align}\nx &= a*b + c');
  const streamOut = { repaired: false };
  const sFrame1 = parseMarkdown('> | A | B |\n> | --- | --- |\n> | 1 | 2', { streaming: true, includeRaw: true, streamingOut: streamOut });
  assert.equal(streamOut.repaired, true);
  assert.equal(sFrame1[0].raw, null);
  const sFrame2 = parseMarkdown('> | A | B |\n> | --- | --- |\n> | 1 | 2', { streaming: false, reuse: sFrame1, prevText: '> | A | B |\n> | --- | --- |\n> | 1 | 2' });
  assert.notEqual(sFrame2[0].type, 'reused');
  assert.equal(sFrame2[0].blocks[0].rows.length, 1);

  // 2. MMS-06, MMS-10, MMS-11, MMS-13: RichMarkdown unclosed $$ fence, adjacent \[...\] blocks, UTF-8 BOM list
  const unclosedRichMath = parseRichMarkdown('$$\nx = 1\ny = 2');
  assert.equal(unclosedRichMath.doc.firstChild.type.name, 'source_block');
  const twoBrackets = parseRichMarkdown('\\[\na = 1\n\\]\ntext\n\\[\nb = 2\n\\]\n');
  assert.equal(twoBrackets.doc.firstChild.type.name, 'paragraph');
  const bomDoc = parseRichMarkdown('\ufeff- one\n- two\n');
  assert.equal(bomDoc.serialize(bomDoc.doc), '\ufeff- one\n- two\n');

  // 3. UPP-01, UPP-02, UPP-03, UPP-10, UPP-11, UPP-12, UPP-13:
  const dotStart = performance.now();
  assert.equal(settledPathScanText('Chapter 1 ' + '.'.repeat(30) + ' 5'), 'Chapter 1 ' + '.'.repeat(30) + ' ');
  assert.ok(performance.now() - dotStart < 50, 'settledPathScanText has zero exponential backtracking on dots');

  const pathlessLinks = parseMarkdown('Visit https://example.com, or http://localhost:3000. Also **https://example.org**!');
  const countLinks = (nodes) => nodes.reduce((acc, n) => acc + (n.type === 'link' ? 1 : 0) + (n.children ? countLinks(n.children) : 0), 0);
  assert.equal(countLinks(pathlessLinks[0].inline), 3);

  assert.deepEqual(findUrls('https://user:pass@example.com/secret'), []);
  assert.deepEqual(findUrls('https://...'), []);
  assert.deepEqual(findUrls('(https://example.com/a),https://example.org/b').map((u) => u.url), ['https://example.com/a', 'https://example.org/b']);

  const nonOverlappingCjk = findPathTokens('详情见src/main.go:12以及internal/app.go#L30。');
  assert.deepEqual(nonOverlappingCjk.map((t) => t.path), ['src/main.go', 'internal/app.go']);
  const cjkDirTokens = findPathTokens('中文目录/src/app.go');
  assert.equal(cjkDirTokens.some((t) => t.path === '/src/app.go'), false, 'never fabricates root-absolute path from CJK relative dir');

  const source = { hostID: 'h1', ws: 'ws1', ctx: 'root:/repo', cwd: '/repo', home: '/home/dev' };
  const bracketedProse = findProsePathCandidates('Modified [web/js/app.js] and [app/users/[id]/page.tsx].', source);
  assert.deepEqual(bracketedProse.map((c) => c.file.relPath), ['web/js/app.js', 'app/users/[id]/page.tsx']);
  assert.deepEqual(extractAnswerPathCandidates('参考 [服务实现](internal/server/files.go:70)', '/repo', '/home/dev'), ['/repo/internal/server/files.go']);
  assert.equal(resolveDocPath('/repo/docs/a.md', 'a%00b.md', ['/repo']), null);
  assert.equal(resolveDocPath('/repo/docs/a.md', '%2f%2fcdn.example.com/x', ['/repo']), null);
  assert.equal(resolveDocPath('/repo/a.md', 'b.md', ['/repo/'])?.path, '/repo/b.md');
  assert.equal(resolveDocPath('/etc/a.md', 'b.md', ['/'])?.path, '/etc/b.md');

  // 4. FNA-01, FNA-02, FNA-03, FNA-04, FNA-10, FNA-11, CST-01:
  const mmdEl = renderChatMermaidBlock('graph TD; A-->B;');
  assert.match(mmdEl.querySelector('pre.sv-mermaid-source code')?.textContent || '', /graph TD/);

  const tocSample = '> ## Notes\n\n# ![logo](logo.png) Overview\n\n#\n\n## Section\n\n## Notes';
  const tocHeadings = extractMarkdownHeadings(tocSample);
  const renderedSample = renderFileMarkdown(tocSample);
  const sampleWrap = bootDOM.document.createElement('div');
  sampleWrap.append(...renderedSample);
  const domHeadingIds = [...sampleWrap.querySelectorAll('.fmd-h')].map((el) => el.getAttribute('id'));
  for (const hd of tocHeadings) {
    assert.ok(domHeadingIds.includes(hd.id), `TOC heading id ${hd.id} exists in rendered DOM (${domHeadingIds.join(', ')})`);
    assert.doesNotThrow(() => renderFileInlineNodes(hd.inline, { inLink: true, plainImages: true }));
  }

  const cleanNamespacedSvg = sanitizeNotebookSvg('<svg xmlns="http://www.w3.org/2000/svg" xmlns:s="http://www.w3.org/2000/svg"><s:script>alert(1)</s:script><a href="&#x6a;avascript:alert(1)"><rect width="10" height="10"/></a><set attributeName="href" to="javascript:alert(1)"/><circle r="5"/></svg>');
  assert.doesNotMatch(cleanNamespacedSvg, /script|javascript|<a\b|<set\b/i);
  assert.match(cleanNamespacedSvg, /<circle\b/i);

  const svgDosStart = performance.now();
  sanitizeNotebookSvg('<svg>' + '<script '.repeat(20000) + '</svg>');
  const htmlSrcdoc = buildNotebookHtmlSrcdoc('<meta http-equiv="refresh" content="0;url=https://example.com"><base href="https://example.com">' + '<script '.repeat(20000) + '<p>ok</p>');
  assert.ok(performance.now() - svgDosStart < 300, 'linear SVG and HTML sanitizers resist unclosed <script DoS');
  assert.match(htmlSrcdoc, /base-uri 'none'; form-action 'none'/);
  assert.doesNotMatch(htmlSrcdoc, /http-equiv="refresh"|<base\b/i);

  const pastedStart = performance.now();
  const manyUnclosedPasted = '<pasted_content>'.repeat(4000) + ' `</pasted_content>`';
  assert.equal(unwrapPastedContent(manyUnclosedPasted), manyUnclosedPasted);
  assert.ok(performance.now() - pastedStart < 250, 'unwrapPastedContent runs linearly on thousands of unclosed tags');
  assert.equal(unwrapPastedContent('<pasted_content id="1">\n```go\nfunc broken() {\n</pasted_content id="1">'), '```go\nfunc broken() {');

  // CST-01: AskUserQuestion non-string preview object is rejected in toolPresentation
  const badAsk = toolPresentation({
    name: 'AskUserQuestion',
    text: JSON.stringify({ questions: [{ question: 'Pick?', options: [{ label: 'A', preview: { onclick: 'alert(1)' } }] }] }),
  });
  assert.equal(badAsk.kind, 'other');

  // Scroll-up & foldedProcess ChatWindow: 450 tool+result pairs (900 raw rows) keep surrounding user/assistant messages mounted without evicting the turn!
  const { ChatWindow } = await import('../../js/agent-chat-window.js');
  const win = new ChatWindow();
  const heavyTurn = [
    { id: 'u-start', offset: 10, type: 'message', role: 'user', text: '开始重构' },
    ...Array.from({ length: 450 }, (_, k) => ([
      { id: `t-${k}`, offset: 20 + k * 2, type: 'tool', name: 'Read', call: `c-${k}`, text: '{}' },
      { id: `r-${k}`, offset: 21 + k * 2, type: 'result', call: `c-${k}`, text: 'ok' },
    ])).flat(),
    { id: 'a-end', offset: 950, type: 'message', role: 'assistant', text: '重构已完成' },
  ];
  win.read({ items: heavyTurn, start: 10, end: 1000, newer: false }, 'latest', true, { foldedProcess: true });
  assert.equal(win.visible[0].id, 'u-start', 'foldedProcess retains user prompt above 450 tool+result pairs');
  assert.equal(win.visible.at(-1).id, 'a-end', 'foldedProcess retains final assistant reply below 450 tool+result pairs');

  // Round-2 delta regressions: SVG <style> entity escaping, HTML5 bare-quote/abrupt-comment smuggling, backtick env barrier, and position-aware pasted_content backticks
  const styleEntitySvg = sanitizeNotebookSvg('<svg><style>&lt;script&gt;alert(1)&lt;/script&gt;</style><circle r="3"/></svg>');
  assert.doesNotMatch(styleEntitySvg, /<script/i);
  const smuggleHtml = buildNotebookHtmlSrcdoc('<p \'><meta http-equiv="refresh" content="0;url=https://example.com"><!--><script>alert(1)</script><!-- --><p>safe</p>');
  assert.doesNotMatch(smuggleHtml, /http-equiv="refresh"|<script/i);
  assert.match(smuggleHtml, /<p>safe<\/p>/);
  const codeBarrierEnv = parseMarkdown('\\begin{align}\nSee `foo` here\n\\end{align}');
  assert.equal(codeBarrierEnv[0].type, 'para', 'closed inline code on backslash-free line breaks bare LaTeX env');
  const backtickPasted = '<pasted_content id="1">\n`<pasted_content id="2">hello</pasted_content id="2">`\n`\n```\n</pasted_content id="1">\n```';
  assert.equal(unwrapPastedContent(backtickPasted), backtickPasted);
});



'use strict';

const http = require('http');
const fs = require('fs/promises');
const path = require('path');
const crypto = require('crypto');
const { within, realPath, resolveRoots } = require('./diagnostics');
const { browserCall } = require('./loom-control');

const MAX_PDF = 8 * 1024 * 1024; // v1.24's PDF transport limit
const MEDIA = __dirname;
const IMAGE_TYPES = { '.png': 'image/png', '.jpg': 'image/jpeg', '.jpeg': 'image/jpeg', '.gif': 'image/gif', '.webp': 'image/webp', '.svg': 'image/svg+xml' };
let mermaidBundlePromise = null;
function readMermaidBundle() {
  if (!mermaidBundlePromise) {
    mermaidBundlePromise = fs.readFile(path.join(MEDIA, 'mermaid.min.js')).catch((err) => {
      mermaidBundlePromise = null;
      throw err;
    });
  }
  return mermaidBundlePromise;
}

// A short-lived loopback page, reached by the Mac browser through Loom's
// existing dev-machine network route. A random capability path protects the
// document; only images inside the window's roots can be loaded. No files are
// written, no directory listing or general file server is exposed.
// The page lives at <prefix>doc<document directory>/, so relative images
// resolve like in VS Code's preview, including ../ into parent directories.
async function serveDocument(html, documentPath, roots, log) {
  const token = crypto.randomBytes(24).toString('hex');
  const prefix = `/${token}/`, nonce = crypto.randomBytes(18).toString('base64');
  const realRoots = (await resolveRoots(roots, log)).map((r) => r.realRoot);
  const assets = new Map([
    ['markdown-preview.js', ['text/javascript', await fs.readFile(path.join(MEDIA, 'markdown-preview.js'))]],
  ]);
  const css = await fs.readFile(path.join(MEDIA, 'markdown-preview.css'), 'utf8');
  const dir = path.dirname(path.resolve(documentPath));
  const pagePath = `${prefix}doc${dir.split('/').map(encodeURIComponent).join('/').replace(/\/$/, '')}/`;
  const page = `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width">
<style>body{font:15px/1.6 -apple-system,BlinkMacSystemFont,"Segoe UI",sans-serif;margin:32px;color:#24292f;background:white}img{max-width:100%}pre{padding:12px;background:#f6f8fa;overflow:auto}code{font-family:monospace}table{border-collapse:collapse}th,td{border:1px solid #d0d7de;padding:6px 12px}h1,h2,h3{break-after:avoid}${css}.loom-mermaid-count{display:none}</style>
<script nonce="${nonce}" src="${prefix}markdown-preview.js" defer></script>
</head><body>${html}</body></html>`;
  const server = http.createServer(async (req, res) => {
    res.setHeader('Cache-Control', 'no-store');
    res.setHeader('X-Content-Type-Options', 'nosniff');
    res.setHeader('Content-Security-Policy', `default-src 'none'; script-src 'nonce-${nonce}'; style-src 'unsafe-inline'; img-src 'self' data:; font-src data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'`);
    try {
      const url = new URL(req.url, 'http://localhost');
      if (req.method !== 'GET' || !url.pathname.startsWith(prefix)) { res.writeHead(404).end(); return; }
      if (url.pathname === pagePath) { res.setHeader('Content-Type', 'text/html; charset=utf-8'); res.end(page); return; }
      const name = decodeURIComponent(url.pathname.slice(prefix.length));
      if (name === 'mermaid.min.js') { res.setHeader('Content-Type', 'text/javascript'); res.end(await readMermaidBundle()); return; }
      if (assets.has(name)) { const [type, body] = assets.get(name); res.setHeader('Content-Type', type); res.end(body); return; }
      if (!name.startsWith('doc/')) { res.writeHead(404).end(); return; }
      const file = await realPath(path.resolve(name.slice(3)));
      const type = IMAGE_TYPES[path.extname(file).toLowerCase()];
      if (!type || !realRoots.some((r) => within(file, r))) { res.writeHead(403).end(); return; }
      const stat = await fs.stat(file);
      if (!stat.isFile() || stat.size > 20 * 1024 * 1024) { res.writeHead(413).end(); return; }
      res.setHeader('Content-Type', type); res.end(await fs.readFile(file));
    } catch (error) { res.writeHead(error.code === 'ENOENT' ? 404 : 403).end(); }
  });
  await new Promise((resolve, reject) => { server.once('error', reject); server.listen(0, '127.0.0.1', resolve); });
  return { url: `http://127.0.0.1:${server.address().port}${pagePath}`,
    close: () => new Promise((resolve) => { server.close(resolve); server.closeAllConnections(); }) };
}

async function renderPDF({ html, documentPath, roots, call, ws, paper = 'A4', landscape = false, log = () => {} }) {
  const page = await serveDocument(html, documentPath, roots, log);
  // The extension host has no run/terminal identity; loomd fills the window's
  // workspace file setting `loom.workspaceId` and the control call must carry
  // it explicitly (an unbound caller cannot be scoped from UI state).
  const hostCall = ws ? (params) => call({ ...params, ws }) : call;
  let tab;
  try {
    const opened = await hostCall({ op: 'open', args: { url: page.url } });
    tab = opened?.tab?.id;
    if (!/^t[1-9]\d*$/.test(tab || '')) throw new Error('Argo 浏览器没有返回有效标签');
    await hostCall({ op: 'wait', tab, args: { load: true } });
    const ready = await hostCall({ op: 'eval', tab, args: { script: `(async () => {
      if (!globalThis.loomMarkdownReady) throw new Error('Markdown 渲染脚本未加载');
      await globalThis.loomMarkdownReady;
      if (globalThis.loomMarkdownErrors.length) throw new Error(globalThis.loomMarkdownErrors.join('\\n'));
      const broken = [...document.images].filter(i => !i.naturalWidth);
      if (broken.length) throw new Error('图片加载失败：' + broken.map(i => i.getAttribute('src')).join(', '));
      return true;
    })()` } });
    if (ready?.value !== true) throw new Error('Markdown 预览尚未完成渲染');
    // Reuse the v1.24 browser operation (WKWebView.createPDF); do not add a
    // second PDF engine or launch a browser/Agent process in the extension.
    const result = await hostCall({ op: 'pdf', tab, args: { paper, landscape } });
    if (typeof result?.pdf !== 'string' || result.pdf.length > Math.ceil(MAX_PDF / 3) * 4) throw new Error('PDF 数据无效或超过 8 MiB');
    const pdf = Buffer.from(result.pdf, 'base64');
    if (pdf.length > MAX_PDF || pdf.subarray(0, 5).toString() !== '%PDF-') throw new Error('PDF 数据无效或超过 8 MiB');
    return pdf;
  } finally {
    if (tab) {
      try { await hostCall({ op: 'close', tab }); }
      catch (error) { log(`导出标签 ${tab} 未关闭：${error.message}`); }
    }
    await page.close();
  }
}

function activate(context, vscode, { log }) {
  context.subscriptions.push(vscode.commands.registerCommand('loom.markdown.exportPDF', async (uri) => {
    try {
      const source = uri || vscode.window.activeTextEditor?.document.uri;
      if (!source || !/\.(?:md|markdown)$/i.test(source.path)) throw new Error('请先打开 Markdown 文件');
      const document = await vscode.workspace.openTextDocument(source);
      const folders = vscode.workspace.workspaceFolders || [];
      const resolvedRoots = await resolveRoots(folders, log);
      const real = await fs.realpath(source.fsPath);
      if (!resolvedRoots.some((r) => within(real, r.realRoot))) throw new Error('Markdown 文件不在当前工作区内');
      const destination = await vscode.window.showSaveDialog({
        defaultUri: source.with({ path: source.path.replace(/\.(md|markdown)$/i, '.pdf') }), filters: { PDF: ['pdf'] }, title: '导出 Markdown 为 PDF',
      });
      if (!destination) return;
      await vscode.window.withProgress({ location: vscode.ProgressLocation.Notification, title: '正在通过 Argo Mac 客户端导出 PDF…' }, async () => {
        const html = await vscode.commands.executeCommand('markdown.api.render', document.getText());
        if (typeof html !== 'string') throw new Error('VS Code Markdown 渲染器不可用');
        const pdf = await renderPDF({ html, documentPath: source.fsPath, roots: folders, log,
          ws: vscode.workspace.getConfiguration('loom').get('workspaceId'),
          call: (params) => browserCall(process.env.LOOM_CONTROL_SOCKET, params) });
        await vscode.workspace.fs.writeFile(destination, pdf);
      });
      vscode.window.showInformationMessage(`PDF 已导出：${destination.fsPath}`);
      return destination;
    } catch (error) { log(`Markdown PDF：${error.message}`); vscode.window.showErrorMessage(`Argo：${error.message}`); }
  }));
}

module.exports = { activate, renderPDF, serveDocument, _resetMermaidCache: () => { mermaidBundlePromise = null; } };

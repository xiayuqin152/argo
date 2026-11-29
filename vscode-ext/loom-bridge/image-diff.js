'use strict';

// The image comparison tab of the review view and of the page's 「对比 HEAD」
// entry. The webview runs the exact viewer Argo's page uses: image-diff-view.js
// and image-diff-core.js are byte-identical copies (a test in web/dev/test
// guards the drift). This module only reads the two versions through VS Code's
// own file system (git: URIs included) and hands them over as base64; it writes
// nothing, scans nothing and starts no process.

const path = require('path');
const vscode = require('vscode');

const IMAGE = /\.(png|jpe?g|gif|webp|svg)$/i;
const isImagePath = (p) => IMAGE.test(String(p || ''));
const MAX_BYTES = 20 << 20; // same bound as /api/image
const panels = new Map(); // title \0 left \0 right -> webview panel

function nonce() {
  let s = '';
  for (let i = 0; i < 32; i++) s += Math.floor(Math.random() * 16).toString(16);
  return s;
}

function html(webview, extensionUri) {
  const url = (name) => webview.asWebviewUri(vscode.Uri.joinPath(extensionUri, name));
  const n = nonce();
  const csp = [
    "default-src 'none'",
    'img-src data: blob:',
    `style-src ${webview.cspSource} 'nonce-${n}'`,
    `script-src 'nonce-${n}' ${webview.cspSource}`,
  ].join('; ');
  return `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta http-equiv="Content-Security-Policy" content="${csp}">
<link rel="stylesheet" href="${url('image-diff.css')}">
<style nonce="${n}">
html, body { margin: 0; height: 100%; background: var(--vscode-editor-background); color: var(--vscode-editor-foreground); }
body {
  --imgdiff-height: calc(100vh - 16px);
  --card: var(--vscode-editor-background);
  --background: var(--vscode-sideBar-background, var(--vscode-editor-background));
  --foreground: var(--vscode-editor-foreground);
  --muted-foreground: var(--vscode-descriptionForeground, #a1a1a1);
  --secondary: var(--vscode-button-secondaryBackground, #2a2d2e);
  --accent: var(--vscode-button-background, #0e639c);
  --accent-half: var(--vscode-list-hoverBackground, #2a2d2e);
  --border: var(--vscode-panel-border, #444);
  --ring: var(--vscode-focusBorder, #007fd4);
  --link: var(--vscode-textLink-foreground, #3794ff);
  --fs-md: 12px;
  --fs-sm: 11px;
  padding: 8px;
  box-sizing: border-box;
  font: 13px/1.4 var(--vscode-font-family);
}
.imgdiff { height: var(--imgdiff-height); }
#msg { padding: 12px; color: var(--vscode-descriptionForeground); }
</style>
</head>
<body>
<div id="msg">正在读取图片…</div>
<div id="root"></div>
<script type="module" nonce="${n}">
import { createImageDiff } from "${url('image-diff-view.js')}";
const msg = document.getElementById('msg');
const root = document.getElementById('root');
const requestId = crypto.randomUUID();
let view = null;
window.addEventListener('message', (e) => {
  const m = e.data;
  if (!m || typeof m !== 'object' || m.requestId !== requestId) return;
  if (m.type === 'error') {
    if (msg) msg.textContent = m.message || '读取图片失败';
    return;
  }
  if (m.type !== 'images') return;
  view?.destroy();
  view = createImageDiff({
    before: m.before ? { base64: m.before, label: '修改前' } : null,
    after: m.after ? { base64: m.after, label: '修改后' } : null,
    missingBefore: m.missingBefore || '这一侧没有图片',
    missingAfter: m.missingAfter || '这一侧没有图片',
  });
  root.append(view.el);
  msg?.remove();
});
acquireVsCodeApi().postMessage({ type: 'ready', requestId });
</script>
</body>
</html>`;
}

// readSide returns the side as base64, or null when that version simply does
// not exist (an added or deleted file). Every other failure is reported: a
// permission or file-system error must not look like a deletion.
async function readSide(uri) {
  if (!uri) return null;
  let data;
  try {
    data = await vscode.workspace.fs.readFile(uri);
  } catch (e) {
    if (e && (e.code === 'FileNotFound' || e.code === 'EntryNotFound')) return null;
    throw e;
  }
  if (data.length > MAX_BYTES) throw new Error('图片超过 20 MiB，未打开对比');
  return Buffer.from(data).toString('base64');
}

// open shows (or reveals) one comparison tab. opts:
//   left/right   vscode.Uri of the old/new version, null for a missing side
//   title        tab title, usually the review diff title
//   missingBefore/missingAfter  placeholders for a one-sided change
async function open(opts, extensionUri) {
  const title = opts.title || '图片对比';
  const key = [title, opts.left ? opts.left.toString() : '', opts.right ? opts.right.toString() : ''].join('\u0000');
  const existing = panels.get(key);
  if (existing) {
    existing.reveal();
    return { ok: true, reused: true };
  }
  const panel = vscode.window.createWebviewPanel('loom.imageDiff', title, vscode.ViewColumn.Active, {
    enableScripts: true,
    retainContextWhenHidden: false,
    localResourceRoots: [extensionUri],
  });
  panels.set(key, panel);
  let requestId = '', disposed = false;
  panel.onDidDispose(() => { disposed = true; if (panels.get(key) === panel) panels.delete(key); });
  panel.webview.html = html(panel.webview, extensionUri);
  // A hidden webview can recreate its document while keeping the same panel.
  // Each document owns one read; late replies must not reach its replacement.
  panel.webview.onDidReceiveMessage(async (m) => {
    if (disposed || !m || m.type !== 'ready' || typeof m.requestId !== 'string' || !m.requestId || m.requestId === requestId) return;
    const id = requestId = m.requestId;
    const current = () => !disposed && requestId === id;
    try {
      const [before, after] = await Promise.all([readSide(opts.left), readSide(opts.right)]);
      if (!current()) return;
      await panel.webview.postMessage({ type: 'images', requestId: id, before, after,
        missingBefore: opts.missingBefore || '这一侧没有图片', missingAfter: opts.missingAfter || '这一侧没有图片' });
    } catch (e) {
      if (!current()) return;
      await panel.webview.postMessage({ type: 'error', requestId: id, message: String((e && e.message) || e || '读取图片失败') });
    }
  });
  return { ok: true, reused: false };
}

module.exports = { isImagePath, open, html, readSide, MAX_BYTES, panels, fileName: (p) => path.basename(String(p || '')) };

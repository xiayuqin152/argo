// A draft belongs to the visible workspace context. Opening a shell, closing
// the draft tab or repainting tabs leaves it in memory. Only a launch consumes it.
import { h, bus, cliLabel, modKey, icon } from './util.js';
import { activeHostID, sameHostID } from './host-client.js';
import { app } from './state.js';
import { groupProfiles, lastCLI, levelBlocked, profileTitle } from './clis.js';
import { AUTONOMY, levelOf } from './autonomy.js';
import { cachedProfiles, refreshProfiles } from './profiles-cache.js';
import { bindImeGuard, createImeGuard } from './ime.js';
import { PASTE_IMAGE_TYPES, PASTE_IMAGE_MAX } from './clip-model.js';
import { cleanText } from './delivery-model.js';
import { viewImage } from './images.js';

const drafts = new Map();

function revokeImageURL(url) {
  if (url && typeof URL !== 'undefined' && typeof URL.revokeObjectURL === 'function') URL.revokeObjectURL(url);
}
function pruneDraftEntry(key, draft) {
  for (const img of draft.images || []) revokeImageURL(img?.url);
  if (Array.isArray(draft.images)) draft.images.length = 0;
  draft.text = '';
  drafts.delete(key);
  draft.onPrune?.();
}
function bindDraftPrune(box) {
  if (typeof WeakRef !== 'function') return () => { if (box.isConnected) box._onDraftPrune?.(); };
  const ref = new WeakRef(box);
  return () => {
    const el = ref.deref();
    if (el?.isConnected) el._onDraftPrune?.();
  };
}
bus.on('hosts-removed', (ids) => {
  if (!Array.isArray(ids) || !ids.length) return;
  for (const [key, draft] of [...drafts]) {
    if (ids.some((id) => sameHostID(id, draft.hostID))) pruneDraftEntry(key, draft);
  }
});
bus.on('workspace-deleted', ({ hostID, wsID } = {}) => {
  if (!wsID) return;
  const targetHost = hostID || activeHostID();
  for (const [key, draft] of [...drafts]) {
    if (draft.wsID === wsID && sameHostID(draft.hostID, targetHost)) pruneDraftEntry(key, draft);
  }
});
function pruneDraftWorkspaces(hostID, workspaces) {
  if (!hostID || !Array.isArray(workspaces)) return;
  const present = new Set(workspaces.map((w) => w.id));
  for (const [key, draft] of [...drafts]) {
    if (draft.wsID && sameHostID(draft.hostID, hostID) && !present.has(draft.wsID)) pruneDraftEntry(key, draft);
  }
}
bus.on('workspace-lists', () => pruneDraftWorkspaces(activeHostID(), app.workspaces));
bus.on('workspace-list-read', ({ hostID, workspaces } = {}) => pruneDraftWorkspaces(hostID, workspaces));

export function sessionStart({ hostID, wsID, ctx, cwd, recent, launch, valid, done, configure }) {
  const key = JSON.stringify([hostID, wsID, ctx, cwd]);
  const draft = drafts.get(key) || { hostID, wsID, images: [] };
  draft.hostID = hostID;
  draft.wsID = wsID;
  const text = h('textarea.start-input', { rows: 1, placeholder: '描述任务、提问，或粘贴一段报错…', 'aria-label': '新会话内容', spellcheck: 'false' });
  text.value = draft.text || '';
  const cli = h('select.start-cli', { 'aria-label': '启动 CLI' });
  const level = h('select.start-level', { 'aria-label': '启动权限' },
    AUTONOMY.map((l) => h('option', { value: l.id, title: l.hint }, l.label)));
  level.value = draft.level || 'full';
  const send = h('button.start-submit', { type: 'button', title: `发送并开始会话 (${modKey}Enter)`, 'aria-label': '发送并开始会话', onclick: submit },
    icon('arrowUp'));
  const error = h('div.start-warning', { role: 'status' });
  const setup = h('button.start-setup', { type: 'button', onclick: configure }, '配置 CLI…');
  const strip = h('div.start-images', { 'aria-label': '首条消息的图片' });
  const picker = h('input', { type: 'file', hidden: true, multiple: true, accept: PASTE_IMAGE_TYPES.join(',') });
  const add = h('button.start-image-add', { type: 'button', title: '添加图片，也可以直接粘贴或拖入', 'aria-label': '添加图片',
    onclick: () => picker.click() }, icon('paperclip'));
  const configureCLI = h('button.start-configure', { type: 'button', title: '添加或配置 CLI', 'aria-label': '添加或配置 CLI',
    onclick: configure }, icon('plus'));
  const box = h('div.start-box', { dataset: { draft: 'off' } }, picker, strip, text,
    h('div.start-bar', configureCLI, add, cli, level, send), error, setup);
  const ime = createImeGuard();
  bindImeGuard(text, ime);
  let profiles = cachedProfiles(hostID);
  let failed = '', warning = '';
  const profile = () => profiles?.find((p) => p.name === cli.value && !p.hidden && p.available);
  function sync() {
    const p = profile();
    const reason = !p ? failed || (profiles ? '当前 CLI 不可用' : '') : levelBlocked(p, level.value);
    error.textContent = warning || reason;
    setup.hidden = !!p || !profiles && !failed;
    cli.title = p ? profileTitle(p) : cli.value;
    level.title = levelOf(level.value).hint;
    text.readOnly = cli.disabled = level.disabled = add.disabled = !!draft.pending;
    strip.inert = !!draft.pending;
    send.disabled = !p || !!reason || !!draft.pending || (!text.value.trim() && !draft.images.length);
    send.setAttribute('aria-busy', String(!!draft.pending));
  }
  function fill() {
    const groups = groupProfiles(profiles || [], recent);
    const selected = draft.cli || lastCLI(profiles || [], recent)?.name || groups.flatMap((g) => g.items).find((p) => p.available)?.name;
    cli.replaceChildren(...groups.map((g) => h('optgroup', { label: g.header },
      g.items.map((p) => h('option', { value: p.name, disabled: !p.available }, cliLabel(p.name))))));
    if (selected) cli.value = selected;
    if (cli.selectedIndex < 0) cli.prepend(h('option', { value: '', selected: true, disabled: true }, selected || (profiles || failed ? '选择 CLI' : '正在读取 CLI…')));
    sync();
  }
  function remember() {
    if (text.value || draft.images.length || cli.value !== initialCLI || level.value !== 'full') drafts.set(key, draft);
    else drafts.delete(key);
    draft.text = text.value;
    draft.cli = cli.value;
    draft.level = level.value;
    sync();
  }
  // Keep local files with this directory's draft. Upload only after submit,
  // once the target host has confirmed it can launch with images.
  function paintImages() {
    strip.replaceChildren(...draft.images.map(({ file, url }, i) => {
      const name = file.name || `图片 ${i + 1}`;
      return h('div.start-image',
        h('button.start-image-preview', { type: 'button', title: name, 'aria-label': `预览 ${name}`,
          onclick: () => viewImage({ hostID }, { images: draft.images.map(img => ({ url: img.url, name: img.file.name })), index: i }) },
          h('img', { src: url, alt: name, draggable: 'false' })),
        h('button.start-image-remove', { type: 'button', title: '移除图片', 'aria-label': `移除 ${name}`, onclick: () => {
          revokeImageURL(url);
          draft.images.splice(i, 1);
          warning = '';
          paintImages();
          remember();
          text.focus();
        } }, icon('x')));
    }));
  }
  function attach(files, plain = '') {
    if (!files.length || draft.pending) return;
    if (plain) text.setRangeText(cleanText(plain), text.selectionStart, text.selectionEnd, 'end');
    if (files.some(f => !PASTE_IMAGE_TYPES.includes(f.type))) warning = '请添加 PNG、JPEG、GIF 或 WebP 图片';
    else if (files.some(f => f.size > 10 << 20)) warning = '每张图片最大 10 MiB，请先缩小';
    else if (draft.images.length + files.length > PASTE_IMAGE_MAX) warning = `一条消息最多添加 ${PASTE_IMAGE_MAX} 张图片`;
    else {
      warning = '';
      for (const file of files) draft.images.push({ file, url: URL.createObjectURL(file) });
      paintImages();
      strip.scrollLeft = strip.scrollWidth;
    }
    remember();
    text.focus();
  }
  picker.addEventListener('change', () => { attach([...picker.files]); picker.value = ''; });
  text.addEventListener('paste', e => {
    const files = [...(e.clipboardData?.files || [])].filter(f => f.type.startsWith('image/'));
    if (!files.length) return;
    e.preventDefault();
    e.stopPropagation();
    attach(files, e.clipboardData.getData('text/plain'));
  });
  box.addEventListener('dragover', e => {
    if (!e.dataTransfer.types.includes('Files')) return;
    e.preventDefault();
    box.classList.add('drop-target');
  });
  box.addEventListener('dragleave', e => { if (!box.contains(e.relatedTarget)) box.classList.remove('drop-target'); });
  box.addEventListener('drop', e => {
    if (!e.dataTransfer.files.length) return;
    e.preventDefault();
    e.stopPropagation();
    box.classList.remove('drop-target');
    attach([...e.dataTransfer.files]);
  });
  text.addEventListener('input', remember);
  cli.addEventListener('change', remember);
  level.addEventListener('change', remember);
  text.addEventListener('keydown', (e) => {
    if (ime.ownsKeyDown(e) || e.key !== 'Enter' || !(e.metaKey || e.ctrlKey) || e.shiftKey || e.altKey) return;
    e.preventDefault();
    e.stopPropagation();
    if (!e.repeat) submit();
  });
  // A workspace or mode change can replace the form while a POST is in
  // flight. The draft owns its receipt. A reopened form observes the same one.
  function observe() {
    draft.pending.then((started) => {
      if (!box.isConnected) return;
      if (started) { text.value = ''; paintImages(); }
      fill();
      if (started && valid()) done();
    });
  }
  function submit() {
    if (ime.composing || send.disabled || !valid()) return;
    remember();
    warning = '';
    draft.pending = launch(cli.value, level.value, text.value, [...draft.images]).then((started) => {
      if (started) {
        drafts.delete(key);
        draft.text = '';
        for (const { url } of draft.images) revokeImageURL(url);
        draft.images.length = 0;
      }
      draft.pending = null;
      return started;
    });
    sync();
    observe();
  }
  box._onDraftPrune = () => {
    if (!box.isConnected) return;
    text.value = '';
    warning = '';
    paintImages();
    sync();
  };
  draft.onPrune = bindDraftPrune(box);
  paintImages();
  fill();
  const initialCLI = cli.value;
  if (draft.pending) observe();
  refreshProfiles(hostID).then((list) => {
    if (!box.isConnected) return;
    profiles = list;
    if (!draft.pending) fill();
  }, (e) => {
    if (!box.isConnected || profiles) return;
    failed = `读取 CLI 失败：${e.message}`;
    fill();
  });
  return box;
}

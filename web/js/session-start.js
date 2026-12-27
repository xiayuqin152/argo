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

const START_MODEL_NAME_RE = /[\s\p{Cc}*?\[\]]/u;
function startModelNameOK(name) {
  return typeof name === 'string' && !!name && name.length <= 200 && !name.startsWith('-') && !START_MODEL_NAME_RE.test(name);
}
// Parse the model flag a profile's saved args already pass to the CLI. Mirrors
// the server's profile model rule: --model (Claude) / -m (Codex) / -c model=.
function profileArgsModel(profile) {
  const args = Array.isArray(profile?.args) ? profile.args.map(String) : [];
  const codex = profile?.engine === 'codex';
  let name = '';
  for (let i = 0; i < args.length; i++) {
    const a = args[i];
    let flag = a, value = '', inline = false;
    const eq = a.indexOf('=');
    if (eq >= 0) { flag = a.slice(0, eq); value = a.slice(eq + 1); inline = true; }
    if (codex && a.startsWith('-m') && a.length > 2) { flag = '-m'; value = a.slice(2).replace(/^=/, ''); inline = true; }
    if (codex && a.startsWith('-c') && a.length > 2) { flag = '-c'; value = a.slice(2).replace(/^=/, ''); inline = true; }
    if (flag === '--model' || (codex && flag === '-m')) {
      if (!inline && i + 1 < args.length) value = args[++i];
      name = value || '';
      continue;
    }
    if (codex && (flag === '-c' || flag === '--config')) {
      let v = value;
      if (!inline && i + 1 < args.length) v = args[++i];
      const cut = v.indexOf('=');
      if (cut >= 0 && v.slice(0, cut).trim() === 'model') {
        name = v.slice(cut + 1).trim().replace(/^["']|["']$/g, '');
      }
    }
  }
  return name.trim();
}
function profileDefaultModel(profile) {
  const explicit = typeof profile?.defaultModel === 'string' ? profile.defaultModel.trim() : '';
  return explicit || profileArgsModel(profile);
}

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

export function sessionStart({ hostID, wsID, ctx, cwd, recent, launch, valid, done, configure, loadModelCandidates }) {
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
  const modelLabel = h('span.start-model-label', '默认模型');
  const modelBtn = h('button.start-model', { type: 'button', 'aria-haspopup': 'dialog', 'aria-expanded': 'false', title: '选择启动模型', 'aria-label': '启动模型', onclick: () => toggleModelMenu() }, modelLabel, icon('chevronDown'));
  const modelOptions = h('div.start-model-options');
  const menuError = h('div.start-model-error', { role: 'status' });
  const menuInput = h('input.text.start-model-input', { type: 'text', spellcheck: 'false', value: '', 'aria-label': '启动模型 ID', placeholder: '输入模型 ID…' });
  const modelApply = h('button.btn.sm.start-model-apply', { type: 'button', onclick: () => applyCustomModel() }, '使用');
  const modelMenu = h('div.start-model-menu', { role: 'dialog', 'aria-label': '选择启动模型', hidden: true },
    modelOptions, menuError, h('div.start-model-custom', menuInput, modelApply),
    h('div.start-model-note', '留空跟随 CLI 默认；也可直接输入完整模型 ID'));
  const modelWrap = h('div.start-model-wrap', modelBtn, modelMenu);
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
    h('div.start-bar', configureCLI, add, cli, modelWrap, level, send), error, setup);
  const ime = createImeGuard();
  bindImeGuard(text, ime);
  let profiles = cachedProfiles(hostID);
  let failed = '', warning = '';
  let modelTiers = null;
  let modelTiersLoading = false;
  let modelTiersFailed = false;
  let modelPopoverOpen = false;
  let menuCLI = '';
  let menuListeners = null;
  let menuObserver = null;
  const profile = () => profiles?.find((p) => p.name === cli.value && !p.hidden && p.available);
  function explicitModel() {
    const value = typeof draft.model === 'string' ? draft.model.trim() : '';
    if (!startModelNameOK(value)) return '';
    if (draft.modelCli && draft.modelCli !== cli.value) return '';
    return value;
  }
  function dropStaleModel() {
    if (!draft.model) return;
    const owner = draft.modelCli || draft.cli || '';
    if (owner && owner !== cli.value) { draft.model = ''; draft.modelCli = ''; }
  }
  function menuDocument() {
    return modelBtn.ownerDocument || (typeof document !== 'undefined' ? document : null);
  }
  function releaseMenuListeners() {
    if (!menuListeners) return;
    menuListeners();
    menuListeners = null;
  }
  function closeModelMenu({ focus = false } = {}) {
    modelPopoverOpen = false;
    modelMenu.hidden = true;
    modelBtn.setAttribute('aria-expanded', 'false');
    releaseMenuListeners();
    if (focus) modelBtn.focus?.();
  }
  function bindMenuListeners() {
    releaseMenuListeners();
    const doc = menuDocument();
    const onDown = (e) => { if (!modelWrap.contains?.(e.target)) closeModelMenu(); };
    const onKeyDown = (e) => {
      if (e.key !== 'Escape') return;
      e.preventDefault?.(); e.stopPropagation?.();
      closeModelMenu({ focus: true });
    };
    const onFocusOut = (e) => {
      if (!modelPopoverOpen) return;
      const next = e.relatedTarget;
      if (next && modelWrap.contains?.(next)) return;
      closeModelMenu();
    };
    doc?.addEventListener?.('pointerdown', onDown, true);
    doc?.addEventListener?.('keydown', onKeyDown, true);
    modelWrap.addEventListener('focusout', onFocusOut);
    menuListeners = () => {
      doc?.removeEventListener?.('pointerdown', onDown, true);
      doc?.removeEventListener?.('keydown', onKeyDown, true);
      modelWrap.removeEventListener?.('focusout', onFocusOut);
    };
  }
  function modelCandidates(p) {
    if (!p) return [];
    const seen = new Set(), out = [];
    const add = (raw) => {
      const value = typeof raw === 'string' ? raw.trim() : '';
      if (!startModelNameOK(value) || seen.has(value)) return;
      seen.add(value);
      out.push(value);
    };
    add(profileDefaultModel(p));
    add(explicitModel());
    for (const m of p.models || []) {
      const value = typeof m === 'string' ? m.trim() : '';
      if (!/[?*\[\]]/.test(value)) add(value);
    }
    for (const m of p.fallbackModels || []) add(m);
    for (const t of modelTiers || []) {
      if (!t || typeof t !== 'object' || t.available === false || t.problem) continue;
      if (t.profile && p.name && t.profile !== p.name) continue;
      if (t.cli && p.name && t.cli.toLowerCase() !== p.name.toLowerCase() && t.profile !== p.name) continue;
      if (t.engine && p.engine && t.engine !== p.engine) continue;
      add(t.model);
    }
    return out;
  }
  function applyCustomModel() {
    const raw = typeof menuInput?.value === 'string' ? menuInput.value.trim() : '';
    if (!raw) { chooseModel(''); return; }
    if (!startModelNameOK(raw)) {
      if (menuError) menuError.textContent = '请输入完整模型 ID，不含空白、控制字符或通配符，不以 - 开头（最多 200 字符）';
      menuInput?.focus?.();
      return;
    }
    chooseModel(raw);
  }
  function paintModelMenu() {
    if (!modelPopoverOpen) return;
    const p = profile();
    const defaultName = profileDefaultModel(p);
    const explicit = explicitModel();
    const candidates = modelCandidates(p).filter((m) => m !== defaultName);
    const nodes = [
      h('div.start-model-head', h('span', '启动模型'), p ? h('span.start-model-profile', cliLabel(p.name)) : null),
      h('button.start-model-option.start-model-default', {
        type: 'button', dataset: { model: '' },
        'aria-pressed': String(!explicit || explicit === defaultName),
        onclick: () => chooseModel(''),
      }, h('span.start-model-option-label', defaultName ? `跟随默认 · ${defaultName}` : '跟随默认模型'), (!explicit || explicit === defaultName) ? icon('check') : null),
      ...candidates.map((m) => {
        const active = explicit === m;
        return h('button.start-model-option', {
          type: 'button', dataset: { model: m }, 'aria-pressed': String(active),
          onclick: () => chooseModel(m),
        }, h('span.start-model-option-label', m), active ? icon('check') : null);
      }),
    ];
    if (modelTiersLoading) nodes.push(h('div.start-model-note', '正在读取可用模型…'));
    else if (!candidates.length) nodes.push(h('div.start-model-note', modelTiersFailed ? '未能读取模型档位，可直接输入模型 ID' : '暂无本地候选，可直接输入模型 ID'));
    // Only the option list is replaced; the custom input, its draft and focus
    // survive the async model-tier refresh.
    const doc = menuDocument();
    const active = doc?.activeElement;
    const focusedModel = active && modelOptions.contains?.(active) ? active.dataset?.model : null;
    modelOptions.replaceChildren(...nodes);
    menuInput.placeholder = defaultName ? `输入模型 ID（默认 ${defaultName}）` : '输入模型 ID…';
    modelMenu.hidden = false;
    if (focusedModel !== null && focusedModel !== undefined) {
      const match = [...(modelOptions.querySelectorAll?.('.start-model-option') || [])]
        .find((el) => el.dataset?.model === focusedModel);
      (match || menuInput).focus?.();
    }
  }
  function loadTiers() {
    if (modelTiers !== null || modelTiersLoading || typeof loadModelCandidates !== 'function') return;
    modelTiersLoading = true;
    paintModelMenu();
    Promise.resolve().then(() => loadModelCandidates()).then((rows) => {
      modelTiers = Array.isArray(rows) ? rows : [];
    }, () => {
      modelTiers = [];
      modelTiersFailed = true;
    }).then(() => {
      modelTiersLoading = false;
      if (modelPopoverOpen && box.isConnected) paintModelMenu();
    });
  }
  function toggleModelMenu() {
    if (draft.pending) return;
    if (modelPopoverOpen) { closeModelMenu({ focus: true }); return; }
    modelPopoverOpen = true;
    menuCLI = cli.value;
    modelBtn.setAttribute('aria-expanded', 'true');
    menuInput.value = explicitModel() || '';
    menuError.textContent = '';
    paintModelMenu();
    bindMenuListeners();
    loadTiers();
    menuInput.focus?.();
  }
  function chooseModel(model) {
    const value = typeof model === 'string' ? model.trim() : '';
    if (value && !startModelNameOK(value)) return;
    if (value) { draft.model = value; draft.modelCli = cli.value; }
    else { draft.model = ''; draft.modelCli = ''; }
    closeModelMenu();
    remember();
    text.focus?.();
  }
  const onMenuKeyDown = (e) => {
    if (e.key !== 'Escape') return;
    e.preventDefault?.(); e.stopPropagation?.();
    closeModelMenu({ focus: true });
  };
  modelMenu.addEventListener('keydown', onMenuKeyDown);
  menuInput.addEventListener('keydown', (e) => {
    if (e.isComposing || e.keyCode === 229) return;
    if (e.key !== 'Enter') return;
    e.preventDefault?.(); e.stopPropagation?.();
    applyCustomModel();
  });
  function disposeModelMenu() {
    closeModelMenu();
    modelMenu.removeEventListener?.('keydown', onMenuKeyDown);
    menuObserver?.disconnect?.();
    menuObserver = null;
  }
  box._dispose = disposeModelMenu;
  function sync() {
    const p = profile();
    const reason = !p ? failed || (profiles ? '当前 CLI 不可用' : '') : levelBlocked(p, level.value);
    error.textContent = warning || reason;
    setup.hidden = !!p || !profiles && !failed;
    cli.title = p ? profileTitle(p) : cli.value;
    level.title = levelOf(level.value).hint;
    const explicit = explicitModel();
    const defaultName = profileDefaultModel(p);
    const shownModel = explicit || defaultName;
    modelLabel.textContent = shownModel || '默认模型';
    modelBtn.dataset.explicit = explicit ? 'true' : 'false';
    modelBtn.title = explicit
      ? `启动模型：${explicit}（显式选择，点击切换）`
      : (defaultName ? `CLI 默认模型：${defaultName}（点击切换）` : '未配置默认模型，点击选择启动模型');
    modelBtn.setAttribute('aria-label', `启动模型：${modelLabel.textContent}`);
    modelBtn.setAttribute('aria-expanded', String(modelPopoverOpen && !draft.pending));
    text.readOnly = cli.disabled = level.disabled = add.disabled = modelBtn.disabled = !!draft.pending;
    if (draft.pending && modelPopoverOpen) closeModelMenu();
    strip.inert = !!draft.pending;
    send.disabled = !p || !!reason || !!draft.pending || (!text.value.trim() && !draft.images.length);
    send.setAttribute('aria-busy', String(!!draft.pending));
  }
  function fill() {
    const groups = groupProfiles(profiles || [], recent);
    const selected = draft.cli || lastCLI(profiles || [], recent)?.name || groups.flatMap((g) => g.items).find((p) => p.available)?.name;
    const unownedModel = !!draft.model && !draft.modelCli && !draft.cli;
    cli.replaceChildren(...groups.map((g) => h('optgroup', { label: g.header },
      g.items.map((p) => h('option', { value: p.name, disabled: !p.available }, cliLabel(p.name))))));
    if (selected) cli.value = selected;
    if (cli.selectedIndex < 0) cli.prepend(h('option', { value: '', selected: true, disabled: true }, selected || (profiles || failed ? '选择 CLI' : '正在读取 CLI…')));
    // A model entered before the CLI catalog arrived has no owner yet; bind it
    // to the CLI the form settles on so switching CLI later still resets it.
    if (unownedModel && cli.value) draft.modelCli = cli.value;
    dropStaleModel();
    if (modelPopoverOpen) {
      if (menuCLI !== cli.value) closeModelMenu();
      else paintModelMenu();
    }
    sync();
  }
  function remember() {
    dropStaleModel();
    if (text.value || draft.images.length || cli.value !== initialCLI || level.value !== 'full' || draft.model) drafts.set(key, draft);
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
  cli.addEventListener('change', () => {
    if (draft.model && !(draft.modelCli || draft.cli)) { draft.model = ''; draft.modelCli = ''; }
    dropStaleModel();
    closeModelMenu();
    remember();
  });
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
    draft.pending = launch(cli.value, level.value, text.value, [...draft.images], explicitModel()).then((started) => {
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
    draft.model = '';
    draft.modelCli = '';
    closeModelMenu();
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
  if (typeof MutationObserver === 'function') {
    const doc = menuDocument();
    if (doc?.body) {
      menuObserver = new MutationObserver(() => { if (!box.isConnected) disposeModelMenu(); });
      menuObserver.observe(doc.body, { childList: true, subtree: true });
    }
  }
  return box;
}

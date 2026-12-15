// A draft belongs to the visible workspace context. Opening a shell, closing
// the dialog or repainting tabs leaves it in memory. Only a launch consumes it.
import { h, cliLabel, modKey, icon } from './util.js';
import { groupProfiles, lastCLI, levelBlocked, profileTitle } from './clis.js';
import { AUTONOMY, levelOf } from './autonomy.js';
import { cachedProfiles, refreshProfiles } from './profiles-cache.js';
import { bindImeGuard, createImeGuard } from './ime.js';

const drafts = new Map();

export function sessionStart({ hostID, wsID, ctx, cwd, recent, launch, valid, done, configure }) {
  const key = JSON.stringify([hostID, wsID, ctx, cwd]);
  const draft = drafts.get(key) || {};
  const text = h('textarea.start-input', { rows: 3, placeholder: '描述任务、提问，或粘贴一段报错…', 'aria-label': '新会话内容', spellcheck: 'false' });
  text.value = draft.text || '';
  const cli = h('select.start-cli', { 'aria-label': '启动 CLI' });
  const level = h('select.start-level', { 'aria-label': '启动权限' },
    AUTONOMY.map((l) => h('option', { value: l.id, title: l.hint }, l.label)));
  level.value = draft.level || 'full';
  const send = h('button.start-submit', { type: 'button', title: `发送并开始会话 (${modKey}Enter)`, 'aria-label': '发送并开始会话', onclick: submit },
    icon('send'));
  const error = h('div.start-warning', { role: 'status' });
  const setup = h('button.start-setup', { type: 'button', onclick: configure }, '配置 CLI…');
  const box = h('div.start-box', { dataset: { draft: 'off' } }, text,
    h('div.start-bar', cli, level, h('span.start-key', `${modKey}Enter`), send), error, setup);
  const ime = createImeGuard();
  bindImeGuard(text, ime);
  let profiles = cachedProfiles(hostID);
  let failed = '';
  const profile = () => profiles?.find((p) => p.name === cli.value && !p.hidden && p.available);
  function sync() {
    const p = profile();
    const reason = !p ? failed || (profiles ? '当前 CLI 不可用' : '') : levelBlocked(p, level.value);
    error.textContent = reason;
    setup.hidden = !!p || !profiles && !failed;
    cli.title = p ? profileTitle(p) : cli.value;
    level.title = levelOf(level.value).hint;
    text.readOnly = cli.disabled = level.disabled = !!draft.pending;
    send.disabled = !p || !!reason || !!draft.pending || !text.value.trim();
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
    if (text.value || cli.value !== initialCLI || level.value !== 'full') drafts.set(key, draft);
    else drafts.delete(key);
    draft.text = text.value;
    draft.cli = cli.value;
    draft.level = level.value;
    sync();
  }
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
      if (started) text.value = '';
      fill();
      if (started && valid()) done();
    });
  }
  function submit() {
    if (ime.composing || send.disabled || !valid()) return;
    remember();
    draft.pending = launch(cli.value, level.value, text.value).then((started) => {
      if (started) {
        drafts.delete(key);
        draft.text = '';
      }
      draft.pending = null;
      return started;
    });
    sync();
    observe();
  }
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

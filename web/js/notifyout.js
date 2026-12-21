// Off-machine notification targets (docs/api.md v1.39): 飞书群机器人 and
// generic webhooks. Server-owned state; the secret is never sent back, so an
// edit that leaves the secret field empty keeps the saved one.
import { h, icon, bus, asset, ensureStylesheet } from './util.js';
import { whenText } from './time-text.js';
import { apiFor, onLinkRecovery } from './api.js';
import { activeHostID } from './host-client.js';
import { modal, toast, keyboardFocusIn } from './ui.js';
import { showError } from './error-detail.js';
import { digestSettings } from './digest.js';
import { errorLine } from './error-model.js';
import { DIGEST, EVENTS, defaultEvents, previewEvents, previewRequest, createLatest, outboxStatusLabel, outboxTone, outboxCounts } from './notifyout-model.js';
const KIND = { lark: '飞书机器人', json: '通用 Webhook' };

let activeReload = null;
let activeSync = null;
let activeAbort = null;
let activeHost = null;
let visibilityBound = false;
let connBound = false;
let settingsBound = false;
// These listeners outlive every settings group. Define their closures at
// module scope so a shared activation context cannot retain the first list.
const reloadOnVisible = () => { if (document.visibilityState === 'visible') activeReload?.(); };
const reloadOnConnect = () => { activeReload?.(); };
const syncOnSettings = () => { activeSync?.(); };
function panelVisible(el) {
  if (!el?.isConnected) return false;
  for (let p = el; p; p = p.parentElement) if (p.hidden) return false;
  return true;
}

function kindLabel(kind) { return KIND[kind] || kind; }
function eventLabel(name) { return (EVENTS.find((e) => e[0] === name) || [name, name])[1]; }

// Settings group for the existing 通知 category.
export function notifyOutSettings() {
  ensureStylesheet('notifyout', asset('/css/notifyout.css'));
  activeAbort?.();
  const hostID = activeHostID();
  const hostApi = apiFor(hostID);
  let cache = { publicUrl: '', targets: [] };
  let reloadSeq = 0;
  let reloadCtl = null;
  let digestEl = null;
  let add = null;
  let loaded = false, loading = false, dirty = false, savingBase = false;

  const err = h('div.error-text', { role: 'alert' });
  const list = h('div.nw-list', h('div.nw-empty', '正在读取…'));
  const status = new Map();
  const base = h('input.text', { type: 'url', 'aria-label': 'Argo 外部地址', placeholder: 'https://argo.example.com', spellcheck: 'false' });
  const saveBase = h('button.btn.sm', { type: 'button', disabled: true }, '保存地址');
  function syncControls() {
    saveBase.disabled = !loaded || savingBase;
    if (add) {
      add.disabled = !loaded || cache.targets.length >= 5;
      add.title = loaded && cache.targets.length >= 5 ? '最多 5 个通知目标' : '';
    }
  }
  saveBase.addEventListener('click', async () => {
    if (!loaded || savingBase) return;
    savingBase = true;
    syncControls();
    try {
      const v = await saveTargets(cache.targets, base.value.trim());
      if (!group.isConnected) return;
      adopt(v);
      if (activeHostID() === hostID) toast('已保存外部地址');
    } catch (e) {
      if (group.isConnected) showError(err, e, '保存失败：');
    } finally {
      savingBase = false;
      if (group.isConnected) syncControls();
    }
  });

  async function reload() {
    const initial = !loaded;
    const seq = ++reloadSeq;
    reloadCtl?.abort();
    const ctl = reloadCtl = new AbortController();
    loading = true;
    dirty = false;
    try {
      const [v, st] = await Promise.all([hostApi.notifyTargets({ signal: ctl.signal }), hostApi.notifyStatus({ signal: ctl.signal })]);
      if (seq !== reloadSeq || !group.isConnected) return; // a newer reload/adopt owns the page now
      if (reloadCtl === ctl) reloadCtl = null;
      status.clear();
      for (const s of st?.targets || []) status.set(s.id, s);
      loaded = true;
      adopt(v, { refreshDigest: !initial });
      err.textContent = '';
    } catch (e) {
      if (seq !== reloadSeq || e?.name === 'AbortError' || !group.isConnected) return;
      if (reloadCtl === ctl) reloadCtl = null;
      loaded = false;
      syncControls();
      showError(err, e, '读取通知目标失败：');
      list.textContent = '';
      list.append(h('div.nw-empty', '暂时读不到通知目标。'));
    } finally {
      if (seq === reloadSeq) loading = false;
    }
  }

  function adopt(v, { refreshDigest = true } = {}) {
    // A save or test result is authoritative over any read started earlier.
    reloadSeq += 1;
    reloadCtl?.abort();
    reloadCtl = null;
    loading = false;
    loaded = true;
    cache = { publicUrl: v?.publicUrl || '', targets: Array.isArray(v?.targets) ? v.targets : [] };
    base.value = cache.publicUrl;
    render();
    // 每日回顾 selects from these same targets; refresh it in place.
    if (refreshDigest) digestEl?.dispatchEvent(new Event('digest-refresh'));
  }

  function render() {
    list.textContent = '';
    syncControls();
    if (!cache.targets.length) {
      list.append(h('div.nw-empty', '还没有通知目标。新建一个后，人不在电脑前时会收到飞书或 Webhook 提醒。'));
      return;
    }
    for (const t of cache.targets) list.append(row(t));
  }

  function row(t) {
    const st = status.get(t.id);
    const last = !st?.lastAt ? '最近一次：尚未发送'
      : st.lastOk ? `最近一次：${whenText(st.lastAt)} · 成功`
        : `最近一次：${whenText(st.lastAt)} · 失败：${st.lastError || '未知原因'}`;
    const queued = outboxCounts(st);
    const sw = h('button.nw-switch', {
      type: 'button', role: 'switch', 'aria-checked': t.enabled ? 'true' : 'false',
      title: t.enabled ? '点击停用' : '点击启用',
      onclick: async () => {
        if (!loaded) return;
        try {
          const v = await saveTargets(cache.targets.map((x) => (x.id === t.id ? { ...x, enabled: !t.enabled } : x)), cache.publicUrl);
          if (group.isConnected) adopt(v);
        } catch (e) { if (group.isConnected) showError(err, e, '切换失败：'); }
      },
    }, t.enabled ? '已启用' : '已停用');
    const test = h('button.btn.sm', {
      type: 'button', title: '同步发送一条测试消息',
      onclick: async () => {
        test.disabled = true;
        test.textContent = '发送中…';
        try {
          await hostApi.testNotifyTarget(t.id);
          if (activeHostID() === hostID) toast(`测试消息已发送到「${t.name}」`);
          basis(t.id, { ok: true, at: new Date().toISOString() });
        } catch (e) {
          const detail = e.body?.status ? `HTTP ${e.body.status}${e.body.code ? ` · 飞书错误码 ${e.body.code}` : ''}：` : '';
          if (group.isConnected) showError(err, e, `「${t.name}」测试失败：${detail}`);
          if (activeHostID() === hostID) toast(`「${t.name}」测试失败`, 'err');
          basis(t.id, { ok: false, at: new Date().toISOString(), error: `${detail}${errorLine(e)}` });
        } finally {
          test.disabled = false;
          test.textContent = '发送测试消息';
          if (group.isConnected) render();
        }
      },
    }, '发送测试消息');
    return h('div.nw-row' + (t.enabled ? '.on' : ''),
      h('div.nw-main',
        h('div.nw-title', h('span.nw-name', t.name), h('span.nw-kind', kindLabel(t.kind)),
          t.hasSecret && t.kind === 'lark' ? h('span.nw-kind', '已签名') : null,
          t.onlyWhenAway ? h('span.nw-kind', '仅离开时') : null),
        h('div.nw-events', t.events.map(eventLabel).join(' · ') || '未选择事件'),
        h('div.nw-last' + (st && st.lastAt && !st.lastOk ? '.bad' : ''), last),
        queued ? h('div.nw-last', queued) : null),
      h('div.nw-acts', sw, test,
        h('button.btn.sm', {
          type: 'button', title: '查看逐条投递记录，可手动重试失败项',
          'aria-label': `${t.name} 的投递记录`,
          onclick: () => history(t),
        }, '投递记录'),
        h('button.icon-btn', { type: 'button', title: '编辑', 'aria-label': `编辑 ${t.name}`, onclick: () => edit(t) }, icon('edit')),
        h('button.icon-btn', {
          type: 'button', title: '删除', 'aria-label': `删除 ${t.name}`,
          onclick: (e) => remove(t, e.currentTarget),
        }, icon('trash'))));
  }

  // feat/notify-outbox: the persisted per-record delivery history of one
  // target. A retry is a user action here (an Agent's call is a write-global
  // approval); it only requeues, so the modal stays open and reloads.
  async function history(t) {
    const list = h('div.nw-history', h('div.nw-empty', '正在读取…'));
    const err = h('div.error-text', { role: 'alert' });
    let seq = 0, closed = false;
    async function load() {
      if (closed) return;
      const n = ++seq;
      try {
        const v = await hostApi.notifyHistory({ target: t.id, limit: 100 });
        if (closed || n !== seq) return;
        err.textContent = '';
        list.textContent = '';
        const records = v?.records || [];
        if (!records.length) {
          list.append(h('div.nw-empty', '这个目标还没有投递记录。每条已决定外发的通知都会在这里留一条。'));
          return;
        }
        for (const r of records) list.append(historyRow(t, r, load, err));
      } catch (e) {
        if (closed || n !== seq) return;
        list.textContent = '';
        list.append(h('div.nw-empty', '暂时读不到投递记录。'));
        showError(err, e, '读取投递记录失败：');
      }
    }
    load();
    try {
      await modal({
        title: `「${t.name}」的投递记录`,
        body: h('div.nw-dialog',
          h('p.hint', '一条记录是一个事件对这个目标的一次外发决定；待投递和发送失败的项目可以立即重试，重试会再次向这个 webhook 发送消息。记录在 Argo 自己的状态目录里，不含目标地址或密钥。'),
          list, err),
        buttons: [
          { label: '刷新', onClick: async () => { await load(); return false; } },
          { label: '关闭', value: null, primary: true },
        ],
      });
    } finally {
      closed = true;
    }
  }

  function historyRow(t, r, reload, err) {
    const title = r?.payload?.title || r?.payload?.event || '通知';
    const meta = [
      whenText(r.created), eventLabel(r.payload?.event), outboxStatusLabel(r.status),
      r.attempts ? `尝试 ${r.attempts} 次` : '',
    ].filter(Boolean).join(' · ');
    const act = r.status === 'sent' ? null : h('button.btn.sm', {
      type: 'button', title: '立即重新排队并发送',
      onclick: async (e) => {
        const b = e.currentTarget;
        b.disabled = true;
        b.textContent = '重试中…';
        try {
          await hostApi.retryNotifyDelivery(r.id);
          if (activeHostID() === hostID) toast(`已重新排队到「${t.name}」`);
          await reload();
        } catch (e2) {
          showError(err, e2, '重试失败：');
        } finally {
          b.disabled = false;
          b.textContent = '立即重试';
        }
      },
    }, '立即重试');
    return h('div.nw-hist-row' + (r.status === 'sent' ? '.ok' : r.status === 'failed' ? '.bad' : ''),
      h('div.nw-hist-main',
        h('div.nw-hist-title', title),
        h('div.nw-hist-meta', meta),
        r.error ? h('div.nw-hist-err', r.error) : null),
      act);
  }

  // FT141-01: delete at once; 撤销 asks loomd to put the target back (it
  // keeps the removed one, secret included, for a minute; the page never has
  // the secret). The delivery history starts empty either way.
  async function remove(t, button) {
    if (!loaded) return;
    const focus = keyboardFocusIn(button); // the row is redrawn by adopt()
    try {
      const v = await saveTargets(cache.targets.filter((x) => x.id !== t.id), cache.publicUrl);
      if (group.isConnected) adopt(v);
    } catch (e) {
      if (group.isConnected) err.textContent = '删除失败：' + e.message;
      return;
    }
    toast(`已删除「${t.name}」`, '', { action: { label: '撤销', run: () => restore(t) }, focus });
  }
  async function restore(t) {
    try {
      const v = await hostApi.restoreNotifyTarget(t.id);
      if (group.isConnected) adopt(v);
      else if (activeHost === hostID) activeReload?.();
      toast(`已恢复「${t.name}」`);
    } catch (e) {
      if (e.status === 409) {
        toast(`「${t.name}」已经恢复过`, 'warn');
        if (group.isConnected) reload();
        else if (activeHost === hostID) activeReload?.();
        return;
      }
      const again = e.status === 404 ? `已超过撤销时间，需要重新新建「${t.name}」${t.hasSecret ? '并重新填写签名密钥' : ''}` : (e.body?.error || e.message);
      toast('撤销失败：' + again, 'err');
    }
  }

  // After a test the server status is the authority; update locally so the row
  // shows the result without waiting for a refetch.
  function basis(id, { ok, at, error }) {
    const prev = status.get(id) || { id };
    status.set(id, { ...prev, lastAt: at, lastOk: ok, lastError: error || '' });
  }

  async function saveTargets(targets, publicUrl) {
    const body = {
      publicUrl,
      targets: targets.map((t) => ({
        id: t.id, name: t.name, kind: t.kind, url: t.url, events: t.events,
        includeBody: t.includeBody, onlyWhenAway: t.onlyWhenAway, enabled: t.enabled,
        ...(t.pendingSecret !== undefined ? { secret: t.pendingSecret } : {}),
      })),
    };
    const v = await hostApi.updateNotifyTargets(body);
    // A one-shot secret write must not be replayed on the next save.
    for (const t of v.targets || []) delete t.pendingSecret;
    return v;
  }

  async function edit(t) {
    if (!loaded) return;
    const draft = t || { name: '', kind: 'json', url: '', events: defaultEvents(), includeBody: false, onlyWhenAway: true, enabled: true };
    const name = h('input.text', { value: draft.name, 'aria-label': '名称', placeholder: '例如：研发群机器人', spellcheck: 'false' });
    const kind = h('select.text', { 'aria-label': '类型' }, h('option', { value: 'json' }, '通用 Webhook'), h('option', { value: 'lark' }, '飞书群机器人'));
    kind.value = draft.kind;
    const url = h('input.text.code', { value: draft.url, 'aria-label': 'Webhook 地址', placeholder: 'https://…', spellcheck: 'false' });
    const secret = h('input.text', { type: 'password', 'aria-label': '签名密钥', placeholder: draft.hasSecret ? '已设置，留空保持不变' : '可选；飞书机器人开启签名时填写', spellcheck: 'false' });
    const clearSecret = h('input', { type: 'checkbox' });
    const includeBody = h('input', { type: 'checkbox', checked: draft.includeBody ? 'checked' : undefined });
    const away = h('input', { type: 'checkbox', checked: draft.onlyWhenAway ? 'checked' : undefined });
    const enabled = h('input', { type: 'checkbox', checked: draft.enabled ? 'checked' : undefined });
    const events = new Map();
    const evBox = h('div.nw-checks');
    for (const [id, label] of EVENTS) {
      const cb = h('input', { type: 'checkbox', checked: draft.events.includes(id) ? 'checked' : undefined });
      events.set(id, cb);
      evBox.append(h('label.nw-check', cb, label));
    }
    const localErr = h('div.error-text', { role: 'alert' });
    const secretRow = h('div.nw-secret', secret, h('label.nw-check', clearSecret, '清除已保存的密文'));
    // Only signed bot targets (kind lark) use a secret; the whole field, label included, hides.
    const secretField = h('div.nw-field', h('label', '签名密钥'), secretRow);
    const toggleKind = () => { secretField.hidden = kind.value !== 'lark'; };
    toggleKind();
    kind.addEventListener('change', toggleKind);
    // FT14-01: what this target would receive, rendered by loomd from the
    // unsaved choices. The last text stays until the new one arrives, so a
    // toggle never shows an empty or loading box.
    const previewEvent = h('select.text', { 'aria-label': '预览事件', dataset: { draft: 'off' } });
    const previewText = h('pre.nw-preview', { 'aria-live': 'polite', 'aria-label': '发出去的内容' }, '');
    // Not .error-text: that one belongs to the save result below.
    const previewErr = h('div.nw-preview-err', { role: 'alert' });
    const latest = createLatest();
    let previewCtl = null;
    let previewTimer = 0;
    let closed = false;
    const chosenEvents = () => [...events].filter(([, cb]) => cb.checked).map(([id]) => id);
    const fillPreviewEvents = () => {
      const want = previewEvents(chosenEvents());
      const keep = want.includes(previewEvent.value) ? previewEvent.value : want[0];
      previewEvent.replaceChildren(...want.map((id) => h('option', { value: id }, id === DIGEST ? '每日回顾' : eventLabel(id))));
      previewEvent.value = keep;
    };
    const refreshPreview = async () => {
      previewTimer = 0;
      if (closed) return;
      const n = latest.next();
      previewCtl?.abort();
      const ctl = previewCtl = new AbortController();
      try {
        const v = await hostApi.notifyPreview(previewRequest({
          kind: kind.value, includeBody: includeBody.checked, event: previewEvent.value,
          secretTyped: secret.value, hasSecret: draft.hasSecret, clearSecret: clearSecret.checked,
        }), { signal: ctl.signal });
        if (closed || !latest.current(n)) return;
        previewText.textContent = v.text;
        previewErr.textContent = '';
      } catch (e) {
        if (closed || !latest.current(n) || e?.name === 'AbortError') return;
        previewErr.textContent = '预览失败：' + e.message;
      }
    };
    const schedulePreview = () => {
      if (closed) return;
      if (previewTimer) clearTimeout(previewTimer);
      previewTimer = setTimeout(refreshPreview, 80);
    };
    for (const cb of events.values()) cb.addEventListener('change', () => { fillPreviewEvents(); schedulePreview(); });
    for (const el of [kind, includeBody, previewEvent, clearSecret]) el.addEventListener('change', schedulePreview);
    secret.addEventListener('input', schedulePreview);
    fillPreviewEvents();
    refreshPreview();
    let saving = false;
    try {
      await modal({
        title: t ? '编辑通知目标' : '新建通知目标',
        body: h('div.nw-dialog',
          h('div.nw-field', h('label', '名称'), name),
          h('div.nw-field', h('label', '类型'), kind),
          h('div.nw-field', h('label', 'Webhook 地址'), url),
          secretField,
          h('div.nw-field', h('label', '事件'), evBox),
          h('div.nw-field', h('label', '内容'), h('div.nw-opts',
            h('label.nw-check', includeBody, '附带摘要（问题、错误或结果，最多 300 字，令牌和密钥会打码）'),
            h('p.hint', '不勾时只发事件类型（如「Argo · Agent 等你回答」），每日回顾只发计数；勾选后带工作区名、Agent 标题和摘要，回顾包含当天所有 Agent 的标题。'),
            h('label.nw-check', away, '仅在我离开时发送'),
            h('label.nw-check', enabled, '启用'))),
          h('div.nw-field', h('label', '预览'), h('div.nw-preview-box', previewEvent, previewText, previewErr)),
          h('p.hint', '地址必须使用 https；本地回环地址（127.0.0.1 / localhost）可用 http。密钥只保存在 Argo 自己的配置目录，接口不会返回。'),
          localErr),
        buttons: [
          { label: '取消', value: null },
          {
            label: '保存', primary: true, onClick: async () => {
              // Save inside the dialog: a server rejection must keep what the
              // user typed (the old code closed first and lost the form).
              if (saving) return false;
              const chosen = [...events].filter(([, cb]) => cb.checked).map(([id]) => id);
              if (!name.value.trim()) { localErr.textContent = '请填写名称'; return false; }
              if (!url.value.trim()) { localErr.textContent = '请填写 Webhook 地址'; return false; }
              if (!chosen.length) { localErr.textContent = '至少选择一个事件'; return false; }
              const next = {
                id: t?.id, name: name.value.trim(), kind: kind.value, url: url.value.trim(), events: chosen,
                includeBody: includeBody.checked, onlyWhenAway: away.checked, enabled: enabled.checked,
              };
              if (kind.value === 'lark') {
                if (secret.value) next.pendingSecret = secret.value;
                else if (clearSecret.checked) next.pendingSecret = '';
              }
              const targets = t ? cache.targets.map((x) => (x.id === t.id ? { ...x, ...next } : x)) : [...cache.targets, next];
              saving = true;
              try {
                const v = await saveTargets(targets, cache.publicUrl);
                if (group.isConnected) adopt(v);
                return true;
              } catch (e) {
                showError(localErr, e, '保存失败：');
                return false;
              } finally { saving = false; }
            },
          },
        ],
      });
    } finally {
      closed = true;
      if (previewTimer) { clearTimeout(previewTimer); previewTimer = 0; }
      previewCtl?.abort();
      previewCtl = null;
    }
  }

  add = h('button.btn.primary', { type: 'button', disabled: true, onclick: () => edit(null) }, icon('plus'), '新建通知目标');
  const head = h('div.nw-head', h('div', h('h3', '通知外发'),
    h('p.settings-desc', '人不在电脑前时，把「等你回答 / 出错 / 任务结果」推到飞书群机器人或任意 Webhook。')),
    add);
  const group = h('div.set-group.nw-group', head,
    h('div.nw-base', h('div.nw-field', h('label', 'Argo 外部地址'), h('div.nw-base-row', base, saveBase)),
      h('p.hint', '可选。填写后，Agent 通知里会带回到该终端页面的链接；不填就不带链接。')),
    list, err);
  const digest = digestSettings();
  if (digest) { digestEl = digest; group.append(digest); }
  function requestReload() {
    if (!panelVisible(group)) { dirty = true; return; }
    reload();
  }
  function sync() {
    if (!panelVisible(group)) return;
    if ((!loaded && !loading) || dirty) reload();
  }
  // Keep the list in step when the page becomes visible again; never a
  // resident poller. One module-level listener serves every page open.
  activeHost = hostID;
  activeAbort = () => { reloadSeq++; reloadCtl?.abort(); reloadCtl = null; };
  activeReload = requestReload;
  activeSync = sync;
  if (!visibilityBound && typeof document !== 'undefined') {
    visibilityBound = true;
    document.addEventListener('visibilitychange', reloadOnVisible);
  }
  // D-reconnect: targets/status may have changed while the page was offline.
  // Keep the settings group honest without a resident poller.
  if (!connBound) {
    connBound = true;
    onLinkRecovery(reloadOnConnect);
  }
  if (!settingsBound) {
    settingsBound = true;
    bus.on('settings-visibility', syncOnSettings);
    bus.on('settings-category', syncOnSettings);
  }
  sync();
  return group;
}

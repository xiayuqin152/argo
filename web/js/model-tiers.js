import { h, put, basename } from './util.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { addSettingsSection } from './settings.js';
import { confirmDialog, modal } from './ui.js';
import { errorLine } from './error-model.js';
import { app, focusRef, stillFocused } from './state.js';
import { liveLeaders, rolesMessage } from './team-model.js';
import { deliver } from './delivery.js';
import { sendSummary } from './multisend-model.js';
import { RANKS, QUOTAS, SPEEDS, UNDO_MS, cleanTiers, tierSummary, newTier } from './model-tiers-model.js';

function modelTiersSection() {
  const host = activeHostID();
  const api = apiFor(host);
  const box = h('div.set-group', { role: 'group', 'aria-labelledby': 'model-tiers-h' },
    h('h3#model-tiers-h', '模型档位'),
    h('p.team-note', 'Lead 按任务难度自动选模型，不用再提醒安排 worker。角色决定职责与权限，档位决定 CLI 与模型；不限量档只看能力和速度。有安全且可派的待办时持续调度。'),
    h('p.team-note', '初始能力与速度来自公开模型资料，按 profile 的明确模型名推导；未识别的模型和账户额度标为未知。可按实际体验修改；模型留空使用 CLI 默认。不会自动测连通或消耗模型额度。'));
  const body = h('div'), status = h('div.team-msg', { role: 'status', 'aria-live': 'polite' });
  box.append(body, status);
  const visibleBox = () => {
    if (activeHostID() !== host || !box.isConnected) return false;
    for (let p = box; p; p = p.parentElement) if (p.hidden) return false;
    return true;
  };
  let rows = [], profiles = [], custom = false, busy = false, sending = false, previewing = false, loaded = false, undo = null, timer = null;
  const note = (text, error = false, canUndo = false, tell = false) => {
    status.className = 'team-msg' + (error ? ' err' : '');
    put(status, text);
    if (canUndo && undo) status.append(' ', h('button.btn.sm', { type: 'button', disabled: busy, onclick: undoReset }, '撤销'));
    const leaders = tell && activeHostID() === host ? liveLeaders(app.agents?.values()) : [];
    if (leaders.length) status.append(' ', h('button.btn.sm.model-tiers-tell', { type: 'button', disabled: busy || sending, onclick: async () => {
      if (busy || sending || !visibleBox()) return;
      const focus = focusRef();
      const stillHere = () => visibleBox() && stillFocused(focus);
      sending = true; enable();
      try {
        const table = (await api.runLeadPrompt(leaders[0].run)).roles;
        if (!stillHere()) return;
        const all = [];
        for (const a of leaders) {
          if (!stillHere()) return;
          all.push({ key: a.run, run: a.run, r: await deliver({ run: a.run, hostID: host, valid: stillHere, text: rolesMessage(table), submit: true, source: 'roles', when: 'auto', focus: false, notify: false }) });
        }
        if (stillHere()) note(sendSummary(all, run => run).state, all.some(x => !x.r.ok || x.r.unknown || x.r.pasted || x.r.native && x.r.native.state !== 'accepted'));
      } catch (e) { if (stillHere()) note('读取档位表失败：' + errorLine(e), true); }
      finally { sending = false; enable(); }
    } }, '发给正在运行的主 Agent'));
  };
  const accept = (r) => { rows = r.tiers || []; custom = !!r.custom; loaded = true; };
  const save = async () => {
    undo = null; clearTimeout(timer);
    busy = true; render();
    try { accept(await api.saveModelTiers(cleanTiers(rows))); render(); note('已保存。新任务立即使用当前表；正在运行的主 Agent 保留启动时的表。', false, false, true); }
    catch (e) { note('保存失败：' + errorLine(e), true); }
    finally { busy = false; enable(); }
  };
  async function undoReset() {
    if (!undo || busy) return;
    const before = undo;
    busy = true; enable();
    try {
      accept(await api.saveModelTiers(before)); undo = null; clearTimeout(timer);
      render(); note('已撤销：恢复为之前的模型档位表', false, false, true);
    } catch (e) { note('撤销失败：' + errorLine(e), true, true); }
    finally { busy = false; enable(); }
  }
  const reset = async () => {
    if (!await confirmDialog('恢复默认模型档位？', '当前表会由已发现的 CLI 配置重新推导；原 model-tiers.json 改名留底。之后 15 秒内可以撤销。', { ok: '恢复默认', danger: true })) return;
    const before = custom ? cleanTiers(rows) : null;
    busy = true; enable();
    try {
      const r = await api.resetModelTiers(); accept(r); undo = before; clearTimeout(timer);
      render(); note('已恢复默认模型档位' + (r.backup ? `，原表留底为 ${basename(r.backup)}` : '') + (undo ? '（15 秒内可以撤销）' : ''), false, !!undo, true);
      if (undo) timer = setTimeout(() => { undo = null; if (box.isConnected && activeHostID() === host) note('已恢复默认模型档位', false, false, true); }, UNDO_MS);
    } catch (e) { note('恢复失败：' + errorLine(e), true); }
    finally { busy = false; enable(); }
  };
  const preview = async () => {
    if (previewing) return;
    previewing = true; enable();
    try {
      const d = await api.defaultModelTiers();
      if (!visibleBox()) return;
      await modal({ title: '默认模型档位（只看，不会改动）', center: true,
        body: h('div', d.tiers.length ? d.tiers.map((t) => h('p.team-note', tierSummary(t), h('br'), `擅长：${t.strengths}；短板：${t.weaknesses}；适合：${t.suitable}`)) : h('p', '没有可用的 Claude 系或 Codex 系 CLI 配置。')),
        buttons: [{ label: '关闭', value: null }] });
    } catch (e) { if (visibleBox()) note('读取默认表失败：' + errorLine(e), true); }
    finally { previewing = false; enable(); }
  };
  const enable = () => {
    for (const el of box.querySelectorAll('input, select, button')) {
      el.disabled = busy || (el.classList?.contains('model-tiers-tell') && sending) || (el.classList?.contains('model-tiers-preview') && previewing);
    }
  };
  function render() {
    body.textContent = '';
    if (!loaded) return;
    const list = h('div.model-tier-list');
    rows.forEach((r, i) => {
      const summary = h('summary', tierSummary(r));
      const fields = h('div.model-tier-fields');
      const add = (key, label, choices, max = 200) => {
        const input = choices ? h('select', choices.map(([value, text]) => h('option', { value, selected: String(value) === String(r[key]) }, text)))
          : h('input', { type: 'text', value: r[key], maxlength: max, spellcheck: 'false' });
        input.setAttribute('aria-label', `档位 ${i + 1} 的${label}`);
        input.dataset.field = key;
        input.addEventListener(choices ? 'change' : 'input', () => { r[key] = key === 'rank' ? Number(input.value) : input.value; summary.textContent = tierSummary(r); });
        fields.append(h('label', h('span', label), input));
      };
      add('id', 'ID', null, 160);
      const clis = profiles.map((p) => [p.name, p.name + (p.available === false ? '（未安装）' : '')]);
      if (!clis.some(([name]) => name === r.cli)) clis.unshift([r.cli, r.cli || '请选择 CLI']);
      add('cli', 'CLI', clis); add('model', '模型');
      add('rank', '能力', RANKS); add('quota', '额度', QUOTAS); add('speed', '速度', SPEEDS);
      add('strengths', '擅长'); add('weaknesses', '短板'); add('suitable', '适合的活');
      const details = h('details.model-tier', { open: !r.id }, summary, fields,
        r.problem ? h('p.team-note.warn', r.problem) : null,
        h('button.btn.sm', { type: 'button', 'aria-label': `删除档位 ${i + 1}`, onclick: () => { rows.splice(i, 1); render(); } }, '删除档位'));
      list.append(details);
    });
    body.append(list, h('div.team-actions',
      h('button.btn.sm', { type: 'button', onclick: () => { rows.push(newTier(profiles[0]?.name)); render(); body.querySelector('.model-tier:last-child input')?.focus(); } }, '添加档位'),
      h('button.btn.sm.primary', { type: 'button', onclick: save }, '保存档位'),
      custom ? h('button.btn.sm', { type: 'button', onclick: reset }, '恢复默认') : null,
      h('button.btn.sm.model-tiers-preview', { type: 'button', onclick: preview }, '先看看默认表')));
    enable();
  }
  note('正在读取…');
  Promise.all([api.modelTiers(), api.profiles()]).then(([r, p]) => {
    accept(r); profiles = (p || []).filter((p) => p.engine === 'claude' || p.engine === 'codex'); render(); note(custom ? '已使用自定义模型档位' : '当前是按 CLI 配置推导的默认档位');
  }, (e) => note('读取失败：' + errorLine(e), true));
  return box;
}
addSettingsSection('agent', modelTiersSection);

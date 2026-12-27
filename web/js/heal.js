// v1.25 upstream-error self-heal: a card in the Agent drawer that matches the
// error's original text against the user's editable rules and runs one only
// when clicked. Commands are argument arrays (healrules.js), never shell
// lines. Output stays in the card; 「续跑」 claims a resume from loomd for the
// same Agent (resume-claim.js), which writes its sentence once per error and
// never into a dialog (D69, BG196-01).
import { h, icon } from './util.js';
import { apiFor, api } from './api.js';
import { activeHostID, HostScopedMap } from './host-client.js';
import { modal, toast, toastError } from './ui.js';
import { writeTo, focusTerminal } from './terminals.js';
import { matchingHealRules, commandsToText, textToCommands, ruleError, cardRules, sameErrorAgents } from './healrules.js';
import { showError } from './error-detail.js';
import { app } from './state.js';
import { claimResume } from './resume-claim.js';
import { resumeRefusal } from './usage.js';
import { errorLine } from './error-model.js';
import { failureContext } from './failure-diagnostics-model.js';
// Rules, results and running state belong to the host that owns the run.
const rulesByHost = new Map(); // host -> {data, promise}
const allResults = new HostScopedMap(); // run -> last heal Result (or {error})
const allBusy = new HostScopedMap();    // run -> true while a rule runs
// In-flight /api/heal/latest reads, keyed by run within the host that owns it.
// Only a read that returns a result is settled permanently (allResults): an
// empty read stays retryable so a card created after an external/automatic
// heal (a rule run by another window or by loomd itself) still sees it. This
// is an on-demand read at card render, never a timer or a polling loop.
const latestByHost = new HostScopedMap(); // run -> Promise
const rulesOf = (hostID) => rulesByHost.get(hostID)?.data || null;
const unpicked = new HostScopedMap();

function ensureRules(force = false, hostID = activeHostID()) {
  if (force) rulesByHost.delete(hostID);
  let r = rulesByHost.get(hostID);
  if (r?.data) return Promise.resolve(r.data);
  if (!r) { r = {}; rulesByHost.set(hostID, r); }
  if (!r.promise) {
    r.promise = apiFor(hostID).healRules().then((d) => {
      r.data = { rules: d?.rules || [], defaults: d?.defaults || [], views: d?.views || [], builtin: d?.builtin !== false };
      return r.data;
    }).catch((e) => { r.promise = null; throw e; });
  }
  return r.promise;
}
export function clearHealRulesCache() { rulesByHost.delete(activeHostID()); }

// Returns the latest heal result for `run`. Concurrent cards for the same
// host+run share one in-flight request (de-dup), but an empty response does
// not pin the run: the next card reads again, so a rule completed elsewhere
// after the first empty read is still observed. No timer, no polling — reads
// happen only when a card is rendered.
function ensureLatest(run, hostID) {
  if (!run) return Promise.resolve();
  const inflight = latestByHost.bound(hostID);
  const going = inflight.get(run);
  if (going) return going;
  const p = apiFor(hostID).healLatest(run).then((d) => {
    if (d?.result) allResults.bound(hostID).set(run, d.result);
  }).catch(() => { /* the card keeps showing its rules; a later card retries */ })
    .finally(() => { inflight.delete(run); });
  inflight.set(run, p);
  return p;
}

const exitText = (r) => (r.exitCode === 0 ? '成功' : r.exitCode > 0 ? `失败（退出码 ${r.exitCode}）` : '失败');

// The card for one error. Returns null when there is nothing to show.
export function healCard(a, errorText = '') {
  if (!a || a.state !== 'error') return null;
  const text = String(errorText || a.error || '');
  const diagnostics = { error: { message: text }, prefix: 'Agent 失败：', context: failureContext({ ...a, workspace: a.ws }) };
  const box = h('div.heal', { 'aria-label': '上游错误一键自愈' });
  const hostID = a.hostID || activeHostID();
  const results = allResults.bound(hostID), busy = allBusy.bound(hostID);
  let rulesError = '';
  const render = () => {
    box.textContent = '';
    // A heal result from an earlier failure must not hide the rules for a new
    // error (the run can fail, recover, then fail again).
    const stateAt = Date.parse(a.stateStartedAt || '') || 0;
    let result = results.get(a.run);
    if (result && stateAt && result.finished && Date.parse(result.finished) < stateAt) {
      results.delete(a.run);
      result = undefined;
    }
    const running = busy.get(a.run) === true;
    box.append(h('div.heal-head', icon('bolt'), h('b', '一键自愈'),
      text ? h('button.btn.sm.failure-diagnostics-open', { type: 'button', title: '整理这次失败的脱敏诊断文本',
        onclick: () => { void import('./failure-diagnostics.js').then((m) => m.openFailureDiagnostics(diagnostics)).catch((e) => toastError('打开失败诊断：', e)); } }, '复制诊断…') : null,
      result || running ? null : h('button.btn.sm', { type: 'button', onclick: () => editHealRulesDialog().then(() => { rulesError = ''; render(); }) }, icon('settings'), '规则…')));
    box.append(h('pre.heal-error', { title: 'Agent 记录的原始错误' }, text || '没有拿到错误的原始文本；错误详情见终端。'));
    if (running) box.append(h('div.heal-now', '正在执行自愈命令…'));
    if (rulesError) box.append(h('div.error-text', { role: 'alert' }, rulesError));
    if (!result && !running) {
      const rulesData = rulesOf(hostID);
      if (!rulesData) {
        box.append(h('div.heal-now', '正在读取规则…'));
      } else {
        const rules = cardRules(text, rulesData);
        if (!rules.length) {
          box.append(h('div.heal-now', rulesData.rules.length ? '没有规则匹配这段错误。' : '还没有自愈规则。',
            ' ', h('button.btn.sm', { type: 'button', onclick: () => editHealRulesDialog().then(() => { rulesError = ''; render(); }) }, '编辑规则…')));
        } else {
          for (const { rule, view, available } of rules) {
            box.append(h('div.heal-rule',
              h('div.heal-desc', h('b', rule.description || rule.id), rule.timeoutSeconds ? h('span.sub', `${rule.timeoutSeconds} 秒超时`) : null),
              h('code.heal-cmd', { title: view?.path || '' }, (rule.command || []).join(' ')),
              h('button.btn.sm.primary', {
                type: 'button', disabled: running || !available || undefined, title: available ? '' : '这台机器上找不到这个命令',
                onclick: () => runRule(a, rule, render),
              }, available ? '执行' : '命令未找到')));
          }
        }
      }
    }
    if (result) {
      box.append(h('div.heal-result',
        h('div.heal-status', h('b', exitText(result)),
          h('span.sub', (result.command || []).join(' ')), result.truncated ? h('span.sub', '输出已截断') : null),
        result.error ? h('div.error-text', result.error) : null,
        h('pre.heal-out', { 'aria-label': '自愈命令输出' }, result.output || '（没有输出）'),
        h('div.heal-actions',
          h('button.btn.sm.primary', { type: 'button', onclick: () => continueAgent(a) }, icon('send'), '续跑'),
          h('button.btn.sm', { type: 'button', onclick: () => { results.delete(a.run); render(); } }, '收起结果')),
        result.exitCode === 0 ? sameErrorBlock(a, result, render) : null));
    }
  };
  render();
  ensureRules(false, hostID).then(() => { rulesError = ''; render(); }).catch((e) => { rulesError = '读取自愈规则失败：' + errorLine(e); render(); });
  ensureLatest(a.run, hostID).then(() => render());
  return box;
}

async function runRule(a, rule, render) {
  const hostID = a.hostID || activeHostID();
  const results = allResults.bound(hostID), busy = allBusy.bound(hostID);
  busy.set(a.run, true);
  render();
  try {
    const res = await apiFor(hostID).healRun(rule.id, a.run);
    results.set(a.run, res);
    toast(res.exitCode === 0 ? `自愈命令完成：${rule.description || rule.id}` : `自愈命令结束（退出码 ${res.exitCode}）`, res.exitCode === 0 ? 'ok' : 'warn');
  } catch (e) {
    results.set(a.run, { rule: rule.id, command: rule.command, exitCode: -1, output: '', error: errorLine(e), started: '', finished: '' });
    toastError('自愈命令失败：', e);
  } finally {
    busy.delete(a.run);
    render();
  }
}

// 「续跑」 after the fix claims the error like the drawer's button
// (resume-claim.js): loomd writes its resume sentence once per error, never
// into a dialog, so this cannot add a second one to its own automatic
// resume or another window's (BG222-02, BG234-02).
async function continueAgent(a) {
  const r = await claimResume(a);
  if (r.sent) toast(`已向 ${a.title || a.profile || 'Agent'} 发送续跑`, 'ok');
  else toast(resumeRefusal(r), r.reason === 'failed' ? 'err' : 'warn');
}
// FT163-01: the command fixed the shared cause (an upstream hiccup stops
// several Agents at once), so the others stopped on it are listed, all
// ticked, and 「全部续跑」 claims each one's resume like 续跑.
function sameErrorBlock(a, result, render) {
  // The rule data belongs to the host the healed Agent came from, never the
  // host the page happens to focus now.
  const hostID = a.hostID || activeHostID();
  const rule = rulesOf(hostID)?.rules.find((r) => r.id === result.rule);
  const wsMap = typeof app.agentsByWs?.bound === 'function' ? app.agentsByWs.bound(hostID) : app.agentsByWs;
  const all = [...(wsMap?.values() || [])].flat();
  const others = sameErrorAgents(all, a.run, rule, result.started);
  if (!others.length) return null;
  const unpickedMap = typeof unpicked?.bound === 'function' ? unpicked.bound(hostID) : unpicked;
  const off = unpickedMap.get(a.run) || new Set();
  unpickedMap.set(a.run, off);
  const picked = others.filter((x) => !off.has(x.run)).map((x) => (x.hostID ? x : { ...x, hostID }));
  const name = (x) => x.title || x.profile || x.run;
  return h('div.heal-batch', { role: 'group', 'aria-label': '同样出错的 Agent' },
    h('div.heal-batch-head', `同样停在这条错误上的还有 ${others.length} 个 Agent`),
    h('ul.heal-batch-list', others.map((x) => h('li', h('label',
      h('input', { type: 'checkbox', checked: !off.has(x.run), onchange: (e) => { if (e.target.checked) off.delete(x.run); else off.add(x.run); render(); } }),
      ' ', name(x))))),
    h('div.heal-actions', h('button.btn.sm', { type: 'button', disabled: !picked.length || undefined, onclick: () => continueAll(picked) },
      icon('send'), `全部续跑（${picked.length} 个）`)));
}

async function continueAll(list) {
  let sent = 0;
  const refused = [];
  for (const x of list) {
    const r = await claimResume(x);
    if (r.sent) sent++;
    else refused.push(`${x.title || x.profile || x.run}：${resumeRefusal(r)}`);
  }
  if (sent) toast(`已向 ${sent} 个 Agent 发送续跑`, 'ok');
  if (refused.length) toast(refused.join('；'), 'warn');
}

// Settings › 出错与续跑 › 上游错误自愈 › 编辑规则. Only user edits, no execution here.
export async function editHealRulesDialog() {
  const hostID = activeHostID();
  let data;
  try { data = await ensureRules(true, hostID); }
  catch (e) { if (activeHostID() === hostID) toastError('读取自愈规则失败：', e); return false; }
  if (activeHostID() !== hostID) return false;
  let nextId = 1;
  const rows = [];
  const list = h('div.heal-edit-list');
  const err = h('div.error-text', { role: 'alert' });
  const addRow = (rule) => {
    const id = rule?.id || `rule-${Date.now().toString(36)}-${nextId++}`;
    const match = h('input.text.code', { value: rule?.match || '', placeholder: '例如 429|529|overloaded', spellcheck: 'false', 'aria-label': '错误匹配正则' });
    const desc = h('input.text', { value: rule?.description || '', placeholder: '这条规则做什么（显示在卡片上）', 'aria-label': '说明' });
    const cmd = h('textarea.text.code', { rows: '2', spellcheck: 'false', 'aria-label': '命令参数，每行一个', placeholder: '第一行是可执行文件，其余每个参数一行' }, commandsToText(rule?.command));
    const timeout = h('input.num', { type: 'number', min: '1', max: '600', value: rule?.timeoutSeconds || 120, 'aria-label': '超时秒数' });
    const row = { id, match, desc, cmd, timeout };
    const missing = (data.views || []).some((v) => v.id === id && v.available === false);
    const el = h('div.heal-edit-row', { dataset: { draftRow: id } }, // drafts restore by rule id (BG93-01)
      h('div.heal-edit-head', h('code', id), missing ? h('span.hint', '这台机器没有该命令') : null, h('button.icon-btn', { type: 'button', title: '删除这条规则', 'aria-label': '删除规则', onclick: () => { const i = rows.indexOf(row); if (i >= 0) rows.splice(i, 1); el.remove(); } }, icon('x'))),
      h('div.form-row', h('label', '说明'), desc),
      h('div.form-row', h('label', '匹配'), match, h('div.hint', '对错误原文做不区分大小写的正则匹配；匹配上才在卡片上出现「执行」。')),
      h('div.form-row', h('label', '命令（参数数组）'), cmd, h('div.hint', '不经过 shell：每行是一个参数，$、引号和分号都按字面传参。')),
      h('div.form-row', h('label', '超时（秒）'), timeout));
    rows.push(row);
    list.append(el);
  };
  const paint = (rules) => {
    rows.length = 0;
    list.textContent = '';
    for (const rule of rules) addRow(rule);
    if (!rules.length) list.append(h('div.hint', '没有规则。可以「恢复示例」或添加一条。'));
  };
  paint(data.rules);
  const body = h('div',
    h('p.hint', '规则只在你在错误卡片上点击「执行」时才运行；Argo 不会自动执行。内置示例不会自动运行。'),
    list,
    h('div.heal-edit-actions',
      h('button.btn.sm', { type: 'button', onclick: () => { if (!rows.length) list.textContent = ''; addRow(null); } }, icon('plus'), '添加规则'),
      h('button.btn.sm', { type: 'button', onclick: () => paint(data.defaults || []) }, icon('refresh'), '恢复示例')),
    err);
  const saved = await modal({
    title: '上游错误自愈规则', draftKey: 'heal-rules',
    body,
    buttons: [
      { label: '取消', value: null },
      { label: '保存', primary: true, onClick: async () => {
        err.textContent = '';
        const rules = [];
        for (const row of rows) {
          const rule = {
            id: row.id,
            match: row.match.value.trim(),
            description: row.desc.value.trim(),
            command: textToCommands(row.cmd.value),
            timeoutSeconds: Number(row.timeout.value) || 0,
          };
          const msg = ruleError(rule);
          if (msg) {
            err.textContent = `${rule.description || rule.id}：${msg}`;
            (msg.includes('匹配') ? row.match : msg.includes('命令') ? row.cmd : row.timeout).focus();
            return false;
          }
          rules.push(rule);
        }
        try {
          await apiFor(hostID).saveHealRules(rules);
          rulesByHost.delete(hostID);
          toast(rules.length ? `已保存 ${rules.length} 条自愈规则` : '已清空自愈规则');
          return true;
        } catch (e) {
          showError(err, e);
          return false;
        }
      } },
    ],
  });
  return saved === true;
}

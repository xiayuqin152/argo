import test from 'node:test';
import assert from 'node:assert/strict';
import { openPage } from '../browser-agent-page.mjs';
import { serveTwo } from '../browser-fixtures.mjs';
import { formPages } from '../browser-form-fixture.mjs';

// What a write returns about the page (BrowserAutomation.execute: observers
// on, act, effects, notices), against loom-agent.js in real Chromium.
let servers, page;
test.before(async () => { servers = await serveTwo(() => formPages()); page = await openPage(); });
test.after(async () => { await page?.close(); await servers?.close(); });

const url = (rerender = false) => servers.A.origin + '/form' + (rerender ? '?rerender=1' : '');
const settle = () => page.evaluate('new Promise(r => setTimeout(r, 60))');
async function write(act, skipRef = '') {
  const marks = await page.frames.feedbackStart();
  await act();
  await settle();
  const effect = await page.frames.effectsFinish(marks, skipRef);
  const notices = await page.frames.feedbackFinish(marks);
  return { effect, notices };
}
const find = async (q) => { const r = await page.find(q); assert.equal(r.matches.length, 1, JSON.stringify(r)); return r.matches[0].ref; };
async function click(ref) {
  const at = await page.frames.actionPoint(ref, 'click', 500);
  assert.equal(at.ok, true, JSON.stringify(at));
  await page.click(at);
  return at;
}
const clickWrite = (ref) => write(() => click(ref));
async function fill(ref, text) {
  const at = await page.frames.actionPoint(ref, 'fill', 500);
  assert.equal(at.ok, true, JSON.stringify(at));
  const state = await page.call(ref, 'fillPrepare', text);
  await page.insertText(text);
  return page.call(ref, 'fillVerify', text, state.before);
}
const fillWrite = (ref, text) => write(() => fill(ref, text), ref);
const named = (list, role, name) => list.find((x) => x.role === role && x.name === name);

async function openDialog(rerender = false) {
  await page.goto(url(rerender));
  const { effect } = await clickWrite(await find({ role: 'button', name: '新建任务', exact: true }));
  return effect;
}

test('opening a dialog returns its fields and buttons with refs that work at once', async () => {
  const effect = await openDialog();
  const [dialog] = effect.dialogs.opened;
  assert.equal(dialog.role, 'dialog'); assert.equal(dialog.name, '新建任务');
  for (const [role, name] of [['textbox', '任务名称'], ['textbox', '负责人'], ['textbox', '备注'], ['combobox', '任务类型'], ['combobox', '区域']]) {
    assert.ok(named(dialog.fields, role, name), `${role} ${name}: ${JSON.stringify(dialog.fields)}`);
  }
  assert.deepEqual(dialog.buttons.map((b) => b.name), ['取消', '提交']);
  assert.ok(dialog.text.includes('新建任务'));
  // The refs come without a snapshot: fill through one.
  const name = named(dialog.fields, 'textbox', '任务名称').ref;
  assert.equal((await fill(name, '每日汇总任务')).value, '每日汇总任务');
  assert.equal(await page.evaluate("document.getElementById('name').value"), '每日汇总任务');
});

test('a write that changes nothing reports no effect; fill leaves its own value to its reply', async () => {
  const effect = await openDialog();
  const name = named(effect.dialogs.opened[0].fields, 'textbox', '任务名称').ref;
  const owner = named(effect.dialogs.opened[0].fields, 'textbox', '负责人').ref;
  const filled = await fillWrite(name, '每日汇总任务');
  assert.deepEqual(filled.effect, {}, 'the filled field is in fill\'s own reply');
  // Another field the fill touched would show: only the skipped ref is silent.
  const other = await write(() => fill(owner, '李四'), name);
  assert.deepEqual(other.effect.changed.map((c) => c.name), ['负责人']);
  assert.equal(other.effect.changed[0].value, '李四');
  // A click on a heading changes nothing.
  assert.deepEqual((await clickWrite(await find({ role: 'heading', name: '任务中心', exact: true }))).effect, {});
});

test('a custom dropdown: options with refs on open, the shown value after choosing', async () => {
  const effect = await openDialog();
  const type = named(effect.dialogs.opened[0].fields, 'combobox', '任务类型').ref;
  const open = (await clickWrite(type)).effect;
  assert.equal(open.options.total, 3);
  assert.deepEqual(open.options.items.map((o) => o.name), ['批处理', '流式', '定时']);
  const expanded = named(open.changed, 'combobox', '任务类型');
  assert.equal(expanded.expanded, true);
  const choose = open.options.items[1].ref;
  const chosen = (await clickWrite(choose)).effect;
  const shown = named(chosen.changed, 'combobox', '任务类型');
  assert.equal(shown.value, '流式'); assert.equal(shown.expanded, false);
  assert.equal(chosen.options, undefined, 'the closed list is not an effect');
});

test('a native select reports what the page now has selected', async () => {
  const effect = await openDialog();
  const region = named(effect.dialogs.opened[0].fields, 'combobox', '区域').ref;
  const { effect: after } = await write(() => page.call(region, 'select', ['华东']));
  const row = named(after.changed, 'combobox', '区域');
  assert.deepEqual(row.selected, ['华东']);
});

test('validation errors come back with the field ref and the page\'s own message', async () => {
  const effect = await openDialog();
  const fields = effect.dialogs.opened[0];
  const name = named(fields.fields, 'textbox', '任务名称').ref;
  await fill(name, '汇总');
  const submit = fields.buttons.find((b) => b.name === '提交').ref;
  const { effect: failed } = await clickWrite(submit);
  assert.equal(failed.errors.length, 1);
  assert.equal(failed.errors[0].name, '任务名称'); assert.equal(failed.errors[0].message, '名称至少 4 个字符');
  assert.equal(failed.errors[0].ref, name, 'the ref is the one the Agent already holds');
  assert.deepEqual(failed.buttons.map((b) => b.name), ['取消', '提交'], 'the form\'s buttons come back with the error');
  assert.equal(failed.buttons.find((b) => b.name === '提交').ref, submit);
  assert.equal(failed.dialogs, undefined, 'the dialog is still open');
  // Correct it with that ref and submit again: the dialog closes, the page says so.
  await fill(failed.errors[0].ref, '每日汇总任务');
  const { effect: done, notices } = await clickWrite(submit);
  assert.deepEqual(done.dialogs.closed, [{ role: 'dialog', name: '新建任务' }]);
  assert.ok(notices.some((n) => n.role === 'status' && n.text === '任务已创建：每日汇总任务（请选择）'), JSON.stringify(notices));
  assert.deepEqual(await page.evaluate('submits.map(s => s.name)'), ['每日汇总任务']);
});

test('a secret field is reported as changed but never echoed', async () => {
  await openDialog();
  await page.evaluate(`const host = document.getElementById('fields');
    const add = (type, label, extra = {}) => { const i = Object.assign(document.createElement('input'), { type, ...extra }); i.setAttribute('aria-label', label); host.append(i); };
    add('password', '登录密码'); add('text', '验证码', { autocomplete: 'one-time-code' }); add('checkbox', '同意');`);
  const { effect } = await write(() => page.evaluate(`for (const i of document.querySelectorAll('#fields input[type=password], #fields input[autocomplete]')) i.value = 'hunter2-secret';
    document.querySelector('#fields input[type=checkbox]').checked = true;`));
  assert.ok(!JSON.stringify(effect).includes('secret'), JSON.stringify(effect));
  assert.equal(effect.changed.filter((c) => c.masked).length, 2);
  assert.equal(named(effect.changed, 'checkbox', '同意').checked, true);
});

test('after a re-render the old refs are stale: click is found again by role+name, consumed and fill refs get candidates', async () => {
  const effect = await openDialog(true);
  const dialog = effect.dialogs.opened[0];
  const name = named(dialog.fields, 'textbox', '任务名称').ref;
  const submit = dialog.buttons.find((b) => b.name === '提交').ref;
  await fill(name, '汇总');
  const { effect: failed } = await clickWrite(submit);
  assert.equal(failed.errors[0].name, '任务名称');
  // The inputs were re-mounted during the submit: the error row already carries
  // the live element's ref, which works right away.
  const live = failed.errors[0].ref;
  assert.notEqual(live, name);
  // The old ref is gone. fill is never retargeted by itself, but the error
  // lists the live candidates with refs.
  const message = await page.frames.actionPoint(name, 'fill', 200).then(() => '', (e) => e.message);
  assert.match(message, /页面已变化，请重新 snapshot/);
  assert.match(message, /页面上现有同名控件/);
  assert.equal(/textbox "任务名称" \[ref=([^\]]+)\]/.exec(message)?.[1], live, message);
  assert.equal((await fill(live, '每日汇总任务')).value, '每日汇总任务');
  // The re-mounted form's buttons came back with the error: submit is live again.
  assert.equal(failed.buttons.length, 2);
  assert.notEqual(failed.buttons.find((b) => b.name === '提交').ref, submit);
  // The buttons were re-mounted too. Cancel was never used: click finds it
  // again by its unique role+name and says so.
  const cancel = dialog.buttons.find((b) => b.name === '取消').ref;
  const at = await page.frames.actionPoint(cancel, 'click', 500);
  assert.equal(at.ok, true);
  assert.equal(at.relocated.via, 'role+name'); assert.equal(at.relocated.from, cancel);
  assert.equal(at.relocated.role, 'button'); assert.equal(at.relocated.name, '取消');
  // Submit already took a click: it is not retargeted, the live one is listed.
  const refused = await page.frames.actionPoint(submit, 'click', 500).then(() => '', (e) => e.message);
  assert.match(refused, /已提交过写操作，不重定位/);
  const liveSubmit = /button "提交" \[ref=([^\]]+)\]/.exec(refused)?.[1];
  assert.ok(liveSubmit && liveSubmit !== submit, refused);
  assert.equal(await page.evaluate('submits.length'), 0, 'nothing was clicked for the Agent');
  await click(liveSubmit);
  await settle();
  assert.deepEqual(await page.evaluate('submits.map(s => s.name)'), ['每日汇总任务']);
});

test('twin buttons are never "the one left": the stale ref asks for a snapshot', async () => {
  await openDialog(true);
  // The submit button has a same-named twin when its ref is issued.
  await page.evaluate(`document.getElementById('buttons').append(Object.assign(document.createElement('button'), { type: 'button', id: 'submit2', textContent: '提交' }))`);
  const both = await page.find({ role: 'button', name: '提交', exact: true });
  assert.equal(both.matches.length, 2);
  await page.evaluate("document.getElementById('submit').remove()");
  await assert.rejects(page.frames.actionPoint(both.matches[0].ref, 'click', 200), /不重定位.*snapshot/);
  assert.equal(await page.evaluate("submits.length"), 0);
});

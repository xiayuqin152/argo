// A "create task" page with a modal form, the shape of the internal-platform
// form the efficiency work was measured on: a button opens a dialog with text
// fields, a custom dropdown (combobox + listbox) and a native select; submit
// shows a validation error until the name has 4+ characters, then closes the
// dialog and announces the result in a status region.
//
//   /form             plain
//   /form?bulk=40     40 list rows (a link and two buttons each) around the form
//   /form?rerender=1  a failed submit re-mounts the form's inputs and buttons,
//                     the way a framework re-render does: every ref issued
//                     before it is stale
// Used by web/dev/test/browser-agent-effects.test.mjs and
// web/dev/e2e-browser-agent-efficiency.mjs.
export const formPages = () => ({
  '/form': `<!doctype html><meta charset="utf-8"><title>任务中心</title>
<style>
  #dlg { position: fixed; left: 80px; top: 50px; width: 520px; background: #fff; border: 1px solid #888; padding: 16px; z-index: 5 }
  #dlg[hidden], #types[hidden] { display: none }
  label { display: block; margin: 6px 0 }
  #type { display: inline-block; min-width: 160px; border: 1px solid #888; padding: 4px; cursor: pointer }
  #types { margin: 0; padding: 0; list-style: none; background: #fff; border: 1px solid #888; width: 160px }
  #types li { padding: 4px 12px; cursor: pointer }
</style>
<h1>任务中心</h1>
<button id="new" type="button">新建任务</button>
<div id="result" role="status"></div>
<div id="dlg" role="dialog" aria-modal="true" aria-label="新建任务" hidden>
  <h2>新建任务</h2>
  <form id="form" novalidate>
    <div id="fields">
      <label>任务名称 <input id="name" aria-errormessage="name-err"></label><div id="name-err"></div>
      <label>负责人 <input id="owner"></label>
      <label>备注 <textarea id="note"></textarea></label>
    </div>
    <label>任务类型 <span id="type" role="combobox" aria-label="任务类型" aria-expanded="false" aria-haspopup="listbox" tabindex="0">请选择</span></label>
    <ul id="types" role="listbox" aria-label="任务类型选项" hidden><li role="option">批处理</li><li role="option">流式</li><li role="option">定时</li></ul>
    <label>区域 <select id="region"><option value="north">华北</option><option value="east">华东</option><option value="south">华南</option></select></label>
    <div id="buttons"><button type="button" id="cancel">取消</button> <button type="submit" id="submit">提交</button></div>
  </form>
</div>
<script>
  const $ = (id) => document.getElementById(id);
  const rerender = new URLSearchParams(location.search).get('rerender') === '1';
  window.submits = [];
  // ?bulk=N: N list rows of a link and two buttons around the form, the size of
  // a real platform page (the Agent's snapshots are mostly this).
  for (let i = 1, n = Number(new URLSearchParams(location.search).get('bulk')) || 0; i <= n; i++) {
    const row = document.createElement('div');
    row.innerHTML = '<a href="#item-' + i + '">任务记录 ' + i + '</a> <button type="button">查看 ' + i + '</button> <button type="button">下线 ' + i + '</button>';
    document.body.append(row);
  }
  $('new').onclick = () => { $('dlg').hidden = false; };
  $('form').addEventListener('click', (e) => { if (e.target.id === 'cancel') $('dlg').hidden = true; });
  const type = $('type'), types = $('types');
  type.onclick = () => { const open = types.hidden; types.hidden = !open; type.setAttribute('aria-expanded', String(open)); };
  for (const li of types.children) li.onclick = () => { type.textContent = li.textContent; types.hidden = true; type.setAttribute('aria-expanded', 'false'); };
  const remount = (el) => { const copy = el.cloneNode(true); if ('value' in el) copy.value = el.value; el.replaceWith(copy); return copy; };
  $('form').onsubmit = (e) => {
    e.preventDefault();
    const name = $('name');
    if (name.value.trim().length < 4) {
      name.setAttribute('aria-invalid', 'true');
      $('name-err').textContent = '名称至少 4 个字符';
      if (rerender) { for (const id of ['name', 'owner', 'note']) remount($(id)); $('buttons').replaceWith($('buttons').cloneNode(true)); }
      return;
    }
    submits.push({ name: name.value, owner: $('owner').value, note: $('note').value, type: type.textContent, region: $('region').value });
    $('dlg').hidden = true;
    $('result').textContent = '任务已创建：' + name.value + '（' + type.textContent + '）';
  };
</script>`,
});

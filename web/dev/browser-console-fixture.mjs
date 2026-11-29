// A data-platform console page, the shape of the internal platform whose
// session the token work was measured on (nothing of the real page: only its
// structure). What makes its snapshots expensive:
//   * a left menu, header selects and toolbars full of clickable icon wrappers
//     (cursor:pointer divs with an icon-font glyph or an <img>, no name);
//   * a file tree and a task table whose rows are clickable containers around
//     plain text, so an interactive snapshot lists them without a name;
//   * a single-page route change: a menu click replaces the main area and
//     changes the URL and title;
//   * a "新建任务" drawer with custom comboboxes and a date picker whose
//     calendar adds forty-odd plain text cells to the page.
//
//   /console                 the page; ?route=development|instances
//   ?rows=N                  task table rows (default 12)
// Used by web/dev/e2e-browser-agent-efficiency.mjs.
export const consolePages = () => ({
  '/console': `<!doctype html><meta charset="utf-8"><title>控制台</title>
<style>
  body { margin: 0; font: 13px sans-serif; display: grid; grid-template-columns: 180px 1fr; grid-template-rows: 44px 1fr; height: 100vh }
  header { grid-column: 1 / 3; display: flex; align-items: center; gap: 10px; padding: 0 12px; background: #243b55; color: #fff }
  .ptr { cursor: pointer }
  .sel { border: 1px solid #89a; padding: 2px 10px; min-width: 90px }
  .ic { font-family: sans-serif; font-style: normal; display: inline-block; min-width: 14px }
  nav { background: #eef2f6; overflow: auto } nav .item { display: flex; align-items: center; gap: 6px; padding: 8px 10px }
  main { padding: 8px 14px; overflow: auto; position: relative }
  .tabs { display: flex; gap: 6px } .tabs [role=tab] { padding: 4px 8px; border: 1px solid #ccc; display: inline-flex; gap: 6px }
  .bar { margin: 8px 0; display: flex; gap: 8px; align-items: center }
  .row { display: flex; gap: 8px; padding: 3px 0 } .row > .cell { min-width: 110px }
  #drawer { position: fixed; right: 0; top: 44px; bottom: 0; width: 420px; background: #fff; border-left: 1px solid #888; padding: 14px; overflow: auto; z-index: 5 }
  #drawer[hidden], .pop[hidden] { display: none }
  .pop { border: 1px solid #888; background: #fff; margin: 2px 0 6px; width: 200px }
  .pop div { padding: 3px 10px } .cal { display: grid; grid-template-columns: repeat(7, 28px); width: 200px; background: #fff; border: 1px solid #888 }
  label { display: block; margin: 6px 0 }
  .field { display: inline-block; border: 1px solid #888; padding: 3px 8px; min-width: 180px }
  #toast { position: fixed; top: 52px; left: 50%; background: #2d7; color: #000; padding: 4px 12px }
  @media (prefers-color-scheme: dark) {
    body { background: #14181d; color: #d7dde4 } nav { background: #1d242c } #drawer, .pop, .cal { background: #1d242c; border-color: #56626f }
    .sel, .field, .tabs [role=tab] { border-color: #56626f } input { background: #0f1317; color: #d7dde4; border: 1px solid #56626f }
    button { background: #2a3440; color: #d7dde4; border: 1px solid #56626f }
  }
</style>
<header>
  <div class="ptr" id="logo"><img alt="" width="20" height="20" src="data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7"></div>
  <div class="sel ptr" role="combobox" aria-label="区域" aria-expanded="false"><span>US-TTP</span><i class="ic">&#xe6bd;</i></div>
  <div class="sel ptr" role="combobox" aria-label="项目" aria-expanded="false"><span>USDS_ADS</span><i class="ic">&#xe6bd;</i></div>
  <div class="sel ptr" role="combobox" aria-label="环境" aria-expanded="false"><span>线上</span><i class="ic">&#xe6bd;</i></div>
  <div class="ptr"><i class="ic">&#xe738;</i></div><div class="ptr"><i class="ic">&#xe737;</i></div><div class="ptr"><i class="ic">&#xe783;</i></div>
</header>
<nav aria-label="主菜单" id="nav"></nav>
<main id="main"></main>
<div id="drawer" role="dialog" aria-label="新建任务" aria-modal="true" hidden>
  <h2>新建任务</h2>
  <form id="form" novalidate>
    <label>任务名称 <input id="name" aria-errormessage="name-err"></label><div id="name-err"></div>
    <label>任务类型 <span id="type" class="field ptr" role="combobox" aria-label="任务类型" aria-expanded="false" tabindex="0">请选择</span></label>
    <div id="types" class="pop" role="listbox" aria-label="任务类型选项" hidden><div role="option" class="ptr">批处理</div><div role="option" class="ptr">流式集成</div><div role="option" class="ptr">定时调度</div></div>
    <label>数据来源 <span id="source" class="field ptr" role="combobox" aria-label="数据来源" aria-expanded="false" tabindex="0">请选择</span></label>
    <div id="sources" class="pop" role="listbox" aria-label="数据来源选项" hidden></div>
    <label>Topic <input id="topic"></label>
    <label>起始日期 <input id="date" aria-label="起始日期" autocomplete="off"></label>
    <div id="cal" class="cal" hidden></div>
    <label>负责人 <input id="owner"></label>
    <div><button type="button" id="cancel">取消</button> <button type="submit" id="save">保存</button></div>
  </form>
</div>
<script>
  const $ = (id) => document.getElementById(id);
  const q = new URLSearchParams(location.search);
  const ROWS = Number(q.get('rows')) || 12;
  window.saved = [];
  const MENU = ['数据开发', '任务开发', '实例运维', '数据集成', '资源管理', '数据地图', '质量中心', '运维大屏'];
  $('nav').innerHTML = MENU.map((m) => '<div class="item ptr"><div class="ptr"><i class="ic">&#xe6bd;</i></div><div role="menuitem" class="ptr" tabindex="0">' + m + '</div></div>').join('');
  const tree = Array.from({ length: 18 }, (_, i) => '<div class="row ptr"><span class="ptr"><i class="ic">&#xe700;</i></span><span class="ptr">' + (i % 3 ? 'ods_acme_table_' + i : '目录_' + i) + '</span></div>').join('');
  const tasks = [];
  for (let i = 1; i <= ROWS; i++) tasks.push('任务_' + String(i).padStart(3, '0'));
  const row = (t, i) => '<div class="row"><div class="cell ptr"><span class="ptr">' + t + '</span></div><div class="cell ptr"><span>' + (i % 2 ? '流式集成' : '批处理') + '</span></div><div class="cell ptr"><span>xin.cai</span></div><div class="cell ptr"><span>2026-11-0' + (1 + i % 9) + '</span></div><div class="ptr"><i class="ic">&#xe738;</i></div><div class="ptr"><i class="ic">&#xe737;</i></div></div>';
  const table = () => tasks.map(row).join('');
  const views = {
    development: () => '<div class="tabs" role="tablist"><span role="tab" class="ptr">任务开发<i class="ic ptr">&#xe783;</i></span><span role="tab" class="ptr">脚本<i class="ic ptr">&#xe783;</i></span><span role="tab" class="ptr">依赖<i class="ic ptr">&#xe783;</i></span></div>' +
      '<div class="bar"><button type="button" id="new">新建任务</button><button type="button">刷新</button><button type="button">导入</button>' +
      '<span class="ptr"><i class="ic">&#xe738;</i></span><span class="ptr"><i class="ic">&#xe737;</i></span><span class="ptr"><i class="ic">&#xe783;</i></span><span class="ptr"><i class="ic">&#xe6bd;</i></span></div>' +
      '<div style="display:flex;gap:24px"><div id="tree">' + tree + '</div><div id="tasks">' + table() + '</div></div>',
    instances: () => '<h2>实例运维</h2><div class="bar"><button type="button">重跑</button><button type="button">置成功</button></div><div id="tasks">' + table() + '</div>',
  };
  const route = (name) => {
    $('main').innerHTML = (views[name] || (() => '<h2>' + name + '</h2><p>暂无数据</p>'))();
    history.pushState({}, '', '?route=' + encodeURIComponent(name) + (q.get('rows') ? '&rows=' + ROWS : ''));
    document.title = name + ' - 控制台';
    const n = $('new');
    if (n) n.onclick = () => { $('drawer').hidden = false; };
  };
  $('nav').onclick = (e) => { const m = e.target.closest('.item'); if (m) route(m.querySelector('[role=menuitem]').textContent === '任务开发' ? 'development' : m.querySelector('[role=menuitem]').textContent === '实例运维' ? 'instances' : m.querySelector('[role=menuitem]').textContent); };
  route(q.get('route') || 'instances');
  const pop = (field, list) => { field.onclick = () => { const open = list.hidden; list.hidden = !open; field.setAttribute('aria-expanded', String(open)); }; for (const o of list.children) o.onclick = () => { field.textContent = o.textContent; list.hidden = true; field.setAttribute('aria-expanded', 'false'); }; };
  $('sources').innerHTML = ['bmq_ad_union_sg', 'bmq_public_2_oci', 'bmq_acme_us', 'kafka_row_a', 'kafka_row_b', 'rocketmq_c'].map((s) => '<div role="option" class="ptr">' + s + '</div>').join('');
  pop($('type'), $('types')); pop($('source'), $('sources'));
  // The calendar opens while the date field is typed in: forty-odd plain text cells.
  const openCal = () => {
    const days = ['一', '二', '三', '四', '五', '六', '日'];
    $('cal').innerHTML = '<div style="grid-column:1/8">2026 年 11 月</div>' + days.map((d) => '<div>' + d + '</div>').join('') + Array.from({ length: 35 }, (_, i) => '<div class="ptr">' + (((i + 25) % 31) + 1) + '</div>').join('');
    $('cal').hidden = false;
  };
  $('date').addEventListener('input', openCal); $('date').addEventListener('focus', openCal);
  $('form').addEventListener('click', (e) => { if (e.target.id === 'cancel') $('drawer').hidden = true; });
  $('form').onsubmit = (e) => {
    e.preventDefault();
    const name = $('name');
    if (name.value.trim().length < 4) { name.setAttribute('aria-invalid', 'true'); $('name-err').textContent = '名称至少 4 个字符'; return; }
    saved.push({ name: name.value, type: $('type').textContent, source: $('source').textContent, topic: $('topic').value, date: $('date').value, owner: $('owner').value });
    tasks.unshift(name.value);
    $('drawer').hidden = true; $('cal').hidden = true;
    // Like a keyed list: only the new row is added, the others stay.
    $('tasks').insertAdjacentHTML('afterbegin', row(name.value, 0));
    document.title = '任务开发 - ' + name.value + ' - 控制台';
    // A message node added to the page, the way component libraries do it.
    const toast = document.createElement('div');
    toast.id = 'toast'; toast.setAttribute('role', 'status'); toast.textContent = '保存成功：' + name.value;
    document.body.appendChild(toast);
    setTimeout(() => toast.remove(), 4000);
  };
</script>`,
});

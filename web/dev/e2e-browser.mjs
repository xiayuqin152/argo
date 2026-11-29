import './safe-path.mjs';
// UI protocol fixture regression for the plain-Web browser pane. Production
// Mac local engine integration is separate.
export async function browserScenario({ ev, apiPost, apiGet, ok, until, click, shot, sleep, key }) {
  const ws = await ev('__loom.app.wsId');
  // e2e.mjs installs a fake native bridge for its title/badge checks. The
  // browser pane chooses plain-Web mode when the pane is constructed, so drop
  // the bridge first to exercise the real local-browser-less behaviour.
  await ev('delete window.webkit');
  await apiPost(`/__mock/browser/state?ws=${encodeURIComponent(ws)}`, { tabs: [{ id: 'fixture-user', title: 'Local fixture', url: 'https://example.test/', owner: 'user' }, { id: 'fixture-agent', title: 'Agent fixture', owner: 'agent:fixture-run' }], active: 'fixture-user' });
  await ev('__loom.browser.newBrowserPane()');
  await until(`__loom.browser._debug.tabs.length === 2 && !!document.querySelector('.bw-bar')`, 'catalog and toolbar');
  ok(await ev(`!document.querySelector('.bw-canvas') && !document.querySelector('.bw-view iframe')`), 'plain Web does not render arbitrary site pixels/iframe');
  ok(await ev(`document.querySelector('.bw-control')?.hidden === true && document.querySelector('.bw-connection').textContent.includes('本地 Argo 客户端')`), 'plain Web cannot grant and says the local client is required');
  ok(await ev(`!!document.querySelector('.bw-view .bw-start') && !!document.querySelector('[data-op="openExternal"]')`), 'plain Web shows metadata and external open');
  const records = await apiGet(`/__mock/browser/records?ws=${encodeURIComponent(ws)}`);
  ok(!records.some((x) => x.type === 'viewerOpened' || x.type === 'ack'), 'no server viewer/ACK traffic');
  ok(records.some((x) => x.type === 'tabsRead'), 'plain Web reads the scoped catalog');
  await shot('local-browser-plain-web');

  // A native WKView receives mouse/keyboard input outside the main page's DOM.
  // Its focus event must update the owning pane without moving DOM focus, and
  // stale/other-workspace events must never target a previously focused PTY.
  await ev(`window.webkit = {messageHandlers:{loom:{postMessage:m=>window.__posts.push(m)}}}; __loom.browser.newBrowserPane({tab:'fixture-user'})`);
  await until(`[...__loom.browser._debug.panes.values()].some(p=>p.native && p.frame().visible)`, 'native browser pane visible');
  await ev(`window.__nativeFocusPane = [...__loom.browser._debug.panes.values()].find(p=>p.native && p.frame().visible); __loom.term.splitPane(__nativeFocusPane.key, 'h')`);
  await until(`__loom.term.focusedPane()?.kind === 'terminal' && __nativeFocusPane.frame().visible`, 'terminal split next to native browser');
  // splitPane marks the new pane focused, then asks xterm for DOM focus on the
  // next animation frame (terminals.js focusNextFrame). Wait for that frame
  // instead of sampling between the two.
  await until(`(() => { const p = __loom.term.focusedPane(); return p?.kind === 'terminal' && !!p.term && document.activeElement === p.term.textarea; })()`, 'split terminal owns DOM focus');
  const before = await ev(`(() => { const p=__loom.term.focusedPane(); window.__focusTerminalId=p.id; return document.activeElement === p.term.textarea; })()`);
  ok(before, 'terminal owns DOM focus before the native click');
  const event = await ev(`({type:'focus',hostID:__loom.activeHostID(),ws:__nativeFocusPane.ws,tab:__nativeFocusPane.st.tab,pane:__nativeFocusPane.key})`);
  ok(await ev(`window.loom.browser({...${JSON.stringify(event)},ws:'another-workspace'}) === false`), 'native focus rejects another workspace');
  ok(await ev(`window.loom.browser({...${JSON.stringify(event)},pane:'browser:missing'}) === false`), 'native focus rejects a stale pane');
  ok(await ev(`window.loom.browser(${JSON.stringify(event)}) === true`), 'native focus accepts the visible browser pane');
  ok(await ev(`document.activeElement === __loom.term.paneOf(__focusTerminalId).term.textarea`), 'native pane synchronization does not move DOM/IME focus');
  await ev(`window.loom.command('closeTab')`);
  await until(`!__loom.browser._debug.panes.has(__nativeFocusPane.id)`, 'Cmd+W closes the native browser pane');
  ok(await ev(`__loom.term.paneOf(__focusTerminalId)?.info.alive === true`), 'Cmd+W preserves the previously focused terminal');

  // OR-017: the start page and one user tab use the same single row, so the
  // first catalog push changes no geometry; a second tab brings the strip back.
  console.log('新开窗格到首个标签：单行到底；两个标签恢复内层标签条');
  const one = [{ id: 'only', title: '唯一页面', url: 'https://only.example/', owner: 'user' }];
  await apiPost(`/__mock/browser/state?ws=${encodeURIComponent(ws)}`, { tabs: [], active: null });
  await until(`__loom.browser._debug.tabs.length === 0`, '目录清空');
  const initial = await ev(`(() => {
    __loom.browser.newBrowserPane();
    const p = [...__loom.browser._debug.panes.values()].filter((x) => x.native).at(-1);
    window.__or17Pane = p; window.__or17Top = p.bar.getBoundingClientRect().top;
    return { hidden: p.head.hidden, single: p.bar.classList.contains('bw-single'), top: window.__or17Top };
  })()`);
  ok(initial.hidden && initial.single, '构造窗格时就是单行（不会先画标签条）');
  await until(`!!__or17Pane && !!__or17Pane.el.isConnected`, '起始页单行');
  ok(await ev(`__or17Pane.head.hidden === true && __or17Pane.bar.classList.contains('bw-single')`), '起始页不显示标签条，＋已在地址栏');
  await apiPost(`/__mock/browser/state?ws=${encodeURIComponent(ws)}`, { tabs: one, active: 'only' });
  await until(`__or17Pane.cur()?.id === 'only'`, '首个标签到达');
  await sleep(300);
  ok(await ev(`__or17Pane.head.hidden === true && Math.abs(__or17Pane.bar.getBoundingClientRect().top - __or17Top) < 0.5`),
     '首个标签到达后顶栏位置不变（不会先出现标签条再消失）');
  const layout = () => ev(`(() => { const p=__or17Pane; const bar=p.bar;
    return { headHidden: p.head.hidden === true, headRows: p.head.offsetParent ? 1 : 0, inBar: !!bar.querySelector('.bw-single-acts'),
      newInBar: !!bar.querySelector('.bw-single-acts .bw-new'),
      // Splitting and closing the pane are the tab bar's, not the pane head's (取消拆分).
      dupes: p.el.querySelectorAll('[aria-label^="向右拆分"], [aria-label^="向下拆分"], [aria-label="关闭浏览器窗格"], .pane-head .acts').length }; })()`);
  let chrome = await layout();
  ok(chrome.headHidden && chrome.headRows === 0 && chrome.inBar && chrome.newInBar && chrome.dupes === 0,
     '单网页时内层标签条隐藏，＋并进地址栏；窗格头没有和顶部标签栏重复的拆分/关闭按钮');
  await apiPost(`/__mock/browser/state?ws=${encodeURIComponent(ws)}`, {
    tabs: [...one, { id: 'second', title: '第二个页面', url: 'https://second.example/', owner: 'user' }], active: 'only',
  });
  await until(`__or17Pane.head.hidden === false && __or17Pane.tabsEl.querySelectorAll('.bw-tab').length === 2`, '两个标签时恢复内层标签条');
  chrome = await layout();
  ok(!chrome.headHidden && !chrome.inBar && chrome.dupes === 0, '两个标签时恢复内层标签条，＋回到标签行，仍没有重复的拆分/关闭按钮');

  // FT65-02: the shell says which tabs sleep; their tab shows 「已休眠」.
  const sleepMark = `__or17Pane.tabsEl.querySelector('.bw-tab[data-tab="second"]')`;
  ok(await ev(`window.loom.browser({ type: 'sleeping', hostID: __loom.activeHostID(), ws: 'another-workspace', tabs: ['second'] }) === false`), '别的工作区的休眠列表被拒绝');
  ok(await ev(`window.loom.browser({ type: 'sleeping', ws: ${JSON.stringify(ws)}, tabs: ['second'] }) === false`), '缺少主机的休眠列表被拒绝');
  ok(await ev(`window.loom.browser({ type: 'sleeping', hostID: __loom.activeHostID(), ws: ${JSON.stringify(ws)}, tabs: ['second'] }) === true`), '壳推送休眠列表被页面接受');
  await until(`${sleepMark}?.querySelector('.bw-sleep')?.textContent === '已休眠'`, '休眠的标签显示「已休眠」');
  ok(await ev(`${sleepMark}.title.includes('再次打开会重新加载') && ${sleepMark}.getAttribute('aria-label').endsWith('，已休眠')`), '悬停写「再次打开会重新加载」，读屏读出已休眠');
  ok(await ev(`!__or17Pane.tabsEl.querySelector('.bw-tab[data-tab="only"] .bw-sleep')`), '没休眠的标签没有灰标');
  ok(await ev(`window.loom.browser({ type: 'sleeping', hostID: __loom.activeHostID(), ws: ${JSON.stringify(ws)}, tabs: [] }) === true`), '醒来后壳推送空列表');
  await until(`!${sleepMark}?.querySelector('.bw-sleep')`, '醒来后灰标消失');

  // OR-016: the shell's load failure shows a reason + 重试, parks the native
  // page view, and retry navigates again instead of leaving a blank pane.
  console.log('网页加载失败：提示原因并可重试');
  const loadEvent = { type: 'loadError', ws, tab: 'only', url: 'http://127.0.0.1:1/', message: '连不上 127.0.0.1:1' };
  const lastFrame = (tab) => `window.__posts.filter((m) => m.type === 'browserFrame' && m.tab === ${JSON.stringify(tab)}).at(-1)`;
  ok(await ev(`${lastFrame('only')}?.visible === true`), '失败前网页视图是可见的');
  // The shell names the host of every browser event (one window, many hosts).
  ok(await ev(`window.loom.browser({ ...${JSON.stringify(loadEvent)}, hostID: __loom.activeHostID() }) === true`), '壳推送 loadError 被页面接受');
  await until(`!!document.querySelector('.bw-load-failed') && ${lastFrame('only')}?.visible === false`, '失败提示出现且原生网页视图让出');
  ok(await ev(`document.querySelector('.bw-load-failed')?.textContent.includes('连不上 127.0.0.1:1') && document.querySelector('.bw-load-failed')?.textContent.includes('重试')`), '提示包含原因和「重试」');
  ok(await ev(`__loom.browser._debug.loadErrors.has('only')`), '失败状态按标签记录');
  await click(`document.querySelector('.bw-load-failed button')`);
  await until(`!document.querySelector('.bw-load-failed') && window.__posts.some((m) => m.type === 'browser' && m.op === 'navigate' && m.tab === 'only' && String(m.url).includes('only.example'))`, '点重试重新导航并让出提示');
  await until(`${lastFrame('only')}?.visible === true`, '重试后网页视图恢复可见');
  ok(await ev(`window.loom.browser({...${JSON.stringify(loadEvent)}, hostID: __loom.activeHostID(), message: null}) === true && !__loom.browser._debug.loadErrors.has('only')`), '新文档提交后壳可清除失败提示');

  // S1: the address schedules select() from its focus handler; Chromium focuses
  // an input from select(). Under load that timer used to fire after ⌘F and
  // steal the keyboard. Reproduce the exact race: focus the address and open
  // the find bar in the same task, then let the timer run.
  console.log('查找栏打开时，地址栏的延迟 select 不能抢走焦点');
  ok(await ev(`__or17Pane.findUI.open() === true && document.activeElement === __or17Pane.findUI.input`), '查找栏打开且输入框持有焦点');
  ok(await ev(`(() => {
    __or17Pane.findUI.close(false);
    __or17Pane.addr.focus();
    __or17Pane.findUI.open();
    return document.activeElement === __or17Pane.findUI.input;
  })()`), '同一任务内打开查找栏时输入框持有焦点');
  await sleep(150);
  ok(await ev(`document.activeElement === __or17Pane.findUI.input`), '地址栏的延迟 select 触发后焦点仍在查找框');
  await key('Escape');
  await until(`!document.querySelector('.bw-find')`, 'Esc 从查找框关闭查找栏');
  ok(await ev(`__or17Pane.findUI.open() === true && document.activeElement === __or17Pane.findUI.input`), '再次打开查找栏');
  ok(await ev(`__or17Pane.focusAddress() === true && document.activeElement === __or17Pane.addr`), '用户 ⌘L 仍可把焦点移到地址栏');
  await ev(`__or17Pane.findUI.input.focus()`);
  await key('Escape');
  await until(`!document.querySelector('.bw-find')`, '查找栏最终关闭');
}

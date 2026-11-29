// The monkey's vocabulary: one function per everyday operation, weighted like
// a real user's day. Every action returns when its own observable consequence
// has happened; the runner enforces the 5 s feedback rule around it.
//
// Actions use real clicks and keys where the user does, and the page's public
// debug entry points only for the things a mouse cannot express (switch
// context, focus an already-adopted terminal). Reads go to the server through
// the direct port, never the latency proxy, so a check is not itself delayed.

import path from 'node:path';

const q = (v) => JSON.stringify(v);
const sel = (v) => JSON.stringify(v);

export function buildActions(S) {
  const wsOf = (id) => S.world.workspaces.find((w) => w.id === id);
  const current = () => wsOf(S.currentWsId());
  const roots = (ws) => ws.contexts.map((c) => c.slice('root:'.length));
  const ctxName = (ctx) => path.basename(ctx.slice('root:'.length));

  async function ensureWorkspaceRow(wsId) {
    if (await S.ev(`!!document.querySelector('.t-row.ws-row[data-ws=${JSON.stringify(wsId)}]')`)) return;
    // A collapsed Project hides its Workspaces. Expand the owning project once.
    const proj = S.world.project;
    await S.click(`.t-row.project-row[data-id="project:${proj.id}"] .nm`).catch(() => {});
    await S.until(`!!document.querySelector('.t-row.ws-row[data-ws=${JSON.stringify(wsId)}]')`, '工作区行出现', 5000);
  }

  async function switchWorkspace(wsId) {
    if (S.currentWsId() === wsId) return;
    await ensureWorkspaceRow(wsId);
    await S.click(`.t-row.ws-row[data-ws="${wsId}"] .nm`);
    await S.until(`__loom.app.wsId === ${q(wsId)}`, '切到工作区', 5000);
    await S.until(`__loom.term.workspaceStatus() === 'ready'`, '工作区终端列表就绪', 8000);
  }

  async function switchContext(ctx) {
    if (await S.ev(`__loom.app.ui.ctx === ${q(ctx)}`)) return;
    // Half the time through the real Context palette (⌘K), otherwise the
    // public switch used by deep links.
    if (S.rng.chance(0.55)) {
      await S.closeModals();
      await S.key('Meta+KeyK');
      await S.until(`!!document.querySelector('.palette')`, '上下文面板打开');
      const name = ctxName(ctx);
      await S.page.keyboard.type(name);
      await S.until(`[...document.querySelectorAll('.palette [role=option]')].some((e) => e.textContent.includes(${q(name)}))`, '面板列出目标上下文');
      await S.page.locator('.palette [role=option]', { hasText: name }).first().click({ timeout: 5000 });
      await S.until(`!document.querySelector('.palette')`, '选择后面板关闭');
    } else {
      await S.ev(`__loom.switchContext(${q(ctx)})`);
    }
    await S.until(`__loom.app.ui.ctx === ${q(ctx)}`, '切到上下文', 6000);
  }

  async function focusTerminal(id) {
    await S.ev(`__loom.term.focusTerminal(${q(id)})`);
    await S.until(`document.querySelector('.pane.focused[data-term]')?.dataset.term === ${q(id)}`, '聚焦终端', 5000);
  }

  async function clickTerminal(id) {
    await S.click(`.pane[data-term="${id}"] .xterm`);
    await S.until(`document.activeElement?.classList.contains('xterm-helper-textarea')`, '终端获得键盘焦点', 5000);
  }

  function agentRecs() {
    return S.world.agents.filter((a) => !a.closed);
  }

  function agentsOf(wsId) {
    return agentRecs().filter((a) => a.ws === wsId);
  }

  // Pick an Agent that is finished, or wait for the one closest to finishing.
  // The caller holds the run before typing so ambient load cannot start a new
  // turn underneath the interaction.
  async function waitIdleAgent(wsId, budgetMs) {
    const deadline = Date.now() + budgetMs;
    let held = null;
    while (Date.now() < deadline) {
      for (const a of agentsOf(wsId)) {
        if (S.holds.has(a.run) || (a.manualUntil || 0) > Date.now()) continue;
        const st = S.inferState(a);
        if (st.state === 'done' || st.state === 'unknown') {
          if (held) S.holds.delete(held.run);
          return a;
        }
      }
      if (!held) {
        const candidates = agentsOf(wsId).filter((a) => !S.holds.has(a.run) && (a.manualUntil || 0) <= Date.now());
        if (candidates.length) {
          held = candidates.map((a) => ({ a, st: S.inferState(a) })).sort((x, y) => x.st.lastAt - y.st.lastAt)[0].a;
          S.holds.add(held.run);
        }
      }
      await S.sleep(400);
    }
    if (held) S.holds.delete(held.run);
    return null;
  }

  async function prepareAgent(a) {
    await switchWorkspace(a.ws);
    await switchContext(a.ctx);
    await S.ev(`__loom.term.focusTerminal(${q(a.terminal)})`).catch(() => {});
    await S.until(`!!document.querySelector('.pane[data-term=${q(a.terminal)}]')`, 'Agent 终端窗格出现', 5000);
    await clickTerminal(a.terminal);
  }

  async function serverTerminals(wsId) {
    return S.api('GET', `/api/terminals?ws=${encodeURIComponent(wsId)}`);
  }

  const actions = [];
  const add = (name, weight, run, opts = {}) => actions.push({ name, weight, run, ...opts, enabled: opts.enabled });

  // ---- workspace / context / tab navigation -----------------------------
  add('switchWorkspace', 6, async () => {
    const choices = S.world.workspaces.filter((w) => w.id !== S.currentWsId());
    if (!choices.length) return;
    const target = S.rng.pick(choices);
    await switchWorkspace(target.id);
  });

  add('switchContext', 5, async () => {
    const ws = current();
    if (!ws) return;
    const others = ws.contexts.filter((c) => c !== S.currentCtx());
    if (!others.length) return;
    await switchContext(S.rng.pick(others));
    await S.until(`__loom.term.workspaceStatus() === 'ready'`, '上下文终端就绪', 6000);
  });

  add('switchTab', 5, async () => {
    const tabs = await S.ev(`[...document.querySelectorAll('.tabbar .tab[data-tab]')].map((e) => ({ id: e.dataset.tab, active: e.getAttribute('aria-selected') === 'true' }))`);
    const inactive = tabs.filter((t) => !t.active);
    if (!inactive.length) return;
    const tab = S.rng.pick(inactive);
    await S.click(`.tabbar .tab[data-tab="${tab.id}"] .label`);
    await S.until(`document.querySelector('.tabbar .tab[data-tab="${tab.id}"]')?.getAttribute('aria-selected') === 'true'`, '标签切换', 5000);
  });

  add('focusAgentRow', 5, async () => {
    const wsId = S.currentWsId();
    const rows = await S.ev(`[...document.querySelectorAll('#sidebar .agent-row[data-ws=${JSON.stringify(wsId)}]')].map((e) => e.dataset.id)`);
    if (!rows.length) return;
    const row = S.rng.pick(rows);
    const terminal = row.slice('agent:'.length);
    await S.click(`#sidebar .agent-row[data-id="${row}"] .nm`);
    // The user-visible result is that the keyboard is in the target terminal.
    // Looking up the first `.pane.focused` is wrong: panes in other context
    // spaces may keep a stale class, so the selector can name a different
    // terminal while the clicked pane is correctly focused.
    await S.until(`document.activeElement?.closest?.('.pane')?.dataset?.term === ${q(terminal)}`, '侧栏点击聚焦 Agent 终端', 8000);
    const diag = await S.ev(`(() => {
      const pane = document.activeElement?.closest?.('.pane');
      const ctx = __loom.app.ui.contexts[__loom.app.ui.ctx];
      const tab = (ctx?.tabs || []).find((x) => x.id === ctx.active);
      return { activeTerm: pane?.dataset?.term || '', activePaneFocused: !!pane?.classList.contains('focused'), tabFocus: tab?.focus || '', activeTab: ctx?.active || '', panesForTerm: [...document.querySelectorAll('.pane[data-term=${q(terminal)}]')].length };
    })()`);
    if (!diag.activePaneFocused) {
      await S.fail('ui', '点击侧栏 Agent 行后键盘焦点在目标终端，但该窗格没有 focused 外观', diag);
    }
  }, { slow: true, timeout: 15000 });

  // ---- terminal typing / churn -----------------------------------------
  add('typeInShell', 5, async () => {
    const ws = current();
    if (!ws) return;
    const shells = S.world.shells.filter((s) => s.ws === ws.id);
    if (!shells.length) return;
    // Type into a quiet shell: a terminal that is also printing five lines a
    // second interleaves its output with the echoed input, so the token never
    // appears contiguously in the buffer. That is a fixture artifact, not a UI
    // bug; the streaming shells keep running for load.
    const quiet = shells.filter((s) => s.kind === 'quiet');
    const shell = S.rng.pick(quiet.length ? quiet : shells);
    await switchContext(shell.ctx);
    // focusTerminal may legitimately be superseded by the tab strip taking
    // focus on the same frame; the user's click is what actually focuses the
    // terminal, so click it and hold that as the observable outcome.
    await S.ev(`__loom.term.focusTerminal(${q(shell.id)})`).catch(() => {});
    await clickTerminal(shell.id);
    const token = `soak-${S.step}-${S.rng.int(1000, 9999)}`;
    await S.page.keyboard.type(`echo ${token}`, { delay: S.rng.int(12, 30) });
    await S.key('Enter');
    await S.until(`(() => { const p = __loom.term.paneOf(${q(shell.id)}); const b = p?.term?.buffer.active; if (!b) return false; for (let i = 0; i < b.length; i++) if (b.getLine(i).translateToString(true).includes(${q(token)})) return true; return false; })()`, '终端回显输入', 5000);
  });

  add('promptAgent', 4, async () => {
    const a = (await waitIdleAgent(S.currentWsId(), 3000)) || S.rng.pick(agentsOf(S.currentWsId()));
    if (!a) return;
    S.holds.add(a.run);
    try {
      await prepareAgent(a);
      const sleep = S.rng.int(18, 45);
      const token = `continue step ${S.step} [fake {"sleep":${sleep}}]`;
      await S.page.keyboard.type(token, { delay: S.rng.int(12, 30) });
      await S.key('Enter');
      a.manualUntil = Date.now() + (sleep + 8) * 1000;
      await S.until(async () => (await S.serverAgent(a.ws, a.run))?.state === 'working', 'Agent 开始工作', 8000);
    } finally { S.holds.delete(a.run); }
  }, { slow: true, timeout: 25000 });

  // The + menu and the toolbar buttons are the user's ordinary path. Cmd+T /
  // Cmd+W / Cmd+D can be swallowed by the browser engine's own key handling,
  // so the soak does not depend on them for terminal churn.
  async function newTerminalViaMenu() {
    const before = new Set((await serverTerminals(S.currentWsId())).map((t) => t.id));
    await S.closeModals();
    await S.click('.tab-new');
    await S.until(`!!document.querySelector('.menu')`, '新建菜单打开', 5000);
    await S.page.locator('.menu [role=menuitem]', { hasText: '新建终端' }).first().click({ timeout: 5000 });
    const t = await S.until(async () => {
      const list = await serverTerminals(S.currentWsId());
      return list.find((x) => !before.has(x.id)) || null;
    }, '新建终端', 8000);
    await S.until(`!!document.querySelector('.pane[data-term="${t.id}"]')`, '新终端窗格出现', 8000);
    return t;
  }

  add('newTerminal', 4, async () => {
    await newTerminalViaMenu();
  }, { slow: true, timeout: 20000 });

  add('splitTerminal', 3, async () => {
    const before = new Set((await serverTerminals(S.currentWsId())).map((t) => t.id));
    await S.closeModals();
    await S.click('[aria-label="向右拆分终端"]');
    const t = await S.until(async () => {
      const list = await serverTerminals(S.currentWsId());
      return list.find((x) => !before.has(x.id)) || null;
    }, '拆分终端', 8000);
    await S.until(`!!document.querySelector('.pane[data-term="${t.id}"]')`, '拆出的终端窗格出现', 8000);
  }, { slow: true, timeout: 20000 });

  add('closeReopenTemp', 3, async () => {
    const wsId = S.currentWsId();
    const before = new Set((await serverTerminals(wsId)).map((t) => t.id));
    const made = await newTerminalViaMenu();
    // Close through the tab's own × so the confirmation dialog is exercised.
    await S.click('.tabbar .tab[aria-selected="true"] .close');
    await S.until(`!!document.querySelector('.dialog')`, '关闭终端确认框', 8000);
    await S.page.locator('.dialog footer .btn', { hasText: '结束并关闭' }).first().click({ timeout: 5000 });
    await S.until(async () => {
      const res = await fetch(`${S.world.baseUrl}/api/terminals/${made.id}`, { headers: S.world.auth() });
      return res.status === 404;
    }, '临时终端从服务端删除', 8000);
    await S.closeModals();
    await S.key('Meta+Shift+KeyP');
    await S.until(`!!document.querySelector('.palette')`, '命令面板');
    await S.page.keyboard.insertText('重新打开关闭的终端');
    await S.until(`[...document.querySelectorAll('.palette [role=option]')].some((e) => e.textContent.includes('重新打开关闭的终端'))`, '重开终端命令');
    await S.page.locator('.palette [role=option]', { hasText: '重新打开关闭的终端' }).first().click({ timeout: 5000 });
    const reopened = await S.until(async () => {
      const list = await serverTerminals(wsId);
      return list.find((x) => !before.has(x.id) && x.id !== made.id) || null;
    }, '重新打开刚关的终端', 10000);
    await S.until(`!!document.querySelector('.pane[data-term="${reopened.id}"]')`, '重开的终端窗格出现', 8000);
  }, { slow: true, timeout: 35000 });

  // ---- command palette / panels ----------------------------------------
  add('paletteToggleSidebar', 4, async () => {
    await S.closeModals();
    const before = await S.ev('!!__loom.app.ui.sidebarHidden');
    for (let i = 0; i < 2; i++) {
      await S.key('Meta+Shift+KeyP');
      await S.until(`!!document.querySelector('.palette')`, '命令面板打开');
      await S.page.keyboard.insertText('显示/隐藏侧栏');
      await S.until(`[...document.querySelectorAll('.palette [role=option]')].some((e) => e.textContent.includes('显示/隐藏侧栏'))`, '命令面板列出侧栏命令');
      await S.page.locator('.palette [role=option]', { hasText: '显示/隐藏侧栏' }).first().click({ timeout: 5000 });
      await S.until(`!document.querySelector('.palette')`, '命令面板关闭');
    }
    await S.until(`!!__loom.app.ui.sidebarHidden === ${before}`, '侧栏状态恢复', 5000);
  });

  add('settings', 3, async () => {
    await S.closeModals();
    await S.key('Meta+Comma');
    await S.until(`!document.getElementById('settings')?.hidden && !!document.querySelector('.settings-tab')`, '设置打开', 5000);
    const cats = await S.ev(`[...document.querySelectorAll('.settings-tab[data-cat]')].map((e) => e.dataset.cat)`);
    if (cats.length) {
      const cat = S.rng.pick(cats);
      await S.click(`.settings-tab[data-cat="${cat}"]`);
      await S.until(`!!document.querySelector('.settings-panel:not([hidden])')`, `设置分类 ${cat}`, 5000);
    }
    await S.click('.settings-back');
    await S.until(`document.getElementById('settings')?.hidden`, '设置关闭', 5000);
  });

  add('sessionSearch', 2, async () => {
    await S.closeModals();
    await S.key('Meta+Shift+KeyH');
    await S.until(`!!document.querySelector('.dialog [aria-label="搜索历史会话"]')`, '历史会话打开', 8000);
    await S.until(`(() => { const d = document.querySelector('.dialog'); return !!d && (d.querySelectorAll('.session-row').length > 0 || !!d.querySelector('.none')); })()`, '会话列表出现', 8000);
    const input = S.page.locator('.dialog [aria-label="搜索历史会话"]');
    await input.fill('继续');
    await S.until(`(() => { const d = document.querySelector('.dialog'); return !!d && (d.querySelectorAll('.session-row').length > 0 || d.textContent.includes('没有匹配')); })()`, '会话标题搜索有反馈', 8000);
    // v1.38 body search is the slow path on a real 5 GB transcript tree; give
    // it 20 s but keep the measured latency in the log.
    const t0 = performance.now();
    await S.closeModals();
    await S.key('Meta+Shift+KeyP');
    await S.until(`!!document.querySelector('.palette')`, '命令面板');
    await S.page.keyboard.insertText('搜索历史会话正文');
    await S.until(`[...document.querySelectorAll('.palette [role=option]')].some((e) => e.textContent.includes('搜索历史会话正文'))`, '正文搜索命令');
    await S.page.locator('.palette [role=option]', { hasText: '搜索历史会话正文' }).first().click({ timeout: 5000 });
    await S.until(`!!document.querySelector('.dialog [aria-label="搜索历史会话"]')`, '正文搜索面板', 8000);
    await S.page.locator('.dialog [aria-label="搜索历史会话"]').fill('loom');
    await S.until(`(() => { const d = document.querySelector('.dialog'); return !!d && (d.querySelectorAll('.body-list .session-row').length > 0 || d.querySelector('.body-status')?.textContent || d.textContent.includes('没有匹配')); })()`, '正文搜索有反馈', 20000);
    const ms = Math.round(performance.now() - t0);
    S.log(`正文搜索反馈 ${ms} ms`);
    if (ms > 5000) await S.fail('feedback', `历史会话正文搜索 ${ms} ms 才出现反馈（超过 5 秒）`);
    await S.closeModals();
  }, { slow: true, timeout: 35000 });

  add('teamDrawer', 2, async () => {
    await S.closeModals();
    const a = agentsOf(S.currentWsId())[0];
    if (!a) return;
    await focusTerminal(a.terminal);
    await S.key('Meta+Shift+KeyA');
    await S.until(`[...document.querySelectorAll('.pane.agent-session-pane')].some((e) => e.offsetParent !== null)`, '团队/会话信息打开', 5000);
    await S.until(`![...document.querySelectorAll('.pane.agent-session-pane .dr-now')].some((e) => e.textContent.includes('正在读取'))`, '会话信息加载完成', 5000);
    await S.page.evaluate(() => __loom.term.closePane([...document.querySelectorAll('.pane.agent-session-pane')].find((e) => e.offsetParent !== null).dataset.pane));
    await S.until(`![...document.querySelectorAll('.pane.agent-session-pane')].some((e) => e.offsetParent !== null)`, '会话信息关闭', 5000);
  });

  // ---- browser pane -----------------------------------------------------
  add('browserOpenNavigateFindZoom', 3, async () => {
    await S.closeModals();
    if (S.host.closed) await S.connectHost();
    await S.closeBrowserPane();
    await S.key('Meta+Shift+KeyP');
    await S.until(`!!document.querySelector('.palette')`, '命令面板');
    await S.page.keyboard.insertText('新建浏览器窗格');
    await S.until(`[...document.querySelectorAll('.palette [role=option]')].some((e) => e.textContent.includes('新建浏览器窗格'))`, '浏览器窗格命令');
    await S.page.locator('.palette [role=option]', { hasText: '新建浏览器窗格' }).first().click({ timeout: 5000 });
    await S.until(`!!document.querySelector('.pane.bw-pane')`, '浏览器窗格出现', 5000);
    await S.click('.bw-pane .bw-new');
    await S.until(`document.activeElement?.classList.contains('bw-addr')`, '地址栏聚焦', 5000);
    const url = `https://soak.test/step-${S.step}`;
    await S.page.locator('.bw-pane .bw-addr').fill(url);
    await S.key('Enter');
    await S.until(() => S.host.tabs.size > 0, '宿主目录新增标签', 8000);
    await S.until(`document.querySelectorAll('.pane.bw-pane .bw-tab').length > 0`, '浏览器标签渲染', 5000);
    // One user tab uses the single-row layout (OR-017), where the strip is
    // hidden: select that tab through the pane API instead of clicking it.
    const tabId = await S.ev(`document.querySelector('.pane.bw-pane .bw-tab')?.dataset.tab || null`);
    if (tabId) {
      if (await S.ev(`document.querySelector('.pane.bw-pane .bw-tab .label')?.offsetParent !== null`)) {
        await S.click('.pane.bw-pane .bw-tab .label');
      } else {
        await S.ev(`(() => { const p=[...__loom.browser._debug.panes.values()].find((x)=>x.native&&x.ws===__loom.app.wsId); if (p) p.show(${JSON.stringify(tabId)}); })()`);
      }
      await S.until(`document.querySelector('.pane.bw-pane .bw-tab')?.getAttribute('aria-selected') === 'true'`, '浏览器标签选中', 5000);
    }
    // ⌘L, then a second navigation through the existing tab.
    await S.click('.pane.bw-pane .bw-addr');
    await S.key('Meta+KeyL');
    await S.until(`document.activeElement?.classList.contains('bw-addr')`, '地址栏再次聚焦', 5000);
    await S.page.locator('.pane.bw-pane .bw-addr').fill(`https://soak.test/next-${S.step}`);
    await S.key('Enter');
    await S.until(`(__nativeMessages || []).some((m) => m.type === 'browser' && (m.op === 'navigate' || m.op === 'open') && String(m.url || '').includes('next-${S.step}'))`, '导航发往宿主', 5000);
    // ⌘F in-page find, then the three zoom shortcuts.
    await S.key('Meta+KeyF');
    await S.until(`!!document.querySelector('.bw-find input')`, '网页查找栏打开', 5000);
    await S.page.locator('.bw-find input').fill('soak');
    await S.until(`(__nativeMessages || []).some((m) => m.type === 'browser' && m.op === 'find' && String(m.query || '').includes('soak'))`, '查找发往宿主', 5000);
    await S.key('Escape');
    try {
      await S.until(`!document.querySelector('.bw-find')`, '查找栏关闭', 5000);
    } catch (e) {
      const diag = await S.ev(`(() => {
        const a = document.activeElement;
        return { active: a ? a.tagName + '.' + String(a.className || '') : 'none', addrFocused: a?.classList?.contains('bw-addr') || false, findOpen: !!document.querySelector('.bw-find'), findInputFocused: a?.matches?.('.bw-find input') || false };
      })()`).catch(() => null);
      await S.fail('ui', '网页查找栏按 Esc 没有关闭（焦点不在查找框时 Esc 落到别处）', diag || {});
      await S.closeBrowserPane();
      return;
    }
    for (const [key, action] of [['Meta+Equal', 'in'], ['Meta+Minus', 'out'], ['Meta+0', 'adaptive']]) {
      await S.key(key);
      await S.until(`(__nativeMessages || []).some((m) => m.type === 'browser' && m.op === 'zoom' && m.action === ${q(action)})`, `缩放 ${action} 发往宿主`, 5000);
    }
    await S.closeBrowserPane();
  }, { slow: false });

  add('agentRail', 2, async () => {
    const wsId = S.currentWsId();
    const recs = agentsOf(wsId);
    if (!recs.length) return;
    const a = S.rng.pick(recs);
    await switchContext(a.ctx);
    await S.ev(`__loom.term.focusTerminal(${q(a.terminal)})`).catch(() => {});
    await S.until(`!!document.querySelector('.pane[data-term=${q(a.terminal)}]')`, 'Agent 终端窗格出现', 5000);
    const box = await S.page.locator(`.pane[data-term="${a.terminal}"]`).boundingBox();
    if (!box) throw new Error('Agent 窗格没有尺寸');
    await S.page.mouse.move(Math.round(box.x + 6), Math.round(box.y + Math.min(120, box.height / 2)));
    await S.until(`document.querySelector('.pane[data-term="${a.terminal}"] .agent-rail')?.dataset.state === 'available'`, 'Agent 消息 rail 可用', 8000);
    const tick = S.page.locator(`.pane[data-term="${a.terminal}"] .agent-rail-tick`).first();
    const tbox = await tick.boundingBox();
    if (!tbox) {
      // A fresh or forked Agent may not have a user turn yet; no ticks is a
      // valid state, not a UI failure.
      S.log(`Agent ${a.run} 的 rail 没有用户消息刻度，跳过本次悬停`);
      await S.page.mouse.move(5, 5);
      return;
    }
    await S.page.mouse.move(Math.round(tbox.x + tbox.width / 2), Math.round(tbox.y + tbox.height / 2));
    let previewHidden = true;
    try {
      await S.until(`document.querySelector('.pane[data-term="${a.terminal}"] .agent-rail-preview')?.hidden === false`, 'rail 预览', 3000);
      previewHidden = false;
    } catch { /* the rail may keep the preview hidden for a very short prompt */ }
    if (previewHidden) await S.fail('ui', 'Agent 消息 rail 悬停 3 秒没有预览');
    await tick.click({ timeout: 5000 });
    await S.sleep(300);
    await S.page.mouse.move(5, 5);
  }, { slow: true, timeout: 20000 });

  add('forkAgent', 1, async () => {
    await S.closeModals();
    const wsId = S.currentWsId();
    const a = (await waitIdleAgent(wsId, 3000)) || (agentsOf(wsId).length ? S.rng.pick(agentsOf(wsId)) : null);
    if (!a) return;
    await prepareAgent(a);
    const before = new Set((await S.api('GET', `/api/agents?ws=${encodeURIComponent(wsId)}`)).map((x) => x.run));
    await S.key('Meta+Shift+KeyP');
    await S.until(`!!document.querySelector('.palette')`, '命令面板');
    await S.page.keyboard.insertText('分叉 Agent');
    await S.until(`[...document.querySelectorAll('.palette [role=option]')].some((e) => e.textContent.includes('分叉 Agent'))`, '分叉命令');
    await S.page.locator('.palette [role=option]', { hasText: '分叉 Agent' }).first().click({ timeout: 5000 });
    await S.until(`!!document.querySelector('.dialog .fork-prompt')`, '分叉对话框', 5000);
    await S.page.locator('.dialog footer .btn.primary', { hasText: '分叉' }).first().click({ timeout: 5000 });
    const fresh = await S.until(async () => {
      const list = await S.api('GET', `/api/agents?ws=${encodeURIComponent(wsId)}`);
      return list.find((x) => !before.has(x.run)) || null;
    }, '分叉出的 Agent', 15000);
    await S.world.refreshAgentSession(fresh);
    await S.until(`[...document.querySelectorAll('#sidebar .agent-row')].some((e) => e.dataset.id === ${q('agent:' + fresh.terminal)})`, '侧栏出现分叉 Agent', 8000);
    await S.ev(`__loom.term.closePane('terminal:' + ${q(fresh.terminal)}, { ask: false })`).catch(() => {});
    await S.until(async () => {
      const res = await fetch(`${S.world.baseUrl}/api/terminals/${fresh.terminal}`, { headers: S.world.auth() });
      return res.status === 404;
    }, '分叉终端关闭', 8000);
    a.manualUntil = 0;
  }, { slow: true, timeout: 30000 });

  // ---- Agent states a user can see -------------------------------------
  add('askAgent', 2, async () => {
    const a = await waitIdleAgent(S.currentWsId(), 15000);
    if (!a) return;
    S.holds.add(a.run);
    try {
      await prepareAgent(a);
      await S.page.keyboard.type(`confirm [fake {"sleep":2,"ask":{"text":"continue export?","options":["yes","no"]}}]`, { delay: S.rng.int(10, 24) });
      await S.key('Enter');
      await S.until(async () => (await S.serverAgent(a.ws, a.run))?.state === 'waiting', 'Agent 进入等你回答', 10000);
      await S.until(`__loom.app.agents.get(${q(a.run)})?.state === 'waiting'`, '页面显示等你回答', 5000);
      await S.page.keyboard.press('Enter');
      await S.until(async () => (await S.serverAgent(a.ws, a.run))?.state === 'done', '回答后回合结束', 10000);
    } finally {
      S.holds.delete(a.run);
      a.manualUntil = Date.now() + 3000;
    }
  }, { slow: true, timeout: 65000 });

  add('quotaAgent', 1, async () => {
    const a = await waitIdleAgent(S.currentWsId(), 15000);
    if (!a) return;
    S.holds.add(a.run);
    try {
      await S.world.sendInput(a.terminal, `额度 [fake {"quota":${Math.floor(Date.now() / 1000) + 3600}}]\r`);
      await S.until(async () => (await S.serverAgent(a.ws, a.run))?.state === 'error', 'Agent 进入出错状态', 10000);
      await S.world.sendInput(a.terminal, `继续 [fake {"sleep":12}]\r`);
      await S.until(async () => (await S.serverAgent(a.ws, a.run))?.state === 'working', '出错后继续工作', 8000);
      a.manualUntil = Date.now() + 18000;
    } finally {
      S.holds.delete(a.run);
    }
  }, { slow: true, timeout: 65000 });

  // ---- hover stability --------------------------------------------------
  add('hoverRows', 3, async () => {
    const targets = [
      ['侧栏工作区行', '#sidebar .t-row.ws-row'],
      ['侧栏 Agent 行', '#sidebar .agent-row'],
      ['终端标签', '.tabbar .tab[aria-selected="true"]'],
      ['状态栏', '#statusbar [data-key="context"]'],
    ];
    for (const [name, selector] of targets) {
      if (!(await S.ev(`!!document.querySelector(${q(selector)})`))) continue;
      // The list is rebuilt on Agent events; the row may move between reading
      // its box and moving the pointer. Recompute and retry a few times before
      // calling it a hover failure.
      let x = 0, y = 0, ok = false, attempts = 0;
      for (; attempts < 5 && !ok; attempts++) {
        const box = await S.page.locator(selector).first().boundingBox();
        if (!box) break;
        x = Math.round(box.x + Math.min(box.width / 2, 60));
        y = Math.round(box.y + box.height / 2);
        await S.page.mouse.move(x - 3, y);
        await S.page.mouse.move(x, y);
        await S.sleep(90);
        ok = await S.ev(`document.elementFromPoint(${x}, ${y})?.matches(':hover') === true`);
      }
      if (!ok) {
        const detail = await S.ev(`(() => { const el = document.elementFromPoint(${x}, ${y}); return { x: ${x}, y: ${y}, tag: el?.tagName || '', cls: String(el?.className || '').slice(0, 120), text: (el?.textContent || '').slice(0, 80), row: document.querySelector(${q(selector)})?.getAttribute('data-id') || '' }; })()`).catch(() => null);
        await S.fail('hover', `${name} 指针下元素没有 :hover（重试 ${attempts} 次）`, detail || {});
        continue;
      }
      const stable = await S.ev(`new Promise((resolve) => {
        let frames = 0, replaced = 0, nohover = 0, prev = document.elementFromPoint(${x}, ${y});
        const loop = () => {
          const el = document.elementFromPoint(${x}, ${y});
          frames++;
          if (el !== prev) { if (prev) replaced++; prev = el; }
          if (!(el && el.matches(':hover'))) nohover++;
          if (frames < 20) requestAnimationFrame(loop); else resolve({ frames, replaced, nohover });
        };
        requestAnimationFrame(loop);
      })`);
      if (stable.nohover > 3) await S.fail('hover', `${name} 在 ${stable.frames} 帧内 ${stable.nohover} 帧没有 :hover（替换 ${stable.replaced} 次）`);
    }
    await S.page.mouse.move(5, 5);
  }, { timeout: 15000 });

  // ---- page and daemon lifecycle ----------------------------------------
  add('reloadPage', 1, async () => {
    await S.closeModals();
    await S.reloadPage();
  }, { slow: true, timeout: 45000, cooldown: 'reload' });

  add('restartLoomd', 1, async () => {
    await S.closeModals();
    const wsId = S.currentWsId();
    const before = new Set((await serverTerminals(wsId)).map((t) => t.id));
    S.restarting = true;
    try {
      const r = await S.world.restart();
      if (!r.ptydSame) await S.fail('daemon', `Argo 重启后 ptyd 变了：${r.before.ptyd} → ${r.after.ptyd}`);
      await S.connectHost();
      await S.reconnectPage({ what: 'Argo 重启' });
      await S.until(`__loom.term.workspaceStatus() === 'ready'`, '重启后终端列表就绪', 20000);
      const after = new Set((await serverTerminals(wsId)).map((t) => t.id));
      if (after.size !== before.size || [...before].some((id) => !after.has(id))) {
        await S.fail('daemon', `Argo 重启后终端集合变化：${before.size} → ${after.size}`);
      }
    } finally { S.restarting = false; }
  }, { slow: true, timeout: 60000, cooldown: 'restart' });

  add('networkCut', 1, async () => {
    await S.closeModals();
    const wsId = S.currentWsId();
    const before = new Set((await serverTerminals(wsId)).map((t) => t.id));
    S.outage = true;
    try {
      S.proxy.cut();
      await S.until(`__soak.wsOpen === 0 || document.querySelector('#statusbar')?.innerText.match(/已断开|重新连接|等待开发机/)`, '页面察觉网络断开', 10000);
      await S.sleep(S.rng.int(5000, 30000));
      S.proxy.restore();
      if (S.host.closed) await S.connectHost();
      await S.reconnectPage({ what: '网络恢复' });
      await S.until(`__loom.term.workspaceStatus() === 'ready'`, '恢复后终端列表就绪', 20000);
      const after = new Set((await serverTerminals(wsId)).map((t) => t.id));
      if (after.size !== before.size || [...before].some((id) => !after.has(id))) {
        await S.fail('network', `断网恢复后终端集合变化：${before.size} → ${after.size}`);
      }
    } finally { S.outage = false; }
  }, { slow: true, timeout: 90000, cooldown: 'network' });

  return actions;
}

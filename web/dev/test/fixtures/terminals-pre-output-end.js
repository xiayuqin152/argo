// Pre-output-end TerminalPane snapshot fixture for terminal-ended-history.test.mjs.
// Represents the released behavior before outputEndSupported / output-end negotiation.
class TerminalPane {
  constructor(info) {
    this.kind = 'terminal';
    this.id = info.id;
    // The pane, its socket and its requests belong to the host that created it;
    // the bare terminal id is only used through this bound client.
    this.hostID = info.hostID || activeHostID();
    this.ws = info.ws || app.wsId;
    this.key = termKey(info.id);
    this.info = info;
    this.opened = false;
    this.wheel = { events: 0, sends: 0 };
    this.wheelFrame = frameBatcher((all) => { this.wheel.sends++; this.sendNow(all); }, undefined, joinBytes);
    this.probes = []; // bounded startup observations after Enter
    this.logoEl = h('span.pane-logo', { style: { display: 'inline-flex' } });
    this.st = h('span.st.sm', { 'aria-hidden': 'true' });
    this.nameEl = h('span.nm');
    // WOW-06: 「上游出错」「等你回答」「退出码 1」 beside the CLI name; a click
    // opens the session info at its error or question block.
    this.stateChip = h('button.pane-agent-state', { type: 'button', hidden: true, 'aria-label': '查看 Agent 状态详情',
      onclick: () => bus.emit('agent-session-view', { run: this.agent?.run, view: this.stateChip.dataset.kind === 'waiting' ? 'ask' : 'error' }) });
    // CLI-8: the CLI's current native model (a wrapper's real model).
    this.modelEl = h('span.pane-model', { hidden: true });
    this.tagEl = h('span.pane-tag', { hidden: true });
    this.permEl = h('span.pane-perm', { hidden: true });
    this.remoteEl = h('span.pane-remote', { hidden: true }); // FT66-01 「→ host」
    // FT120-01: 「后台 N」 opens the background commands; FT81-01: the
    // 「未托管」 tag opens 「转为托管」.
    const tagAction = (e) => {
      const key = e.type === 'keydown';
      if (key && e.key !== 'Enter' && e.key !== ' ') return;
      if (this.tagEl.classList.contains('background-state') && this.agent) {
        if (key) { e.preventDefault(); e.stopPropagation(); }
        openBackground(this.agent.run, this.label());
        return;
      }
      if (this.agent || !this.info.unmanaged?.engine) return;
      if (key) e.preventDefault();
      openTakeoverMenu(this, this.tagEl);
    };
    this.tagEl.addEventListener('click', tagAction);
    this.tagEl.addEventListener('keydown', tagAction);
    this.dirEl = h('span.dir');
    // FT30-01: 「rebase 中 3/7 · 2 个冲突」 while the pane's repository is mid-operation.
    this.gitOpEl = h('span.pane-git-op', { hidden: true });
    this.gitOpKey = '';
    // Link state lives in the header: short text, full sentence on hover, and
    // exhausted reconnects through the status bar's one entry (OR-021 r2).
    this.linkChip = h('span.pane-link-state', { hidden: true, role: 'status' });
    this.linkChip.addEventListener('click', () => { if (this.linkCurrent?.kind === 'exhausted') manualReconnect(this.hostID); });
    this.linkChip.addEventListener('keydown', (e) => {
      if (e.key !== 'Enter' && e.key !== ' ') return;
      if (this.linkCurrent?.kind !== 'exhausted') return;
      e.preventDefault(); manualReconnect(this.hostID);
    });
    this.linkGate = new LinkNoticeGate();
    this.linkTimer = 0;
    this.linkInfo = {};
    this.linkCurrent = null;
    this.stopChip = h('span.pane-interrupted', { hidden: true, role: 'status' }); // 「已打断 · 撤回…」 (interrupt.js)
    this.usageFull = h('span.usage-full');
    this.usageMini = h('span.usage-mini');
    this.usageMeter = ctxMeter();
    this.usageEl = h('button.pane-usage', { type: 'button', hidden: true, title: '用量详情', 'aria-label': '用量详情', 'aria-haspopup': 'dialog', 'aria-expanded': 'false',
      onclick: (e) => toggleUsagePopover(this, e.currentTarget) }, this.usageFull, this.usageMini, this.usageMeter);
    // FT29-03: the agent's last test/build/lint command; a click scrolls to
    // its line in this terminal, like the user-message rail.
    this.checkEl = h('button.pane-check', { type: 'button', hidden: true, 'aria-label': '最近一次测试或构建', onclick: () => this.jumpToCheck() });
    // FT7-01: how long a waiting Agent's prompt cache stays warm.
    this.cacheEl = h('span.pane-cache', { hidden: true });
    this.changeBtn = h('button.pane-link', { type: 'button', hidden: true,
      title: `审阅这个 Agent 的改动 (${shortcutOf('reviewAgent')})：开始工作时的提交 → 当前工作区，含共享的未提交改动`,
      onclick: () => bus.emit('agent-review', { run: this.agent?.run }) }, icon('diff'), h('span', '改动'));
    this.membersBtn = h('button.pane-link.pane-members', { type: 'button', hidden: true, title: '打开团队', 'aria-label': '打开团队', onclick: () => bus.emit('agent-session-view', { run: this.agent?.run, view: 'team' }) });
    this.moreBtn = h('button.icon-btn.pane-more', { type: 'button', hidden: true, title: '会话操作', 'aria-label': '会话操作', 'aria-haspopup': 'menu', 'aria-expanded': 'false',
      onclick: (e) => openPaneMenu(this, e.currentTarget) }, icon('more'));
    // 拆分窗格头部右侧的小 ×（pane-close.js）；点击就是关闭窗格 ⌘W 的同一个函数。
    this.closeBtn = createPaneCloseButton(() => closePane(this.key));
    this.banner = h('div.pane-banner', { hidden: true, role: 'status' });
    // FT66-02 「到 host 的 ssh 已断开 · 重新连接」 (ssh-drop-model.js). Only
    // while a dropped session is on offer; the click types, nothing else does.
    this.sshEl = h('div.pane-ssh-drop', { hidden: true, role: 'group', 'aria-label': 'ssh 已断开' });
    this.sshShown = null;
    this.sshDismissed = '';
    this.sshRetriedAfter = 0;
    // FT110-02: with the banner focused, Enter is 「在此重新打开」.
    this.banner.addEventListener('keydown', (e) => {
      const action = this.banner.querySelector('.pane-reopen, .pane-agent-shell');
      if (e.key !== 'Enter' || e.target !== this.banner || !action) return;
      e.preventDefault();
      action.click();
    });
    this.bcastHint = h('span.pane-bcast-hint', { hidden: true, title: '广播输入不会发送到这个终端' }, '不接收广播');
    // FT160-01/02: a plain shell's broadcast switch, and whether it still runs
    // the previous command while the tab broadcasts.
    this.bcastBtn = h('button.pane-bcast', { type: 'button', hidden: true, onclick: () => { setBroadcastMember(this, this.bcastBtn.getAttribute('aria-pressed') !== 'true'); this.focus(); } }, '参与广播');
    this.bcastBusy = h('span.pane-bcast-busy', { hidden: true, title: '广播的输入会进入正在运行的程序，或排在它后面执行' }, '忙：上一条还没结束');
    this.unsavedHint = h('span.pane-unsaved', { hidden: true, role: 'status' });
    this.host = h('div.xterm-host');
    // TM-08: shown only while the user reads scrollback and output arrives
    // below; back at the bottom (or on the alternate screen) it goes away.
    this.newOut = h('button.term-newout', { type: 'button', hidden: true, title: '回到底部', 'aria-label': '有新输出，回到底部',
      onclick: () => { this.scrollToBottom(); this.term?.focus(); } }, icon('chevronDown'), h('span', '新输出'));
    // FT18-04: at the top of a full scrollback the oldest lines are gone from
    // xterm; ptyd's replay (all-terminal search) may still have them.
    this.topNote = h('button.term-topnote', { type: 'button', hidden: true, title: '在全部终端中搜索（查 ptyd 保留的最近 1 MiB 输出）',
      onclick: () => openWorkspaceSearch() }, h('span', '更早的输出已不在终端里'), h('span.act', '在全部终端中搜索'));
    this.host.append(this.newOut, this.topNote);
    this.linkDown = null;
    this.suppressMouseReports = false;
    this.mouseReportCleanup = null;
    // Broadcast input source (broadcast.js): xterm marks mouse reports as
    // user input too, so the pane records which DOM gesture produced the next
    // onData. Paste events are marked for the same reason.
    this.inputSource = null;
    // MAC-02: input typed while the shell answers a ⌃V waits behind it.
    this.inputHold = new InputHold({
      run: ({ d, user, source }) => this.takeInput(d, user, source),
      settle: (answer) => this.settleControlV(answer),
    });
    this.clipNoted = false;
    this.pointerHeld = false;
    this.selectHint = ''; // FT69-03 hover text set while Option/Alt is held
    this.pointerMove = null;
    this.pointerUp = null;
    this.head = h('div.pane-head', this.logoEl, this.st, this.bcastHint, this.bcastBtn, this.bcastBusy, this.nameEl, this.stateChip, this.modelEl, this.permEl, this.remoteEl, this.tagEl, this.dirEl, this.gitOpEl, this.linkChip, this.unsavedHint, this.stopChip, ...paneChips.map((fn) => fn(this)).filter(Boolean), this.cacheEl, this.usageEl, this.checkEl, this.changeBtn, this.membersBtn, this.moreBtn,
        h('div.acts', ...paneActions.map((fn) => fn(this)).filter(Boolean)), this.closeBtn);
    this.el = h('div.pane.pane-term', { dataset: { pane: this.key, term: this.id } },
      this.head, this.sshEl, this.host, this.banner);
    this.el.addEventListener('mousedown', (e) => {
      if (e.target.closest('.agent-chat')) this.markSeen();
      else if (!e.target.closest('button')) focusNextFrame(() => this.focus(), { valid: () => this.el.isConnected });
    });
    // The capture route is the single action route for terminal HTTP links.
    // xterm's own linkifier remains responsible for hover/underline but its
    // activate callbacks are no-ops. A link mousedown in a mouse-reporting TUI
    // must not also send xterm's mouse report to the PTY.
    this.host.addEventListener('mousedown', (ev) => {
      this.markInputSource('mouse');
      this.syncSelectMode(ev);
      if (ev.button !== 0) return;
      this.startPointerDrag(ev);
      const downUrl = this.urlAtEvent(ev);
      this.linkDown = { x: ev.clientX, y: ev.clientY, url: downUrl };
      if (this.linkGestureAllowed(ev) && downUrl && this.term?._core?.coreMouseService?.areMouseEventsActive) {
        // In a mouse-reporting TUI, stop xterm before it can send the press
        // (and before it registers its document mouseup/move reporters).
        this.suppressMouseReportsForGesture();
        ev.preventDefault();
        ev.stopImmediatePropagation();
        this.focus();
      }
    }, true);
    this.host.addEventListener('mouseup', (ev) => this.activateMouseLink(ev), true);
    // Before xterm's own mousemove (column-select cursor) sees the event.
    this.host.addEventListener('mousemove', (ev) => this.syncSelectMode(ev), true);
    this.el.addEventListener('paste', () => this.markInputSource('paste'), true);
    this.el.addEventListener('paste', (e) => this.onPaste(e), true);
    // FT69-01: right after xterm's own double-click selection (now stopping
    // at Chinese punctuation; the same press, so nothing wider is drawn), a
    // Han cell narrows it to the word.
    this.host.addEventListener('mousedown', (e) => { if (e.detail === 2) this.selectCjkWord(e); });
    // FT69-02: ⌘C / Ctrl+C on xterm's textarea; this runs before xterm's copy.
    this.host.addEventListener('copy', (e) => {
      const tidy = this.tidySelection();
      if (tidy === null || !e.clipboardData) return;
      e.clipboardData.setData('text/plain', tidy);
      e.preventDefault();
      e.stopPropagation();
    }, true);
    // One pane menu for every terminal pane (v1.41 output export plus the
    // split/close actions a header-less pane has no buttons for). Command-block
    // menus stop propagation first, so their rows keep their own actions. A
    // full-screen program that tracks the mouse gets the right click itself
    // (xterm has already reported it); Shift+right-click still opens the menu.
    this.el.addEventListener('contextmenu', (e) => {
      if (!this.host.contains(e.target)) return;
      e.preventDefault();
      e.stopPropagation();
      if (this.term?._core?.coreMouseService?.areMouseEventsActive && !e.shiftKey) return;
      focusNextFrame(() => this.focus(), { valid: () => this.el.isConnected });
      openTerminalMenu(this, e.clientX, e.clientY);
    });
    this.el.addEventListener('pointerdown', () => bus.emit('terminal-will-focus', this.key), true); // v1.17: drop.js saves VS Code first
    // FT38-03: a trackpad pinch zooms every terminal font of this window
    // (WebKit gesture events; Chromium reports a pinch as wheel + ctrlKey).
    // Mac only: elsewhere Ctrl+wheel is the user's, and goes to the program.
    if (isMac) {
      let start = 0, acc = 0;
      this.host.addEventListener('gesturestart', (e) => { e.preventDefault(); start = termFontSize(); fontGesture = this; }, true);
      this.host.addEventListener('gesturechange', (e) => { e.preventDefault(); if (start) zoomTerminals(0, this, pinchSize(start, e.scale)); }, true);
      this.host.addEventListener('gestureend', (e) => { e.preventDefault(); start = 0; fontGesture = null; resizeGate.dragEnded(); }, true);
      this.host.addEventListener('wheel', (e) => {
        if (!e.ctrlKey) return;
        e.preventDefault(); e.stopImmediatePropagation();
        acc += e.deltaY;
        const steps = Math.trunc(acc / 20);
        if (!steps) return;
        acc -= steps * 20;
        zoomTerminals(0, this, termFontSize() - steps);
      }, { capture: true, passive: false });
    }
    // v1.10: in the alternate screen, wheel input goes out once per animation frame
    this.host.addEventListener('wheel', () => {
      this.markInputSource('mouse'); // a wheel report is a mouse report
      if (this.term?.buffer.active.type === 'alternate') { this.wheel.events++; this.batchInput(); }
    }, { capture: true, passive: true });
    this.cwdSoon = debounce(() => this.refreshCwd(), 600);
    this.blocks = new CommandBlocks(this); // v1.22 command blocks
    this.menu = blockMenu(this);
    this.makeTerm();
    // Managed Agent panes get the conversation rail; plain shells never do.
    // The rail owns its own listeners and unsubscribes when the pane is not
    // on screen (IntersectionObserver + visibilitychange).
    this.rail = this.agent ? new AgentRail(this) : null;
    // v1.43: a pane in an Argo worktree shows its initialisation state in the
    // existing banner. Polling stops when the pane is gone or setup ends.
    this.setupText = '';
    this.setupTitle = '';
    this.setupUnwatch = null;
    this.chat = new AgentChat(this);
    this.update();
    // W1: do not connect here. A workspace switch creates a pane for every
    // terminal it lists; the visible ones connect first (connectShown, or
    // ensureOpen), the hidden ones one by one in the background afterwards
    // (pumpBackground), so eight replays never compete with the one on screen.
    // v1.43: the terminal response already carries the worktree summary. No
    // per-pane status request while mounting; only a running worktree is
    // polled, and panes in the same worktree share one poller.
    this.applySetupSummary();
  }
  renderSetupSummary(st) {
    this.setupText = '';
    this.setupTitle = '';
    if (st && (st.state === 'pending' || st.state === 'running')) {
      this.setupText = `工作树初始化中…${st.portRange ? ` · 端口段 ${st.portRange}` : ''}`;
      this.setupTitle = [st.command || '', st.error || ''].filter(Boolean).join('\n');
    } else if (st && st.state === 'unknown') {
      this.setupText = st.error || '工作树初始化状态未知';
    } else if (st && st.state === 'failed') {
      this.setupText = `工作树初始化失败：${st.error || '见日志'}`;
      this.setupTitle = [st.command ? `命令：${st.command}` : '', st.exitCode !== null && st.exitCode !== undefined ? `退出码：${st.exitCode}` : '', st.error || ''].filter(Boolean).join('\n');
    }
    this.update();
  }
  applySetupSummary() {
    this.unwatchSetup?.();
    this.unwatchSetup = null;
    if (this.released) { this.renderSetupSummary(null); return; }
    const st = this.info.setup;
    this.renderSetupSummary(st);
    if (!st || (st.state !== 'pending' && st.state !== 'running')) return;
    const key = st.worktree || this.info.cwdNow || this.info.cwd;
    if (!key) return;
    this.unwatchSetup = watchSetup(key, (next) => {
      if (this.released) return;
      this.info.setup = next;
      this.renderSetupSummary(next);
      if (next && next.state !== 'pending' && next.state !== 'running') {
        this.unwatchSetup?.();
        this.unwatchSetup = null;
      }
    });
  }
  makeTerm() {
    this.fontMeasurementPending = false;
    this.geometry = null;
    this.syncing = true;
    this.term = new Terminal({
      allowProposedApi: true, wordSeparator: WORD_SEPARATOR, fontFamily: fontFamilyFor(app.settings.termFontFamily), fontSize: termFontSize(), lineHeight: app.settings.termLineHeight, cursorBlink: true,
      scrollback: app.settings.termScrollback, macOptionIsMeta: optionIsMeta(), drawBoldTextInBrightColors: false, minimumContrastRatio: minContrast(), screenReaderMode: screenReader(),
      // TM-03 / FT69-03: set per gesture by syncSelectMode (term-select.js).
      macOptionClickForcesSelection: false,
      // OSC 8 links are offered as links and routed through the same validation
      // and menu as bare URLs. Unsafe schemes are rejected before any action.
      linkHandler: {
        // Hover/underline still come from xterm; action is capture-only so a
        // provider callback cannot open the same gesture twice.
        activate: () => false,
        hover: (_ev, uri) => { this.host.title = this.urlHint(uri); },
        leave: () => { this.host.title = ''; leaveImage(); },
      },
    });
    this.unbindTermTheme = bindXtermTheme(this.term);
    const term = this.term;
    // Hidden panes parse output before reveal. xterm creates its native color
    // service in open(), so open lazily before a color control reaches it.
    // Return false to keep xterm's own queries, explicit colors and resets.
    for (const osc of [4, 10, 11, 12, 104, 110, 111, 112]) {
      term.parser.registerOscHandler(osc, () => {
        if (this.term === term) this.openTerm();
        return false;
      });
    }
    this.fit = new OverlayScrollbarFitAddon();
    this.term.loadAddon(this.fit);
    this.term.loadAddon(new Unicode11Addon());
    this.term.unicode.activeVersion = '11';
    this.searchAddon = new SearchAddon({ highlightLimit: HIGHLIGHT_LIMIT }); // FT60-05
    this.term.loadAddon(this.searchAddon);
    // xterm's onData carries both human input and the terminal's automatic
    // DA/DSR/color answers.  onUserInput fires synchronously only for the
    // former (including paste and mouse-generated data), so it is the source
    // marker used by the daemon's trust guard.  Binary input is mouse
    // tracking, never an automatic text reply.
    this.inputUserPending = false;
    const coreService = this.term._core?.coreService;
    this.inputOriginSupported = !!coreService?.onUserInput;
    if (this.inputOriginSupported) {
      coreService.onUserInput(() => { this.inputUserPending = true; });
    } else {
      // Fail closed: without xterm's user-input event we cannot distinguish a
      // real keystroke/paste from an automatic DA/DSR reply. Treat every
      // onData as user input so the daemon's trust guard cancels instead of
      // guessing by bytes.
      console.error('Argo: xterm onUserInput unavailable; startup trust auto-confirm disabled');
    }
    this.term.onData((d) => {
      // Consume the input-origin marker even when this report is dropped:
      // xterm's onUserInput fires for SGR mouse reports, and leaving it set
      // would mislabel the next automatic DA/DSR reply as human input.
      const user = !this.inputOriginSupported || this.inputUserPending;
      this.inputUserPending = false;
      const source = this.inputSource || 'keyboard';
      // A click/drag on a link is an Argo gesture, not child-TUI input. Drop
      // only xterm's mouse reports for that gesture; coordinates and mode are
      // still owned by xterm for non-link areas.
      if (this.suppressMouseReports && isXtermMouseReport(d)) return;
      if (user && this.inputHold.push({ d, user, source })) return;
      this.takeInput(d, user, source);
    });
    // The parser runs this before the DA1 query that follows the probe, so the
    // answer reaches the CLI first, as its probe requires.
    // FT110-02: the shell's own directory report. ptyd answers an ended
    // terminal with its start directory, so this is what 在此重新打开 uses.
    this.term.parser.registerOscHandler(7, (data) => {
      const dir = osc7Dir(data);
      if (dir) this.oscCwd = dir;
      return false;
    });
    this.term.parser.registerOscHandler(7501, (data) => {
      const managed = !!this.agent && this.agent.engine !== 'other';
      if (answersProgramStatus(data, { live: !this.syncing, managed })) this.sendInput(enc.encode(PROGRAM_STATUS_REPLY), false);
      return true;
    });
    this.term.onBinary((d) => {
      // Classic X10/DEFAULT mouse encoding uses triggerBinaryEvent, so the
      // same gesture suppression must cover onBinary too. The marker is
      // consumed either way; non-dropped binary input keeps this pane's
      // existing human-input semantics.
      this.inputUserPending = false;
      if (this.suppressMouseReports && isXtermMouseReport(d)) return;
      const b = new Uint8Array(d.length);
      for (let i = 0; i < d.length; i++) b[i] = d.charCodeAt(i) & 255;
      this.sendInput(b, true);
    });
    // Reflow changes cell ranges even when the logical text is identical.
    // Replace old precise covers synchronously; invalidate in-flight answers.
    this.term.onResize(() => { this.mask.restart(); if (!this.syncing && !this.remoteResize) this.sendResize(); });
    this.term.registerLinkProvider({ provideLinks: (y, cb) => this.provideLinks(y, cb) });
    // MAC-01: OSC 52 is always consumed here; a query is never answered.
    this.term.parser.registerOscHandler(52, (data) => { this.onOsc52(data); return true; });
    // TM-08: one comparison per parsed write; the DOM changes only when the
    // button's state does.
    const scrolledUp = () => { const b = term.buffer.active; return b.type === 'normal' && b.viewportY < b.baseY; };
    term.onWriteParsed(() => { if (!this.syncing && scrolledUp()) this.setNewOutput(true); this.mask.output(); });
    // onScroll also fires for every output line; hints need the frame's final viewport.
    term.onScroll(() => {
      this.mask.scroll();
      // Viewport dispatches user scrolls synchronously while handling the
      // scrollbar. Output/resize syncs must not cancel a pending restoration.
      if (this.term === term && term._core?._viewport?._isHandlingScroll && !scrolledUp()) this.readBack = false;
      if (this.scrollStatusFrame) return;
      this.scrollStatusFrame = requestAnimationFrame(() => {
        this.scrollStatusFrame = 0;
        if (this.term !== term || this.released) return;
        const b = term.buffer.active, normal = b.type === 'normal';
        if (!normal || b.viewportY >= b.baseY) this.setNewOutput(false);
        this.setTopNote(normal && b.viewportY === 0 && b.baseY > 0 && b.length >= term.rows + term.options.scrollback);
      });
    });
    term.buffer.onBufferChange(() => { this.setNewOutput(false); this.setTopNote(false); this.mask.restart(); });
    // FT124-03: covers for credentials while presenting, for this xterm.
    (this.mask ||= new TermMask(this)).restart();
    // stream bytes go through the command blocks (v1.22), which interleave their marks
    this.flow = new TermFlow({
      write: (b, cb) => this.blocks.feed(b, cb),
      // The old screen's queued bytes must not land after the reset; what
      // follows is the replay for the new one.
      reset: () => {
        // 所有重建回放都保留阅读意图；gap 通知仍由 resync 单独负责。
        // 未完成回放中的空画面不能覆盖意图；只由有效 ready 消费。
        // 回看者落到新缓冲的首行，底部读者继续跟随最新输出。
        this.readBack ||= scrolledUp();
        if (this.geometry) { this.geometry.fit = null; this.geometry.remote = null; }
        termBatch.drop(this);
        // Cancel an unfinished escape sequence, then reset in parser order:
        // old bytes already handed to xterm must finish before the new replay.
        // Keep this binary so an unfinished UTF-8 character is cancelled too.
        term.write(Uint8Array.of(0x18, 0x1b, 0x63)); // CAN + RIS
        this.blocks.reset(); this.setNewOutput(false); this.setTopNote(false); this.mask.restart();
      },
      ack: (n) => this.sock?.sendJSON({ type: 'ack', n }),
      resize: (cols, rows) => this.resizeScreen(cols, rows),
      ready: () => {
        if (this.term !== term || this.released || !this.sock?.open) return;
        this.inputGeometry().known = { cols: term.cols, rows: term.rows };
        this.syncing = false; this.refit(); bgPump();
        this.sendViewerReady();
        if (this.geometry?.waiter) this.claimOnActivity();
        const r = this.resync, readBack = this.readBack;
        this.resync = null;
        this.readBack = false;
        if (readBack) term.scrollToTop();
        if (r) this.showResync(r.dropped);
      },
    });
    this.released = false;
  }
  // Only a parsed current snapshot, native color service and a live reply
  // transport authorize startup. Empty replay must open xterm as well.
  sendViewerReady() {
    const v = this.viewerLaunch, socket = this.sock, term = this.term;
    if (!v || v.sent || document.hidden || this.released || this.syncing || !socket?.open || v.socket !== socket || v.generation !== socket.generation || !term) return;
    this.openTerm();
    if (this.term !== term || !term.element || !this.inputOriginSupported) { this.showBanner('终端颜色应答尚未就绪，Codex未启动。'); return; }
    this.inputQueue(true);
    v.sent = socket.sendJSON({ type: 'viewer-ready', viewer: v.proof });
  }
  setNewOutput(on) {
    if (this.newOut.hidden !== on) return;
    // FT60-02: the tooltip names the shortcut (registered after the first panes).
    if (on) { const k = shortcutOf('scrollTerminalBottom'); this.newOut.title = k ? `回到底部 (${k})` : '回到底部'; }
    this.newOut.hidden = !on;
  }
  // A user's explicit bottom action supersedes a pending replay restoration,
  // including when the replacement screen is still empty.
  scrollToBottom() {
    this.readBack = false;
    this.term?.scrollToBottom();
    this.setNewOutput(false);
  }
  setTopNote(on) { if (this.topNote.hidden === on) this.topNote.hidden = !on; }
  // A short notice in the pane's corner (FT38-03 font zoom); one at a time.
  showHint(text) {
    clearTimeout(this.hintTimer);
    if (!this.hintEl) { this.hintEl = h('div.term-hint', { role: 'status' }); this.host.append(this.hintEl); }
    if (!this.hintEl.isConnected) this.host.append(this.hintEl);
    this.hintEl.textContent = text;
    this.hintEl.hidden = false;
    this.hintTimer = setTimeout(() => { if (this.hintEl) this.hintEl.hidden = true; }, 1500);
  }
  // LRU eviction (termpool.js): free the xterm and the socket; revive() on demand
  release() {
    switchTimings.forget(this);
    this.mountGeneration = (this.mountGeneration || 0) + 1;
    // LRU 恢复会重建 xterm；把回看意图交给同一条回放完成路径。
    const b = this.term?.buffer?.active;
    if (b?.type === 'normal' && b.viewportY < b.baseY) this.readBack = true;
    this.cancelGeometryInput();
    this.cancelCwdObservation();
    cancelAnimationFrame(this.raf);
    cancelAnimationFrame(this.scrollStatusFrame); this.scrollStatusFrame = 0;
    this.inputHold.drop();
    this.endPointerDrag();
    closeTerminalSearch(this);
    closeTermHints(this);
    this.flow?.closed();
    this.sock?.close(); this.sock = null;
    this.handoff?.close(); this.handoff = null;
    this.blocks?.reset();
    this.rail?.releaseTerm();
    this.dropWebgl();
    this.unbindTermTheme?.(); this.unbindTermTheme = null;
    this.term?.dispose(); this.term = null; this.flow = null; this.searchAddon = null;
    this.opened = false; this.released = true;
    this.chat?.cancelRead();
    this.unwatchSetup?.();
    this.unwatchSetup = null;
    this.host.textContent = '';
    this.setNewOutput(false);
    this.setTopNote(false);
    this.host.append(this.newOut, this.topNote);
    // After flow.closed(): a pending replay was just queued and belongs to no
    // screen any more.
    termBatch.drop(this);
  }
  revive() {
    if (!this.released) return;
    this.makeTerm();
    this.connect();
  }
  get ctx() { return isFloating(this) ? floating.state.ctx : termCtx.bound(this.hostID).get(this.id); }
  get floating() { return isFloating(this); }
  get agent() { return this.info.agent || null; }
  get isAgentPane() { return !!this.agent || !!this.info?.unmanaged?.engine; }
  get bracketedMode() { return !!this.term?.modes?.bracketedPasteMode; }
  setBroadcastHint(on) { if (this.bcastHint) this.bcastHint.hidden = !on; }
  // member: true / false while the tab broadcasts, null when the switch does not apply.
  setBroadcastMember(member) {
    if (!this.bcastBtn) return;
    this.bcastBtn.hidden = member === null;
    if (member !== null) {
      this.bcastBtn.setAttribute('aria-pressed', String(member));
      this.bcastBtn.textContent = member ? '参与广播' : '已排除';
      this.bcastBtn.title = member ? '点击让这个终端不参与本次广播' : '这个终端不接收也不发出广播；点击重新参与';
    }
    this.paintBroadcastBusy();
  }
  blocksChanged() { this.paintBroadcastBusy(); }
  paintBroadcastBusy() {
    if (!this.bcastBusy) return;
    const on = this.bcastBtn?.getAttribute('aria-pressed') === 'true' && !this.bcastBtn.hidden;
    this.bcastBusy.hidden = !(on && busyState(this.blocks?.recs) === 'busy');
  }
  // UD-07: VS Code could not save n files before this Agent got the focus.
  setUnsavedHint(n) {
    const show = n > 0 && this.isAgentPane;
    this.unsavedHint.hidden = !show;
    const text = show ? `${n} 个文件未保存，Agent 读到的是旧内容` : '';
    if (this.unsavedHint.textContent !== text) this.unsavedHint.textContent = text;
    this.unsavedHint.title = show ? text + '。在编辑器里保存成功后，这条提示会消失。' : '';
  }
  // Input from this view's keyboard, paste or mouse (user), or xterm's own
  // replies, on to the terminal and any broadcast group.
  userInput(d, user = true, source = this.inputSource || 'keyboard') {
    // Typing claims this view's grid. The input queue waits for its parser
    // fence and resize send before handing the key/paste to that same socket.
    if (user) this.claimOnActivity();
    this.sendInput(enc.encode(d), user);
    // FT37-02 latency-hint.js times from here: a key held behind a ⌃V
    // (InputHold) counts from when it actually goes out.
    if (user && source === 'keyboard') bus.emit('terminal-typed', { pane: this, data: d });
    this.fanOut(d, { user, source });
    if (d.includes('\r')) { this.cwdSoon(); this.observeStartup(); }
  }
  // A dismissible note under the header (FT33-01). It floats over the
  // terminal so the PTY keeps its size; one at a time. action: {label, run}.
  showNote(text, action = null) {
    this.note?.remove();
    const close = () => { const had = this.note?.contains(document.activeElement); this.note?.remove(); this.note = null; if (had) this.focus(); };
    this.note = h('div.pane-note', { role: 'status' }, h('span', text),
      action ? h('button.btn.sm', { type: 'button', onclick: () => { close(); action.run(); } }, action.label) : null,
      h('button.btn.sm', { type: 'button', onclick: close }, '知道了'));
    this.el.append(this.note);
  }
  // The workspace summary also owns the sidebar row, including when this
  // pane is restored outside the active workspace. Terminal metadata has no
  // members; keep that absence explicit until the summary is available.
  card() { return (this.agent && app.agentsByWs.bound(this.hostID).get(this.ws)?.find((a) => a.run === this.agent.run)) || this.agent; }
  // Usage evidence: a managed card's native summary, or the native accounting
  // bound to a manually started CLI. null means unknown, never zero.
  usageOf() { return this.agent ? this.card()?.usage : this.info.unmanaged?.usage; }
  logo() { return this.agent ? cliLogo(this.agent.profile) : icon('terminal'); }
  // One xterm onData report on its way to the PTY. FT34-04: typing into an
  // Agent handed to a fork waits for a confirm (handed.js), a key held behind
  // a ⌃V (MAC-02 InputHold) included.
  takeInput(d, user, source) {
    if (user && this.agent && !isXtermMouseReport(d) && inputHold?.(this, d)) return;
    this.userInput(d, user, source);
  }
  // MAC-02: in an Agent terminal inside the Mac shell, ⌃V first asks the
  // shell whether the Mac clipboard holds an image (Claude Code's image paste
  // key). Other terminals, other keys and other shells keep xterm's ⌃V.
  onKey(e) {
    if (!isControlV(e) || !this.isAgentPane || !canAskClipboardImage()) return false;
    e.preventDefault();
    this.inputHold.decide(clipboardImage());
    return true;
  }
  // An image goes the ⌘V image way (/api/paste-image, its path typed); no
  // image sends the ⌃V byte xterm would have sent.
  settleControlV(answer) {
    if (this.released) return;
    const file = clipboardImageFile(answer?.png);
    if (file) { this.pasteImage(file); return; }
    if (answer?.tooLarge) { toast('图片超过 10 MiB，没有粘贴', 'warn'); return; }
    if (!answer?.none) {
      const message = answer?.denied ? '未能读取剪贴板图片，请在当前 Argo 窗口重新按 Ctrl-V，或用 ⌘V 粘贴'
        : answer?.reason === 'timeout' ? '读取剪贴板图片超时，请重试，或用 ⌘V 粘贴'
        : '读取剪贴板图片失败，请重新复制图片后粘贴，或用 ⌘V 粘贴';
      toast(message, 'warn');
    }
    this.scrollToBottom();
    this.takeInput('\x16', true, 'keyboard');
  }
  // MAC-01: a program's OSC 52 clipboard write (osc52Accepted says which
  // terminal may write). Queries and clears are ignored.
  onOsc52(data) {
    const req = parseOsc52(data);
    if (req.kind === 'ignore') return;
    const tab = tabOf(this.ctx, this.key);
    const accepted = osc52Accepted({
      replaying: this.syncing,
      visible: isFloating(this) ? floating.visible(this) : visiblePane(this.key),
      focusedPane: isFloating(this) ? this.el.contains(document.activeElement) : !!tab && (tab.focus || leafKeys(tab.tree)[0]) === this.key,
      windowActive: document.hasFocus() || nativeWindowKey === true,
    });
    if (!accepted) { count('terminal.osc52Dropped'); return; }
    if (req.kind === 'tooLarge') { this.noteClipTooLarge(); return; }
    count('terminal.osc52Write');
    writeClipboardText(req.text);
  }
  // Said once per pane, at the top of the pane, without moving the terminal.
  noteClipTooLarge() {
    if (this.clipNoted) return;
    this.clipNoted = true;
    const note = h('div.pane-clip-note', { role: 'status' }, '要复制的内容超过 1 MiB，没有写入剪贴板');
    this.el.append(note);
    setTimeout(() => note.remove(), 6000);
  }
  sendInput(b, user = true) {
    // Native keys, raw paste and processed text share this acceptance point.
    // A queued user action supersedes replay restoration even without scrolling;
    // replies, empty writes and input refused by sendNow's size limit do not.
    if (user && b.length && b.length <= INPUT_MAX) this.readBack = false;
    if (user && this.wheelFrame.pending) { this.wheelFrame.push(b); return; }
    this.sendNow(b, user);
  }
  // Resolves to whether every piece was handed to the socket or written.
  sendNow(b, user = true) {
    bgNoteInput();
    if (b.length > INPUT_MAX) { toast('粘贴内容超过 8 MiB，没有发送', 'warn'); return Promise.resolve(false); }
    // The socket when it is open, else the HTTP fallback; in typing order
    // across both (PS-1, inputbatch.js orderedInput).
    // FT59-06: the pieces of one paste are one group in the queue.
    const parts = splitInput(b);
    // DA/DSR replies must be able to finish a replay while human input waits
    // for its geometry. Reuse the same bounded transport queue for replies;
    // keyboard/paste bytes retain their original FIFO.
    const queue = this.inputQueue(!user);
    return parts.length > 1 ? queue.pushAll(parts, user) : queue.push(b, user);
  }
  // One FIFO per pane for keys, linkage writes and submits (BG1-13).
  // Protocol replies have their own transport FIFO: even a reply queued
  // before a disconnect must not end up behind a later geometry wait.
  inputQueue(reply = false) {
    const key = reply ? 'replyOrder' : 'inputOrder';
    if (this[key]) return this[key];
    const hostID = this.hostID, id = this.id;
    return this[key] = orderedInput((p, u) => {
      if (this.hostID !== hostID || this.id !== id) return false;
      if (u) { this.claimOnActivity(); if (!this.geometryInputReady()) return false; }
      return !!this.sock?.open && this.sock.sendInput(p, u);
    }, async (p, u, signal) => {
      try {
        if (u && !this.geometryInputReady()) {
          const g = this.geometry;
          while (await this.waitForGeometry(g, signal)) {
            // A resize or reconnect can happen between waking the waiter and
            // this continuation. Recheck under the original queue timeout.
            if (signal.aborted || this.geometry !== g || this.released) return false;
            this.claimOnActivity();
            if (this.sock?.open && this.geometryInputReady()) return this.sock.sendInput(p, u);
          }
          return false;
        }
        await apiFor(hostID).terminalInput(id, new TextDecoder().decode(p), u, { signal });
        lostInputToastAt = 0;
        return true;
      } catch { return false; }
    }, INPUT_CHUNK, INPUT_HTTP_TIMEOUT_MS, {
      // HTTP input is not idempotent: retrying could type twice. Say it was
      // not sent (or, timed out, may not have arrived) instead of silently
      // dropping or duplicating it.
      onLost: ({ aborted }) => {
        if (Date.now() - lostInputToastAt < 5000) return;
        lostInputToastAt = Date.now();
        toast(aborted ? '终端输入请求超时，刚才的输入可能没有送达；请检查后再输入' : '连接中断，刚才的输入没有发送；恢复后请重新输入', 'err');
      },
      // FT59-06: a split paste stops at the refused piece; say how much of it
      // the terminal really got.
      onCut: ({ sent, total, aborted }) => {
        lostInputToastAt = Date.now();
        const why = aborted ? '终端输入请求超时' : '连接中断';
        toast(sent ? `${why}，粘贴只发出了前 ${fmtBytes(sent)} / 共 ${fmtBytes(total)}，其余没有发送` : `${why}，粘贴没有发送（共 ${fmtBytes(total)}）`, 'err');
      },
    });
  }
  // OR-8: a wheel notch in an alternate-screen program opens a frame; all
  // input until the next animation frame (the wheel's arrows or mouse
  // reports and any key typed meanwhile, in order) goes out as one message.
  batchInput() { if (!this.wheelFrame.pending) this.wheelFrame.push(new Uint8Array(0)); }
  // A DOM gesture that xterm will turn into input. Cleared after the task so
  // the onData it caused sees it and a later keystroke does not.
  markInputSource(source) {
    this.inputSource = source;
    queueMicrotask(() => { if (this.inputSource === source) this.inputSource = null; });
  }
  // xterm attaches its drag listeners to the document, so a mouse report of a
  // drag arrives outside this pane's element. Track the gesture while a
  // button is down to keep marking it as mouse input.
  startPointerDrag(down) {
    this.endPointerDrag();
    this.pointerHeld = true;
    const term = this.term, selection = term?._core?._selectionService;
    const selecting = !!this.host.querySelector('.xterm-screen')?.contains(down.target) && selection && (!term._core.coreMouseService.areMouseEventsActive || selection.shouldForceSelection(down));
    this.pointerSelecting = selecting;
    const before = JSON.stringify(term?.getSelectionPosition());
    let moved = false;
    this.pointerMove = (ev) => {
      const pane = ev.target.closest?.('.pane');
      if (!(ev.buttons & 1) || selecting && pane && pane !== this.el) { this.endPointerDrag(); return; }
      moved ||= Math.abs(ev.clientX - down.clientX) > 2 || Math.abs(ev.clientY - down.clientY) > 2;
      this.markInputSource('mouse');
    };
    this.pointerUp = (ev) => {
      if (ev.button !== 0) return;
      this.markInputSource('mouse');
      const inside = this.host.contains(ev.target);
      const copy = inside && selecting && term.hasSelection() && (moved || down.detail > 1 || before !== JSON.stringify(term.getSelectionPosition()));
      this.endPointerDrag(!inside);
      // Still in the release's trusted gesture: WebKit requires this for clipboard writes.
      if (copy && app.settings.termCopyOnSelect) this.copyOnSelect();
    };
    document.addEventListener('mousemove', this.pointerMove, true);
    document.addEventListener('mouseup', this.pointerUp, true);
    if (selecting) {
      this.pointerCancel = () => this.endPointerDrag();
      this.pointerFocus = (ev) => { if (!this.el.contains(ev.target)) this.endPointerDrag(); };
      this.pointerDown = (ev) => { if (!this.host.contains(ev.target)) this.endPointerDrag(); };
      document.addEventListener('mousedown', this.pointerDown, true);
      document.addEventListener('focusin', this.pointerFocus, true);
      document.addEventListener('pointercancel', this.pointerCancel, true);
      window.addEventListener('blur', this.pointerCancel);
    }
  }
  endPointerDrag(cancelSelection = true) {
    // The pinned xterm has no public cancel-drag API. Detach its document listeners
    // and autoscroll timer without clearing the user's existing selection.
    if (this.pointerSelecting && cancelSelection) this.term?._core?._selectionService?._removeMouseDownListeners();
    this.pointerHeld = false;
    this.pointerSelecting = false;
    if (this.pointerMove) document.removeEventListener('mousemove', this.pointerMove, true);
    if (this.pointerUp) document.removeEventListener('mouseup', this.pointerUp, true);
    if (this.pointerDown) document.removeEventListener('mousedown', this.pointerDown, true);
    if (this.pointerFocus) document.removeEventListener('focusin', this.pointerFocus, true);
    if (this.pointerCancel) {
      document.removeEventListener('pointercancel', this.pointerCancel, true);
      window.removeEventListener('blur', this.pointerCancel);
    }
    this.pointerMove = null;
    this.pointerUp = null;
    this.pointerDown = null;
    this.pointerFocus = null;
    this.pointerCancel = null;
  }
  // The tab and the panes that get a copy of this pane's input; none for an
  // Agent pane or a tab without broadcast.
  broadcastTargets() {
    if (isFloating(this)) return { tab: null, targets: [] };
    if (this.isAgentPane) return { tab: null, targets: [] }; // typing into an agent pane is local
    const tab = tabOf(this.ctx, this.key);
    if (!tab || !broadcasts.has(tab.id)) return { tab: null, targets: [] };
    return { tab, targets: selectBroadcastTargets(allTabInfos(tab), this.key).map((d) => panes.get(d.key)).filter(Boolean) };
  }
  // Copy keyboard/paste input to the tab's other plain shells (v1.37). The
  // source pane has already sent its own copy; this only fans out.
  fanOut(text, { user = true, source = 'keyboard' } = {}) {
    if (!user) return;
    const { tab, targets } = this.broadcastTargets();
    if (!targets.length) return;
    const kind = classifyInput(text, { user, source });
    if (!broadcastable(kind)) return;
    // `to`: a held Enter/paste goes out later, only to these (guardBroadcastEnter).
    const deliver = (sends, to = null) => {
      for (const [t, payload, bytes] of sends) {
        if (to && !to.includes(t)) continue;
        t.sendInput(bytes, true);
        t.afterBroadcastInput(payload);
      }
    };
    const sends = [];
    let count = 0;
    if (kind === 'paste') {
      for (const t of targets) {
        const payload = pasteForTarget(text, t);
        if (!payload.length) continue;
        const bytes = enc.encode(payload);
        if (bytes.length > INPUT_MAX) continue; // the source already reported the refusal
        sends.push([t, payload, bytes]);
      }
      count = sends.filter(([, payload]) => pasteRunsLines(payload)).length;
    } else {
      const bytes = enc.encode(text);
      if (bytes.length > INPUT_MAX) return; // the source already reported the refusal
      for (const t of targets) sends.push([t, text, bytes]);
      if (text.includes('\r')) { count = sends.length; noteBusyEnter(tab, targets); }
    }
    if (count && guardBroadcastEnter(tab, this, sends, count, deliver)) return;
    deliver(sends);
  }
  afterBroadcastInput(text) {
    if (!/[\r\n]/.test(text)) return;
    this.cwdSoon();
    this.observeStartup();
  }
  connect() {
    if (this.sock) return; // already connected (or waiting to reconnect); never two streams for one pane
    // N8: a terminal this page just created comes with its first socket open.
    const adopt = this.handoff;
    this.handoff = null;
    this.sock = new LiveSocket(() => terminalIoPath(this.id, this.flow?.since()), {
      client: clientFor(this.hostID),
      core: true,
      adopt,
      onOpen: () => {
        this.viewerLaunch = null;
        this.syncing = true;
        this.showBanner(null);
        this.flow?.open();
        this.update();
      },
      onBinary: (b) => { const st = termStat(this.id, this.hostID); st.msgs++; st.bytes += b.byteLength; bgNoteOutput(this); if (!this.syncing && b.byteLength) floating?.noteOutput(this); this.flow?.data(b); },
      onText: (m) => {
        termStat(this.id, this.hostID).msgs++;
        if (m.type === 'snapshot') {
          this.viewerLaunch = m.viewer ? { proof: m.viewer, socket: this.sock, generation: this.sock.generation, sent: false } : null;
          this.syncing = true;
          if (!this.flow?.snapshot(m)) {
            this.showBanner('终端服务不支持尺寸回放，请使用配套版本的 Argo / ptyd 后重新连接。');
            this.sock.close();
            return;
          }
          this.blocks.onSnapshot(m); // flow first: it may reset the view and blocks
          this.updateSshDrop();
          if (this.el?.offsetParent) editorBootGate.open(); // a visible terminal has its first screen
        }
        else if (m.type === 'viewer-request') { this.viewerLaunch = { proof: m.viewer, socket: this.sock, generation: this.sock.generation, sent: false }; this.sendViewerReady(); }
        else if (m.type === 'viewer-started') { this.viewerLaunch = null; this.info.awaitingViewer = false; this.showBanner(null); }
        else if (m.type === 'resize') this.resizeScreen(m.cols, m.rows);
        else if (m.type === 'gap') { // a fresh snapshot follows on the same stream (FT60-03: said once replayed)
          this.resync = { dropped: (this.resync?.dropped || 0) + (Number(m.dropped) || 0) };
          this.flow?.gap();
        }
        else if (m.type === 'block' && m.block) { this.blocks.onBlock(m.block); this.updateSshDrop(); } // v1.22 command blocks
        else if (m.type === 'title' && typeof m.title === 'string') noteTitle(this, m.title);
        else if (m.type === 'exit') {
          const hadManual = unmanagedSignature(this.info.unmanaged) !== '';
          this.info.alive = false; this.info.exitCode = m.code;
          this.syncing = false;
          this.searchAddon?.clearDecorations();
          // Keep the last proof of a manual CLI for the reopen record: an
          // exited unmanaged Agent can still be resumed by its native session.
          this.info.unmanagedExited = this.info.unmanaged || this.info.unmanagedExited;
          this.info.unmanaged = undefined;
          this.update(); renderTabs();
          reconcileBroadcast(tabOf(this.ctx, this.key));
          // A manual CLI's terminal has no server-side agent event; the count
          // must drop now, not at the next unrelated render.
          if (hadManual) bus.emit('terminals-changed');
          bus.emit('terminal-ended');
        }
      },
      onState: (s, info = {}) => {
        // A stream that failed or stopped no longer holds a background slot.
        if (s !== 'connecting' && s !== 'open') bgPump();
        // OR-11: a lost link is never shown as 「已退出」. The terminal keeps
        // its server-side process; only an explicit exit/close ends it. The
        // link notice is a header marker now, so it never covers output.
        if (s === 'retry' || s === 'exhausted' || s === 'waiting-host') this.flow?.closed();
        if (s === 'retry' || s === 'exhausted' || s === 'waiting-host' || s === 'connecting') this.linkInfo = info;
        else this.linkInfo = {};
        if (s === 'gone') { this.info.alive = false; this.linkInfo = {}; this.refreshLinkNotice(); this.showBanner('终端已不存在', true); bus.emit('terminal-ended'); return; }
        this.refreshLinkNotice();
      },
    });
  }
  // Writes into xterm's queue: bytes (cb after they are parsed), or a
  // command-block mark (cmdblocks.js), a function that runs after the bytes
  // written before it. Flow control is TermFlow's (acks), not done here.
  //
  // perf_storm: the call only queues. termbatch.js hands the queue to xterm
  // once per frame for a pane that is not on screen, and in the next task for
  // the pane the user is looking at (its echo must not wait for a frame).
  write(x, cb) {
    if (!this.term) return;
    this.writeVersion = (this.writeVersion || 0) + 1;
    termBatch.push(this, x, cb);
  }
  writeStream(b, cb) {
    if (!this.term) return;
    const st = termStat(this.id, this.hostID);
    st.writes++; st.writeBytes += b.length;
    this.term.write(b, cb);
  }
  writeOp(fn, cb) {
    if (!this.term) return;
    this.term.write('', () => { fn(); cb?.(); });
  }
  isOnScreen() { return !this.released && !this.chat?.active && (isFloating(this) ? floating.visible(this) : visiblePane(this.key)); }
  // The pane was revealed: its queued output is part of the screen the user
  // is switching to, so write it before anything the reveal enqueues next.
  flushOutbox() { termBatch.flushOwner(this); }
  // Resize in the parser queue between bytes from the old/new PTY sizes.
  // A replayed resize changes only xterm; it must never resize the PTY back.
  resizeScreen(cols, rows) {
    // A resumed connection keeps the queued bytes, including bytes on either
    // side of this resize. Only a screen reset may invalidate their geometry.
    const flow = this.flow, screenEpoch = flow.screenEpoch, term = this.term;
    const g = this.inputGeometry(), remote = {};
    g.remote = remote;
    this.write(() => {
      if (this.flow !== flow || flow.screenEpoch !== screenEpoch) return;
      if (g.remote === remote) g.remote = null;
      this.remoteResize = true;
      try { term.resize(cols, rows); } finally { this.remoteResize = false; }
      g.known = { cols, rows };
      if (g.waiter) { this.claimOnActivity(); g.waiter?.check(); }
    });
  }
  outputFailureMessage(reason = this.flow?.outputFailure) {
    const message = {
      'history-unavailable': '终端历史没有安全回放起点，无法恢复画面。',
      'read-failed': '终端输出读取失败，历史尺寸适配已暂停。',
      'aborted': '终端输出读取已中断，历史尺寸适配已暂停。',
    };
    return reason ? (message[reason] || '终端输出完成边界无效，历史尺寸适配已暂停。') : null;
  }
  showBanner(text, exit = false) {
    // Process metadata refreshes and connection notices cannot erase an
    // unresolved output failure. Only fresh replay clears its screen state.
    text = this.outputFailureMessage() || text;
    // An old ptyd cannot hand an exited Agent back to a shell in place. Keep
    // that Agent's history and offer an ordinary terminal beside it instead.
    // An update() repainting the same banner
    // keeps its buttons (and the keyboard focus on them).
    const actions = exit && !this.agent;
    const agentShell = exit && canOpenExitedAgentShell(this);
    const sig = text ? `${text}\u0000${actions}\u0000${agentShell}` : '';
    if (sig && sig === this.bannerSig && !this.banner.hidden) return;
    this.bannerSig = sig;
    this.banner.hidden = !text;
    this.banner.textContent = text || '';
    this.banner.title = '';
    this.banner.classList.remove('setup');
    this.banner.classList.toggle('exit', exit);
    if (actions || agentShell) {
      this.banner.setAttribute('role', 'group');
      this.banner.setAttribute('aria-label', `${text}；${agentShell ? '按 Enter 打开同目录终端，原 Agent 记录保留' : '按 Enter 在此重新打开'}`);
      this.banner.tabIndex = 0;
      this.banner.append(
        agentShell
          ? h('button.btn.sm.pane-agent-shell', { type: 'button', title: '新标签打开同目录的普通 shell，保留这个 Agent 的标签、输出和记录', onclick: () => openExitedAgentShell(this) }, '打开同目录终端')
          : h('button.btn.sm.pane-reopen', { type: 'button', title: '在这个窗格、退出时的目录里新开一个终端，旧输出留在上方', onclick: () => reopenHere(this) }, '在此重新打开'),
        h('button.btn.sm', { type: 'button', onclick: () => closePane(this.key) }, '关闭'));
    } else {
      this.banner.setAttribute('role', 'status');
      this.banner.removeAttribute('aria-label');
      this.banner.removeAttribute('tabindex');
    }
  }
  // FT110-02: the ended shell's last output, read-only above the new one,
  // until the user closes it (not kept across a reload).
  showPrev({ text, cut }, code) {
    this.prevEl?.remove();
    this.prevEl = null;
    if (!text) return;
    const close = h('button.icon-btn', { type: 'button', 'aria-label': '关闭上次输出', title: '关闭上次输出',
      onclick: () => { this.prevEl?.remove(); this.prevEl = null; this.refit(); this.focus(); } }, icon('x'));
    const pre = h('pre', { tabindex: '0' }, text);
    this.prevEl = h('section.pane-prev', { 'aria-label': '上次输出' },
      h('div.pane-prev-head', h('span', `上次输出${code !== null && code !== undefined ? `（进程已退出，代码 ${code}）` : ''}${cut ? ` · 只保留最后 ${PREV_LINES} 行` : ''}`), close),
      pre);
    this.el.insertBefore(this.prevEl, this.host);
    pre.scrollTop = pre.scrollHeight;
    this.refit();
  }
  // The header marker replaces the floating unknown banner. Transient link
  // loss waits LINK_NOTICE_DELAY_MS so a one-second jitter does not flash;
  // exhausted (the user must act) is immediate.
  refreshLinkNotice() {
    const notice = linkNotice({
      socket: this.sock?.state || 'idle',
      everOpened: !!this.sock?.everOpened,
      info: this.linkInfo,
      unknown: linkUnknown(this.hostID),
      exhausted: linkExhausted(this.hostID),
      nativeMessage: linkDetail(this.hostID).message || '',
    });
    const gate = this.linkGate.update(notice);
    clearTimeout(this.linkTimer); this.linkTimer = 0;
    if (gate.show) { this.renderLinkNotice(notice); return; }
    if (gate.dueAt) {
      this.linkTimer = setTimeout(() => { this.linkTimer = 0; this.refreshLinkNotice(); }, Math.max(0, gate.dueAt - Date.now()));
      // An already-visible marker keeps speaking while the outage continues.
      if (this.linkCurrent && this.linkCurrent.kind !== 'resync') this.renderLinkNotice(notice);
      else this.renderLinkNotice(this.resyncNote);
      return;
    }
    this.renderLinkNotice(this.resyncNote);
  }
  // FT60-03: 「已重新同步」 where the link marker goes, for 10 s, and once in
  // the pane's live region.
  showResync(dropped) {
    const notice = resyncNotice(dropped);
    this.resyncNote = notice;
    clearTimeout(this.resyncTimer);
    this.resyncTimer = setTimeout(() => { this.resyncTimer = 0; this.resyncNote = null; this.refreshLinkNotice(); }, RESYNC_NOTICE_MS);
    this.refreshLinkNotice();
    this.blocks.live.textContent = notice.title;
  }
  renderLinkNotice(notice) {
    const was = this.linkCurrent;
    this.linkCurrent = notice;
    // A header-less pane (a lone plain shell, an information-free split) has
    // its marker carried by the tab instead (renderTabs).
    if (was?.kind !== notice?.kind || was?.short !== notice?.short || was?.title !== notice?.title) renderTabs();
    if (!notice) {
      this.linkChip.hidden = true;
      this.linkChip.textContent = '';
      this.linkChip.title = '';
      this.linkChip.removeAttribute('aria-label');
      this.linkChip.classList.remove('clickable');
      delete this.linkChip.dataset.kind;
      this.linkChip.setAttribute('role', 'status');
      this.linkChip.tabIndex = -1;
      return;
    }
    this.linkChip.hidden = false;
    this.linkChip.textContent = notice.short;
    this.linkChip.dataset.kind = notice.kind; // colour only: unknown/waiting-host grey, retry warn, exhausted red
    this.linkChip.title = notice.title;
    this.linkChip.setAttribute('aria-label', notice.title);
    const clickable = notice.kind === 'exhausted';
    this.linkChip.classList.toggle('clickable', clickable);
    this.linkChip.setAttribute('role', clickable ? 'button' : 'status');
    this.linkChip.tabIndex = clickable ? 0 : -1;
  }
  // working|waiting|error|done|interrupted|idle for agents, 'unknown' while the
  // link to the dev machine is unknown, 'exited', or null for a live shell
  status() {
    if (linkUnknown(this.hostID)) return 'unknown';
    if (!this.info.alive) return 'exited';
    if (this.agent) return uiStatus(this.card());
    // v1.21: a hand-started CLI has a generic terminal state; a plain shell
    // has none (null) and never shows a status dot.
    return this.info.unmanaged?.engine ? (this.info.unmanaged.state || 'unknown') : null;
  }
  attention() { return this.agent && this.info.alive ? attention(this.card()) : -1; }
  // FT66-01: what this pane's keyboard reaches when it is another machine.
  remote() { return !this.agent && this.info.alive ? remoteMark(this.info.remote) : null; }
  unread() { return this.agent ? isUnread(this.card()) : !!this.cmdNews || this.info.unmanaged?.unread === true; }
  markSeen() { if (this.unread()) markSeen(this); }
  label() {
    const a = this.agent && this.card();
    // A managed Agent is named by the Agent (rename goes to /api/agents), so
    // its launch-time terminal title is never a second name. The server always
    // projects a non-empty title (manual or automatic).
    if (this.agent) return a?.title || this.info.title || basename(this.info.cwd);
    // A plain terminal (including a manually started CLI) uses the same title
    // as the sidebar: a user rename (`pinned`) first, then the native session
    // title, then the terminal title. One Agent never shows two names.
    if (this.info.unmanaged?.engine) return unmanagedTitle(this.info);
    if (this.info.pinned && this.info.title) return this.info.title;
    return this.info.unmanaged?.title || this.info.title || basename(this.info.cwd);
  }
  update() {
    this.chat?.update();
    const st = this.status();
    // A manual CLI in a plain terminal is named by its engine, like a managed
    // Agent is named by its profile; otherwise the header names the shell.
    const um = !this.agent && this.info.alive && this.info.unmanaged;
    const background = st === 'done' && this.card()?.backgroundCommands > 0;
    const indicator = background ? 'background' : st;
    this.st.className = 'st sm ' + (indicator ? stClass(indicator) : '');
    this.st.hidden = !st;
    patchChildren(this.st, stIcon(indicator).map((node) => stamp(node)));
    this.setUnsavedHint(unsavedFiles.get(this.ws) || 0); // a shell can become an Agent pane
    patchChildren(this.logoEl, [stamp(um ? cliLogo(um.name || um.engine, um.engine) : this.logo())]);
    // herdr: the pane header names the program (agent CLI or shell); the tab carries the title
    setText(this.nameEl, this.agent ? cliLabel(this.agent.profile) : um ? cliLabel(um.name || um.engine) : basename(this.info.command?.[0] || 'shell'));
    this.nameEl.title = [this.label(), ...terminalCreatorLines(this.info)].join('\n');
    const chip = this.agent && st !== 'unknown' ? paneStateChip(this.card(), this.info.alive) : null;
    this.stateChip.hidden = !chip;
    this.stateChip.dataset.kind = chip?.kind || '';
    setText(this.stateChip, chip?.text || '');
    this.stateChip.title = chip ? `${chip.title}\n点击查看会话信息` : '';
    this.stateChip.setAttribute('aria-label', chip ? `${chip.title}，查看会话信息` : '查看 Agent 状态详情');
    // A plain shell alone in its tab needs no header (the tab names it); agents and
    // manual CLIs keep theirs for usage, review and session actions.
    this.el.classList.toggle('pane-rich', !!this.agent || !!um);
    // v1.10: an agent CLI typed by hand in a plain terminal (loomd: terminal.unmanaged)
    const handed = !um && this.card()?.handedTo;
    this.tagEl.hidden = !um && !background && !handed;
    this.tagEl.classList.toggle('background-state', !!background);
    this.tagEl.classList.toggle('handed-state', !!handed);
    if (handed) {
      setText(this.tagEl, `${handedText(handed)} · 发消息前会先确认`);
      this.tagEl.title = `${handedText(handed)}，再给它发消息前会先确认`;
    }
    if (background) {
      setText(this.tagEl, `后台 ${this.card().backgroundCommands}`);
      this.tagEl.title = stateLabel(this.card()) + '：点开看是哪些命令、跑了多久、最近输出';
    }
    // FT120-01: the tag opens the list while it shows background commands.
    if (um) {
      setText(this.tagEl, um.stateText ? `未托管 · ${um.stateText}` : '未托管 Agent');
      const native = um.title || (um.session?.id ? `会话 ${um.session.id.slice(0, 8)}` : '');
      const detail = um.session
        ? `已绑定原生${native ? '会话：' + native : '会话'}，${um.usage ? '用量可读' : '用量未知'}`
        : '原生会话与用量未知';
      const source = um.session && um.state ? '原生记录与终端信号' : '终端信号';
      const ask = askText(um.ask);
      this.tagEl.title = `${cliLabel(um.name || um.engine)} 手动启动。${detail}${um.stateText ? `。状态：${um.stateText}（${source}）` : ''}。${ask ? '\n' + ask : ''}`;
      this.tagEl.setAttribute('role', 'button');
      this.tagEl.tabIndex = 0;
      this.tagEl.setAttribute('aria-haspopup', 'menu');
      this.tagEl.title += '\n点击可转为托管';
      const name = cliLabel(um.name || um.engine);
      if (takeoverWhenIdle(this.takeoverArmed, um)) {
        this.takeoverArmed = false;
        this.takeoverToast = toast(`${name} 停下了，可以转为托管`, '', { action: { label: '转为托管', run: () => takeOver(this) } });
      } else if (!this.chat?.active && takeoverHint(um, takeoverHinted, app.settings.takeoverHint !== false)) {
        this.takeoverToast = toast(`${name} 是在终端里手动启动的，可以交给 Argo 托管（续接同一个会话）`, '', { action: { label: '转为托管', run: () => takeOver(this) } });
      }
    } else {
      if (background) { this.tagEl.setAttribute('role', 'button'); this.tagEl.tabIndex = 0; }
      else { this.tagEl.removeAttribute('role'); this.tagEl.removeAttribute('tabindex'); }
      this.tagEl.removeAttribute('aria-haspopup');
      this.takeoverArmed = false;
      this.takeoverToast?.remove();
    }
    const rm = this.remote();
    this.remoteEl.hidden = !rm;
    setText(this.remoteEl, rm?.short || '');
    this.remoteEl.title = rm?.title || '';
    const dir = this.info.cwdNow || this.info.cwd;
    setText(this.dirEl, shortPath(dir));
    this.dirEl.title = dir;
    this.updateGitOp();
    this.updateAgentInfo();
    const view = this.el.closest('.term-tabview');
    if (view?._tab) dedupeHeads(view._tab);
    this.el.setAttribute('aria-label', `${this.agent ? cliLabel(this.agent.profile) + ' Agent' : um ? cliLabel(um.name || um.engine) + '（未托管 Agent）' : '终端'}：${this.label()}，${shortPath(dir)}${this.permEl.hidden ? '' : '，权限' + this.permEl.textContent}${st === 'unknown' ? '，状态未知' : ''}`);
    this.refreshLinkNotice();
    this.updateSshDrop();
    // While the native link is unknown the header marker carries the outage;
    // do not turn a stale terminal record into 「已退出」 or replace a setup hint.
    if (linkUnknown(this.hostID)) return;
    if (!this.info.alive) this.showBanner(`进程已退出${this.info.exitCode !== null && this.info.exitCode !== undefined ? `（代码 ${this.info.exitCode}）` : ''}`, true);
    else if (this.setupText) { this.showBanner(this.setupText); this.banner.title = this.setupTitle; this.banner.classList.add('setup'); }
    else if (this.banner.classList.contains('setup')) {
      // Do not erase a setup hint on an unrelated re-render while the terminal
      // socket is still retrying or has stopped after 3/3.
      const down = this.sock && ['retry', 'exhausted', 'waiting-host', 'connecting'].includes(this.sock.state);
      if (!down) this.showBanner(null);
    }
  }
  // The operation badge of the repository holding this pane's directory.
  // Rebuilt only when its text changes; true when it did.
  updateGitOp() {
    const ctx = contextOf(app.ws, this.info.cwdNow || this.info.cwd || '');
    const root = ctx ? ctx.slice('root:'.length) : '';
    const op = root ? app.git.get(root)?.op : null;
    const key = op ? root + '\0' + opText(op) : '';
    if (key === this.gitOpKey) return false;
    this.gitOpKey = key;
    this.gitOpEl.replaceChildren(...(op ? [gitOpBadge([root], { run: this.agent?.run || (this.isAgentPane ? targetKey({ terminal: this.id }) : null) })] : []));
    this.gitOpEl.hidden = !op;
    return true;
  }
  // Pane-head usage and explicit session entries (T10). The usage entry
  // appears only after the first report; a manually started CLI also needs a
  // native session that proves its accounting.
  updateAgentInfo() {
    const a = this.card();
    const on = !!this.agent;
    // FT4-04: 「需确认」/「只读」 for a launch without full permission.
    const perm = on ? permissionMark(a) : null;
    this.permEl.hidden = !perm;
    setText(this.permEl, perm?.text || '');
    this.permEl.title = perm?.title || '';
    this.permEl.dataset.level = perm?.level || '';
    const usage = this.usageOf();
    // Before the first usage report the header showed 「上下文 — · 压缩 —」,
    // which reads like a read failure. Show the entry only once there is data;
    // fields that are still unknown are omitted, not dashed (OR-020).
    const head = usageHead(usage);
    const showUsage = !!usage && head.known;
    const model = usageMetrics(usage).model;
    this.modelEl.hidden = !model;
    setText(this.modelEl, model || '');
    this.modelEl.title = model ? `模型：${model}（原生会话当前模型）` : '';
    this.usageEl.hidden = !showUsage;
    const chip = showUsage && on ? cacheChip(a) : null;
    this.cacheEl.hidden = !chip;
    if (chip) {
      setText(this.cacheEl, chip.text);
      this.cacheEl.title = chip.title;
      this.cacheEl.classList.toggle('warn', chip.warn);
      this.cacheEl.classList.toggle('cold', chip.cold);
    }
    this.changeBtn.hidden = !on || !hasCap(CAP.editor);
    this.renderCheck(on ? a?.lastCheck : null);
    this.moreBtn.hidden = !on && !(this.info.alive && this.info.unmanaged?.engine);
    // Team navigation is available before the first usage report. Only the
    // owning managed Agent's explicit leadership or members creates the entry.
    const members = Array.isArray(a?.members) ? a.members : [];
    this.membersBtn.hidden = !on || (a?.leader !== true && members.length === 0);
    if (!this.membersBtn.hidden) {
      patchChildren(this.membersBtn, [stamp(icon('agents')), stamp(h('span', '团队'))]);
      this.membersBtn.title = '打开团队';
      this.membersBtn.setAttribute('aria-label', '打开团队');
    }
    interruptChip(this.stopChip, this.agent?.run);
    if (!showUsage) {
      if (usagePop && usagePane === this) closeUsagePopover();
      return;
    }
    setText(this.usageFull, head.text);
    setText(this.usageMini, head.percent === null ? '用量' : `${head.percent}%`);
    paintCtxMeter(this.usageMeter, head.percent, head.level);
    const detail = usageTooltip(usage);
    this.usageEl.title = detail;
    this.usageEl.setAttribute('aria-label', '用量详情：' + (chip ? chip.text + '；' : '') + detail.replace(/\n/g, '；'));
    this.usageEl.classList.toggle('warn', head.warn);
    if (!on) {
      if (usagePop && usagePane === this) fillUsagePopover(this);
      return;
    }
    if (usagePop && usagePane === this) fillUsagePopover(this);
  }
  renderCheck(last, now = Date.now()) {
    const chip = checkChip(last, now);
    this.checkLast = chip ? last : null;
    this.checkEl.hidden = !chip;
    if (chip) checkPanes.add(this); else checkPanes.delete(this);
    if (!chip) return;
    if (this.checkEl.textContent !== chip.text) this.checkEl.textContent = chip.text;
    this.checkEl.title = chip.title;
    this.checkEl.setAttribute('aria-label', chip.title.replace(/\n/g, '；'));
    this.checkEl.dataset.tone = chip.tone;
    tickCheckChips();
  }
  // Scroll to the command's own line (Claude `● Bash(…)`, Codex `• Ran …`)
  // in the normal buffer, never a guessed row.
  jumpToCheck() {
    const last = this.checkLast;
    const buf = this.term?.buffer?.active;
    if (!last || !buf) return;
    if (buf.type !== 'normal') { toast('终端当前是全屏界面，无法定位这条命令', 'warn'); return; }
    const row = locateCommandRow(logicalLines(buf), last.command);
    if (row === null || !this.rail?.jumpTo(row)) toast('这条命令已不在终端的回滚记录中', 'warn');
  }
  // Released panes still receive CLI state through the sidebar's shared read.
  cancelCwdObservation() {
    this.refreshing?.abort();
    this.refreshing = null; // release/dispose invalidates the in-flight owner
    this.cwdSoon?.cancel();
    for (const timer of this.probes || []) clearTimeout(timer);
    this.probes = [];
  }
  // A submitted command can spend seconds in a wrapper before exec'ing the
  // real CLI (the old 600 ms check missed it). Observe this terminal a bounded
  // number of times after Enter; idle shells are never scanned on a timer.
  observeStartup() {
    if (this.released || this.agent) return; // managed Agent state is pushed by loomd
    for (const timer of this.probes) clearTimeout(timer);
    this.probes = [];
    for (const ms of [1600, 4000, 8000]) {
      this.probes.push(setTimeout(() => {
        if (isFloating(this) || panes.get(this.key) === this) this.refreshCwd();
      }, ms));
    }
  }
  async refreshCwd() {
    if (this.released || this.refreshing) return;
    // A slow response may arrive after a workspace switch or after the pane was
    // closed. Capture the scope before awaiting and never let that stale result
    // touch the new workspace's terminal map or emit a current-scope event.
    const ws = this.info.ws;
    const key = this.key;
    const hostID = this.hostID;
    if (!isFloating(this) && (!hostFocused(hostID) || app.wsId !== ws || panes.get(key) !== this)) return;
    const owner = this.refreshing = new AbortController();
    try {
      const t = await apiFor(hostID).terminal(this.id, { signal: owner.signal });
      if (this.refreshing !== owner || this.released || (!isFloating(this) && (!hostFocused(hostID) || app.wsId !== ws || panes.get(key) !== this)) || t.ws !== ws) return;
      this.observeTerminal(t);
    } catch { /* gone */ }
    finally { if (this.refreshing === owner) this.refreshing = null; }
  }
  // The sidebar's all-workspace read also observes CLIs started by an
  // external writer or a wrapper that outlasted the startup probes. Reuse
  // that read for panes and delivery targets rather than keeping two views.
  observeTerminal(t, after = null) {
    const current = hostFocused(this.hostID) && app.wsId === this.info.ws && panes.get(this.key) === this;
    if ((!current && !isFloating(this)) || t.ws !== this.info.ws || t.id !== this.id) return;
    // A complete observation supersedes the pending single-terminal read.
    // Keep its owner check effective even if the transport finishes after abort.
    this.refreshing?.abort();
    this.refreshing = null;
    const before = unmanagedSignature(this.info.unmanaged);
    const beforeState = this.info.unmanaged?.state || '';
    const wasAlive = this.info.alive;
    const wasAgent = !!this.info.agent;
    const beforeLabel = wasAgent ? null : this.label();
    const beforeRemote = remoteSignature(this.info.remote);
    const creatorSignature = (c) => JSON.stringify(c ? [c.execution, c.name, c.state, c.outcome, c.error] : null);
    const beforeCreator = creatorSignature(this.info.creator);
    Object.assign(this.info, t);

    // Ordinary terminal snapshots omit a false pin after clearing a manual
    // name. Replace that fact together with the current CLI observation.
    if (!t.agent) this.info.pinned = t.pinned === true;
    this.info.agent = t.agent;
    this.info.unmanaged = t.unmanaged;
    this.info.remote = t.remote;
    this.info.remoteEnded = t.remoteEnded;
    if (current) app.terms.set(this.id, this.info);
    // A complete list installs every pane's identity before any observation
    // renders or reconciles the group. Single-terminal observations run now.
    const observed = () => {
      if (wasAgent && !t.agent) {
        this.inputHold.drop();
        this.rail?.dispose();
        this.rail = null;
      }
      this.applySetupSummary();
      this.update();
      if (isFloating(this)) floating.paint();
      const nextState = t.unmanaged?.state || '';
      if (nextState && nextState !== beforeState) this.notifyGenericState(t.unmanaged);
      if (!current) return;
      const manualLabelChanged = !t.agent && this.label() !== beforeLabel;
      // Counts and the sidebar only need identity/liveness changes; usage grows
      // without moving any Agent count. The tab label follows the native title
      // (or the pinned user title), so it is re-rendered here too.
      if (unmanagedSignature(t.unmanaged) === before && t.alive === wasAlive && wasAgent === !!t.agent && !manualLabelChanged) {
        if (remoteSignature(t.remote) !== beforeRemote || creatorSignature(t.creator) !== beforeCreator) renderTabs(); // the tab's 「→ host」 and creator tooltip
      } else {
        renderTabs();
        const tab = tabOf(this.ctx, this.key);
        applyBroadcast(tab);
        reconcileBroadcast(tab);
        bus.emit('terminals-changed');
      }
    };
    if (after) after.push(observed); else observed();
  }
  // FT66-02: offer 「重新连接」 for a dropped ssh session. Re-rendered only
  // when the offer changes, so block and refresh traffic never flickers it.
  blockList() { return [...this.blocks.recs.values()].map((r) => r.b); }
  sshOpts() { return { retriedAfter: this.sshRetriedAfter, dismissed: this.sshDismissed }; }
  updateSshDrop() {
    const d = this.agent ? null : sshDrop(this.info, this.blockList(), this.sshOpts());
    if ((d?.key || '') === (this.sshShown?.key || '')) return;
    this.sshShown = d;
    this.sshEl.hidden = !d;
    if (!d) this.sshEl.replaceChildren();
    else {
      const t = dropText(d);
      this.sshEl.title = t.title;
      this.sshEl.setAttribute('aria-label', t.text);
      this.sshEl.replaceChildren(icon('warn'), h('span.ssh-drop-text', t.text),
        h('button.btn.sm', { type: 'button', onclick: () => this.reconnectSsh() }, '重新连接'),
        h('button.icon-btn', { type: 'button', title: '不再提示', 'aria-label': '关闭 ssh 断开提示', onclick: () => { this.sshDismissed = d.key; this.updateSshDrop(); } }, icon('x')));
    }
    bus.emit('ssh-drops');
  }
  // Re-read the terminal, type the line only if the drop shown is still the
  // state (stillDropped), and keep the offer when the write failed.
  // expect: the offer the user confirmed (全部重连 lists them first); a
  // different one since then is not typed.
  async reconnectSsh(expect = null) {
    const shown = this.sshShown;
    if (!shown || this.sshBusy || (expect && shown.key !== expect)) return false;
    this.sshBusy = true;
    const key = this.key;
    try {
      let t;
      try { t = await apiFor(this.hostID).terminal(this.id); } catch (e) { toastError('重新连接失败：', e, { context: failureContext({ hostID: this.hostID, workspace: this.info.ws, terminal: this.info.id }) }); return false; }
      if (panes.get(key) !== this) return false;
      Object.assign(this.info, t);
      this.info.remote = t.remote; this.info.remoteEnded = t.remoteEnded;
      const blocks = this.blockList();
      if (!stillDropped(shown.key, this.info, blocks, this.sshOpts())) {
        toast('终端状态已变化，没有重新连接', 'warn');
        this.update();
        return false;
      }
      if (!(await writeTo(this.id, reconnectInput(shown.line), this.hostID))) return false; // writeTo said why; the offer stays
      this.sshDismissed = shown.key;
      this.sshRetriedAfter = latestCommand(blocks)?.seq || 0;
      this.updateSshDrop();
      this.cwdSoon(); this.observeStartup(); // what an Enter typed here would do
      return true;
    } finally { this.sshBusy = false; }
  }
  // A manual CLI transition asks the shell for a fresh host snapshot. That
  // snapshot owns its notification, including when no page is open.
  notifyGenericState(u) {
    const message = terminalSignalMessage(this.id, u, this.info.cwdNow || this.info.cwd || '', workspaceLevel(this.ws));
    if (message) terminalSignal({ ...message, hostID: this.hostID });
  }
  // EX1-06: a plain shell's long command ended out of sight: the tab gets an
  // unread mark in the result's color until the pane is focused, and the
  // shell gets the D58 done signal.
  commandDone(b) {
    if (this.isAgentPane || (isFloating(this) ? floating.visible(this) : visiblePane(this.key))) return;
    this.cmdNews = isFailed(b) ? 'fail' : 'ok';
    renderTabs();
    terminalSignal({ ...commandDoneMessage(this.id, b, this.info.cwdNow || this.info.cwd || ''), hostID: this.hostID });
  }
  // called whenever the pane is shown: it becomes the most recently used xterm
  ensureOpen() {
    if (!this.host.isConnected || !this.host.offsetWidth) return;
    if (this.released) this.revive();
    this.syncFont();
    // A hidden pane's last frame of output may still be queued; it belongs on
    // screen before the reveal continues.
    this.flushOutbox();
    const timing = switchTimings.pending(this);
    switchTimings.mark(timing, 'outputFlushMs');
    if (this.chat?.active) switchTimings.stop(timing, 'non-xterm-surface');
    // W1: a pane the background queue has not reached yet is connected now,
    // ahead of the queue, because the user is looking at it.
    if (!this.sock) this.connect();
    pool.touch(poolKey(this.id, this.hostID));
    if (this.opened) { this.reattachWebgl(); return; }
    this.openTerm();
    this.opened = true;
    this.attachWebgl();
    this.refit();
  }
  // Parked panes miss settings events. A hidden xterm also retains its last
  // valid DOM measurement when an option change measures zero. Refresh that
  // cache once on reveal, before WebGL can draw, without measuring warm repeats.
  syncFont() {
    const options = this.term.options, fontSize = termFontSize(), fontFamily = fontFamilyFor(app.settings.termFontFamily);
    const fontChanged = options.fontSize !== fontSize || options.fontFamily !== fontFamily;
    const remeasure = this.term.element && !fontChanged && this.fontMeasurementPending && this.host.offsetHeight;
    const lineChanged = options.lineHeight !== app.settings.termLineHeight;
    if (options.fontSize !== fontSize) options.fontSize = fontSize;
    if (options.fontFamily !== fontFamily) options.fontFamily = fontFamily;
    if (lineChanged) options.lineHeight = app.settings.termLineHeight;
    if (remeasure) {
      const char = this.term._core._charSizeService;
      char.measure();
      this.fontMeasurementPending = !char.hasValidSize;
    }
    if (fontChanged || lineChanged || remeasure) this.refit();
  }
  // Renderer setup is shared by reveal and background color controls. Fitting
  // and WebGL still belong to the visible pane; opening never resets its TUI.
  openTerm() {
    if (this.term.element) return;
    this.term.open(this.host);
    // DPR rounding can change cell height without resizing the CSS host.
    const core = this.term._core;
    core._register(core._coreBrowserService.onDprChange(() => this.refit()));
    this.fontMeasurementPending = !core._charSizeService.hasValidSize;
    // Registered after CharSizeService's listener: every font write has
    // already measured. Hidden measurements can retain an older valid size.
    core._register(core.optionsService.onMultipleOptionChange(['fontFamily', 'fontSize'], () => {
      this.fontMeasurementPending = !this.host.isConnected || !this.host.offsetWidth || !this.host.offsetHeight || !core._charSizeService.hasValidSize;
    }));
    bindTerminalIme(this.term, () => agentNewline(this.agent, this.info?.unmanaged), (e) => this.onKey(e));
    this.term.textarea?.addEventListener('focus', () => onFocus(this.key));
    this.term.textarea?.setAttribute('aria-label', `终端：${this.label()}`);
    if (!this.ro) { this.ro = new ResizeObserver(() => this.refit()); this.ro.observe(this.host); }
  }
  attachWebgl() {
    if (!WebglAddon || this.gl || !this.opened || this.released) return;
    try {
      const gl = new WebglAddon();
      // The browser took the context: DOM renderer until the pane is shown again.
      gl.onContextLoss(() => { count('terminal.webglLost'); if (this.gl === gl) this.dropWebgl(); });
      this.term.loadAddon(gl);
      this.gl = gl;
      this.webgl = true;
      webglPool.add(poolKey(this.key, this.hostID), this);
    } catch { this.webgl = false; }
  }
  // Over the WebGL budget, or the context was lost: back to the DOM renderer.
  dropWebgl() {
    const gl = this.gl;
    this.gl = null; this.webgl = false;
    webglPool.delete(poolKey(this.key, this.hostID));
    try { gl?.dispose(); } catch { /* the terminal is being disposed */ }
  }
  // Shown again without a context: WebGL is attached right here, in the
  // reveal's frame, and draws the rows synchronously. Measured with a CDP
  // screencast (e2e-term-more): the DOM renderer that took over while the
  // pane was hidden paints an empty first frame when shown, and swapping
  // later (perf_w7w9: after one DOM frame, from a task) showed that empty
  // frame; xterm's own first WebGL draw waits for its next render frame, so
  // the draw is forced (RenderService _renderRows; pinned xterm 6, skipped if
  // absent).
  reattachWebgl() {
    if (this.gl) { webglPool.touch(poolKey(this.key, this.hostID)); return; }
    if (!WebglAddon || !this.host.offsetWidth) return;
    count('terminal.webglAttached');
    this.attachWebgl();
    const render = this.term._core?._renderService;
    if (this.gl && typeof render?._renderRows === 'function') render._renderRows(0, this.term.rows - 1);
  }
  // One PTY has one size for every view of the terminal (another browser
  // window, the Mac shell, a restored page). Only the view the user is
  // actually looking at and using owns that size: a background tab or an
  // unfocused window must not reflow the terminal away from the width the
  // focused view is reading. Those views keep the PTY's current grid instead
  // of fitting to their own host (Orca: isRendererPtyResizeAuthoritative /
  // shouldClaimRemoteDesktopViewport require visible + focused).
  //
  // In the Mac shell a native browser pane is a sibling view of the page, not
  // another client: while it holds the first responder the page's
  // document.hasFocus() is false but this window is still the active one. The
  // shell pushes its key state over the native bridge; trusting it keeps the
  // geometry with this client instead of dropping every refit until the page
  // happens to be focused again (U146: a refit after the browser pane closed
  // was dropped and the PTY kept the old split width).
  canClaimGeometry() {
    return document.visibilityState === 'visible' && (document.hasFocus() || nativeWindowKey === true);
  }
  measuredGrid() {
    if (!this.term || !this.host.offsetWidth || !this.host.offsetHeight) return null;
    let proposed;
    try { proposed = this.fit.proposeDimensions(); } catch { return null; }
    return proposed && [proposed.cols, proposed.rows].every((n) => Number.isSafeInteger(n) && n > 0) ? proposed : null;
  }
  // Request the measured grid after already received output. The parser grid
  // follows server boundaries only when that peer advertises output-end.
  // Once its final marker is parsed, history may reflow locally. Older peers
  // retain the published local-fit behavior, including ended-history fitting.
  // `now` bypasses the drag gate, never the parser fence.
  applyMeasuredGrid(now = false) {
    const proposed = this.measuredGrid();
    if (!proposed || this.released) return false;
    const g = this.inputGeometry(), flow = this.flow, epoch = flow?.epoch, term = this.term;
    g.wanted = proposed;
    if (this.syncing) return false; // retain the new measurement without disturbing replay
    // Revealing a retained pane commonly measures the already-settled grid.
    // No buffer geometry changes here: an empty parser fence would only hold
    // subsequent input behind its background output. Still claim the PTY size
    // on reveal and align a composer's sub-cell remainder after a layout change.
    if (term.cols === proposed.cols && term.rows === proposed.rows && this.geometryInputReady()) {
      this.alignComposerToGrid(proposed.cols);
      if (this.canClaimGeometry() && (now ? (resizeGate.take(this), true) : resizeGate.allow(this))) this.sendResize();
      // No parser boundary is observed on this fast path. Finish the partial
      // diagnostic instead of leaving it pending or adding a fence for timing.
      // A changed-grid observation already waiting for its frame stays intact.
      const timing = switchTimings.pending(this);
      if (timing?.outputParsedMs === null) switchTimings.stop(timing, 'same-grid-no-fence');
      return true;
    }
    // Reuse a fence only while nothing has been written after it. Otherwise
    // the latest refit belongs after those bytes and invalidates the old one.
    if (g.fit && g.fit.version === this.writeVersion && g.fit.epoch === epoch) {
      g.fit.now ||= now;
      g.fit.switchSequence = switchTimings.pending(this)?.sequence;
      return true;
    }
    const fit = g.fit = { version: this.writeVersion, epoch, now: now || !!g.fit?.now,
      switchSequence: switchTimings.pending(this)?.sequence };
    this.flushOutbox();
    switchTimings.mark(switchTimings.pending(this), 'outputFlushMs');
    this.writeOp(() => {
      if (this.geometry !== g || g.fit !== fit) return;
      g.fit = null;
      if (this.released || this.term !== term || this.flow !== flow || flow?.epoch !== epoch || this.syncing || !this.canClaimGeometry()) return;
      const current = this.measuredGrid();
      if (!current) return;
      // This existing parser fence follows the reveal's queued output. Observe
      // it without adding a write, parser fence, resize or rendering request.
      // Queued fences retain a primitive token, not an evicted timing record.
      const pending = switchTimings.pending(this);
      const timing = pending?.sequence === fit.switchSequence ? pending : null;
      switchTimings.mark(timing, 'outputParsedMs');
      g.wanted = current;
      this.remoteResize = true;
      try { this.fit.fit(); } finally { this.remoteResize = false; }
      if (term.cols !== current.cols || term.rows !== current.rows) return;
      this.alignComposerToGrid(current.cols);
      if (fit.now ? (resizeGate.take(this), true) : resizeGate.allow(this)) this.sendResize(current);
      // Sending a resize is not an observed inbound parser boundary. Keep
      // unknown grid/frame phases partial; diagnostics must add no fence.
      if (flow?.outputFailure) switchTimings.stop(timing, 'output-failed');
      else if (term.cols !== current.cols || term.rows !== current.rows) switchTimings.stop(timing, 'server-grid-pending');
      else switchTimings.afterGrid(timing, () => this.term === term && !this.released
        && this.hostID === activeHostID() && this.ws === app.wsId
        && !!this.el.offsetParent && document.visibilityState === 'visible');
    });
    return true;
  }
  inputGeometry() {
    return this.geometry ||= { term: this.term, hostID: this.hostID, id: this.id, wanted: null, known: null, sent: null, waiter: null };
  }
  geometryInputReady() {
    const g = this.geometry, wanted = g?.wanted;
    if (!wanted) return true;
    if (g.cancelled || g.fit || g.remote) return false;
    const same = size => size?.cols === wanted.cols && size?.rows === wanted.rows;
    // The HTTP fallback is still valid when the daemon's last reported size
    // matches this view. A changed size needs a ready WS, resize then input.
    if (!this.sock?.open) return same(g.known) && (!g.sent || same(g.sent));
    if (this.released || g.term !== this.term || g.hostID !== this.hostID || g.id !== this.id) return false;
    // Resize requests and user input share one ordered outbound stream. ptyd
    // applies the request before accepting the next input frame. Its inbound
    // resize event is an output boundary, not a request ack (same-size requests
    // emit none, and consecutive requests may share one boundary).
    // A later different server grid makes the next activity claim ours again.
    const sized = same(this.term);
    return !this.syncing && sized && g.sent?.socket === this.sock && g.sent.generation === this.sock.generation && same(g.sent);
  }
  sendResize(grid = this.term) {
    if (!grid) return false;
    const g = this.inputGeometry(), { cols, rows } = grid;
    if (g.fit) return false; // never publish the old grid while its fit is queued
    g.wanted = { cols, rows };
    const socket = this.sock;
    if (this.released || this.syncing || !socket?.open) return false;
    if (!socket.sendJSON({ type: 'resize', cols, rows })) return false;
    // An older daemon report cannot confirm a size changed by this send.
    if (g.known?.cols !== cols || g.known?.rows !== rows) g.known = null;
    g.sent = { socket, generation: socket.generation, cols, rows };
    g.waiter?.check();
    return true;
  }
  waitForGeometry(g, signal) {
    // orderedInput serialises human input and owns this wait's timeout. Only
    // one callback is retained here; no second queue of user bytes is kept.
    return new Promise(resolve => {
      const finish = ok => {
        if (g.waiter !== waiter) return;
        g.waiter = null;
        signal.removeEventListener('abort', abort);
        resolve(ok);
      };
      const abort = () => finish(false);
      const waiter = { cancel: abort, check: () => {
        if (signal.aborted || this.geometry !== g || g.cancelled || this.released || g.term !== this.term || g.hostID !== this.hostID || g.id !== this.id) { finish(false); return; }
        if (this.sock?.open && this.geometryInputReady()) finish(true);
      } };
      g.waiter = waiter;
      signal.addEventListener('abort', abort, { once: true });
      waiter.check();
    });
  }
  cancelGeometryInput() {
    resizeGate.take(this);
    const g = this.geometry;
    if (!g) return;
    g.cancelled = !!g.waiter || !this.geometryInputReady();
    g.waiter?.cancel();
    g.fit = null; g.remote = null;
  }
  // The grid stays left-aligned like Orca: a sub-cell remainder belongs wholly
  // on the right. Only the external composer needs that remainder so its box
  // ends on the same column as the terminal grid; xterm itself never shifts.
  alignComposerToGrid(cols) {
    const el = this.term?.element;
    const composer = this.el?.querySelector(':scope > .dq-composer');
    if (!el || !composer) return;
    try {
      const cs = getComputedStyle(el);
      const content = el.getBoundingClientRect().width - parseFloat(cs.paddingLeft) - parseFloat(cs.paddingRight);
      const cell = this.term._core?._renderService?.dimensions?.css?.cell?.width || 0;
      if (!(cell > 0)) return;
      const remainder = Math.max(0, content - cols * cell);
      composer.style.setProperty('--term-right-remainder', remainder.toFixed(2) + 'px');
    } catch { /* an unmeasurable pane keeps its last composer alignment */ }
  }
  // A view that is not visible/focused keeps the PTY's current grid, so it
  // does not fight over the shared size. On real activity (key, paste, click,
  // focus, reveal) it re-fits to its own host and claims that size. Input
  // activity records the wanted grid immediately; its resize must precede
  // the key bytes on the wire, after already received output has been parsed.
  claimOnActivity() {
    if (this.released || !this.term || !this.canClaimGeometry() || !this.opened) return;
    const proposed = this.measuredGrid();
    if (!proposed) return;
    const g = this.inputGeometry();
    g.wanted = proposed;
    if (this.syncing) return;
    // A sent request can authorize input while its inbound boundary is still
    // in flight. Never infer the requested size from that older parser grid.
    // An ended pane has no incoming resize to finish a previously sent claim.
    // Its warm reveal must still fit locally when the retained grid differs.
    const onGrid = proposed.cols === this.term.cols && proposed.rows === this.term.rows;
    if (!g.fit && !g.remote && onGrid) {
      if (resizeGate.take(this) || !this.geometryInputReady()) this.sendResize(proposed);
      return;
    }
    this.applyMeasuredGrid(true);
  }
  refit() {
    count('terminal.refit');
    // A floating resize previews the frame while the PTY keeps its grid.
    // Refit once on release; fitting every pointer frame made WebKit spend
    // those frames rewrapping a continuously writing terminal.
    if (isFloating(this) && floating.resizing) return;
    if (this.chat?.active || !this.opened || !this.host.offsetWidth || !this.host.offsetHeight) return;
    if (!this.canClaimGeometry()) return;
    cancelAnimationFrame(this.raf);
    // Layout churn is coalesced into one frame; input requests its parser
    // fence immediately instead of waiting for this frame.
    this.raf = requestAnimationFrame(() => {
      if (!this.term || !this.host.offsetWidth || !this.host.offsetHeight) return;
      if (!this.canClaimGeometry()) return;
      this.applyMeasuredGrid();
    });
  }
  focusInput() { if (this.chat?.active) this.chat.focus(); else this.term?.focus(); onFocus(this.key); }
  focus() { bus.emit('terminal-will-focus', this.key); this.ensureOpen(); pool.touch(poolKey(this.id, this.hostID)); this.focusInput(); this.refit(); }
  // FT69-01: a program that reads the mouse gets the clicks (⌥ forces a
  // selection on the Mac, like xterm's).
  selectCjkWord(e) {
    const t = this.term;
    if (!t || e.button !== 0 || (t._core?.coreMouseService?.areMouseEventsActive && !(isMac && e.altKey))) return;
    const r = this.host.querySelector('.xterm-screen')?.getBoundingClientRect();
    if (!r?.width || !r.height) return;
    const col = Math.floor((e.clientX - r.left) / (r.width / t.cols)), y = Math.floor((e.clientY - r.top) / (r.height / t.rows));
    if (col < 0 || col >= t.cols || y < 0 || y >= t.rows) return;
    const b = t.buffer.active, row = b.viewportY + y, line = b.getLine(row);
    if (!line) return;
    const cell = b.getNullCell(), cells = [];
    for (let x = 0; x < t.cols; x++) { const c = line.getCell(x, cell); cells.push({ chars: c?.getChars() || '', width: c ? c.getWidth() : 1 }); }
    const w = cjkWordAt(cells, col);
    if (w) t.select(w.x, row, w.len);
  }
  copyOnSelect() {
    const t = this.term;
    if (!t?.hasSelection()) return;
    const text = this.tidySelection() ?? t.getSelection();
    if (!text) return;
    navigator.clipboard.writeText(text).then(() => {
      if (copyOnSelectSaid) return;
      copyOnSelectSaid = true;
      toast('已复制选中内容（选中后自动复制已打开，可在设置 › 终端里关掉）');
    }, (e) => toast('复制失败：' + (e?.message || '浏览器不允许访问剪贴板'), 'warn'));
  }
  // FT69-02: an Agent pane's multi-line selection without the TUI layout, or
  // null when copying it as is (a plain shell, one line, nothing to drop).
  tidySelection() {
    const t = this.term;
    if (!this.agent || !t?.hasSelection()) return null;
    const raw = t.getSelection(), tidy = tidyAgentCopy(raw, t.getSelectionPosition()?.start.x || 0);
    return tidy === raw ? null : tidy;
  }
  // v1.10 截图粘贴, v1.5 「复制即引用」, v1.10 agent multi-line → bracketed
  onPaste(e) {
    // Only a paste into the xterm itself: the pane also holds the Agent
    // composer (delivery.js), whose textarea takes its own pastes.
    if (!this.host.contains(e.target)) return;
    // FT22-02: every pasted image of a type loomd takes, one after the other.
    const pick = pastedImages(e.clipboardData?.files);
    if (pick.images.length) {
      e.preventDefault();
      e.stopImmediatePropagation();
      if (pick.dropped) toast(tooManyImagesText(pick.dropped), 'warn');
      if (pick.unsupported) toast(unsupportedImagesText(pick.unsupported), 'warn');
      this.pasteImages(pick.images, e.clipboardData?.getData('text/plain'));
      return;
    }
    // AG-18: another image format alone used to paste nothing, silently.
    const hint = pasteImageHint([...(e.clipboardData?.items || [])].filter((it) => it.kind === 'file').map((it) => it.type), !!e.clipboardData?.getData('text/plain'));
    if (hint) {
      e.preventDefault();
      e.stopImmediatePropagation();
      toast(hint, 'warn');
      return;
    }
    if (this.pasteText(e.clipboardData?.getData('text/plain'))) {
      e.preventDefault();
      e.stopImmediatePropagation();
    }
  }
  // Pasted text from ⌘V or the pane menu's 「粘贴」. True when handled here;
  // false leaves a ⌘V to xterm, which pastes it as is. Image batches opt into
  // waiting for a confirmation; ordinary callers still get a boolean.
  pasteText(text, { confirmed = false, wait = false, valid = () => true } = {}) {
    if (!valid()) return true;
    if (!confirmed && typeof text === 'string') for (const fn of pasteWatchers) fn(this, text);
    const sel = this.ws === app.wsId && this.hostID === activeHostID() ? lastSelection(this.ctx) : null;
    const cwd = this.info.cwdNow || this.info.cwd;
    if (this.agent && agentPaste && pasteMatchesSelection(text, sel)) {
      // 「复制即引用」 goes through delivery.js (v1.22 #6: queued while the
      // Agent works); it registers the handler, which keeps this module free
      // of that dependency.
      agentPaste(this.id, referenceFor(sel, cwd), sel);
      return true;
    }
    if (!confirmed) {
      const large = this.confirmLarge(text, { wait, valid });
      if (large) return large;
    }
    const clean = typeof text === 'string' ? stripPasteMarkers(text) : text;
    // BG126-01: a broadcast paste reaches the targets too, each wrapped by its
    // own mode (pasteForTarget), so each one is judged by that mode.
    const tab = !isFloating(this) && !this.isAgentPane && tabOf(this.ctx, this.key);
    const targets = tab && broadcasts.has(tab.id) ? selectBroadcastTargets(allTabInfos(tab), this.key).map((d) => panes.get(d.key)).filter(Boolean) : [];
    const guard = pasteGuard(clean, { ...pasteModes(this), agent: this.isAgentPane, guard: app.settings.pasteGuard !== false }, targets.map(pasteModes));
    if (guard?.trim !== undefined) { this.pasteRaw(guard.trim); return true; }
    if (guard) {
      const done = this.confirmPaste(clean, guard, tab, targets.length, { valid });
      if (wait) return done.then(() => true);
      done.catch((e) => toastError('粘贴文本失败：', e));
      return true;
    }
    const out = pasteDecision(text, sel, { agent: !!this.agent, cwd, bracketedMode: this.bracketedMode });
    if (out === null) {
      // xterm pastes as is (and wraps it itself in 2004 mode), without removing
      // an ESC[201~ in the text; such a paste goes through xterm sanitized.
      if (clean !== text) { this.pasteRaw(clean); return true; }
      return false;
    }
    this.sendInput(enc.encode(out));
    this.fanOut(out, { user: true, source: 'paste' });
    return true;
  }
  // TM-07: a paste over 1 MiB waits for a confirmation whatever the modes
  // (its echo can flood the terminal); lines are FT59-01's confirmPaste. True
  // when the paste is held (or dropped while another one is asked about).
  confirmLarge(text, { wait = false, valid = () => true } = {}) {
    if (this.pasteAsking) return wait ? this.pasteAsking.then(() => this.pasteText(text, { wait, valid })) : true;
    const big = pasteLarge(text);
    // Over the input limit the paste is refused anyway (sendNow says so).
    if (!big || big.bytes > INPUT_MAX) return false;
    const { targets } = this.broadcastTargets();
    const copies = targets.length ? `广播中，还会发送到另外 ${targets.length} 个终端。` : '';
    const size = `${(big.bytes / (1 << 20)).toFixed(1)} MiB`;
    const done = modal({ title: `粘贴 ${size} 文本？`, center: true, body: h('p', `内容有 ${size}（${big.lines} 行），回显可能刷屏一段时间。${copies}`),
      buttons: [{ label: '取消', value: false }, { label: '粘贴', value: true, primary: true }] }).then(async (yes) => {
      this.pasteAsking = null;
      if (yes !== true || this.released || !valid()) return true;
      const handled = await this.pasteText(text, { confirmed: true, wait: true, valid });
      if (!handled && !this.released && valid()) this.pasteRaw(text);
      return true;
    }).catch((e) => { toastError('粘贴文本失败：', e); return true; }).finally(() => {
      if (this.pasteAsking === done) this.pasteAsking = null;
    });
    this.pasteAsking = done;
    return wait ? done : true;
  }
  // xterm's own paste: CR line ends, wrapped by the mode in force right now,
  // fanned out by onData like a native ⌘V.
  pasteRaw(text) {
    this.markInputSource('paste');
    this.term.paste(text);
  }
  // FT59-01: a pane the paste reaches has no bracketed paste, so each line
  // would run there as it arrives (g.runs: this pane and/or broadcast
  // targets). The answer is applied to the panes as they are then: 2004 turned
  // on meanwhile brackets the paste, an exited pane gets nothing.
  async confirmPaste(text, g, tab, others, { valid = () => true } = {}) {
    const more = g.lines - g.preview.length;
    const here = g.runs.some((r) => r.pane === this);
    const away = g.runs.filter((r) => r.pane !== this).map((r) => r.pane.label());
    const names = away.length > 5 ? `${away.slice(0, 5).join('、')} 等 ${away.length} 个` : away.join('、');
    const choice = await modal({
      title: `粘贴 ${g.lines} 行到终端？`, center: true,
      body: h('div',
        h('p', (here ? `共 ${g.lines} 行，会逐行执行：这个终端里的程序没有开启括号粘贴，每行一到就运行。` : `共 ${g.lines} 行，这个终端里不会直接执行。`)
          + (others ? `广播中，另外 ${others} 个终端也会收到` + (away.length ? `，其中 ${away.length} 个没开括号粘贴，会逐行执行：${names}。` : '。') : '')),
        h('pre.paste-preview', { 'aria-label': `前 ${g.preview.length} 行` }, g.preview.join('\n') + (more > 0 ? `\n… 还有 ${more} 行` : ''))),
      buttons: [
        { label: '取消', value: null },
        { label: '作为一行粘贴', value: 'one', primary: true },
        { label: '逐行执行', value: 'run', danger: true },
      ],
    });
    if (!choice || !valid()) return;
    if (!this.term || this.info.alive === false) { toast('终端已退出，没有粘贴', 'warn'); return; }
    if (choice === 'one') { this.pasteRaw(g.oneLine); return; }
    noteBroadcastConfirmed(tab, others);
    this.pasteRaw(text);
  }
  // Uploaded in paste order within each batch. Reserve the whole batch's
  // delivery turn before awaiting: a later upload can finish first, but its
  // paths and mixed text wait. Keep this outside orderedInput.run: image
  // delivery itself uses that queue (writeTo / manual Agent quickSend).
  async pasteImages(files, text = '') {
    const hostID = this.hostID, wsID = this.info.ws, terminal = this.id, term = this.term;
    const run = this.agent?.run || '', engine = this.agent?.engine || this.info.unmanaged?.engine || '', session = this.agent?.session || this.info.unmanaged?.session?.id || '';
    const valid = () => !this.released && this.term === term && this.hostID === hostID && this.id === terminal && this.info.ws === wsID
      && (this.agent?.run || '') === run && (this.agent?.engine || this.info.unmanaged?.engine || '') === engine && (this.agent?.session || this.info.unmanaged?.session?.id || '') === session
      && this.info.alive !== false && (this.floating || (activeHostID() === hostID && app.wsId === wsID && panes.get(this.key) === this));
    const checkTarget = () => {
      if (valid()) return true;
      toast('页面或终端已切换，图片和文字没有继续粘贴；请回到原终端重试', 'warn');
      return false;
    };
    const previous = this.imagePasteTail;
    let finish;
    this.imagePasteTail = new Promise((resolve) => { finish = resolve; });
    // Capture the authoritative native origin once, when this paste starts.
    // The chat endpoint only returns an identity when its full server-side
    // contract is valid. Later retries must never sample a replacement CLI.
    const origin = this.isAgentPane ? (async () => {
      try {
        const page = await apiFor(hostID).terminalChat(terminal, { session });
        const target = page.identity;
        if (!target) throw Error(page.waiting || '无法确认原 Agent 会话身份');
        if ((target.run || '') !== run || target.engine !== engine || session && target.session !== session) throw Error('原 Agent 会话已切换');
        return { target: { ...target } };
      } catch (e) { return { error: e.message }; }
    })() : Promise.resolve({});
    try {
      for (const file of files) {
        if (!file) continue;
        if (file.size > 10 << 20) { toast('图片超过 10 MiB，没有粘贴', 'warn'); continue; }
        if (!checkTarget()) return;
        let path;
        try {
          const r = await apiFor(hostID).pasteImage(file);
          if (typeof r?.path !== 'string' || !r.path) throw new Error('Argo 没有返回路径');
          path = r.path + ' ';
        } catch (e) { toastError('粘贴图片失败：', e); continue; }
        await previous;
        // The upload already succeeded. Do not strand its path when the target
        // changed before delivery; recovery still requires an explicit action.
        if (!valid()) {
          const error = '页面、终端或 Agent 已切换';
          this.recoverPastedMessage(path, error);
          if (text) this.recoverPastedMessage(text, error);
          return;
        }
        const result = await this.deliverPastedMessage(path, valid, origin);
        if (result?.cancelled) {
          if (text) this.recoverPastedMessage(text, result.error);
          return;
        }
        if (!checkTarget()) return;
      }
      await previous;
      // Keep text even when a single upload failed, in this batch's turn.
      if (!text || !checkTarget()) return;
      if (this.isAgentPane) {
        await this.deliverPastedMessage(text, valid, origin);
        checkTarget();
      }
      else {
        const handled = await this.pasteText(text, { wait: true, valid });
        if (!checkTarget()) return;
        if (!handled) this.pasteRaw(text);
        // Enqueue text and any earlier wheel/keyboard bytes before releasing this batch.
        this.wheelFrame.flush();
      }
    } catch (e) {
      toastError('粘贴图片失败：', e);
    } finally {
      await previous;
      finish(); // every failure/cancellation releases later batches
    }
  }
  // the image goes to loomd (PNG/JPEG/GIF/WebP ≤ 10 MiB), its path into the terminal.
  // ⌘V and the phone's 「截这一帧给 Agent」 both come here. The path is page
  // text, not keys: an Agent gets it through deliver() (queued while a dialog
  // or work holds it, so a 1/y in the path never answers a prompt, D69); a
  // plain terminal gets loomd's program write (BG222-01, BG235-01).
  async pasteImage(file) {
    if (file) return this.pasteImages([file]);
  }
  // This closure owns one uploaded path (or accompanying Agent text), never a
  // content-derived identity. A fresh paste always creates a fresh attempt.
  async deliverPastedMessage(text, valid, origin) {
    const hostID = this.hostID, terminal = this.id, agent = this.isAgentPane, attempt = newAttemptID();
    const { target, error: originError } = await origin;
    if (agent && !target) {
      this.recoverPastedMessage(text, originError);
      return;
    }
    let sending = false, completed = false;
    const send = async () => {
      if (sending || completed) return;
      if (!valid()) {
        const error = '页面、终端或 Agent 已切换';
        this.recoverPastedMessage(text, error);
        return { cancelled: true, error };
      }
      sending = true;
      let error = '';
      try {
        let ok;
        if (agent) {
          const result = await agentDeliver({ terminal, hostID, text, source: 'paste-image', attempt, target, valid });
          ok = result.ok; error = result.error || '';
        } else {
          ok = await orderedWrite(terminal, (signal) => valid() ? apiFor(hostID).terminalWrite(terminal, text, { signal, attempt }) : false,
            (e) => { error = e.message; return true; }, hostID);
          if (ok && valid()) this.fanOut(text, { user: true, source: 'paste' });
        }
        if (ok) { completed = true; return; }
      } catch (e) { error = e.message; }
      finally { sending = false; }
      toast(`图片粘贴消息未完成：${error || '请检查终端中的送达情况'} · ${text.replace(/\s+/g, ' ').slice(0, 100)}`, 'err', {
        action: { label: '重试这条消息', run: retry },
      });
    };
    const retry = async () => {
      // Reserve a new batch turn at the explicit click. Never nest this in
      // orderedInput.run: manual Agent delivery itself uses that input queue.
      const previous = this.imagePasteTail;
      let finish;
      this.imagePasteTail = new Promise(resolve => { finish = resolve; });
      try {
        await previous;
        if (activeHostID() !== hostID) { toast('消息所属主机已切换，消息未重试；请检查原终端中的送达情况', 'warn'); return; }
        await send();
      } finally { finish(); }
    };
    return send();
  }
  recoverPastedMessage(text, error) {
    toast(`图片粘贴消息未发送：${error}；请确认原会话后重新粘贴 · ${text.replace(/\s+/g, ' ').slice(0, 100)}`, 'err', {
      action: { label: '复制待发内容', run: () => copyText(text, '已复制待发内容，请确认会话后重新粘贴') },
    });
  }
  // Resolve the raw http(s) URL under a mouse event from the xterm buffer.
  // OSC 8 destinations come from the cell's URL id (never its visible label);
  // bare URLs come from findUrls on the logical wrapped line.
  urlAtEvent(ev) {
    const screen = this.host.querySelector('.xterm-screen');
    if (!screen || !this.term) return null;
    const r = screen.getBoundingClientRect();
    if (!r.width || !r.height) return null;
    const col = Math.floor((ev.clientX - r.left) / (r.width / this.term.cols));
    const vrow = Math.floor((ev.clientY - r.top) / (r.height / this.term.rows));
    if (col < 0 || vrow < 0 || col >= this.term.cols || vrow >= this.term.rows) return null;
    const buf = this.term.buffer.active;
    const row = buf.viewportY + vrow;
    const line = buf.getLine(row);
    if (!line) return null;
    const cell = line.getCell(col);
    const urlId = cell?.extended?.urlId;
    if (urlId) {
      // The xterm OSC link service keeps the hidden destination for the id.
      // It is private xterm state, so fail closed if the shape is unavailable.
      const uri = this.term._core?._oscLinkService?.getLinkData(urlId)?.uri;
      return isHttpUrl(uri) ? uri : null;
    }
    const { str, cells, onRow } = this.linkLine(row + 1);
    const index = cells.findIndex((c) => c.x === col + 1 && c.y === row + 1);
    if (index < 0) return null;
    const found = findUrls(str).find((u) => onRow(u) && u.start <= index && index < u.end);
    return found && isHttpUrl(found.url) ? found.url : null;
  }
  // FT69-03: Option+drag forces a selection only while the program reports
  // the mouse; otherwise it is a column selection. Runs in the host's capture
  // phase, before xterm reads the option on the same mousedown/mousemove.
  syncSelectMode(ev) {
    const mouse = !!this.term?._core?.coreMouseService?.areMouseEventsActive;
    const force = optionForcesSelection(isMac, mouse);
    if (this.term && this.term.options.macOptionClickForcesSelection !== force) this.term.options.macOptionClickForcesSelection = force;
    if (ev.altKey) {
      this.selectHint = selectDragHint(isMac, mouse);
      this.host.title = this.selectHint;
    } else if (this.selectHint) {
      if (this.host.title === this.selectHint) this.host.title = '';
      this.selectHint = '';
    }
  }
  linkGestureAllowed(ev) {
    if (ev.altKey) return false;
    if (isMac && ev.ctrlKey) return false; // Ctrl+click is the Mac secondary click
    const mod = isMac ? ev.metaKey : ev.ctrlKey;
    // Shift-only stays a selection gesture (extend selection; off the Mac it
    // also forces selection over a mouse-mode TUI). On the Mac that force is
    // Option (macOptionClickForcesSelection), already refused above.
    return !(ev.shiftKey && !mod);
  }
  // xterm has no mouseEventsRequireAlt option in the pinned version. Suppress
  // only the mouse reports generated by this link gesture, then restore after
  // the mouseup event dispatch. Shift-only, Alt, non-left, non-link and TUI
  // gestures are untouched; a drag that starts on a link is also an Argo
  // gesture and does not leak a mouse report into the child program.
  suppressMouseReportsForGesture() {
    if (this.suppressMouseReports) return;
    this.suppressMouseReports = true;
    const clear = () => {
      if (this.mouseReportCleanup !== clear) return;
      this.suppressMouseReports = false;
      this.mouseReportCleanup = null;
      document.removeEventListener('mouseup', onUp, true);
      this.host.removeEventListener('mousemove', onMove, true);
      window.removeEventListener('blur', onBlur, true);
    };
    // Clear after the event dispatch so xterm's document-level mouseup report
    // is also suppressed; a microtask can run between listeners.
    const onUp = () => setTimeout(clear, 0);
    const onMove = (ev) => { if (this.suppressMouseReports) ev.stopImmediatePropagation(); };
    const onBlur = () => clear();
    this.mouseReportCleanup = clear;
    document.addEventListener('mouseup', onUp, true);
    this.host.addEventListener('mousemove', onMove, true);
    window.addEventListener('blur', onBlur, true);
  }
  // Plain primary clicks and all direct modifier chords resolve the URL under
  // the same pointer here. xterm does not activate links under Shift
  // (selection), and its hover cache can be cleared by that same selection;
  // resolving from the buffer keeps the menu/direct route deterministic.
  // Alternate screen is not a reason to disable links: only actual mouse
  // reporting is suppressed for the link gesture.
  activateMouseLink(ev) {
    const down = this.linkDown;
    this.linkDown = null;
    if (ev.altKey || ev.button !== 0 || !down || !this.linkGestureAllowed(ev)) return false;
    // A drag is a selection, not a link gesture; no provider action runs.
    if (Math.abs(ev.clientX - down.x) > 2 || Math.abs(ev.clientY - down.y) > 2) return false;
    const url = this.urlAtEvent(ev);
    // Down and up must resolve the same link; never reuse a stale hover or a
    // neighbouring link when the pointer crosses a boundary.
    if (!url || url !== down.url) return false;
    return this.activateHttpLink(url, ev, { keepPropagation: true });
  }
  // Bare URLs and OSC 8 destinations converge here. The raw OSC payload/text
  // (not the visible label) is the only destination; link-actions validates
  // http(s), owns the plain-click menu and modifier routing.
  // FT66-04: the host this pane's keyboard reaches now, '' when local.
  remoteHost() { return this.remote() ? this.info.remote.host : ''; }
  urlHint(url) {
    const host = this.remoteHost();
    return host && isLoopbackUrl(url) ? remoteLinkHint(host, { mac: isMac }) : terminalLinkHint({ native: inNativeShell(), mac: isMac, swap: !!app.settings.browserLinkSwap });
  }
  activateHttpLink(url, ev, extra = {}) {
    return handleTerminalLink(url, ev, {
      native: inNativeShell(), mac: isMac, swap: !!app.settings.browserLinkSwap,
      ctx: this.ctx, key: this.key, hostID: this.hostID, remoteHost: this.remoteHost(),
      focusTerminal: () => { this.focus(); return true; },
      ...extra,
    });
  }
  // Bounded logical-line context around row y (1-based): its text and the
  // cell of each UTF-16 unit, plus whether a complete range touches row y.
  linkLine(y) {
    const buf = this.term.buffer.active, row = y - 1, radius = 22;
    const lines = new Map();
    const lineAt = (r) => {
      if (!lines.has(r)) lines.set(r, buf.getLine(r));
      return lines.get(r);
    };
    // Center the fixed context on the queried physical row, never on the
    // configured scrollback. Cache probing and collection reads together.
    let top = row, bottom = row;
    for (let n = 0; n < radius && top > 0 && lineAt(top)?.isWrapped; n++) top--;
    for (let n = 0; n < radius && bottom + 1 < buf.length && lineAt(bottom + 1)?.isWrapped; n++) bottom++;
    const clippedStart = row - top === radius && top > 0 && !!lineAt(top)?.isWrapped;
    const clippedEnd = bottom - row === radius && bottom + 1 < buf.length && !!lineAt(bottom + 1)?.isWrapped;
    let str = '';
    const cells = [];
    for (let r = top; r <= bottom; r++) {
      const line = lineAt(r);
      if (!line) break;
      for (let x = 0; x < this.term.cols; x++) {
        const cell = line.getCell(x);
        if (!cell || cell.getWidth() === 0) continue;
        const ch = cell.getChars() || ' ';
        for (let k = 0; k < ch.length; k++) cells.push({ x: x + 1, y: r + 1 });
        str += ch;
      }
    }
    const onRow = (t) => {
      const a = cells[t.start], z = cells[t.end - 1], rawEnd = t.rawEnd ?? t.end;
      if (!a || !z || a.y > y || z.y < y) return false;
      // Observed characters beside a range are its own token delimiters. Only
      // an untrimmed match crossing a clipped seam is incomplete, including
      // when URL punctuation trimming moved the visible end away from it.
      return !((clippedStart && t.start === 0) || (clippedEnd && rawEnd === str.length));
    };
    return { str, cells, onRow };
  }
  // Row y's links: `now` (URLs, module links) and `all`, a promise of the
  // full list once the path tokens are checked (null when there are none).
  lineLinks(y) {
    const { str, cells, onRow } = this.linkLine(y);
    const urls = findUrls(str).filter(onRow).map((u) => ({
      text: u.url, range: { start: cells[u.start], end: cells[u.end - 1] }, decorations: { underline: true, pointerCursor: true },
      activate: () => {}, // capture route owns actions; xterm only hovers/underlines
      // EX1-08: what a plain click on it does, for the link hints.
      press: (ev) => this.activateHttpLink(u.url, ev), copy: u.url,
      hover: () => { this.host.title = this.urlHint(u.url); },
      leave: () => { this.host.title = ''; leaveImage(); },
    }));
    const extra = [];
    for (const fn of linkProviders) {
      let links = [];
      try { links = fn({ text: str, pane: this, ctx: this.ctx }) || []; } catch { links = []; }
      for (const l of links) {
        if (!l || !Number.isInteger(l.start) || !Number.isInteger(l.end)) continue;
        const a = cells[l.start], z = cells[l.end - 1];
        if (!a || !z || !onRow({ start: l.start, end: l.end })) continue;
        extra.push({
          text: l.text, range: { start: a, end: z }, decorations: l.decorations || { underline: true, pointerCursor: true },
          activate: l.activate || (() => {}), hover: l.hover, leave: l.leave,
          press: l.activate, copy: l.text, // a provider without activate is hover-only: no hint
        });
      }
    }
    const now = [...urls, ...extra];
    const toks = findPathTokens(str.replace(/\s+$/, '')).filter(onRow);
    // FT80-01: commit ids loomd confirms come with the path links.
    const commits = terminalCommitLinks(this, str, cells, onRow);
    if (!toks.length && !commits) return { now, all: null };
    const paths = toks.length ? this.pathLinks(toks, cells) : Promise.resolve([]);
    return { now, all: Promise.all([paths, commits || []]).then(([p, c]) => [...now, ...p, ...c]) };
  }
  // TM-14: URLs (and module links) answer at once; path links follow after
  // one existence check for the whole line. xterm keeps a provider's latest
  // reply for the line and re-checks the pointer on each reply (Linkifier
  // _askForLink), so the second reply adds the paths. A second provider
  // would not help: xterm's own OSC 8 provider answers [] first, and a link
  // of a later provider then waits for every provider's reply.
  provideLinks(y, cb) {
    const { now, all } = this.lineLinks(y);
    // xterm stores a late reply as the current line's, so it is only sent
    // while this line is still the newest one asked about.
    const ask = this.linkAsk = (this.linkAsk || 0) + 1;
    cb(now.length ? [...now] : undefined);
    all?.then((list) => { if (list.length > now.length && this.linkAsk === ask) cb(list); });
  }
  // Every link of row y once the path checks are done.
  linksOf(y) { const { now, all } = this.lineLinks(y); return all || Promise.resolve(now); }
  // Path tokens of a line that exist, as xterm links.
  pathLinks(toks, cells) {
    const mod = (ev) => (isMac ? ev.metaKey : ev.ctrlKey);
    const base = this.info.cwdNow || this.info.cwd;
    const files = toks.map((t) => {
      const abs = resolveTermPath(t.path, base, app.home);
      return abs ? { hostID: this.hostID, ws: this.ws, path: abs, terminal: this.id, ctx: this.ctx, line: t.line, column: t.col } : null;
    });
    return pathRoutes(files).then((routes) => toks.map((t, i) => {
      const file = files[i], abs = file?.path, route = routes[i];
      if (!route) return null;
      return {
        text: t.text,
        range: { start: cells[t.start], end: cells[t.end - 1] },
        decorations: { underline: true, pointerCursor: true },
        // FT3-02: a plain click opens the file menu; ⌘/Ctrl+click is the default action.
        activate: (ev) => { if (mod(ev)) openLocalPath(file); else openPathMenu(file, ev, route, () => this.focus()); },
        press: (ev) => openPathMenu(file, ev, route, () => this.focus()), copy: t.text,
        // FT31-02: a path with a line number shows a code peek instead of a tooltip.
        hover: (ev) => {
          // FT66-04: on another machine the path is only a same-named file
          // here; say so, and show no peek or preview of the local file.
          const host = this.remoteHost();
          if (host) { this.host.title = remotePathHint(host, abs, { mac: isMac, line: t.line }); return; }
          this.host.title = t.line && !isImage(abs) ? '' : `${isMac ? '⌘' : 'Ctrl'}+点击${route === 'preview' ? '预览' : '在 Argo 标签页打开'} ${abs}${t.line ? ':' + t.line : ''}，单击打开菜单`;
          if (isImage(abs)) hoverImage(ev, file); else hoverPath(ev, file, route);
        },
        leave: () => { this.host.title = ''; leaveImage(); leavePath(); },
      };
    }).filter(Boolean));
  }
  // EX1-08: the links a click could open in the visible rows, for the link
  // hints (termhints.js): OSC 8 destinations first (xterm's own provider
  // answers a click before ours), then provideLinks row by row, the hover's
  // own recognition. Never reads the scrollback outside the viewport. A row
  // whose async check (path stat, commit probe) is still out after `wait` ms
  // adds nothing. → {links, view: {top, bottom}} in 1-based buffer rows.
  async visibleLinks(wait = 1500) {
    const term = this.term;
    if (!term) return { links: [], view: null };
    const buf = term.buffer.active;
    const view = { top: buf.viewportY + 1, bottom: Math.min(buf.length, buf.viewportY + term.rows) };
    const osc = this.oscLinks(view);
    let timer = 0;
    const late = new Promise((resolve) => { timer = setTimeout(() => resolve([]), wait); });
    const rows = [];
    for (let y = view.top; y <= view.bottom; y++) {
      rows.push(Promise.race([this.linksOf(y), late]));
    }
    const lists = await Promise.all(rows);
    clearTimeout(timer);
    return { links: [...osc, ...lists.flat()], view };
  }
  // OSC 8 links in the visible rows: one per run of cells with the same
  // link id (a wrapped run continues on the next row); http(s) only, like
  // the click (urlAtEvent).
  oscLinks(view) {
    const buf = this.term.buffer.active;
    const service = this.term._core?._oscLinkService;
    if (!service) return [];
    const out = [];
    let run = null;
    for (let y = view.top; y <= view.bottom; y++) {
      const line = buf.getLine(y - 1);
      if (!line) continue;
      if (run && !line.isWrapped) run = null;
      for (let x = 0; x < this.term.cols; x++) {
        const cell = line.getCell(x);
        if (!cell || cell.getWidth() === 0) continue;
        const id = cell.extended?.urlId || 0;
        if (run && run.id === id) { run.link.range.end = { x: x + 1, y }; continue; }
        run = null;
        if (!id) continue;
        const uri = service.getLinkData(id)?.uri;
        if (!isHttpUrl(uri)) continue;
        run = { id, link: { text: uri, range: { start: { x: x + 1, y }, end: { x: x + 1, y } }, press: (ev) => this.activateHttpLink(uri, ev), copy: uri } };
        out.push(run.link);
      }
    }
    return out;
  }
  dispose({ closed = false } = {}) { switchTimings.forget(this); bus.emit('terminal-disposed', { hostID: this.hostID, id: this.id, closed }); this.cancelGeometryInput(); cancelAnimationFrame(this.scrollStatusFrame); this.scrollStatusFrame = 0; if (fontGesture === this) { fontGesture = null; resizeGate.dragEnded(); } floating?.forget(this); this.released = true; this.inputHold.drop(); this.chat?.dispose(); this.mask?.dispose(); clearTimeout(this.resyncTimer); clearTimeout(this.linkTimer); this.linkTimer = 0; this.unwatchSetup?.(); this.unwatchSetup = null; this.mouseReportCleanup?.(); this.endPointerDrag(); this.cancelCwdObservation(); leaveImage(); leavePath(true); this.rail?.dispose(); closeTerminalSearch(this); closeTermHints(this); this.flow?.closed(); this.sock?.close(); this.handoff?.close(); this.handoff = null; this.blocks?.reset(); this.dropWebgl(); this.unbindTermTheme?.(); this.unbindTermTheme = null; this.term?.dispose(); this.term = null; this.flow = null; this.searchAddon = null; this.ro?.disconnect(); this.el.remove(); const mine = panes.bound(this.hostID); if (mine.get(this.key) === this) mine.delete(this.key); pool.delete(poolKey(this.id, this.hostID)); forgetTerm(this.id, this.hostID); termBatch.drop(this); }
}
registerPaneType();

// Acyclic UI leaf for P2 ChatUI Floating Status overlay:
// Appears inside .chat-stage (position: absolute -> zero prose reflow) ONLY
// when active subagents/workflows are running AND a non-Status right-panel tool
// (files/changes/editor) is open (and Focus Reading is off).
// Supports compact bar <-> edge-pill collapse and horizontal drag / ArrowLeft /
// ArrowRight edge snapping (left | right).
import { h, icon, bus } from './util.js';
import { rightPanel, setRightPanel } from './file-explorer.js';
import { resolveStatusOwnerMode } from './chat-composer-status-model.js';

export { resolveStatusOwnerMode };

export function createChatStatusFloat(chat) {
  let edge = 'right';
  let collapsed = false;
  let activeCount = 0;
  let headline = '';
  let unsubPanel = null;

  const dot = h('span.chat-status-float-dot', { 'aria-hidden': 'true' });
  const countEl = h('span.chat-status-float-count');
  const titleEl = h('span.chat-status-float-title');
  const openBtn = h('button.btn.sm.chat-status-float-open', {
    type: 'button',
    title: '在右侧子代理面板查看完整进度',
    onclick: (e) => {
      e.stopPropagation();
      if (typeof setRightPanel === 'function') setRightPanel('delegates');
    },
  }, '详情');
  const collapseBtn = h('button.icon-btn.chat-status-float-collapse', {
    type: 'button',
    title: '收起为贴边按钮',
    'aria-label': '收起状态浮窗为贴边按钮',
    onclick: (e) => {
      e.stopPropagation();
      collapsed = true;
      paint();
    },
  }, icon('x'));

  const el = h('aside.chat-status-float', {
    hidden: true,
    tabindex: '0',
    role: 'region',
    'aria-label': '活跃子代理状态浮窗',
    dataset: { edge: 'right', mode: 'bar' },
    onclick: () => {
      if (collapsed) {
        collapsed = false;
        paint();
      }
    },
    onkeydown: (e) => {
      if (e.key === 'ArrowLeft' && edge !== 'left') {
        e.preventDefault();
        edge = 'left';
        paint();
      } else if (e.key === 'ArrowRight' && edge !== 'right') {
        e.preventDefault();
        edge = 'right';
        paint();
      } else if ((e.key === 'Enter' || e.key === ' ') && collapsed) {
        e.preventDefault();
        collapsed = false;
        paint();
      }
    },
  }, dot, countEl, titleEl, openBtn, collapseBtn);

  let dragStart = null;
  el.addEventListener?.('pointerdown', (e) => {
    if (e.button !== 0 || e.target?.closest?.('button')) return;
    dragStart = { id: e.pointerId, x: e.clientX };
    el.setPointerCapture?.(e.pointerId);
  });
  el.addEventListener?.('pointermove', (e) => {
    if (!dragStart || e.pointerId !== dragStart.id) return;
    if (Math.abs(e.clientX - dragStart.x) < 12) return;
    const stageRect = chat?.stage?.getBoundingClientRect?.();
    if (!stageRect || !(stageRect.width > 0)) return;
    const mid = stageRect.left + stageRect.width / 2;
    const nextEdge = e.clientX < mid ? 'left' : 'right';
    if (nextEdge !== edge) {
      edge = nextEdge;
      paint();
    }
  });
  const endDrag = (e) => {
    if (!dragStart || (e?.pointerId !== undefined && e.pointerId !== dragStart.id)) return;
    dragStart = null;
  };
  el.addEventListener?.('pointerup', endDrag);
  el.addEventListener?.('pointercancel', endDrag);

  let unsubFloating = null;
  function syncSubscription() {
    if (activeCount > 0) {
      if (!unsubPanel && typeof bus?.on === 'function') {
        unsubPanel = bus.on('right-panel', () => paint());
      }
      if (!unsubFloating && typeof bus?.on === 'function') {
        unsubFloating = bus.on('floating-terminal', () => paint());
      }
    } else {
      if (unsubPanel) { unsubPanel(); unsubPanel = null; }
      if (unsubFloating) { unsubFloating(); unsubFloating = null; }
    }
  }

  function computeOwnerMode(countOverride = activeCount) {
    const panelMode = typeof rightPanel === 'function' ? rightPanel() : 'none';
    return resolveStatusOwnerMode(panelMode, {
      activeCount: countOverride,
      floatingPane: !!chat?.p?.floating,
      focusReading: !!chat?.navigation?.focusReading,
    });
  }

  let lastPaintKey = '';
  function paint() {
    const owner = computeOwnerMode(activeCount);
    const show = owner === 'float';
    const key = show ? `${edge}\0${collapsed ? 1 : 0}\0${activeCount}\0${headline}` : 'hidden';
    if (key === lastPaintKey) return;
    lastPaintKey = key;
    if (el.hidden !== !show) el.hidden = !show;
    if (!show) return;
    if (el.dataset) {
      el.dataset.edge = edge;
      el.dataset.mode = collapsed ? 'edge' : 'bar';
    }
    countEl.textContent = collapsed ? `${activeCount}` : `${activeCount} 进行中`;
    titleEl.textContent = headline || '';
    titleEl.hidden = collapsed || !headline;
    openBtn.hidden = collapsed;
    collapseBtn.hidden = collapsed;
    el.title = collapsed ? `${activeCount} 个子代理进行中（点击展开，可左右拖动吸附边缘）` : (headline || `${activeCount} 个子代理进行中`);
  }

  return {
    el,
    ownerMode: computeOwnerMode,
    update({ count = 0, currentTitle = '' } = {}) {
      activeCount = count > 0 ? count : 0;
      headline = String(currentTitle || '').trim();
      if (!activeCount) collapsed = false;
      syncSubscription();
      paint();
    },
    refresh: paint,
    dispose() {
      unsubPanel?.();
      unsubPanel = null;
      unsubFloating?.();
      unsubFloating = null;
      el.remove?.();
    },
  };
}

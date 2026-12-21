// Acyclic UI leaf for ChatUI composer's real-time Context Usage Ring.
import { h } from './util.js';
import { resolveContextRingModel } from './chat-composer-status-model.js';

const SVG_NS = 'http://www.w3.org/2000/svg';
const RADIUS = 6;
const CIRCUMFERENCE = +(2 * Math.PI * RADIUS).toFixed(2);

function makeRingSVG() {
  if (typeof document === 'undefined' || typeof document.createElementNS !== 'function') {
    return { svg: h('span.chat-context-ring-icon'), progress: null };
  }
  const svg = document.createElementNS(SVG_NS, 'svg');
  svg.setAttribute('viewBox', '0 0 16 16');
  svg.setAttribute('aria-hidden', 'true');
  svg.setAttribute('class', 'chat-context-ring-svg');
  const track = document.createElementNS(SVG_NS, 'circle');
  track.setAttribute('cx', '8');
  track.setAttribute('cy', '8');
  track.setAttribute('r', String(RADIUS));
  track.setAttribute('class', 'chat-context-ring-track');
  const progress = document.createElementNS(SVG_NS, 'circle');
  progress.setAttribute('cx', '8');
  progress.setAttribute('cy', '8');
  progress.setAttribute('r', String(RADIUS));
  progress.setAttribute('class', 'chat-context-ring-progress');
  progress.setAttribute('stroke-dasharray', String(CIRCUMFERENCE));
  progress.setAttribute('stroke-dashoffset', String(CIRCUMFERENCE));
  svg.appendChild(track);
  svg.appendChild(progress);
  return { svg, progress };
}

export function createContextRingControl({ onActivate } = {}) {
  const { svg, progress } = makeRingSVG();
  const textEl = h('span.chat-context-ring-text');
  const el = h('button.chat-context-ring', {
    type: 'button',
    hidden: true,
    'aria-label': '上下文用量',
    onclick: () => onActivate?.(),
  }, svg, textEl);
  let lastKey = '';
  return {
    el,
    update(usage) {
      const m = resolveContextRingModel(usage);
      const key = m ? `${m.percent}:${m.usedText}:${m.windowText}:${m.tone}` : '';
      if (key === lastKey) return;
      lastKey = key;
      if (!m) {
        el.hidden = true;
        if (el.dataset) delete el.dataset.tone;
        return;
      }
      el.hidden = false;
      if (el.dataset) el.dataset.tone = m.tone;
      textEl.textContent = m.label;
      el.title = m.title;
      el.setAttribute?.('aria-label', m.ariaLabel);
      if (progress) {
        const offset = +(CIRCUMFERENCE * (1 - m.percent / 100)).toFixed(2);
        progress.setAttribute('stroke-dashoffset', String(offset));
      }
    },
  };
}

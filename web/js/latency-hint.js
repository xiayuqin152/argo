// FT37-02: on a slow link every key typed into an Agent's terminal waits one
// round trip. Once per page session the pane says so and offers the composer
// (local editing, one send). latency-hint-model.js decides; this only shows
// the line. It never intercepts keys, never takes the focus, never switches.
import { h, icon, bus } from './util.js';
import { app, saveSettings } from './state.js';
import { linkRtt } from './link.js';
import { toggleComposer } from './delivery.js';
import { shortcutOf } from './commands.js';
import { rttMedian, pruneSamples, nextBurst, shouldHint } from './latency-hint-model.js';

let samples = []; // {at, ms}: the shell's RTT reports
let burst = null;
let shown = false;

function noteRtt() {
  const ms = linkRtt();
  if (ms === null || samples.at(-1)?.ms === ms) return;
  const now = Date.now();
  samples = pruneSamples([...samples, { at: now, ms }], now);
}
bus.on('link', noteRtt);
bus.on('rtt', noteRtt);

// terminals.js: keyboard input (IME commits included) sent to a terminal.
// Typing into another terminal ends the burst; only an Agent pane hints.
bus.on('terminal-typed', ({ pane, data }) => {
  if (shown || app.settings.latencyHintOff) return;
  const now = Date.now();
  if (!samples.length) noteRtt(); // reported before this module listened
  burst = nextBurst(burst, pane.key, data, now);
  if (!pane.agent) return;
  const median = rttMedian(samples, now);
  if (!shouldHint({ median, chars: burst.chars, shown, off: !!app.settings.latencyHintOff })) return;
  if (pane.el.querySelector('.dq-composer')) return; // the composer is already there
  shown = true;
  show(pane, median);
});

function show(pane, median) {
  const keys = shortcutOf('agentComposer');
  const close = ({ refocus = true } = {}) => {
    bar.remove();
    pane.refit?.();
    if (refocus) pane.focus?.();
  };
  const bar = h('div.latency-hint', { role: 'status' },
    h('span.lh-text', `网络延迟较高（约 ${Math.round(median / 10) * 10} ms），可以用输入框在本地写完再发`),
    h('button.btn.sm', { type: 'button', onclick: () => { close({ refocus: false }); toggleComposer(pane.id, true); } }, keys ? `打开输入框（${keys}）` : '打开输入框'),
    h('button.btn.sm', { type: 'button', onclick: () => { app.settings.latencyHintOff = true; saveSettings(); close(); } }, '不再提示'),
    h('button.icon-btn.lh-close', { type: 'button', title: '关闭提示', 'aria-label': '关闭提示', onclick: () => close() }, icon('x')));
  pane.el.append(bar);
  pane.refit?.();
}

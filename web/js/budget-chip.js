// The Agent pane's budget chip. Clicking it opens the same threshold panel
// the card menu does, including the notice's 继续观察 / 打开会话 / 打断
// actions. The chip is hidden while the run has no budget.
import { h, bus } from './util.js';
import { paneChips, allPanes } from './terminals.js';
import { budgetOf, budgetChip, chipTitle } from './agentbudget-model.js';
import { openBudgetPanel } from './agentbudget.js';

const IDLE_LABEL = '预算提醒';
const owned = new WeakMap(); // pane -> button

function paint(pane) {
  const btn = owned.get(pane);
  if (!btn) return;
  const b = budgetOf(pane.card?.());
  const chip = budgetChip(b);
  btn.hidden = !chip;
  if (!chip) { btn.setAttribute('aria-label', IDLE_LABEL); return; }
  btn.textContent = chip.text;
  btn.title = chipTitle(b);
  btn.setAttribute('aria-label', `${chip.text}。${chipTitle(b).replace(/\n/g, '，')}`);
  btn.classList.toggle('warn', chip.warn);
}

paneChips.push((pane) => {
  if (!pane.agent) return null;
  const btn = h('button.pane-budget', {
    type: 'button', hidden: true, 'aria-haspopup': 'dialog', 'aria-label': IDLE_LABEL,
    onclick: () => openBudgetPanel({ run: pane.agent.run, view: budgetOf(pane.card?.()), card: pane.card?.(), anchor: btn }),
  });
  owned.set(pane, btn);
  paint(pane);
  return btn;
});

bus.on('agents', (d) => { for (const p of allPanes()) if (owned.has(p) && (!d?.wsID || p.ws === d.wsID)) paint(p); });

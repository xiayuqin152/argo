// 「转给其他 Agent…」 / 「引用给 Agent…」 (FT2-03, FT131-01, FT36-01): a quote
// built elsewhere goes into the composer of an Agent the user picks from a
// small menu, the default first (quote-model quoteTargetOrder). It becomes
// one U158 reference chip there: folded, × removes it, sent only with the
// user's own message. A hand-started CLI is an Agent here too; it has no
// composer, so the quote is typed into its own input instead.
import { bus } from './util.js';
import { activeHostID } from './host-client.js';
import { app } from './state.js';
import { contextMenu, toast } from './ui.js';
import { displayName } from './agent-name.js';
import { contextTerminals, paneOf, allPanes } from './terminals.js';
import { addQuote } from './code-context.js';
import { grantPageTo } from './browser-page-grant.js';
import { targetKey } from './manual-agents.js';
import { quoteTargetOrder, workspaceTerminals } from './quote-model.js';

// A menu item's click carries no position: the target menu opens where the
// pointer last went down (the item the user chose).
const last = { x: 8, y: 8 };
document.addEventListener('pointerdown', (e) => { last.x = e.clientX; last.y = e.clientY; }, true);

const currentHostID = () => (typeof activeHostID === 'function' ? activeHostID() : app.hostId || 'self');
const sameHost = (a, b) => (a || 'self') === (b || 'self');

const nameOf = (p) => {
  if (p.hostID && !sameHost(p.hostID, currentHostID())) return p.label();
  if (p.agent) return app.agents.get(p.agent.run) ? displayName(p.agent.run) : p.label();
  return p.isAgentPane ? displayName(targetKey({ terminal: p.id })) : p.label();
};

// placeQuote puts quote into terminal id's composer. A hand-started CLI has
// no composer: the quote is pasted into its own input box (deliver()'s
// terminal branch, no Enter). → true when added.
export async function placeQuote(id, quote, hostID = currentHostID()) {
  const targetHost = hostID || currentHostID();
  const p = paneOf(id, targetHost);
  const onActiveHost = sameHost(targetHost, currentHostID());
  if (!p) {
    if (onActiveHost && addQuote(id, quote)) {
      toast('已放进 Agent 的输入框；补一句再发送');
      return true;
    }
    toast('引用要放进一个可见的 Agent 输入框', 'warn');
    return false;
  }
  if (p.chat?.active && typeof p.chat.addQuoteChip === 'function') {
    if (!p.chat.addQuoteChip(quote)) return false;
  } else if (!p.agent && p.isAgentPane) {
    if (!onActiveHost) {
      if (p.ws && typeof bus !== 'undefined' && typeof bus?.emit === 'function') {
        bus.emit('open-in-workspace', {
          hostID: targetHost, ws: p.ws, ctx: p.ctx || null,
          then: () => { if (sameHost(targetHost, currentHostID()) && p.ws === app.wsId) void placeQuote(id, quote, targetHost); },
        });
        return true;
      }
      toast('请切到该终端所属主机再放进输入框', 'warn');
      return false;
    }
    // Imported here: terminals.js reaches this module, delivery.js reaches terminals.js.
    const { deliver } = await import('./delivery.js');
    if (!(await deliver({ terminal: id, hostID: targetHost, text: quote.text, submit: false, source: 'quote' })).ok) return false;
  } else {
    if (!onActiveHost || (p.ws && p.ws !== app.wsId)) {
      if (p.ws && typeof bus !== 'undefined' && typeof bus?.emit === 'function') {
        bus.emit('open-in-workspace', {
          hostID: targetHost, ws: p.ws, ctx: p.ctx || null,
          then: () => { if (sameHost(targetHost, currentHostID()) && p.ws === app.wsId) void placeQuote(id, quote, targetHost); },
        });
        return true;
      }
      toast('请切到该终端所属主机或工作区再放进输入框', 'warn');
      return false;
    }
    if (!addQuote(id, quote)) return false;
  }
  // A web quote handed to another Agent grants that Agent the page (the
  // quote carries its tab and workspace); a hand-started CLI has no run.
  grantPageTo(p, quote?.tab, quote?.ws, targetHost);
  toast(`已放进「${nameOf(p)}」的输入框；补一句再发送`);
  return true;
}

// The workspace's terminals, most recent first: ctx's own focus order, then
// the other contexts' terminals of this workspace.
const workspaceOrder = (ctx) => workspaceTerminals(contextTerminals(ctx), allPanes(), app.wsId);

// chooseQuoteTarget opens the target menu at (x, y) for quote. ctx: the
// context whose recent Agents come first (all of the workspace's are
// offered); exclude: the source terminal; prefer: the default when it is one
// of them. → the list it offered (tests read it).
export function chooseQuoteTarget(quote, { ctx = app.ui.ctx, exclude = '', prefer = '', x = last.x, y = last.y, anchor = null, title = '放进哪个 Agent 的输入框' } = {}) {
  const panes = quoteTargetOrder(workspaceOrder(ctx), { exclude, prefer }).map((t) => paneOf(t.id)).filter(Boolean);
  if (!panes.length) { toast(exclude ? '这个工作区没有其他 Agent；先打开一个再转发' : '这个工作区没有 Agent；先打开一个再引用', 'warn'); return []; }
  contextMenu(x, y, [{ header: title }, ...panes.map((p, i) => ({
    label: nameOf(p), sub: i === 0 ? (p.id === prefer ? '默认 · 路径所在的 Agent' : '默认 · 最近交互') : '',
    icon: 'send', id: 'quote-to:' + p.id, onClick: () => placeQuote(p.id, quote, p.hostID),
  }))], { anchor, label: title });
  return panes;
}

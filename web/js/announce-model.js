// What the screen-reader live region next to the status bar says (R-01/R-02).
// Pure: no DOM and no imports, so the throttle and the baseline are testable.
//
// Only these changes are spoken: the connection phase, an Agent entering
// 「等你回答」 (「等你批准」 for a permission request) (with the question's first 60 characters, and again when a new
// question replaces it, FT61-02) or 「出错」, and an Agent finishing a turn
// (working → done, FT61-01: 「〈名字〉完成：〈reply 前 60 字〉」), also for the
// Agent the user is looking at.
// RTT, host CPU/memory and counts are never
// spoken. The first observation is the baseline and says nothing (boot, a
// workspace switch bringing in Agents that were already waiting); an Agent
// first seen in a state is recorded silently for the same reason. The same
// sentence for the same subject is spoken at most once per `repeatMs`.

// The connection phases the status bar shows; '' (not known yet) is silent.
export const CONN_TEXT = {
  ok: '已连接',
  down: '与远程断开，正在重连',
  stopped: '自动重连已停止',
  waiting: '等待远程恢复',
};
const AGENT_TEXT = { waiting: '等你回答', error: '出错' };
export const DONE_CHARS = 60;

// The first `n` user-perceived characters (graphemes: a CJK character, an emoji
// with its ZWJ joins) of `text` with whitespace collapsed; … when cut.
const graphemes = typeof Intl?.Segmenter === 'function'
  ? (t) => Array.from(new Intl.Segmenter(undefined, { granularity: 'grapheme' }).segment(t), (x) => x.segment)
  : (t) => Array.from(t);
export function clip(text, n = DONE_CHARS) {
  const g = graphemes(String(text ?? '').replace(/\s+/g, ' ').trim());
  return g.length > n ? g.slice(0, n).join('') + '…' : g.join('');
}
function agentSentence(prev, a, prevAsk) {
  const name = a.name || 'Agent';
  if (a.state === 'waiting') {
    // FT62-02: approve marks a permission request (approved, not answered).
    const q = clip(a.ask), word = a.approve ? '等你批准' : '等你回答';
    if (prev === 'waiting') return q && q !== clip(prevAsk) ? `${name} ${word}：${q}` : '';
    return q ? `${name} ${word}：${q}` : `${name} ${word}`;
  }
  if (AGENT_TEXT[a.state]) return `${name} ${AGENT_TEXT[a.state]}`;
  if (prev === 'working' && a.state === 'done') { const r = clip(a.text); return r ? `${name} 完成：${r}` : `${name} 完成`; }
  return '';
}

export function createAnnouncer({ repeatMs = 5000 } = {}) {
  let conn = '';            // last known phase ('' before one); an unknown spell does not reset it
  let states = null;        // key → last state; null before the first observation
  let asks = new Map();     // key → last question text
  const spoken = new Map(); // subject + sentence → when it was last spoken

  // A flapping link or an Agent bouncing in and out of a question repeats the
  // same sentence; a different one (a question, then an error) is new news.
  function say(out, subject, text, now) {
    const id = subject + '\n' + text;
    if (now - (spoken.get(id) ?? -Infinity) < repeatMs) return;
    spoken.set(id, now);
    out.push(text);
  }

  // update({conn, agents: [{key, name, state, text, ask}]}, now) → sentences to speak, in order.
  // ask is the waiting card's question text.
  // text is the card's reply: the finished turn's answer gist (stateText is
  // only the state's label, 「已完成」).
  return function update(snapshot, now) {
    const out = [];
    const phase = Object.hasOwn(CONN_TEXT, snapshot.conn) ? snapshot.conn : '';
    if (phase) {
      if (conn && phase !== conn) say(out, 'conn', CONN_TEXT[phase], now);
      conn = phase;
    }

    const next = new Map(), nextAsks = new Map();
    for (const a of snapshot.agents || []) {
      if (!a?.key) continue;
      next.set(a.key, a.state);
      nextAsks.set(a.key, a.ask || '');
      const prev = states?.get(a.key);
      if (prev === undefined || (prev === a.state && a.state !== 'waiting')) continue;
      const text = agentSentence(prev, a, asks.get(a.key));
      if (text) say(out, 'agent:' + a.key, text, now);
    }
    states = next;
    asks = nextAsks;
    for (const [id, at] of spoken) if (now - at >= repeatMs) spoken.delete(id);
    return out;
  };
}

// A GET already in flight can carry a question or turn's pre-seen state. Attach
// exact receipts to those reads and reads begun while a seen write is pending.
// They live only until the read/write settles; future reads use loomd's marks.
import { acknowledgeWaiting } from './agentstate.js';

const hosts = new Map();
function entry(hostID) {
  if (!hosts.has(hostID)) hosts.set(hostID, { reads: new Set(), pending: new Set() });
  return hosts.get(hostID);
}
function release(hostID, e) {
  if (!e.reads.size && !e.pending.size) hosts.delete(hostID);
}

// settled(false) retracts only this failed write, preserving a concurrent
// successful receipt for the same identity. A reply is already confirmed and
// calls settled(true) immediately after recording it.
export function waitingSeenReceipt(hostID, ids, card) {
  // Cards, team views and terminal.agent share loomd's state.View identity.
  // Consecutive errors can share stateStartedAt; errorAt names the new error.
  const state = card && (card.state === 'done' || card.state === 'error')
    ? { run: card.run, state: card.state, stateStartedAt: card.stateStartedAt, errorAt: card.errorAt } : null;
  if (!ids.length && !state) return () => {};
  const e = entry(hostID), receipt = { ids: [...ids], state };
  e.pending.add(receipt);
  for (const read of e.reads) read.add(receipt);
  return (ok) => {
    e.pending.delete(receipt);
    if (!ok) for (const read of e.reads) read.delete(receipt);
    release(hostID, e);
  };
}

function apply(value, receipts) {
  if (Array.isArray(value)) {
    for (const item of value) apply(item, receipts);
  } else {
    for (const a of [value, value?.agent, value?.unmanaged]) for (const { ids, state } of receipts) {
      acknowledgeWaiting(a, ids);
      if (state && a?.run === state.run && a.state === state.state && a.stateStartedAt === state.stateStartedAt
          && (state.state !== 'error' || a.errorAt === state.errorAt)) a.unread = false;
    }
  }
  return value;
}

// dataOf selects a body inside opt-in response metadata; raw reads use value.
export async function waitingSeenRead(hostID, read, dataOf = (value) => value) {
  const e = entry(hostID), receipts = new Set(e.pending);
  e.reads.add(receipts);
  try {
    const value = await read();
    if (receipts.size) apply(dataOf(value), receipts);
    return value;
  } finally {
    e.reads.delete(receipts);
    release(hostID, e);
  }
}

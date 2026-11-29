// The page WebSocket and the opener's Target events are separate channels.
export function popupCloseSignal() {
  let notify;
  const signal = { closed: false, notified: new Promise(resolve => { notify = resolve; }) };
  signal.close = () => { signal.closed = true; notify(); };
  return signal;
}

export async function closedPopupClick(op, error, signal, timeout = 1000) {
  if (op !== 'click' || !signal || error.message !== 'CDP 连接已关闭') return false;
  if (signal.closed) return true;
  let timer;
  try {
    return await Promise.race([
      signal.notified.then(() => true),
      new Promise(resolve => { timer = setTimeout(() => resolve(false), timeout); }),
    ]);
  } finally { clearTimeout(timer); }
}

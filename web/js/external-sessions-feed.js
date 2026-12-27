// External observations never enter the managed Agent cache or keep-awake
// feeds. The caller owns visibility; there is no page polling timer.
import { subscribeFeed, unsubscribeFeed } from './events.js';
import { resourceKey } from './host-client.js';

export function externalRows(snapshot, hostID) {
  return (snapshot?.sessions || []).map((row) => ({ ...row, hostID,
    key: resourceKey(hostID, 'external', JSON.stringify(row.source ? [row.engine, row.id, row.source] : [row.engine, row.id])) }));
}

export function externalSessionFeed({ client, ws, onData, onState }) {
  let subscription = null;
  let generation = 0;
  return {
    open() {
      if (subscription) return;
      const current = ++generation;
      subscription = subscribeFeed('external', ws, {}, { client,
        onData: (data) => { if (current === generation) onData(data); },
        onState: (state, info) => { if (current === generation) onState?.(state, info); },
      });
    },
    close() {
      generation++;
      if (subscription) unsubscribeFeed('external', subscription);
      subscription = null;
    },
  };
}

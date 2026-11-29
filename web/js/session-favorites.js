import { h, bus } from './util.js';
import { apiFor } from './api.js';
import { toastError } from './ui.js';

// Capture the rendered row's host and native source before the async write.
// Neither a host switch nor another row with the same ID can redirect it.
export const favoriteIdentity = (hostID, s) => ({ hostID, engine: s.engine, id: s.id, source: s.source });
export const sameFavorite = (a, b) => a.engine === b.engine && a.id === b.id && a.source === b.source;
const pending = new Set();
const identityKey = (s) => JSON.stringify([s.hostID, s.engine, s.id, s.source]);
export const favoritePending = (identity) => pending.has(identityKey(identity));
export const favoriteLabel = (favorite) => favorite ? '取消收藏' : '收藏会话';

export function sessionFavoriteButton(s, { hostID, className = 'icon-btn', isCurrent = () => true } = {}) {
  const identity = favoriteIdentity(hostID, s), client = apiFor(identity.hostID);
  const favorite = !s.favorite, label = favoriteLabel(s.favorite);
  const button = h(`button.${className}.session-favorite`, {
    type: 'button', title: label, 'aria-label': label, 'aria-pressed': String(!!s.favorite), disabled: !identity.source || favoritePending(identity),
    onclick: async (e) => {
      e.stopPropagation();
      const button = e.currentTarget;
      if (button.disabled || favoritePending(identity)) return;
      pending.add(identityKey(identity));
      button.disabled = true;
      bus.emit('session-favorite-pending', identity);
      try {
        await client.setSessionFavorite(identity.id, identity.engine, identity.source, favorite);
        bus.emit('session-favorite', { ...identity, favorite });
      } catch (e) { if (isCurrent()) toastError('更新收藏失败：', e); }
      finally {
        pending.delete(identityKey(identity));
        button.disabled = !identity.source;
        bus.emit('session-favorite-pending', identity);
      }
    },
  }, s.favorite ? '★' : '☆');
  return button;
}

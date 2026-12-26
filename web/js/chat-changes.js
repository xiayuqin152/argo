import { CAP, hasCap } from './caps.js';
import { subscribeFeed, unsubscribeFeed } from './events.js';
import { activeHostID, clientFor, hostDirectory } from './host-client.js';

// One subscription per host, including splits and floating panes. Batch pane
// changes from the same layout pass into a single subscribe frame.
const hosts = new Map();

export function isChatFeedLive(chat) {
  if (!chat || !chat.p) return false;
  const host = hosts.get(chat.p.hostID);
  if (!host || !host.panes.has(chat)) return false;
  const feed = host.feed;
  if (!feed || feed.retired) return false;
  const state = host.feedState !== undefined ? host.feedState : feed.state;
  return state === undefined || state === 'open';
}

export function syncChatFeed(chat) {
  const { hostID, ws, id } = chat.p;
  const session = chat.identity?.session;
  const capable = hostID === activeHostID()
    ? hasCap(CAP.chatChanges) : hostDirectory().get(hostID)?.capabilities.includes(CAP.chatChanges);
  const pollable = chat.canPoll();
  // A same-workspace tab switch hides a live pane (visible=false) without
  // disposing it or disconnecting its element. Keep its feed so switching back
  // does not re-open the socket and the unread badge keeps updating; a closed,
  // disposed, or detached cross-workspace pane still leaves.
  const parkedTab = !pollable && chat.active === true && !chat.disposed && chat.visible === false && chat.p?.el?.isConnected !== false && chat.el?.isConnected !== false;
  const enabled = (pollable || parkedTab) && chat.mode === 'latest' && session && !chat.waiting
    && !chat.clearedSession && !chat.isDead() && capable;
  let host = hosts.get(hostID);
  if (!enabled && !host?.panes.has(chat)) return;
  if (!host) hosts.set(hostID, host = { panes: new Map(), pending: false, feed: null });
  const prev = host.panes.get(chat);
  if (enabled) {
    // A new CLI may create the transcript directory with its first write.
    // Retry the watch on that transition, even if the source didn't change.
    const { source, freshTranscript: fresh } = chat;
    if (prev && !host.feed?.retired && (host.pending || host.feed) && prev.ws === ws && prev.id === id && prev.session === session && prev.source === source && prev.fresh === fresh) return;
    host.panes.set(chat, { ws, id, session, source, fresh });
  } else {
    host.panes.delete(chat);
  }
  if (host.pending) return;
  host.pending = true;
  queueMicrotask(() => {
    host.pending = false;
    if (!host.panes.size) {
      if (host.feed) unsubscribeFeed('chat', host.feed);
      hosts.delete(hostID);
      return;
    }
    const terminals = Array.from(host.panes, ([pane, { ws, id, session }]) => ({ ws, id, session, size: pane.transcriptSize }));
    host.feedState = undefined;
    host.feed = subscribeFeed('chat', '', { terminals }, {
      client: clientFor(hostID),
      onData(ids) {
        if (!Array.isArray(ids)) return;
        const changed = new Set(ids);
        for (const [pane, target] of host.panes) {
          if (changed.has(target.id)) pane.transcriptChanged();
        }
      },
      onState(state) {
        host.feedState = state;
        queueMicrotask(() => {
          if (hosts.get(hostID) !== host) return;
          for (const pane of host.panes.keys()) pane.onChatFeedState?.(state === 'open');
        });
      },
    });
  });
}

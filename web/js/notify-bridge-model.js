// R2-4: the Mac shell owns the two Agent notification switches per host. At
// boot the page proposes its localStorage pair (`query`); the shell keeps its
// stored pair if it has one and replies with it. Afterwards only a real change
// of the pair goes to the shell, so saving any other setting cannot overwrite
// the shell's value (notify_tests round 2).
//
// The shell handles bridge messages in order: a toggle made while the boot
// query is unanswered reaches it after the query, so the shell already holds
// the toggle and its reply is older than the page. That reply is dropped
// rather than undoing the user's choice (BH-NEXT-09).
// FT79-01 adds the 「需要你时通知」 sub-switch and FT74-02 the 「完成时通知」 one
// as third and fourth values; a shell that does not send them keeps them on.
// Sound preferences travel in the same message. A reply without them is from an
// older shell and leaves the page's sound choices untouched.
export const NOTIFY_SOUND_OPTIONS = Object.freeze([
  ['default', '系统默认'],
  ['glass', 'Glass（玻璃）'],
  ['hero', 'Hero（英雄）'],
  ['ping', 'Ping（叮）'],
  ['pop', 'Pop（弹）'],
  ['submarine', 'Submarine（声呐）'],
  ['none', '静音'],
]);
const SOUND_IDS = new Set(NOTIFY_SOUND_OPTIONS.map(([id]) => id));
export const isNotifySound = (v) => typeof v === 'string' && SOUND_IDS.has(v);
export const isNotifyVolume = (v) => Number.isInteger(v) && v >= 0 && v <= 100;
export const normalizeNotifySound = (v, fallback = 'default') => isNotifySound(v) ? v : fallback;
export const normalizeNotifyVolume = (v) => isNotifyVolume(v) ? v : 100;
const pairOf = (s) => [
  !!s.notifyNeedsYou, !!s.notifyDone, s.notifyAsking !== false, s.notifyReply !== false,
  normalizeNotifySound(s.notifyNeedsYouSound), normalizeNotifyVolume(s.notifyNeedsYouVolume),
  normalizeNotifySound(s.notifyDoneSound, 'none'), normalizeNotifyVolume(s.notifyDoneVolume),
];
const same = (a, b) => !!a && !!b && a.every((v, i) => v === b[i]);

export function createNotifySettingsSync({ query, publish, apply }) {
  let known = null;       // the values the shell holds, as far as the page knows
  let asking = false;
  let toggledWhileAsking = false;
  return {
    start(settings) {
      known = pairOf(settings);
      asking = true;
      toggledWhileAsking = false;
      query(...known);
    },
    changed(settings) {
      const pair = pairOf(settings);
      if (same(pair, known)) return;
      if (asking) toggledWhileAsking = true;
      known = pair;
      publish(...pair);
    },
    reply(needsYou, done, askingSwitch, replySwitch, needsYouSound, needsYouVolume, doneSound, doneVolume) {
      const wasAsking = asking;
      asking = false;
      if (wasAsking && toggledWhileAsking) return;
      const sounds = needsYouSound === undefined && doneSound === undefined
        ? known.slice(4)
        : [normalizeNotifySound(needsYouSound), normalizeNotifyVolume(needsYouVolume),
           normalizeNotifySound(doneSound, 'none'), normalizeNotifyVolume(doneVolume)];
      known = [!!needsYou, !!done, askingSwitch !== false, replySwitch !== false, ...sounds];
      apply(...known);
    },
  };
}

// Focus and visibility changes are reported at once: the shell evaluates
// every snapshot against the last report, so a delayed report suppresses or
// releases notices by a stale set (BH-NEXT-02). Other triggers come in bursts
// and share one report after `delay` ms. `send` receives the lists only when
// they changed since the last report.
export function createVisibleReporter({ lists, send, delay = 100, setTimer = setTimeout, clearTimer = clearTimeout }) {
  let timer = null;
  let lastKey = null;
  const report = () => {
    const { runs, terminals } = lists();
    const key = runs.join('\u0000') + '\u0001' + terminals.join('\u0000');
    if (key === lastKey) return;
    lastKey = key;
    send(runs, terminals);
  };
  return function publish(force = false) {
    if (force) {
      // The shell may have cleared its own copy (a restored window): report
      // even an unchanged set.
      lastKey = null;
      if (timer) clearTimer(timer);
      report();
      // Check once more after the burst: the event that forced this report
      // may still be settling (focus moving between frames).
      timer = setTimer(() => { timer = null; report(); }, delay);
      return;
    }
    if (timer) return;
    timer = setTimer(() => { timer = null; report(); }, delay);
  };
}

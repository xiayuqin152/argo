// The user's timezone (US-07). loomd cuts usage days, the review's 「今天」 and
// the scheduled review in one zone: the one set in Settings, else the zone the
// page reports here. Pure helpers, no DOM, so node tests can load them.

// pageZone is this page's IANA zone (the Mac's when the shell hosts it); ''
// when the runtime cannot tell.
export function pageZone() {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || '';
  } catch {
    return '';
  }
}

// dateIn is d's calendar date in zone as YYYY-MM-DD.
export function dateIn(zone, d = new Date()) {
  const parts = Object.fromEntries(new Intl.DateTimeFormat('en-CA', {
    timeZone: zone || undefined, year: 'numeric', month: '2-digit', day: '2-digit',
  }).formatToParts(d).map((p) => [p.type, p.value]));
  return `${parts.year}-${parts.month}-${parts.day}`;
}

// addDays moves a YYYY-MM-DD date by n calendar days.
export function addDays(date, n) {
  const [y, m, d] = date.split('-').map(Number);
  return new Date(Date.UTC(y, m - 1, d + n)).toISOString().slice(0, 10);
}

// digestRange is the review window for a toolbar choice, as the date-only
// from/to loomd reads in the user's zone: today up to now, the whole of
// yesterday, or the last 7 days including today. The browser's own zone never
// decides where a day starts.
export function digestRange(kind, zone, now = new Date()) {
  const today = dateIn(zone, now);
  if (kind === 'yesterday') {
    const y = addDays(today, -1);
    return { from: y, to: y };
  }
  if (kind === 'week') return { from: addDays(today, -6) };
  return { from: today };
}

// zoneList is every IANA zone the runtime knows, for the Settings picker.
export function zoneList() {
  try {
    return Intl.supportedValuesOf('timeZone');
  } catch {
    return [];
  }
}

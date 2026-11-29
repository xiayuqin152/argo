// Address-bar presentation shared by the dropdown (⌘L). Matching and ordering
// happen in the Mac shell (BrowserAddressSuggest, D47/F6): the page only ever
// receives at most 8 rows for the text it just typed, so it never holds the
// per-host history.
export const MAX_SUGGESTIONS = 8;

export function domainOf(url) {
  try {
    const u = new URL(url);
    return u.host || '';
  } catch {
    return '';
  }
}

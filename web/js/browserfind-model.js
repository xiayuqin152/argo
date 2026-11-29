// State of the browser pane's find bar (⌘F). No DOM here, so node --test locks
// the rules: a new query clears the previous result, a shell answer for an old
// query is ignored, and the bar never shows a number.
//
// WKWebView.find reports only whether a match exists — not a count and not an
// index — so the verdict is exactly 有匹配 or 没有匹配 (D47). When an Argo
// popup covers the page view the shell cannot run the find; it says so instead
// of leaving the bar blank.

export class BrowserFindState {
  constructor() {
    this.open = false;
    this.query = '';
    this.found = false;
    this.unavailable = false;
    this.searched = false;
  }

  show(query = '') {
    this.open = true;
    this.query = String(query || '');
    this.found = false;
    this.unavailable = false;
    this.searched = false;
  }

  close() {
    this.open = false;
    this.found = false;
    this.unavailable = false;
    this.searched = false;
  }

  // A new query starts a new search: the old verdict is never shown next to it.
  setQuery(query) {
    const next = String(query || '');
    if (next === this.query) return false;
    this.query = next;
    this.found = false;
    this.unavailable = false;
    this.searched = false;
    return true;
  }

  // The shell answered. A late answer for a query the user already replaced
  // must not paint the new query's result.
  apply({ query, found, unavailable } = {}) {
    if (!this.open || String(query || '') !== this.query) return false;
    this.searched = true;
    this.found = found === true;
    this.unavailable = unavailable === true;
    return true;
  }

  clearResult() {
    this.found = false;
    this.unavailable = false;
    this.searched = false;
  }

  get hasMatch() { return this.found; }

  // '' while a search is on its way; the honest verdict once it answers.
  status() {
    if (!this.query.trim()) return '';
    if (!this.searched) return '';
    if (this.unavailable) return '网页被浮层遮住';
    return this.found ? '有匹配' : '没有匹配';
  }
}

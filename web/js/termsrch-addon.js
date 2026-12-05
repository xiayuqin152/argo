// Keep xterm's navigation and decoration code; execute its search engine in a
// terminable Worker. All entry points, including closed-bar resume, use this.
import { SearchAddon as XtermSearchAddon } from '../vendor/xterm/addon-search.mjs';
import { asset } from './util.js';
import { SearchWorkerClient, SearchCancelled } from './termsrch-client.js';
import { SearchBufferReader, sourceStamp, sameSource } from './termsrch-reader.js';

const matchKey = (match, row = match.row) => {
  let key = `${row}:${match.col}:${match.size}:`;
  if (match.segments) {
    for (let i = 0; i < match.segments.length; i++) {
      const segment = match.segments[i];
      key += `${segment.row - match.row},${segment.col},${segment.size};`;
    }
  }
  return key + ':' + match.term;
};

export class SearchAddon extends XtermSearchAddon {
  constructor(options = {}) {
    super(options);
    this.client = new SearchWorkerClient(options);
    this.generation = 0;
    this.request = 0;
  }

  activate(term) {
    super.activate(term);
    this._register({ dispose: () => { clearTimeout(this.refreshTimer); this.refreshTimer = null; this.cancelNavigation(); this.releaseReader(); this.client.dispose(); } });
    this._onSearchError = new Set();
    this._register(term.onRender(() => this.refreshVisible()));
  }

  onSearchError(listener) {
    this._onSearchError.add(listener);
    return { dispose: () => this._onSearchError.delete(listener) };
  }

  // The base addon also subscribes to write/resize. Our reader owns the
  // ordered source events and calls sourceChanged after recording the delta.
  _updateMatches() {}

  sourceChanged(event) {
    this.generation++;
    this.cancelNavigation();
    if (event.reason === 'clear') this.client.cancel();
    this.highlightsDirty = true;
    this.refreshVisible();
  }

  canRefresh() {
    const term = this._terminal;
    if (!term || this.client.disposed || !this.highlightsDirty || this.navigationTail || !this.desired?.query || !this.desired?.options?.decorations || globalThis.document?.hidden) return false;
    return !(term.element && term.element.offsetParent === null);
  }

  refreshVisible() {
    if (this.refreshTimer || !this.canRefresh()) return;
    this.refreshTimer = setTimeout(() => {
      this.refreshTimer = null;
      // Visibility and desired query/colors can change during the debounce.
      // A render during an in-flight navigation leaves that work in charge.
      if (!this.canRefresh()) return;
      const { query, options } = this.desired;
      // Like the native addon refresh, search from the selected start again.
      // Keeping the cached term would make findPrevious step to another hit.
      this._state.clearCachedTerm();
      void this.findPrevious(query, { ...options, incremental: true }, { noScroll: true }).catch((error) => {
        if (!(error instanceof SearchCancelled)) {
          this.clearDecorations();
          for (const listener of this._onSearchError) listener(error);
        }
      });
    }, 200);
  }

  clearDecorations(keepTerm) {
    this.generation++;
    this.cancelNavigation();
    this.client.cancel();
    clearTimeout(this.refreshTimer);
    this.refreshTimer = null;
    this.highlightsDirty = true;
    this.releaseReader();
    if (!keepTerm) this.desired = null;
    super.clearDecorations(keepTerm);
  }

  releaseReader() { this.reader?.dispose(); this.reader = null; this.lastRead = null; }

  cancelNavigation() {
    this.request++;
    this.navigationTail = null;
    this.navigationKey = null;
    if (this.client.pending) this.client.cancel();
  }

  findNext(query, options, selectOptions) { return this.enqueue(query, options, selectOptions, 1); }
  findPrevious(query, options, selectOptions) { return this.enqueue(query, options, selectOptions, -1); }

  enqueue(query, options = {}, selectOptions, direction) {
    const term = this._terminal;
    if (!term || this.client.disposed) return Promise.reject(new SearchCancelled());
    if (!query) { this.clearDecorations(); term.clearSelection(); return Promise.resolve(false); }
    // Colors may change while searching; they repaint without changing the
    // navigation sequence. Matching/selection options define that sequence.
    const key = JSON.stringify([query, !!options.regex, !!options.caseSensitive, !!options.wholeWord,
      !!options.incremental, !!options.decorations]);
    if (key !== this.navigationKey) this.cancelNavigation();
    this.navigationKey = key;
    this.desired = { query, options };
    const request = this.request;
    const run = () => {
      if (request !== this.request) throw new SearchCancelled();
      this.reader ||= new SearchBufferReader(term, event => this.sourceChanged(event));
      return this.findAsync(query, options, selectOptions, direction, request);
    };
    // A step reads selection only after its predecessor has selected a result.
    // A rejection propagates through the old queue without retrying the query.
    const job = this.navigationTail ? this.navigationTail.then(run) : run();
    this.navigationTail = job;
    const settled = () => {
      if (this.navigationTail === job) {
        this.navigationTail = null;
        if (this.highlightsDirty) this.refreshVisible();
      }
    };
    job.then(settled, settled);
    return job;
  }

  refreshDecorations(theme) {
    super.refreshDecorations(theme);
    if (this.desired) this.desired.options = { ...this.desired.options, decorations: theme };
    this.highlightTheme = JSON.stringify(theme);
  }

  async findAsync(query, options, selectOptions, direction, request) {
    const term = this._terminal;
    clearTimeout(this.refreshTimer);
    this.refreshTimer = null;
    const generation = this.generation;
    const stamp = sourceStamp(term);
    const reuseInput = this.client.worker && this.sentWorker === this.client.worker;
    if (!this.lastRead || this.lastRead.generation !== generation || !sameSource(term, this.lastRead.stamp)) {
      this.lastRead = { generation, stamp, snapshot: this.reader.read(!reuseInput) };
    } else if (!reuseInput) {
      this.lastRead = { generation, stamp, snapshot: this.reader.read(true) };
    }
    const highlight = !!options.decorations && (this.highlightsDirty || this._state.shouldUpdateHighlighting(query, options));
    let result;
    try {
      const job = this.client.run({ kind: 'addon', addonURL: asset('/vendor/xterm/addon-search.mjs'),
        ...(reuseInput && this.sentGeneration === generation ? {} : this.lastRead.snapshot),
        sourceGeneration: generation, fromGeneration: this.sentGeneration, query,
        options: { regex: !!options.regex, caseSensitive: !!options.caseSensitive, wholeWord: !!options.wholeWord },
        selection: term.getSelectionPosition(), previousQuery: this._state.cachedSearchTerm,
        direction, highlightLimit: this._highlightLimit, highlight });
      this.sentWorker = this.client.worker;
      this.sentGeneration = generation;
      result = await job;
    } catch (error) {
      if (request !== this.request || generation !== this.generation) throw new SearchCancelled();
      this.desired = null;
      clearTimeout(this.refreshTimer);
      this.refreshTimer = null;
      this.cancelNavigation();
      this.client.cancel();
      this.releaseReader();
      throw error;
    }
    if (request !== this.request || generation !== this.generation || !sameSource(term, stamp)) throw new SearchCancelled();
    // Theme changes repaint immediately and do not invalidate text work. A
    // reply adopts the latest colors even if it started before that change.
    options = { ...options, decorations: this.desired.options.decorations };
    this._state.lastSearchOptions = options;
    this._state.cachedSearchTerm = query;
    if (highlight) {
      this._resultTracker.updateResults(result.matches, this._highlightLimit);
      this.updateHighlights(result.matches, options.decorations);
      this.highlightsDirty = false;
    }
    const ok = this._selectResult(result.selected, options.decorations, selectOptions?.noScroll);
    this._fireResults(options);
    if (!options.decorations) { this.client.cancel(); this.releaseReader(); } // closed-bar navigation owns no idle text/Worker
    return ok;
  }

  updateHighlights(matches, theme) {
    const manager = this._decorationManager;
    // Markers follow scrollback trims. Retain complete groups at their current
    // rows; any changed match/geometry/theme gets a new group.
    const serializedTheme = JSON.stringify(theme);
    if (serializedTheme !== this.highlightTheme || this.highlightCols !== this._terminal.cols) {
      manager.clearHighlightDecorations();
      this.highlightTheme = serializedTheme;
      this.highlightCols = this._terminal.cols;
    }
    const groups = new Map();
    for (const item of manager._highlightDecorations) {
      let group = groups.get(item.match);
      if (!group) groups.set(item.match, group = []);
      group.push(item);
    }
    const retained = new Map();
    for (const [match, group] of groups) {
      const first = group[0].decoration;
      if (group.every((item) => !item.decoration.marker.isDisposed && !item.decoration.isDisposed)) {
        retained.set(matchKey(match, first.marker.line), group);
      } else for (const item of group) item.dispose();
    }
    manager._highlightDecorations = [];
    manager._highlightedLines.clear();
    for (const match of matches) {
      const key = matchKey(match);
      let group = retained.get(key);
      if (group) {
        let row = match.row, col = match.col, remaining = match.size, i = 0;
        if (match.segments) {
          remaining = 0;
          i = match.segments.length;
          if (match.segments.some((segment, index) => {
            const decoration = group[index]?.decoration;
            return !decoration || decoration.marker.line !== segment.row || decoration.options.x !== segment.col || decoration.options.width !== segment.size;
          })) remaining = 1;
        } else while (remaining > 0) {
          const decoration = group[i++]?.decoration;
          const width = Math.min(this._terminal.cols - col, remaining);
          if (!decoration || decoration.marker.line !== row || decoration.options.x !== col || decoration.options.width !== width) break;
          remaining -= width; row++; col = 0;
        }
        if (remaining || i !== group.length) {
          for (const item of group) item.dispose();
          retained.delete(key);
          group = null;
        }
      }
      if (group) {
        retained.delete(key);
        for (const item of group) {
          item.match = match;
          manager._highlightDecorations.push(item);
          manager._highlightedLines.add(item.decoration.marker.line);
        }
      } else {
        const decorations = manager._createResultDecorations(match, theme, false) || [];
        for (const decoration of decorations) manager._storeDecoration(decoration, match);
      }
    }
    for (const group of retained.values()) for (const item of group) item.dispose();
  }
}

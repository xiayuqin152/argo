// The public surface of Argo's lazy text view. Language packs are separate
// entrypoints so opening a Go file doesn't load the web or JVM parsers.
export { Compartment, EditorSelection, EditorState, Prec, Transaction } from '@codemirror/state';
export {
  EditorView, Decoration, ViewPlugin, keymap, drawSelection, dropCursor, highlightActiveLine,
  highlightActiveLineGutter, highlightSpecialChars, lineNumbers, rectangularSelection,
} from '@codemirror/view';
export { bracketMatching, foldGutter, foldKeymap, indentOnInput, indentUnit, syntaxHighlighting } from '@codemirror/language';
export { defaultKeymap, history, historyKeymap, indentWithTab, undo, redo } from '@codemirror/commands';
export {
  search, SearchQuery, setSearchQuery, findNext, findPrevious, replaceAll,
  replaceNext, selectNextOccurrence, highlightSelectionMatches,
} from '@codemirror/search';
export { classHighlighter } from '@lezer/highlight';

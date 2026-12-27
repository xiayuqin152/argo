// The public surface of Argo's lazy text view. Language packs are separate
// entrypoints so opening a Go file doesn't load the web or JVM parsers.
export { Compartment, EditorSelection, EditorState, Prec } from '@codemirror/state';
export {
  EditorView, keymap, drawSelection, dropCursor, highlightActiveLine,
  highlightActiveLineGutter, highlightSpecialChars, lineNumbers, rectangularSelection,
} from '@codemirror/view';
export { bracketMatching, foldGutter, foldKeymap, indentOnInput, indentUnit, syntaxHighlighting } from '@codemirror/language';
export { defaultKeymap, history, historyKeymap, indentWithTab } from '@codemirror/commands';
export {
  search, searchKeymap, openSearchPanel, closeSearchPanel, gotoLine, highlightSelectionMatches,
} from '@codemirror/search';
export { classHighlighter } from '@lezer/highlight';

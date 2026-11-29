// FT101-01: WebSearch calls that did not really search. Routed models answer
// some with searchCount 0 and text the model wrote itself;
// loomd reads the count from the CLI's own tool result. No DOM here, so
// node --test can load it.

// webSearchHint is a CLI picker's note for a profile whose latest WebSearch
// calls all ran no search (GET /api/agents/profiles webSearch), or '' when
// there is none or the user turned the hint off. The choice stays enabled.
// `short` drops the count for a menu row's narrow subtitle.
export function webSearchHint(p, on = true, { short = false } = {}) {
  const w = p?.webSearch;
  if (!on || !w?.unavailable || !(w.empty > 0)) return '';
  return short ? '联网搜索不可用' : `联网搜索不可用（最近 ${w.empty} 次都没执行）`;
}

// searchNote is the session view's line for a run whose WebSearch calls ran
// no search (team view webSearch), or ''.
export function searchNote(w) {
  if (!w || !(w.empty > 0)) return '';
  return `这一趟有 ${w.empty} 次搜索没执行（共 ${w.known} 次 WebSearch），返回的是模型自己写的文字`;
}

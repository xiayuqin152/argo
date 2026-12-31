// What the session view offers for a waiting native dialog. Pure module
// (node-testable). The server marks a question only the terminal may answer
// (terminalOnly: a permission dialog, multiSelect, a Codex run that shows
// approvals, several queued dialogs — D69, BG1-21) with the reason /reply
// would give; such a question gets that note instead of option buttons.
// Each option keeps the description the CLI shows under it (FT76-02).
// A request with several questions shows the one its dialog is on (FT76-04).
// A plan approval (FT76-01) keeps its own note and the plan id to read it by.
export function askChoices(ask) {
  if (!ask) return { options: [], note: '', step: '' };
  const step = ask.count > 1 ? `第 ${(ask.index || 0) + 1}/${ask.count} 题` : '';
  // FT76-01: Claude's plan approval; plan is the call id the plan is read by.
  if (ask.kind === 'permission' && ask.plan) return { options: [], note: '计划只在终端里批准；可以先在这里看看计划', plan: ask.plan, step };
  if (ask.terminalOnly) return { options: [], note: ask.terminalOnly, step };
  const notes = Array.isArray(ask.optionNotes) ? ask.optionNotes : [];
  const previews = Array.isArray(ask.optionPreviews) ? ask.optionPreviews : [];
  const options = (Array.isArray(ask.options) ? ask.options : []).map((label, i) => {
    const opt = { label, note: notes[i] || '' };
    if (previews[i]) opt.preview = previews[i];
    return opt;
  });
  // Claude has no free-text row on previews or its final review.
  // Multi-question IDs use #0…#(count-1) for items (first suffix
  // omitted) and #count for review. Option labels are user content.
  const review = ask.count > 1 && ask.questionID?.endsWith('#' + ask.count);
  if (options.length && (ask.preview || review)) return { options, note: '', step, optionsOnly: true };
  return { options, note: '', step };
}

// FT62-02: a permission request (a plan approval included) is approved in the
// terminal, not answered: the block's title and its terminal button say so.
export function askLabels(ask) {
  return ask?.kind === 'permission' ? { title: '等你批准', go: '去终端批准' } : { title: '等你回答', go: '去终端回答' };
}

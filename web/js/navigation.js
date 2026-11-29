// One user navigation can cross hosts, workspaces and panes. Carry its check
// through those steps, sharing the terminal-open and attention generation.
// Returning to equal scope values never revives an older request. Passive
// restoration captures the current generation without starting a new request.
let navigationSeq = 0;
export function navigationIntent() {
  const mine = navigationSeq;
  return () => mine === navigationSeq;
}
export function beginNavigation() {
  navigationSeq++;
  return navigationIntent();
}

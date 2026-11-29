// FT106-02: "no git repository here" in a project that only has plain folders
// (a WorkspaceKit workspace root added before D65) says what to do next: the
// toast offers to pick the repositories to add. The sidebar owns the picker.
import { bus } from './util.js';
import { app } from './state.js';
import { toast } from './ui.js';
import { repoHintFolders } from './contexts.js';

export function noRepoToast(msg) {
  const p = app.projects?.find((x) => x.id === app.ws?.projectId);
  if (!p || !repoHintFolders(p).length) return toast(msg, 'warn');
  return toast(`${msg}：这个项目只加了普通目录`, 'warn', { action: { label: '选择要加入的仓库…', run: () => bus.emit('choose-project-repos', p.id) } });
}

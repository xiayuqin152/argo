// 项目目录只解除登记：确认文案完全来自服务端影响计划，活跃写入者只提供
// 关闭指引，页面不提供强制绕过或隐式迁移。
const quoted = (items) => items.map((x) => `「${x}」`).join('、');

export function projectRootRemovalText(plan) {
  const body = [];
  if (plan.defaultPath !== plan.nextDefaultPath) {
    body.push(plan.nextDefaultPath
      ? `默认目录将从 ${plan.defaultPath} 改为 ${plan.nextDefaultPath}。`
      : `默认目录 ${plan.defaultPath} 将清空；项目及其工作区保留。`);
  }
  const focused = plan.workspaces || [];
  if (focused.length) body.push(`将从 ${focused.length} 个工作区的关注目录中移除：${quoted(focused.map((w) => w.name || w.id))}。`);
  const tasks = plan.tasks || [];
  if (tasks.length) {
    body.push(`有 ${tasks.length} 个任务 worktree 位于选中目录或由其派生：`);
    for (const task of tasks) {
      const effect = task.retained
        ? '它仍由单独登记或其他仓库保留，不会因本次操作解除。'
        : '它不再出现在此目录的项目导航中；跨仓库任务的其他目录保留。';
      body.push(`任务「${task.name}」：${task.path}（${task.context}）；可见于工作区 ${quoted((task.workspaces || []).map((w) => w.name || w.id))}。${effect}`);
    }
  }
  body.push(`原目录上下文 ${plan.context} 不再用于新的项目导航。`);
  const terminals = plan.terminals || [];
  const writers = plan.writers || [];
  const writerNames = writers.length ? writers : terminals.map((term) => term.title || term.id);
  const blocked = writerNames.length > 0;
  if (blocked) {
    body.push(`有 ${writerNames.length} 个活跃写入者，不能解除登记：${quoted(writerNames)}。请先结束对应终端、Agent 或任务，再重新读取影响计划。`);
    for (const term of terminals) body.push(`活跃终端「${term.title || term.id}」：${term.cwdNow || term.cwd || plan.path}。`);
  }
  body.push('只解除后续项目关联。物理目录、文件和 Git 不会删除或修改；历史任务、会话记录、其他项目均不变。');
  return { title: `解除登记「${plan.path}」？`, body, ok: '解除登记', blocked };
}

// Display-only terminal provenance and the two independent lifecycle states.
// The server supplies the exact execution and current task record; never infer
// a creator from the terminal title, cwd, or LOOM_TASK_ID.
import { reportBadge, stateLabel } from './team-model.js';

export function terminalCreatorLabel(creator) {
  if (!creator) return '未记录';
  const execution = typeof creator.execution === 'string' ? creator.execution : '';
  const name = typeof creator.name === 'string' && creator.name ? creator.name : execution;
  if (!name) return '未记录';
  return execution && name !== execution ? `${name}（${execution}）` : name;
}

export function terminalTaskStatus(creator) {
  if (!creator) return '未知';
  if (creator.error) return `未知（${creator.error}）`;
  const process = creator.state ? stateLabel(creator.state) : '未知';
  const report = reportBadge({ outcome: creator.outcome });
  return report ? `${process} · ${report.text}` : process;
}

export function terminalResourceStatus(info) {
  if (!info || typeof info.alive !== 'boolean') return '终端状态未知';
  if (info.alive) return '终端进程仍存活';
  const code = info.exitCode === null || info.exitCode === undefined ? '未知' : String(info.exitCode);
  return `终端已退出（exit ${code}）；输出记录保留`;
}

export function terminalCreatorLines(info) {
  const creator = info?.creator;
  return [
    `创建任务：${terminalCreatorLabel(creator)}`,
    ...(creator ? [`任务状态：${terminalTaskStatus(creator)}`] : []),
    `终端状态：${terminalResourceStatus(info)}`,
  ];
}

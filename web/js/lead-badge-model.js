import { workerCounts } from './agent-members-model.js';
export { workerCounts };

// One run's existing Agent card is the source: members excludes the lead,
// and contains native children plus CLI task cards. Never sum global tasks
// or historical rounds; the server's latest execution represents each family.
export function leadBadge(agent) {
  if (agent?.leader !== true) return null;
  const counts = workerCounts(agent);
  if (!counts) return { count: null, title: '主 Agent（Lead），成员统计待同步' };
  return {
    count: counts.running,
    title: `主 Agent（Lead），主数字仅统计运行中成员，不含启动中、排队或待回复；运行中${counts.running}个，启动中${counts.starting}个，排队${counts.queued}个，待回复${counts.waiting}个`,
  };
}

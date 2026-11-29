// FT18-01: per-Agent and per-workspace notification levels. The empty level
// follows the next one out (Agent → workspace → the two global switches);
// loomd resolves it for every channel, this module only names the choices.
export const LEVELS = [
  ['', '跟随全局'],
  ['all', '做完也通知我'],
  ['needs', '只在需要我时通知'],
];

export const levelLabel = (level) => (LEVELS.find(([v]) => v === level) || LEVELS[0])[1];

// What an Agent without its own level follows.
export const followLabel = (wsLevel) => (wsLevel ? `跟随工作区（${levelLabel(wsLevel)}）` : '跟随全局');

const AGENT_HINT = 'Mac 通知按这一档发出；「等你回答」和「出错」不会被静音。通知外发目标只会因此少发「后台任务完成」，不会多发';
const WS_HINT = '工作区里没有单独设置的 Agent 按这一档；Agent 自己的设置优先';

// Radio rows for contextMenu: a header and the three levels. `own` is the
// Agent's (or workspace's) stored level.
export function levelMenuItems({ own = '', wsLevel = '', scope = 'agent', onPick }) {
  const agent = scope === 'agent';
  return [
    { header: agent ? '这个 Agent 的通知' : '工作区 Agent 的通知', title: agent ? AGENT_HINT : WS_HINT },
    ...LEVELS.map(([value, label]) => ({
      label: agent && value === '' ? followLabel(wsLevel) : label,
      checked: (own || '') === value,
      title: agent ? AGENT_HINT : WS_HINT,
      onClick: () => { if ((own || '') !== value) onPick(value); },
    })),
  ];
}

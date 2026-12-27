// The built-in 使用说明 (FT8-05): plain data, rendered by guide.js and checked
// by web/dev/test/guide.test.mjs. Shortcuts, command names and Mac menu items
// are never written out by hand; a token stands for them so the text cannot
// drift from the command table:
//   {key:id}   the command's shortcut, as the palette shows it on this platform
//   {cmd:id}   the command's title, in 「」
//   {menu:A › B}  a Mac shell menu item (Commands.swift), in 「」
//   `text`     inline code
// Only features that have shipped belong here. UI words follow U160 (「远程」).

export const TOKEN = /\{(key|cmd|menu):([^{}]+)\}|`([^`]+)`/g;

// Text → [{text} | {key} | {cmd} | {menu: [menu, item]} | {code}] in order.
export function tokens(text) {
  const out = [];
  let at = 0;
  for (const m of text.matchAll(TOKEN)) {
    if (m.index > at) out.push({ text: text.slice(at, m.index) });
    if (m[3] !== undefined) out.push({ code: m[3] });
    else if (m[1] === 'menu') out.push({ menu: m[2].split(' › ') });
    else out.push({ [m[1]]: m[2] });
    at = m.index + m[0].length;
  }
  if (at < text.length) out.push({ text: text.slice(at) });
  return out;
}

// How the five words relate; the definitions below carry the same facts for
// screen readers (the figure is aria-hidden).
export const FIGURE = [
  '项目：一个大目录，例如 ~/workspaces/shop',
  ' ├ 仓库：项目里登记的目录，例如 repos/api/main',
  ' └ 工作区：一件事一个，从项目里挑几个仓库来关注',
  '    └ 上下文：你此刻所在的仓库或任务，各有一组终端标签',
  '       任务 = 一个名字，在几个仓库里各开一个 worktree',
];

export const SECTIONS = [
  {
    id: 'concepts', title: '项目、工作区、上下文、任务、仓库',
    figure: FIGURE,
    terms: [
      ['项目', '侧栏第一层：一个顶层目录，加上登记进来的仓库和普通目录。新建项目可选择现有目录、从 Git URL 克隆，或有界扫描父目录后勾选仓库，加入同一项目或分别建项目。已有项目在「项目目录…」里添加目录；发现与克隆不会授予仓库信任。'],
      ['仓库', '项目里登记的 git 检出。仓库已有的 worktree 会跟着它一起出现，同名的归成任务。'],
      ['工作区', '侧栏第二层，一件事一个。同一项目的工作区共用目录，会话、标签和布局各自独立；在「选择工作目录…」里挑这个工作区关注哪些仓库。'],
      ['任务', '{cmd:newTask} 用一个名字，在选中的每个仓库里各建一个同名 worktree，它们合成一个上下文，可以给每个仓库各起一个 Agent。'],
      ['上下文', '你在工作区里当前所在的仓库或任务。每个上下文有自己的一组终端标签，新终端和 Agent 默认就在它的目录里打开，不用 cd。{key:switchContext} 搜名字或分支切换。'],
    ],
  },
  {
    id: 'lifecycle', title: 'Agent 关窗也不停',
    items: [
      '终端和 Agent 跑在项目所在主机的 Argo 里，不在窗口里。关窗口、退出 Argo、网络断开，都只是断开界面；远程上的 Agent 照常运行，再打开时自动重连，接着显示输出。',
      '只有关掉 Agent 所在的终端（{cmd:closeTab} {key:closeTab}，Argo 会先确认）或 Agent 自己退出，它才会结束。对话保存在{cmd:sessionLibrary}（{key:sessionLibrary}）里，可以「恢复」原会话，或「分叉」带着上下文另开一个。',
      '侧栏、标签和{cmd:agentsPanel}（{key:agentsPanel}）显示运行中、等你回答、出错、已完成；{cmd:overview}（{key:overview}）列出所有工作区的 Agent，在里面按 `e` `w` `s` `u` 跳到下一个出错、等你回答、卡住、做完未看的卡片；{cmd:nextAttention}（{key:nextAttention}）按 等你 > 出错 > 卡住 > 做完未看 逐个跳过去，Mac 上 `⌃⌥Space` 在任何应用里都能用，两者走同一个队列。Mac 版在 Agent 等你回答、完成或出错时发系统通知。',
      '从 ＋ 菜单启动的 Agent 默认是「完全自主」权限级别，执行命令前不会逐条问你。交代任务时把不能动的东西写清楚。',
    ],
  },
  {
    id: 'keys', title: '常用快捷键',
    keys: ['switchContext', 'commandPalette', 'newAgent', 'newTerminal', 'splitTerminal', 'closeTab', 'reopenClosedTerminal', 'workspaceFiles', 'quickOpen', 'overview', 'sessionLibrary'],
    items: [
      '{key:switchContext} 找地方：搜仓库、任务或分支，回车切过去。{key:commandPalette} 找命令：所有功能都能按名字搜到；在 {key:switchContext} 里先输入 > 也一样。',
    ],
    // Only outside macOS, where plain Ctrl+<key> belongs to the shell (commands.js).
    otherPlatforms: '焦点在终端里时，普通的 Ctrl+字母留给 shell；上表显示的是在终端里也能用的组合。',
  },
  {
    id: 'doctor', title: '出问题先点「体检」',
    items: [
      'Mac 版：菜单{menu:Argo › 体检…}，选要查的主机。标着「需留意」「错误」的项下面写着建议；「复制报告」可以直接贴给维护 Argo 的人。',
      '也可以在远程的终端里运行 `argo doctor`。',
      '界面卡顿时运行{cmd:perfDiag}；状态栏出现 ⚠ 时点开看是哪项告警。',
    ],
  },
];

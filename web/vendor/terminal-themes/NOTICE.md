# 内置终端配色：来源与许可

`web/js/terminal-theme-data.js` 是 Argo 内置的终端配色目录（设置 › 外观 › 终端配色）。配色值是颜色事实（16 个 ANSI 色、前景、背景、光标、选区），逐套标注来源与许可，许可全文原样放在 `licenses/`。

## 数据怎么来的

- 目录和取值转录自 Orca 的内置主题表：stablyai/orca v1.4.255，`src/shared/terminal-themes/*.ts`，MIT，Copyright (c) 2026 Lovecast Inc.（`licenses/orca.LICENSE`）。Argo 运行时不读取 Orca，只带这份静态数据。
- 逐套上游和许可见下表。许可文本是各上游仓库当前 master 上的 LICENSE 文件原文（2026-11-10 抓取）；Gruvbox 的仓库没有 LICENSE 文件，作者在 `package.json` 里声明 MIT，`licenses/gruvbox.LICENSE` 写明了这一点。
- 交叉核对：用 mbadolato/iTerm2-Color-Schemes（MIT，`licenses/iterm2-color-schemes.LICENSE`；该仓库说明每套配色的版权和许可属于配色作者）的 ghostty 目录，逐项比对 18 项（16 个 ANSI 色 + 背景 + 前景）。「相同数」是与最接近的一套 iTerm2 配色相同的项数；18 表示逐项一致。数值偏低的几套（Everforest、One Light、Tokyo Night Light、GitHub Light、Material、Ayu、Palenight）取的是与 iTerm2 收录不同的上游变体，没有逐值对上游核验。
- 未带入 Orca 的 Homebrew 和 Monokai：iTerm2-Color-Schemes 的 `licenses.yml` 把它们标为 `nonfree`（Homebrew 来自 macOS 自带「终端」，Monokai 受 monokai.pro 许可限制），不可再分发。
- `Tango Dark / Tango Light` 的 ANSI 色就是 xterm.js 默认调色板（Tango），来源是仓库已随附的 `web/vendor/xterm/`（MIT）。
- `Argo 默认`（暗）是 Argo 一直以来的终端配色：Ghostty 默认 ANSI 色（也就是 Tomorrow Night 色系）画在 Argo 窗格底色上；`Argo 默认`（亮）是它的亮色对应版：Tomorrow 的 ANSI 色，`brightBlack` 改为 `#737373` 以便在白底上看清，窗格底色用亮色外观的窗格色。

## 逐套来源

| 配色 | 模式 | 上游 | 许可 | 版权/作者行 | 许可文件 | iTerm2 相同数 |
|-|-|-|-|-|-|-|
| Argo 默认 | 暗 | [Ghostty default palette](https://github.com/ghostty-org/ghostty) | MIT | Copyright (c) 2024 Mitchell Hashimoto, Ghostty contributors | `licenses/ghostty.LICENSE` | 11（Ghostty Default Style Dark） |
| Argo 默认 | 暗 | [Tomorrow Theme (Chris Kempson)](https://github.com/chriskempson/tomorrow-theme) | MIT | Copyright (C) 2011 Chris Kempson | `licenses/tomorrow.LICENSE` | 11（Ghostty Default Style Dark） |
| Ghostty Default Style Dark | 暗 | [Ghostty default palette](https://github.com/ghostty-org/ghostty) | MIT | Copyright (c) 2024 Mitchell Hashimoto, Ghostty contributors | `licenses/ghostty.LICENSE` | 13（Ghostty Default Style Dark） |
| Tango Dark | 暗 | [Tango palette as shipped in xterm.js default ANSI colors](https://github.com/xtermjs/xterm.js) | MIT | see web/vendor/xterm/LICENSE | `../xterm/LICENSE` | 16（Ubuntu） |
| Dracula | 暗 | [Dracula](https://github.com/dracula/iterm) | MIT | Copyright (c) 2013-present Dracula Theme | `licenses/dracula.LICENSE` | 18（Dracula） |
| One Dark | 暗 | [One Dark / One Light (Atom)](https://github.com/atom/atom) | MIT | Copyright (c) 2011-2022 GitHub Inc. | `licenses/atom.LICENSE` | 14（One Half Dark） |
| Nord | 暗 | [Nord](https://github.com/nordtheme/nord) | Apache-2.0 | unmodified Apache-2.0 text from the repository, no copyright line in the file | `licenses/nord.LICENSE` | 17（Nord） |
| Tokyo Night | 暗 | [Tokyo Night (folke/tokyonight.nvim port of enkia/tokyo-night)](https://github.com/folke/tokyonight.nvim) | Apache-2.0 | unmodified Apache-2.0 text from the repository, no copyright line in the file | `licenses/tokyonight.LICENSE` | 18（Solarized Osaka Night） |
| Gruvbox Dark | 暗 | [Gruvbox (morhetz)](https://github.com/morhetz/gruvbox) | MIT | Pavel Pertsev; MIT declared in package.json (the repository has no LICENSE file) | `licenses/gruvbox.LICENSE` | 18（Gruvbox Dark） |
| Catppuccin Mocha | 暗 | [Catppuccin](https://github.com/catppuccin/palette) | MIT | Copyright (c) 2021 Catppuccin | `licenses/catppuccin.LICENSE` | 12（Catppuccin Mocha） |
| Solarized Dark | 暗 | [Solarized (Ethan Schoonover)](https://github.com/altercation/solarized) | MIT | Copyright (c) 2011 Ethan Schoonover | `licenses/solarized.LICENSE` | 17（iTerm2 Solarized Dark） |
| Material Dark | 暗 | [Material Theme (kaicataldo/material.vim)](https://github.com/kaicataldo/material.vim) | MIT | Copyright (c) 2017 Kai Cataldo | `licenses/material.LICENSE` | 13（Material Darker） |
| Ayu Dark | 暗 | [Ayu (vscode-ayu)](https://github.com/ayu-theme/vscode-ayu) | MIT | Copyright (c) 2016 Ike Kurghinyan | `licenses/ayu.LICENSE` | 11（Ayu） |
| Nightfox | 暗 | [Nightfox](https://github.com/EdenEast/nightfox.nvim) | MIT | Copyright (c) 2021 James Simpson | `licenses/nightfox.LICENSE` | 18（Nightfox） |
| Kanagawa | 暗 | [Kanagawa](https://github.com/rebelot/kanagawa.nvim) | MIT | Copyright (c) 2021 Tommaso Laurenzi | `licenses/kanagawa.LICENSE` | 18（Kanagawa Wave） |
| Rosé Pine | 暗 | [Rosé Pine](https://github.com/rose-pine/rose-pine-theme) | MIT | Copyright (c) 2023 Rosé Pine | `licenses/rosepine.LICENSE` | 18（Rose Pine） |
| Everforest Dark | 暗 | [Everforest (sainnhe)](https://github.com/sainnhe/everforest) | MIT | Copyright (c) 2019 sainnhe | `licenses/everforest.LICENSE` | 7（Everforest Dark Med） |
| Palenight | 暗 | [Palenight (palenight-iterm2)](https://github.com/JonathanSpeek/palenight-iterm2) | MIT | Copyright (c) 2017 Jonathan Speek | `licenses/palenight.LICENSE` | 11（Material Ocean） |
| Horizon Dark | 暗 | [Horizon (jolaleye)](https://github.com/jolaleye/horizon-theme-vscode) | MIT | Copyright (c) 2018 Jonathan Olaleye | `licenses/horizon.LICENSE` | 13（Horizon） |
| Night Owl | 暗 | [Night Owl (Sarah Drasner)](https://github.com/sdras/night-owl-vscode-theme) | MIT | Copyright (c) 2018 Sarah Drasner | `licenses/nightowl.LICENSE` | 18（Night Owl） |
| Snazzy | 暗 | [Snazzy (hyper-snazzy)](https://github.com/sindresorhus/hyper-snazzy) | MIT | Copyright (c) Sindre Sorhus | `licenses/snazzy.LICENSE` | 17（Snazzy Soft） |
| Argo 默认 | 亮 | [Tomorrow Theme (Chris Kempson)](https://github.com/chriskempson/tomorrow-theme) | MIT | Copyright (C) 2011 Chris Kempson | `licenses/tomorrow.LICENSE` | 16（Tomorrow） |
| Tango Light | 亮 | [Tango palette as shipped in xterm.js default ANSI colors](https://github.com/xtermjs/xterm.js) | MIT | see web/vendor/xterm/LICENSE | `../xterm/LICENSE` | 8（Builtin Tango Light） |
| Solarized Light | 亮 | [Solarized (Ethan Schoonover)](https://github.com/altercation/solarized) | MIT | Copyright (c) 2011 Ethan Schoonover | `licenses/solarized.LICENSE` | 17（iTerm2 Solarized Light） |
| One Light | 亮 | [One Dark / One Light (Atom)](https://github.com/atom/atom) | MIT | Copyright (c) 2011-2022 GitHub Inc. | `licenses/atom.LICENSE` | 7（One Half Light） |
| Gruvbox Light | 亮 | [Gruvbox (morhetz)](https://github.com/morhetz/gruvbox) | MIT | Pavel Pertsev; MIT declared in package.json (the repository has no LICENSE file) | `licenses/gruvbox.LICENSE` | 18（Gruvbox Light） |
| Everforest Light | 亮 | [Everforest (sainnhe)](https://github.com/sainnhe/everforest) | MIT | Copyright (c) 2019 sainnhe | `licenses/everforest.LICENSE` | 7（Everforest Light Med） |
| Tokyo Night Light | 亮 | [Tokyo Night Light (enkia)](https://github.com/enkia/tokyo-night-vscode-theme) | MIT | Copyright (c) 2018-present Enkia | `licenses/tokyonight-enkia.LICENSE` | 0（Builtin Dark） |
| GitHub Light | 亮 | [GitHub Light (Primer)](https://github.com/primer/github-vscode-theme) | MIT | Copyright (c) 2020 Primer | `licenses/github.LICENSE` | 2（GitHub Light High Contrast） |
| Catppuccin Latte | 亮 | [Catppuccin](https://github.com/catppuccin/palette) | MIT | Copyright (c) 2021 Catppuccin | `licenses/catppuccin.LICENSE` | 8（Catppuccin Latte） |
| Rosé Pine Dawn | 亮 | [Rosé Pine](https://github.com/rose-pine/rose-pine-theme) | MIT | Copyright (c) 2023 Rosé Pine | `licenses/rosepine.LICENSE` | 18（Rose Pine Dawn） |

## 更新

加新配色时：在 `terminal-theme-data.js` 的 `THEME_SOURCES` 登记上游和 SPDX 许可，把上游许可原文放进 `licenses/`，并在上表加一行；`web/dev/test/terminal-themes.test.mjs` 会检查每套配色都登记了来源、`licenses/` 里有对应文件。不要加许可不明或不可再分发的配色。

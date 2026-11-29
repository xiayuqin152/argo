# 找 bug 循环 · 第 191 轮（2026-11-06 08:24 · 审 fix/ws-delete 737a9b38（BG175-01/02/03 返工），未合入 next · 基于 next d69546ac）
只读代码（internal/server/wsdelete.go、internal/checkpoints/deleted.go、web/js/sidebar.js、wsdelete-model.js）。

## 已核对无问题
- 读不懂的备份：Error 非空时 continue，不计入 5 份、不 PurgeData、不删目录；页面列出原因与路径，只能复制路径（D68 只读打开，不默认化）。
- 恢复留下的目录：先 Rename 到 .restored-<name> 再 RemoveAll；listDeleted 跳过点开头目录，restoreDeleted 拒绝点开头的名字；下一次 purge 重试删除。删除/恢复/清理都在 wsDeleteMu 下，不会在恢复进行中被当作 Restored 删掉。
- Restored 判定（WS.Get 成功）只删目录、不 PurgeData：checkpoints RestoreData 已把 refs 移回并删掉 manifest，跳过 PurgeData 不会留下孤儿 ref。WS.Get 出其他错时按未恢复处理，走正常路径，偏安全。
- BG175-03：plan token 含 terminal:<id>，确认后新开的终端会让 token 不符 409；只有处理器内 planDelete 与 WS.Delete 之间的窗口会出现 unplanned，现在保留运行并写进 warnings。

## 条目
- BG191-01 · 低 · internal/server/wsdelete.go:269-281 closeEndedTerminals + :400-407 调用处
  - 问题：先把这个备份 id 下所有已结束的终端逐个 Kill，循环结束后才根据 running>0 决定「备份保留」。
  - 失败场景：工作区 W 删除时有一个终端没关掉（stuck）或删除中新开了一个（unplanned），W 之后又被挤出最新 5 份。下一次删别的工作区触发 purge：W 的已结束 Agent 终端（删除时特意留着给恢复看的输出，BG28-01）被 Kill 掉，然后因为还有运行中的终端，备份留下并提示「先恢复这个工作区关掉它们」。用户照提示恢复 W，运行中的终端还在，已结束 Agent 的输出没了。
  - 修法：先数 running（不 Kill），running>0 直接保留备份并报告；running==0 再 Kill 已结束的终端。补测：备份有一个运行中 + 一个已结束终端，purge 后两个都在。
  - 已确认（读代码：closeTerminal → PTY.Kill 对已结束终端同样移除）· fix/ws-delete · 待派

## 结论
本轮立 1 条（低）。未覆盖：页面「恢复已删除的工作区」在所有备份都读不懂时只显示不可恢复行，没核对文案。

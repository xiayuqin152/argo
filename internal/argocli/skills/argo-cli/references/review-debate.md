# Author/reviewer debate

Use only when the user requests adversarial review. The author edits its existing
worktree during the debate; the reviewer starts in that directory with read-only
permissions. Both participants are real terminal panes in one Argo tab.
Managed Claude/Codex runs and hand-started Claude/Codex sessions in Argo terminals
are supported. Sessions outside Argo cannot participate. Profile names are user
configuration; use `argo-cli worker list`, with no name-to-command assumptions.

```sh
argo-cli review debate start --reviewer PROFILE
argo-cli review debate start --reviewer PROFILE --max-rounds 3 --quiet-rounds 1 \
  --token-budget 20000 --base main --brief-file brief.md
argo-cli review debate status [ID] --json
argo-cli review debate stop [ID] --json
```

Start and stop have **write-own-ws** capability: an Agent can only start for
itself and stop its own debate. Status has **read** capability. Confirming the
brief, changing global defaults, pausing/resuming and adjudicating disputes are
page-only user actions. Never impersonate the human to confirm a brief.

Defaults are maxRounds=3, quietRounds=1, argueSuggestions=false, no token budget;
the user may change global defaults under Settings → Automation, and override
all four values at each start. Rounds and quiet rounds accept 1–10; token budget
accepts 1000–1000000000 or 0/unset for no budget. `--argue-suggestions=false`
overrides a true global default. The base defaults to the worktree's base /
merge-base commit. Explicit `--base REF` must resolve as a Git comparison.

Without `--brief-file`, the author receives a separate brief request through its
normal guarded delivery path after its current turn. The brief should state the
requirement, user-confirmed decisions (quote the user when possible), known
tradeoffs and changed scope. `--brief-file -` reads standard input. The page
displays an editable brief; **no reviewer starts before the user confirms**.
Profiles whose fixed permissions cannot be restricted to read-only are refused.

When receiving `【对抗审阅 第 N 轮 · 来自审阅方】`, answer each blocking finding
using `[F3][接受] 已改：file:line …` (edit first) or `[F3][反驳] evidence …`.
The reviewer uses `[F3][阻塞]`, `[F3][建议]`, `[F3][风险]`, then
`[F3][撤回]` / `[F3][坚持]`. Confirmed decisions can only be raised as risks,
except correctness or safety problems. It concludes with `【审阅结论】无阻塞问题`.
Unmarked prose is retained as unmarked; Argo does not infer acceptance from it.

Only new answers are relayed; the brief goes to the reviewer once. A busy CLI,
dialog, terminal draft or live page composer draft holds delivery. The human
may type in either terminal. Pausing stops relay; ending stops further rounds
and leaves the terminals available. Unresolved disputes produce one native
notification entry; the user accepts/rejects each item in the tab summary, and
both participants receive that ruling once. No extra review starts from it.

The daemon persists participants, brief, options, rounds and dispute states.
Restarting continues the same native turns; a missing participant is marked
interrupted after a grace period. `status` returns the current held reason and
grouped summary. Closing the page does not stop the daemon's review.

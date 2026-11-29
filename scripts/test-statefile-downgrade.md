# Statefile downgrade writeback

Run from any directory (Go, Python 3 and the repository history are required):

```sh
nice -n 19 scripts/test-statefile-downgrade.sh
# Use an existing, read-only source export of a release:
nice -n 19 scripts/test-statefile-downgrade.sh \
  --previous-source /path/to/old1010 --previous-release 1.0.10 --keep
# Or export the previous release directly from Git:
nice -n 19 scripts/test-statefile-downgrade.sh --previous-ref 820407cea
# Verify only workspaces v5 against Argo 1.0.11:
nice -n 19 scripts/test-statefile-downgrade.sh --only workspace
# Verify deferred-message v2 origins against the released v1 storage code:
nice -n 19 scripts/test-statefile-downgrade.sh --only server --previous-ref 3e2e7181b
# Verify notification outbox preservation against the published Argo 1.0.15:
nice -n 19 scripts/test-statefile-downgrade.sh --only notify \
  --previous-ref fe55065f217e --previous-release 1.0.15
# Verify conditional-wake v3 against the published v2 server stores:
nice -n 19 scripts/test-statefile-downgrade.sh --only server \
  --previous-ref fe55065f217e --previous-release 1.0.15
# Verify task-model retention and writable roles against the same release:
nice -n 19 scripts/test-statefile-downgrade.sh --only providers \
  --previous-ref fe55065f217e --previous-release 1.0.15
```

The default previous release is Argo 1.0.11 (`820407cea`). Update this ref
and the release table when the next release becomes the downgrade target.
The drivers assert what that release actually supports instead of assuming
1.0.10: the script passes the release's workspaces/quick-commands `Current`,
whether it restores the channel `*-v2` entry kinds, and whether its
manifest/tab structs carry Budget/`grantedRuns` (`ARGO_DOWNGRADE_PREV_*`).
Those reviewed values are the release table in the script. `--previous-ref`
resolves to a release only for the refs in that table; any other ref needs
`--previous-release`, and `--previous-source` always needs it. `--previous-source` uses the directory without changing
any source file. `--only` accepts `channel`, `workspace`, `quickcommands`,
`store`, `browser`, `notify` or `server` and builds/runs just that package. The `server`
check compares v2 origins with Argo 1.0.14's v1 stores (`3e2e7181b`), or
conditional-wake v3 with Argo 1.0.15's v2 stores (`fe55065f217e`). The latter
also reads and writes unchanged v2 approvals and constrained queues, retaining
their native identities and ordinary queue edits. Other release targets skip
that check. `--keep` prints the
scratch directory for inspection; otherwise the script removes its scratch
files on exit. Failures propagate as a nonzero exit status, including build
failures and test binary invocations. This makes the command suitable for a
CI step.

The script builds the selected native test binaries from the current and previous
source trees. The overlaid drivers in
`internal/statefile/testdata/downgrade/` call each release's real storage
implementation; production code is neither replaced nor mocked. Execution
uses private HOME/XDG directories and fixture paths. It starts no daemon,
opens no forwarding listeners and contacts no Mac or live user service.

The checks run current writer → previous reader/writer → current reader:

- `terminal-wakes.json` and `agent-approvals.json` (`--only server`): the
  current server first boots against future documents (each store alone
  and both together). It reports the statefile warning, refuses writes and
  automatic delivery, and preserves both files byte for byte. This startup
  check uses a private in-process server/PTY fixture, not a user daemon.
  The writeback phase then checks the released storage code: the
  current writer saves v3 exit/text conditions with their progress and native
  origins, plus v2 approvals with an explained legacy feedback disposition.
  Argo 1.0.14's real v1 stores refuse delivery, writes and approval decisions
  against these newer documents. Argo 1.0.15's v2 wake store refuses the v3
  document, while its v2 approval and constrained-queue stores remain readable
  and writable. All guarded files stay byte-for-byte intact; an ordinary queue
  edit survives. Each phase uses the same explicit private fixture state path
  across its separate TestMain environment. The current reader verifies the
  original conditions, identities, progress, order and audit reason, then
  writes again.
- `channels.json`: the new writer saves a bare list with host/target,
  localPort and label cases. A previous release that predates the `*-v2`
  entry kinds (1.0.10) restores the two legacy channels and retains all nine
  newer entries verbatim via BG54-02; 1.0.11 restores all eleven. Either way
  it closes one legacy entry and saves a new one. The current reader verifies
  every saved Spec and creation time and checks that nothing was quarantined.
  All six base channel kinds with labels are covered; plain channels retain
  their old kinds.
- `workspaces.json`: the current writer creates notes, a complete titled
  link, consultation questions/evidence/answers, scan roots, adopted
  external-worktree records, a named Project group and a Workspace pin at v5.
  Both previous releases write an older version (v3 in 1.0.10, v4 in 1.0.11):
  the binary displays the workspace, tries `SetNotify`, receives
  `ReadOnlyError` naming its own `Current` and leaves the file byte-for-byte
  intact. The current reader verifies the details, external selections, group
  membership, pin order and original bytes, then successfully writes again.
- `quick-commands.json`: the current writer saves global and project recipes
  at v3. 1.0.11 writes v3 natively: it deletes the global recipe and saves
  the document; the current reader verifies the delete, every project item
  and successfully saves another recipe. 1.0.10 displays the recipes
  read-only, and its delete attempt returns `ReadOnlyError` without changing
  any bytes; the current reader verifies the unchanged items.
- `sessions/<run>/manifest.json`: the current writer saves a budget at v1,
  including time/token/cost thresholds and notification history. Both
  previous releases write manifest v1: the old writer successfully renames
  the run, changes its notification setting and saves its runtime exit state
  and end note. The current reader verifies all other manifest fields, the
  exit state/end note and another rename. 1.0.10 has no Budget field and
  drops it; 1.0.11 carries Budget and keeps it. Budget is only a reminder;
  dropping it stops reminders until the user sets it again.
- `browser/tabs.json`: the current writer saves a user-owned page with an
  explicit Agent grant and a persisted current-page selection at v1. Both
  previous releases write tabs v1 and the old writer successfully edits its
  title. 1.0.10 has no `grantedRuns` field, so the current reader verifies
  that only the grant was dropped and that the Agent is denied access to the
  foreign page despite its persisted selection. 1.0.11 carries the grant,
  so the current reader verifies it survived and still allows the granted
  run. A package regression also verifies that a new explicit user
  reference restores access. Losing a grant revokes access; it does not
  expand permissions. The current writer also creates `browser/audit.json`
  (`browser-audit` v1); after the previous release writes tabs, the current
  reader verifies this independent audit file stayed byte-for-byte intact
  and its retained event remains readable.
- `browser/downloads.json`: this is a new kind no previous release knows.
  The current writer saves one failed Agent download record at v1 next to the
  tab catalog. Both previous releases read and write their tabs without
  changing that file by a single byte, and the current reader still lists the
  record with its tab and run attribution and can write the kind again. (The
  fixture uses a failed record: each release binary runs with its own private
  state root, so a completed record would legitimately lose its file and be
  dropped by startup reconciliation.)
- `notify-outbox.json`: this is a new kind no previous release knows
  (`--only notify`). The current writer decides one event for two targets:
  a reachable one produces a sent record, an unreachable one a pending
  record with its attempt and error. The previous release's real notify
  storage opens the same `notify.json`, renames both targets and saves its
  own version without changing `notify-outbox.json` by a single byte. The
  current reader verifies both records (including the host-namespaced
  eventID, persisted consecutive-failure warning and irreversible sending
  identity, and that no target address or secret is stored). The same
  installation credential stays outside the snapshot. It updates the
  reachable target to a fresh endpoint, and delivers another event, writing
  the kind again.

Ordinary package tests cover legacy channel kinds (including development
records that already used the new fields), storage-kind validation, unknown
future kinds, the v3→v5 and v4→v5 workspace backups and read-only enforcement. Manifest
tests also exercise typed/raw writes protected as v2, successful old-writer
edits of unchanged historical v1 records, lazy upgrade backups on actual writes,
and refusal of malformed or newer-version inputs. The store writeback drivers
also verify that the previous release cannot replace a v2 LD prompt snapshot;
the current reader keeps its private text and can edit the run again.

## Field inventory guard

模型档位的定向演练：`scripts/test-statefile-downgrade.sh --only providers --previous-ref 3e2e7181b`。当前版写 task-meta v2（含 model）、独立 model-tiers v1 与原 roles v1；真实旧版能读任务但拒绝写 v2，仍能保存角色，完整保留新档位文件；当前版再验证原字节、模型与档位并写回。所有 HOME/XDG 均隔离。

```sh
go test ./cmd/loomd -run '^TestStatefile(FieldChangePolicy|FieldsGolden)$'
```

`internal/statefile/testdata/fields.json` records the reviewed `Current`,
persisted type and recursive JSON field paths of every registered kind,
including caches. The test walks the actual Go declarations, following
local imports, embedded structs, pointers, arrays and map values; empty or
optional fields are included. `json:"-"` and private named fields are
excluded. `.*` denotes an open map, RawMessage or `any` value, whose keys
are data rather than declared fields. `config.json` is such an open map;
its existing read/modify/write path retains unknown keys. Custom marshalers
that retain unknown keys still have their declared fields inventoried.

A golden's `current` is the last released version of the kind. While the
source carries an unreleased bump, released binaries open the file read-only,
so fields may be added to that version without further action; rebaseline the
golden to the new `Current` and its fields when the release ships (1.0.11
rebaselined workspaces v4, quick-commands v3, agent-approvals, session-trash
and skills-history/-review v1; 1.0.13 rebaselined workspaces v5; 1.0.14
rebaselined terminal-wakes v1; 1.0.15 rebaselined agent-approvals and
terminal-wakes v2, agent-session-queue, browser-audit, browser-downloads and
review-debates v1, plus reviewed discard-safe fields in task-meta and
worktree-setup v1).

For a newly declared JSON field, keep the reviewed baseline and do one of:

1. Raise that kind's `Current` and supply the migration from its previous
   supported version. Older binaries then open the document read-only.
2. Set `Passthrough` and implement preservation of unknown members in the
   owner's read/write path.
3. Add a comment at the field explaining why an old writer may safely drop
   it, scoped to each affected kind:

   ```go
   // statefile:discard-safe example-kind: rebuilt from the authoritative record on every read
   DisplayHint string `json:"displayHint,omitempty"`
   ```

Reviewed safe-discard exceptions are explicitly recorded in the golden's
`discardSafe` map, keyed by field path and holding the source comment's
reason. The test requires that exact nonempty reason to remain in the source
even after the field becomes part of the baseline. Budget has 13 such paths;
browser grants have one.

An empty reason or a comment for a different kind fails. An added kind also
requires an inventory entry. Refresh the reviewed golden baseline as part
of a release's compatibility review; editing its fields at the same version
does not make an unsafe downgrade safe. Changes within the same unreleased
version can share its version bump because the previous released reader
already rejects that version.

`channels.json` keeps `Current: 0` and the bare-list shape. Its field
inventory must be reviewed together with its per-entry kinds: any new
entry semantics need a kind the older binary does not recognize, plus a
new round-trip case in the writeback drivers. The current revision uses
`to-mac-v2` for Target/LocalPort and `<base-kind>-v2` for Label; these names
exist only on disk, and loading converts them to the usual live/API kinds.

### 绑定原会话的自动队列

`--only server --previous-ref 3e2e7181b` 还验证 `sessions/*/queue-session.json`：当前版把审批回传和对抗审阅消息的身份约束与正文存入这个注册的 `agent-session-queue` kind（v1，尚未发布）。它与普通消息共用一个 runQueue 和投递引擎。`queue.json` / `queue-later.json` 的旧格式无法强制新身份字段，不能存放这类正文。

演练用真实 1.0.14 存储代码读写普通队列，确认它只能看到普通消息、能保存用户的新消息，且完全保留 `queue-session.json` 的字节；当前版重开后恢复原身份和混合顺序。审批和 wakes 的 v2 文件仍按原演练验证只读保留，发布版本的字段 golden 保持 current=1。

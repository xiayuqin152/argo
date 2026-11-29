# Token usage and cost

Read how many tokens (and, when a price table is configured, how much money) the
local CLIs used, so you can answer "how much did this week cost" or "which
project is the most expensive" without asking the user to open the page.

```sh
argo-cli api GET "/api/usage/summary?days=7"
argo-cli api GET "/api/usage/summary?days=1&refresh=1"
```

It is a read: the numbers come from the transcripts of the CLIs on this host
(Claude Code, Codex, ...) that Argo has already indexed. It is not limited to
your workspace and it never changes anything.

- `days` is 1–31 (default 7); anything else returns HTTP 400.
- `refresh=1` asks for one more incremental scan of Argo's own cache. The answer
  does not wait for it; if `scanning` is true, read again a moment later.
- Do not pass `tz`. The page uses it to tell Argo the user's time zone, which
  Argo then remembers for every day boundary; `argo-cli` rejects it (HTTP 400)
  so that a usage read cannot move the user's days. Days are cut in the user's
  current zone, named in `timezone`.

The JSON has, for the last `days` local days:

| field | meaning |
| --- | --- |
| `totals`, `today` | `input`, `output`, `cacheRead`, `cacheWrite`, `requests`, `total` and `cost` |
| `daily` | one row per day, oldest first |
| `byCli`, `byModel`, `byWorkspace` | rows with a `name` and the same counters, largest `total` first |
| `byAgent` | one row per Argo run (`kind: agent`, with `run`, `workspace`, `cli`) or per directory of sessions Argo did not start (`kind: external`) |
| `byOther` | usage outside every project, by top-level directory |
| `pricing` | `configured`, `currency`, `unpricedModels`; without a price table no row has `cost` |
| `coverage`, `warnings` | which native directories were read, which wrapper CLIs could not be located |

`cost` is present only when at least one model of the row has a price;
`costPartial: true` means the row also holds unpriced usage, so the amount is a
lower bound. Report such an amount as "at least". `scanning: true` means the
numbers are the last published ones (all zero before the first scan finishes),
not an error.

A run's own token budget is set with `PUT /api/agents/{run}/budget` (your own run
only; see the workspaces reference).

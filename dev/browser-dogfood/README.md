# Browser Agent dogfood (opt-in)

This is a developer tool, excluded from the default test suite and Mac resources.
It bundles the pinned real React libraries into a private temporary directory;
no dependencies or bundles belong in the repository.

```sh
export LOOM_DOGFOOD_DEPS=/tmp/loom-dogfood-deps
mkdir -p "$LOOM_DOGFOOD_DEPS"
cp dev/browser-dogfood/{package.json,package-lock.json} "$LOOM_DOGFOOD_DEPS/"
npm ci --prefix "$LOOM_DOGFOOD_DEPS" --no-audit --no-fund
bash web/dev/run-browser-dogfood.sh --output /tmp/dogfood-before --phase before --loomd /private/bin/argo
bash web/dev/run-browser-dogfood.sh --output /tmp/dogfood-after --phase after --loomd /private/bin/argo
```

Use the configured npm registry. The dependency path must be outside this repo.
The launcher always uses `web/dev/sandbox.sh` (private PID/network/mount namespaces).
It creates isolated HOME and all XDG directories, random loopback ports, a real
Argo, a fake native host and real Chromium. It never starts a model. It cleans
its private HTTP server, Chromium and argo on exit. `--loomd` is copied to a
private file literally named `argo`; omitting it builds the current source.

The application uses Arco, Semi and Ant controls without changing their ARIA
markup. The first eight tasks run for every library; Ant also runs Quill,
dnd-kit, upload and real window.open/postMessage authorization. Application
result text verifies selected values and saved state. Message tasks require the
CLI action result to contain the transient notification. Uploading through the
drop area uses the supported file-picker path; OS drag-in from Finder still
requires a Mac.

`tasks.mjs` acts as the Agent: it discovers refs from CLI output and performs
all actions through `argo browser`. It does not evaluate page code or inspect
screenshots. The fake native host uses `browser-frames.mjs`, isolated worlds,
trusted CDP input and the native automation's settle interval. `--phase after`
uses bounded scroll search where the baseline needed repeated CLI calls.
`--lib arco|semi|ant`, `--task N` select focused tasks. `--inspect-select` is a
separate diagnostic that opens the real portal and records a semantic snapshot.
`--trace-events` records pointer/mouse enter/leave, focus/blur, keys, scroll and
DOM replacement/ARIA changes in `events.jsonl`, correlated with command and
actionability stages. This opt-in diagnostic runs in its own content world;
task decisions never read it. Component triggers use the library Button itself
so parent Tooltip/Dropdown components retain their React DOM ref.
Popup self-close is confirmed by the opener's `Target.targetDestroyed` event.
If the page WebSocket closes first during a click, the fake host waits up to
one second for that separate signal; a disconnect alone remains a failure.

For a frozen baseline, pass `--agent-source <bundle.js>` (the concatenated
Playwright, loom-agent and loom-demo scripts with Chromium configuration) and
the baseline `--loomd`. `source.json` binds the scripts, application, lockfile
and binary by SHA-256. The before phase does not call the new notice collector.
Use the same application and lockfile for both measurements.

Each run writes `versions.json`, raw `commands.jsonl` (argv, status, stdout,
stderr, exact output bytes), per-scenario `results.json`, and task-level
`summary.json`/`summary.md`. Failed task assertions are recorded separately
from nonzero CLI exits. Gaps are measurements, so the run continues through
all tasks; startup/host errors exit nonzero. A nonempty output directory is rejected; use a new directory for
each measurement. Screenshots are evidence, never an input to Agent decisions.

The default regression fixtures are small HTML/ARIA patterns in
`../../web/dev/browser-aria-scenarios.mjs`. They run under node:test and BrowserJS without
these npm libraries or an external registry.

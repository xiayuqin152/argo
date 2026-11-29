#!/usr/bin/env node
// Seed a throwaway HOME for the Loom mock with the user's real layout (docs/api.md v1.2):
//   <home>/workspaces/demo/            container workspace
//     AGENTS.md memory/
//     repos/svc-api/main               git (master), dirty README
//     repos/svc-api/worktrees/feat-billing   git worktree, branch feat-billing
//     repos/svc-web/main               git (main)
//     repos/svc-web/worktrees/feat-billing   git worktree
//     repos/tools                      plain git checkout (kind "repo")
//   <home>/secret/                     outside every root; svc-web has a symlink to it
//   node web/dev/seed.mjs /tmp/loom-home-XXXX
import fs from 'node:fs';
import path from 'node:path';
import { execFileSync } from 'node:child_process';
import { safePath } from './safe-path.mjs';

export function seed(home) {
  const w = (p, s) => { fs.mkdirSync(path.dirname(p), { recursive: true }); fs.writeFileSync(p, s); };
  const env = { PATH: safePath(), HOME: home, GIT_AUTHOR_NAME: 'loom', GIT_AUTHOR_EMAIL: 'loom@example.com', GIT_COMMITTER_NAME: 'loom', GIT_COMMITTER_EMAIL: 'loom@example.com', GIT_CONFIG_NOSYSTEM: '1' };
  const git = (cwd, ...a) => execFileSync('git', a, { cwd, stdio: 'pipe', env });
  const container = path.join(home, 'workspaces', 'demo');
  w(path.join(container, 'AGENTS.md'), '# demo workspace\n\nRepos live under repos/.\n');
  w(path.join(container, 'memory', 'notes.md'), '- billing v2 in progress\n');

  const api = path.join(container, 'repos', 'svc-api', 'main');
  w(path.join(api, 'go.mod'), 'module example.com/svc-api\n\ngo 1.22\n');
  w(path.join(api, 'cmd', 'server', 'main.go'), `package main

import (
\t"fmt"
\t"net/http"
)

// handleHealth reports liveness for the load balancer.
func handleHealth(w http.ResponseWriter, r *http.Request) {
\tfmt.Fprintln(w, "ok")
}

func main() {
\thttp.HandleFunc("/health", handleHealth)
\tfmt.Println("listening on :8080")
\t_ = http.ListenAndServe(":8080", nil)
}
`);
  w(path.join(api, 'internal', 'billing', 'invoice.go'), `package billing

// Invoice is one customer bill.
type Invoice struct {
\tID     string
\tAmount int64 // cents
}

// Total sums invoice amounts.
func Total(items []Invoice) int64 {
\tvar sum int64
\tfor _, it := range items {
\t\tsum += it.Amount
\t}
\treturn sum
}
`);
  w(path.join(api, 'README.md'), '# svc-api\n\nBilling API. See `internal/billing/invoice.go`.\n');
  w(path.join(api, '.gitignore'), 'bin/\n*.log\n');
  git(api, 'init', '-q', '-b', 'master');
  git(api, 'add', '.');
  git(api, 'commit', '-q', '-m', 'init');
  const apiWt = path.join(container, 'repos', 'svc-api', 'worktrees', 'feat-billing');
  fs.mkdirSync(path.dirname(apiWt), { recursive: true });
  git(api, 'worktree', 'add', '-q', '-b', 'feat-billing', apiWt);
  fs.appendFileSync(path.join(api, 'README.md'), '\nWork in progress.\n'); // dirty

  const web = path.join(container, 'repos', 'svc-web', 'main');
  w(path.join(web, 'package.json'), '{\n  "name": "svc-web",\n  "version": "1.0.0"\n}\n');
  w(path.join(web, 'src', 'app.js'), `// svc-web entry
import { formatPrice } from './price.js';

export function render(total) {
  return \`<p>Total: \${formatPrice(total)}</p>\`;
}
`);
  w(path.join(web, 'src', 'price.js'), `// formatPrice turns cents into a display string.
export function formatPrice(cents) {
  return (cents / 100).toFixed(2) + ' USD';
}
`);
  w(path.join(web, '.gitignore'), 'node_modules/\ndist/\n');
  git(web, 'init', '-q', '-b', 'main');
  git(web, 'add', '.');
  git(web, 'commit', '-q', '-m', 'init');
  const webWt = path.join(container, 'repos', 'svc-web', 'worktrees', 'feat-billing');
  fs.mkdirSync(path.dirname(webWt), { recursive: true });
  git(web, 'worktree', 'add', '-q', '-b', 'feat-billing', webWt);
  w(path.join(web, 'node_modules', 'left-pad', 'index.js'), 'module.exports = 1;\n');

  const tools = path.join(container, 'repos', 'tools');
  w(path.join(tools, 'deploy.sh'), '#!/bin/sh\necho deploy\n');
  git(tools, 'init', '-q', '-b', 'dev');
  git(tools, 'add', '.');
  git(tools, 'commit', '-q', '-m', 'init');

  const outside = path.join(home, 'secret');
  w(path.join(outside, 'token.txt'), 'outside the workspace\n');
  fs.symlinkSync(outside, path.join(web, 'escape-link'));
  fs.mkdirSync(path.join(home, 'notes'), { recursive: true });
  const real = (p) => fs.realpathSync(p);
  return { container: real(container), api: real(api), apiWt: real(apiWt), web: real(web), webWt: real(webWt), tools: real(tools), outside: real(outside), notes: real(path.join(home, 'notes')) };
}

if (import.meta.url === `file://${process.argv[1]}`) {
  const home = process.argv[2];
  if (!home) { console.error('usage: seed.mjs <home>'); process.exit(2); }
  console.log(JSON.stringify(seed(home)));
}

'use strict';

// FT133-01 / BG194: a report's line numbers were read at some commit — the
// reviewed branch head or the commit it reports, not the integration base it
// says it is based on. A path link into a checkout whose copy of the file
// differs from that version gets a mark, and that version can be opened read
// only (git show <commit>:<path>). Git runs here, in the extension host on
// the development machine, asynchronously; the synchronous preview render
// only reads the results.

const fs = require('fs');
const path = require('path');
const { execFile } = require('child_process');

const SHA = '(?<![0-9A-Za-z])([0-9a-f]{7,40})(?![0-9A-Za-z])';
// weak: all digits (a date such as 20261106) or no digit (a word such as
// deadbeef); such an id counts only if Git knows it (BG194-02).
const version = (sha, label) => ({ sha, label, ...(/[0-9]/.test(sha) && /[a-f]/.test(sha) ? {} : { weak: true }) });

// reportVersions reads the line-number version from the first 20 lines:
// 「行号基于 <sha>」 alone when present; otherwise 「分支头 <sha>」, the
// <branch> <sha> pairs after 审 (up to 基于/基线), then 「提交 <sha>」, in that
// order. 基于 / 基线 name the integration base and are not read (BG194-01).
function reportVersions(text) {
  const head = String(text || '').split('\n', 20);
  const all = head.join('\n');
  const explicit = new RegExp(`行号基于[\\s：:\`'"]*${SHA}`).exec(all);
  if (explicit) return [version(explicit[1], '行号基于')];
  const out = [];
  const add = (sha, label) => { if (!out.some((v) => v.sha === sha)) out.push(version(sha, label)); };
  for (const m of all.matchAll(new RegExp(`分支头[\\s：:\`'"]*${SHA}`, 'g'))) add(m[1], '分支头');
  for (const line of head) {
    const at = line.indexOf('审');
    if (at < 0) continue;
    const reviewed = line.slice(at + 1).split(/基于|基线/)[0];
    for (const m of reviewed.matchAll(new RegExp(`\`?([\\w.-]+\\/[\\w./-]+)\`?\\s+\`?${SHA}`, 'g'))) add(m[2], m[1]);
  }
  for (const m of all.matchAll(new RegExp(`提交[\\s：:\`'"]*${SHA}`, 'g'))) add(m[1], '提交');
  return out;
}

// isGit: a .git directory with a HEAD, or a worktree's "gitdir:" file (an
// empty /tmp/.git left by some tool is neither).
function isGit(p) {
  try {
    const st = fs.statSync(p);
    return st.isDirectory() ? fs.existsSync(path.join(p, 'HEAD')) : fs.readFileSync(p, 'utf8').startsWith('gitdir:');
  } catch { return false; }
}

async function isGitAsync(p) {
  try {
    const st = await fs.promises.stat(p);
    if (st.isDirectory()) {
      await fs.promises.access(path.join(p, 'HEAD'), fs.constants.F_OK);
      return true;
    }
    return (await fs.promises.readFile(p, 'utf8')).startsWith('gitdir:');
  } catch { return false; }
}

// repoOf is the Git checkout holding abs and abs relative to it, both with
// symlinks resolved; null outside any checkout.
function repoOf(abs, cache) {
  let real;
  try { real = fs.realpathSync(abs); } catch {
    try { real = path.join(fs.realpathSync(path.dirname(abs)), path.basename(abs)); } catch { return null; } // deleted since
  }
  const visited = cache ? [] : null;
  let found = null;
  for (let dir = path.dirname(real); ; dir = path.dirname(dir)) {
    if (cache && cache.has(dir)) {
      found = cache.get(dir);
      break;
    }
    if (visited) visited.push(dir);
    if (isGit(path.join(dir, '.git'))) {
      found = dir;
      break;
    }
    if (dir === path.dirname(dir)) break;
  }
  if (visited) for (const d of visited) cache.set(d, found);
  return found ? { root: found, rel: path.relative(found, real).split(path.sep).join('/') } : null;
}

async function repoOfAsync(abs, cache, gitChecks) {
  let real;
  try { real = await fs.promises.realpath(abs); } catch {
    try { real = path.join(await fs.promises.realpath(path.dirname(abs)), path.basename(abs)); } catch { return null; } // deleted since
  }
  const visited = cache ? [] : null;
  let found = null;
  for (let dir = path.dirname(real); ; dir = path.dirname(dir)) {
    if (cache && cache.has(dir)) {
      found = cache.get(dir);
      break;
    }
    if (visited) visited.push(dir);
    const gitPath = path.join(dir, '.git');
    let check = gitChecks && gitChecks.get(gitPath);
    if (!check) {
      check = isGitAsync(gitPath);
      if (gitChecks) gitChecks.set(gitPath, check);
    }
    if (await check) {
      found = dir;
      break;
    }
    if (dir === path.dirname(dir)) break;
  }
  if (visited) for (const d of visited) cache.set(d, found);
  return found ? { root: found, rel: path.relative(found, real).split(path.sep).join('/') } : null;
}

const LOG_CONCURRENCY = 6;
const BATCH_LOG_LIMIT = 500;

function git(root, args, input) {
  return new Promise((resolve, reject) => {
    const child = execFile('git', ['--no-optional-locks', '-C', root, ...args], { encoding: 'utf8', timeout: 5000, maxBuffer: 32 << 20, windowsHide: true },
      (err, stdout) => (err ? reject(err) : resolve(stdout)));
    if (input !== undefined) child.stdin.end(input);
  });
}

// checkFiles compares each file with the report's version, one batch per
// checkout. base is {versions: reportVersions(...), before: report mtime}:
// the named versions this checkout has, else (none named, or only weak ids
// Git does not know) the newest commit before the report time that touched
// the file, marked inferred. abs → {root, rel, head, versions: [{commit,
// label, inferred?}], same, missing?, gone?, unknown?}: same is true when
// the file matches one of the versions; missing is the named id the checkout
// lacks; gone, the file is no longer there; unknown, it could not be read.
async function checkFiles(base, files, run = git) {
  const dirCache = new Map();
  const gitChecks = new Map();
  const resolved = await Promise.all(files.map(async (abs) => ({ abs, repo: await repoOfAsync(abs, dirCache, gitChecks) })));
  const byRoot = new Map();
  for (const { abs, repo: r } of resolved) {
    if (!r) continue;
    if (!byRoot.has(r.root)) byRoot.set(r.root, []);
    byRoot.get(r.root).push({ abs, rel: r.rel });
  }
  const out = new Map();
  await Promise.all([...byRoot].map(async ([root, list]) => {
    const head = (await run(root, ['rev-parse', '--verify', 'HEAD']).catch(() => '')).trim();
    const named = [];
    let missing = '';
    for (const v of base.versions || []) {
      const commit = (await run(root, ['rev-parse', '--verify', '--quiet', v.sha + '^{commit}']).catch(() => '')).trim();
      if (commit) named.push({ commit, label: v.label });
      else if (!v.weak && !missing) missing = v.sha;
    }
    // Per file: the versions to compare with.
    const versionsOf = new Map();
    for (const f of list) versionsOf.set(f, named);
    if (!named.length && !missing && base.before) {
      const before = new Date(base.before).toISOString();
      const byRel = new Map();
      for (const f of list) {
        let group = byRel.get(f.rel);
        if (!group) { group = []; byRel.set(f.rel, group); }
        group.push(f);
      }
      const unresolved = new Set(byRel.keys());
      let needFallback = false;
      if (unresolved.size > 1) {
        const batchOut = await run(root, [
          'log', '--exclude=refs/argo/*', '--all', `--before=${before}`,
          '--format=%x1e%H', '--cc', '--name-only', '-z', '-n', String(BATCH_LOG_LIMIT),
        ]).catch(() => null);
        if (batchOut === null) {
          needFallback = true;
        } else {
          let commitCount = 0;
          const records = batchOut.split('\x1e');
          for (let r = 0; r < records.length && unresolved.size > 0; r++) {
            const rec = records[r];
            if (!rec) continue;
            commitCount++;
            const parts = rec.split('\x00');
            const commit = parts[0].trim();
            if (!commit) continue;
            for (let p = 1; p < parts.length && unresolved.size > 0; p++) {
              const raw = parts[p];
              if (!raw) continue;
              const rel = p === 1 && raw.startsWith('\n') ? raw.slice(1) : raw;
              if (!unresolved.has(rel)) continue;
              unresolved.delete(rel);
              const versions = [{ commit, label: '推断', inferred: true }];
              for (const f of byRel.get(rel)) versionsOf.set(f, versions);
            }
          }
          if (unresolved.size > 0 && commitCount >= BATCH_LOG_LIMIT) needFallback = true;
        }
      } else if (unresolved.size === 1) {
        needFallback = true;
      }
      if (needFallback && unresolved.size > 0) {
        const entries = [...unresolved].map((rel) => [rel, byRel.get(rel)]);
        let idx = 0;
        const workers = Array.from({ length: Math.min(LOG_CONCURRENCY, entries.length) }, async () => {
          while (idx < entries.length) {
            const [rel, group] = entries[idx++];
            const commit = (await run(root, ['log', '-1', '--exclude=refs/argo/*', '--all', '--format=%H', `--before=${before}`, '--', rel]).catch(() => '')).trim();
            const versions = commit ? [{ commit, label: '推断', inferred: true }] : [];
            for (const f of group) versionsOf.set(f, versions);
          }
        });
        await Promise.all(workers);
      }
    }
    // Blobs at the versions ("<commit>:<path>" names the object literally: no
    // pathspec, so * ? [ stay plain) and of the files as they are now.
    const asks = list.flatMap((f) => versionsOf.get(f).map((v) => `${v.commit}:${f.rel}\n`));
    const then = asks.length ? (await run(root, ['cat-file', '--batch-check=%(objectname)'], asks.join(''))).split('\n') : [];
    const exists = await Promise.all(list.map((f) => fs.promises.access(path.join(root, f.rel), fs.constants.F_OK).then(() => true, () => false)));
    const present = [];
    const presentSet = new Set();
    for (let j = 0; j < list.length; j++) {
      if (exists[j]) { present.push(list[j]); presentSet.add(list[j]); }
    }
    const now = new Map();
    const hash = async (batch) => (await run(root, ['hash-object', '--stdin-paths'], batch.map((f) => path.join(root, f.rel) + '\n').join(''))).split('\n');
    // One unreadable file must not sink the batch (BG194-03): hash it alone then.
    const all = present.length ? await hash(present).catch(() => null) : [];
    if (all) present.forEach((f, i) => now.set(f, all[i]));
    else for (const f of present) now.set(f, await hash([f]).then((r) => r[0], () => undefined));
    let i = 0;
    for (const f of list) {
      const versions = versionsOf.get(f), blobs = versions.map(() => then[i++]);
      const gone = !presentSet.has(f), unknown = !gone && now.get(f) === undefined;
      out.set(f.abs, { root, rel: f.rel, head, versions, same: !gone && !unknown && blobs.includes(now.get(f)),
        ...(missing && !versions.length ? { missing } : {}), ...(gone ? { gone } : {}), ...(unknown ? { unknown } : {}) });
    }
  }));
  return out;
}

// driftTitle is the mark's hover text; '' when the lines still match or
// there is nothing to compare with.
function driftTitle(d) {
  if (!d || d.same || d.unknown) return '';
  if (d.gone) return '这个文件已不在检出里';
  if (d.missing) return `报告的行号基于 ${d.missing.slice(0, 8)}，这个仓库里没有这个提交，行号可能已变`;
  if (!d.versions.length) return '';
  const v = d.versions[0];
  const said = v.inferred ? `按报告写成的时间推断行号基于 ${v.commit.slice(0, 8)}（推断）` : `报告的行号基于 ${v.commit.slice(0, 8)}（${d.versions.map((x) => x.label).join('、')}）`;
  if (d.versions.some((x) => x.commit === d.head)) return `${said}，这个文件在检出里有未提交的改动，行号可能已变`;
  return `${said}，这个检出在 ${d.head.slice(0, 8)}，行号可能已变`;
}

module.exports = { reportVersions, repoOf, checkFiles, driftTitle, git };

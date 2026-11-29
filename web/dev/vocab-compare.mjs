#!/usr/bin/env node
// Compare two "style vocabularies" written by appearance-probe.mjs
// (LOOM_E2E_VOCAB_OUT): which color vectors each kind of element (tag +
// classes + data-key) was seen with. Run the same e2e scripts in the default
// dark look once on the baseline's loomd and once on this branch's, then:
//
//   node web/dev/vocab-compare.mjs BASE.jsonl[,BASE2.jsonl] NEW.jsonl[,NEW2.jsonl] [--ignore REGEX] [--own-palette script,script]
//
// Several runs per side (comma-separated) are merged: the more runs, the fewer
// states only one side happened to reach.
//
// Two runs of a flow never reach exactly the same hover/focus/selected states,
// so a vector only one side has is not by itself a change. What is: a color
// value NEW paints somewhere (per property) that BASE painted nowhere. Prints,
// per engine, those new values with the element kinds that carry them, and for
// information the state-coverage differences (vectors only NEW / only BASE for
// a kind both have, kinds only on one side). Exits 1 when NEW paints a value
// BASE never did.
//
// --own-palette: scripts that paint their own light palette over the page for a
// screenshot (e2e-readonly-consult adds a <style> with its own tokens at its
// end, e2e-checkpoint-compare too); the vectors with color-scheme light from
// those scripts are theirs, not the page's, and are counted apart. A light
// vector from any other script is a page that did not stay in the default dark.
import fs from 'node:fs';

const PROPS = ['color', 'background-color', 'background-image', 'border-top-color', 'border-right-color', 'border-bottom-color', 'border-left-color', 'outline-color',
  'box-shadow', 'text-decoration-color', 'caret-color', 'fill', 'stroke', 'accent-color', 'color-scheme', 'opacity', 'text-shadow', 'column-rule-color'];
const argv = process.argv.slice(2);
const files = argv.filter((a, i) => !a.startsWith('--') && argv[i - 1] !== '--ignore' && argv[i - 1] !== '--own-palette');
const ignoreAt = argv.indexOf('--ignore');
const ignore = ignoreAt >= 0 ? new RegExp(argv[ignoreAt + 1]) : null;
const ownAt = argv.indexOf('--own-palette');
const ownPalette = new Set(ownAt >= 0 ? argv[ownAt + 1].split(',') : []);
const skippedOwn = { n: 0 };
if (files.length !== 2) { console.error('用法：vocab-compare.mjs BASE.jsonl NEW.jsonl [--ignore REGEX]'); process.exit(2); }

function load(list) {
  const engines = new Map();
  const lines = list.split(',').flatMap((file) => fs.readFileSync(file, 'utf8').split('\n').filter(Boolean));
  for (const line of lines) {
    const { engine, script, batch } = JSON.parse(line);
    const kinds = engines.get(engine) || engines.set(engine, new Map()).get(engine);
    for (const [kind, vector] of batch) {
      if (ownPalette.has(script) && vector.split('|')[PROPS.indexOf('color-scheme')] === 'light') { skippedOwn.n++; continue; }
      (kinds.get(kind) || kinds.set(kind, new Set()).get(kind)).add(vector);
    }
  }
  return engines;
}
const [base, next] = files.map(load);
const diffProps = (a, b) => {
  const x = a.split('|'), y = b.split('|');
  return PROPS.map((p, i) => (x[i] === y[i] ? null : `${p}: ${x[i]} → ${y[i]}`)).filter(Boolean);
};
const closest = (vector, pool) => {
  let best = null;
  for (const v of pool) {
    const d = diffProps(v, vector);
    if (!best || d.length < best.length) best = d;
  }
  return best || [];
};

let regressions = 0;
const valuesOf = (kinds) => {
  const byProp = PROPS.map(() => new Set());
  for (const vectors of kinds.values()) for (const v of vectors) v.split('|').forEach((x, i) => byProp[i]?.add(x));
  return byProp;
};
for (const engine of new Set([...base.keys(), ...next.keys()])) {
  const b = base.get(engine) || new Map(), n = next.get(engine) || new Map();
  const shown = (k) => !(ignore && ignore.test(k));
  const onlyNewKinds = [...n.keys()].filter((k) => !b.has(k) && shown(k));
  const onlyBaseKinds = [...b.keys()].filter((k) => !n.has(k) && shown(k));
  const common = [...n.keys()].filter((k) => b.has(k) && shown(k));
  let vectorsBoth = 0, newOnly = 0, baseOnly = 0;
  const lines = [];
  for (const k of common) {
    const bv = b.get(k), nv = n.get(k);
    for (const v of nv) if (bv.has(v)) vectorsBoth++;
    for (const v of nv) if (!bv.has(v)) { newOnly++; lines.push(`  只在 NEW：${k}\n      ${closest(v, bv).join('\n      ') || '(没有可比的)'}`); }
    for (const v of bv) if (!nv.has(v)) baseOnly++;
  }
  const baseValues = valuesOf(b);
  const fresh = new Map();
  for (const [k, vectors] of n) {
    if (!shown(k)) continue;
    for (const v of vectors) v.split('|').forEach((x, i) => {
      if (i < PROPS.length && !baseValues[i].has(x)) (fresh.get(`${PROPS[i]}: ${x}`) || fresh.set(`${PROPS[i]}: ${x}`, new Set()).get(`${PROPS[i]}: ${x}`)).add(k);
    });
  }
  for (const [value, kinds] of fresh) console.log(`  NEW 画了 BASE 从没画过的值 ${value}\n      元素类：${[...kinds].slice(0, 8).join(' ; ')}`);
  console.log(`== ${engine}：元素类 BASE ${b.size} / NEW ${n.size}，共有 ${common.length}；共有类里相同的颜色组合 ${vectorsBoth}，只在 NEW ${newOnly}，只在 BASE ${baseOnly}`);
  if (onlyNewKinds.length) console.log(`  只在 NEW 的元素类（${onlyNewKinds.length}）：${onlyNewKinds.slice(0, 40).join(' ; ')}${onlyNewKinds.length > 40 ? ' …' : ''}`);
  if (onlyBaseKinds.length) console.log(`  只在 BASE 的元素类（${onlyBaseKinds.length}）：${onlyBaseKinds.slice(0, 40).join(' ; ')}${onlyBaseKinds.length > 40 ? ' …' : ''}`);
  for (const l of lines.slice(0, 60)) console.log(l);
  regressions += fresh.size;
}
if (skippedOwn.n) console.log(`\n（${[...ownPalette].join('、')} 自己铺的亮色调色板上的 ${skippedOwn.n} 个颜色组合不计入）`);
console.log(regressions ? `\nFAIL：NEW 画了 ${regressions} 个 BASE 从没画过的颜色值` : '\nPASS：NEW 画的每个颜色值，BASE 也画过（同一属性）');
process.exit(regressions ? 1 : 0);

#!/usr/bin/env node
// Same parser, markers, decorations and scroll trace for both bundles:
// node web/dev/bench-terminal-decorations.mjs [--xterm /path/to/xterm.mjs]
// Timings measure V8 and an instrumented DOM substitute, not browser frames.
import assert from 'node:assert/strict';
import { performance } from 'node:perf_hooks';
import { loadDecorationXterm, terminalFixture } from './test/support/xterm-decoration-harness.mjs';

const args = process.argv.slice(2), at = args.indexOf('--xterm');
const xterm = await loadDecorationXterm(at >= 0 ? args[at + 1] : undefined);
const results = [];
for (const long of [false, true]) for (const cols of [40, 80, 160]) {
  const fixture = await terminalFixture(xterm, { cols, long });
  const { term, harness, marks } = fixture;
  try {
    const b = term.buffer.active, max = b.baseY;
    const trace = Array.from({ length: 251 }, (_, i) => Math.round(max * i / 250));
    const scroll = () => {
      for (const row of [...trace, ...trace.toReversed()]) { term.scrollToLine(row); harness.refresh(); }
    };
    // Populate all the decoration elements a user encountered, then measure
    // repeated reading of that history. Both bundles perform identical work.
    scroll();
    harness.resetStats();
    const times = [];
    for (let i = 0; i < 5; i++) {
      const before = performance.now(); scroll(); times.push(performance.now() - before);
    }
    assert.equal(term.buffer.active, b);
    assert.equal(b.viewportY, 0);
    assert.equal(b.getLine(b.length - 1).translateToString(true).endsWith('terminal output'), true);
    assert.equal(marks.every(mark => !mark.marker.isDisposed), true);
    results.push({ logicalLines: 5000, long, cols, physicalRows: b.length, decorations: marks.length,
      viewportRefreshes: 5 * trace.length * 2,
      medianMs: +times.sort((a, b) => a - b)[2].toFixed(3),
      ...harness.stats });
  } finally { fixture.dispose(); }
}
console.log(JSON.stringify({ runtime: process.version, results }, null, 2));

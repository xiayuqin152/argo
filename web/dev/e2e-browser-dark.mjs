#!/usr/bin/env node
import './safe-path.mjs';
// Exercise the exact native browser dark-mode fixture through the full suite.
const args = process.argv.slice(2);
const shots = args.indexOf('--shots');
if (shots >= 0) process.argv.push('--out', args[shots + 1]);
await import('../../mac/Tests/BrowserDarkWebKit/run.mjs');

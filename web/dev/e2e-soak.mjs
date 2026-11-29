#!/usr/bin/env node
import './safe-path.mjs';
// Real loomd + ptyd + Chromium, 200 UI workspace/terminal/Agent lifecycles.
// Usage: node web/dev/e2e-soak.mjs --bin /tmp/loomd [--out /tmp/evidence]
// Reuses the soak runner's private HOME, random loopback port, fake hook CLI,
// resource observations and exact-PID cleanup. No model or external service.
process.argv.push('--chrome', '--smoke', '--lifecycle-only');
if (!process.argv.includes('--churn')) process.argv.push('--churn', '200');
if (!process.argv.includes('--sessions')) process.argv.push('--sessions', '0');
if (!process.argv.includes('--terminals')) process.argv.push('--terminals', '1');
if (!process.argv.includes('--agents')) process.argv.push('--agents', '1');
await import('./soak.mjs');

#!/usr/bin/env node
import './safe-path.mjs';
// The real-daemon toolbar regression also runs on engines without native drag
// interception, which the full browser-agent scenario needs later on.
process.argv.push('--toolbar-only');
await import('./e2e-browser-agent.mjs');

// Exercise code references with the same four native session fixtures.
import './safe-path.mjs';
process.argv.push('--source-links-only');
await import('./e2e-agent-chat.mjs');

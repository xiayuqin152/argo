// Use the private service, native terminal and task launch fixtures.
import './safe-path.mjs';
process.argv.push('--review-only');
await import('./e2e-agent-chat.mjs');

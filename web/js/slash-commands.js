// loomd's built-in command table per CLI (GET /api/slash-commands, FT118-01):
// the composer's "/" completion and the rename dialog's 「同时让 CLI 记住」
// (FT130-03) read it, fetched once per page.
import { api } from './api.js';

let tables = null;
export function slashTable(engine) {
  tables ||= api.slashCommands().catch(() => { tables = null; return {}; });
  return tables.then((t) => t?.[engine] || []);
}

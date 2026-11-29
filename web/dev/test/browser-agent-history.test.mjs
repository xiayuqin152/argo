import test from 'node:test';
import { openPage } from '../browser-agent-page.mjs';
import { serveTwo } from '../browser-fixtures.mjs';
import { historyCases, historyPages } from '../browser-history-scenarios.mjs';
const env={openPage};let servers;
test.before(async()=>{servers=await serveTwo(historyPages);Object.assign(env,{A:servers.A,B:servers.B,page:await openPage()})});
test.after(async()=>{await env.page?.close();await servers?.close()});
for(const [name,fn] of historyCases(env))test(name,fn);

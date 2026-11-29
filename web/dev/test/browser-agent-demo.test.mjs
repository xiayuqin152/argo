import test from 'node:test';
import { openPage } from '../browser-agent-page.mjs';
import { serveTwo, testPages } from '../browser-fixtures.mjs';
import { demoCases, demoPages } from '../browser-demo-scenarios.mjs';
const env={openPage};let servers;
test.before(async()=>{servers=await serveTwo(other=>({...testPages(other),...demoPages(other)}));Object.assign(env,{A:servers.A,B:servers.B,page:await openPage()})});
test.after(async()=>{await env.page?.close();await servers?.close()});
for(const [name,fn] of demoCases(env)) test(name,fn);

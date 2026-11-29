// Chromium host mirror of LoomKit's native memory book; normalizes through
// the v1.48 model just as BrowserHistory uses BrowserDemo.
import { DemoRecording, redactURL } from './browser-demo-model.mjs';
export class HistoryMemory {
 constructor(){this.tabs=new Map();this.seq=0;}
 append(tab,op,args,raw,ok,error,url,startURL){
  const seq=++this.seq,entry={seq,at:new Date().toISOString(),op,command:`argo browser --tab ${tab} ${op}${args.ref?' @'+args.ref:''}`,ok,url:redactURL(url),startURL:redactURL(startURL)};
  if(!ok){for(const k of ['text','value','script'])if(args[k])error=error.split(args[k]).join('{{value}}');entry.error=error;}
  if(raw){const d=new DemoRecording(startURL);d.append({step:raw});entry.step=d.demo.steps[0];delete entry.step.ref;if(entry.step.files)entry.step.paths=entry.step.files.map((_,i)=>`{{file_${seq}_${i+1}}}`);entry.target={...entry.step.target,ref:args.ref||raw.ref||''};}
  const all=this.tabs.get(tab)||[];all.push(entry);this.tabs.set(tab,all.slice(-200));return entry;
 }
 list(tab,limit=200){return (this.tabs.get(tab)||[]).slice(-limit).reverse();}
 demo(tab){const all=(this.tabs.get(tab)||[]).filter(e=>e.ok);if(!all.length||all.some(e=>!e.step))throw new Error('缺少可回放步骤');return {version:1,url:all[0].startURL,steps:all.map(e=>e.step)};}
 clear(tab){if(tab)this.tabs.delete(tab);else this.tabs.clear();}
}

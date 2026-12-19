import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';

const readJS = (file) => fs.readFileSync(new URL(`../../js/${file}`, import.meta.url), 'utf8');
const readCSS = (file) => fs.readFileSync(new URL(`../../css/${file}`, import.meta.url), 'utf8');

test('Spec #1 & #2: compact drawers z-index/Settings shade guard, ui.js cross-host reopen/stack guard, and palette close guard', () => {
  const appCss = readCSS('app.css');
  assert.match(appCss, /#main\.compact-panels :is\(#sidebar, #files\)\s*\{\s*position:\s*absolute;\s*top:\s*0;\s*bottom:\s*0;\s*z-index:\s*20;/);
  assert.match(appCss, /\.panel-shade:not\(\[hidden\]\)\s*\{\s*position:\s*absolute;\s*inset:\s*0;\s*z-index:\s*19;/);
  assert.match(readCSS('activity-timeline.css'), /#activity-timeline\s*\{\s*position:\s*absolute;\s*inset:\s*0;\s*z-index:\s*25;/);
  assert.match(readJS('overview.js'), /\.panel-shade:not\(\[hidden\]\)/);

  const mainSrc = readJS('main.js');
  assert.match(mainSrc, /if \(visible && mainEl\.classList\?\.contains\?\.\('settings-active'\)\) return;/);
  assert.match(mainSrc, /if \(compact && settingsActive && rawPanel !== 'none'\) files\.setRightPanel\?\.\('none'\);/);
  assert.match(mainSrc, /bus\.on\('overview-visibility',\s*\(open\)\s*=>\s*\{\s*if \(open\) dismissPanel\(\);/);
  assert.match(readJS('overview.js'), /bus\.emit\('overview-visibility',\s*true\);/);

  const uiSrc = readJS('ui.js');
  assert.match(uiSrc, /remove:\s*\(\)\s*=>\s*\{\s*const i = stack\.indexOf\(dialog\);\s*if \(i >= 0\) stack\.splice\(i, 1\);\s*\}/);
  assert.match(uiSrc, /请先切回打开该窗口的主机再重新打开/);
  assert.match(readJS('palette.js'), /function close\(restore = true\)\s*\{\s*if \(open\?\.input !== input\) return;/);
});

test('Spec #3, #4, #5: checkpoints, worktrees, and race post-await focus/closed/background guards', () => {
  const ckSrc = readJS('checkpoints.js');
  assert.match(ckSrc, /const openingCheckpoints = new Set\(\);/);
  assert.match(ckSrc, /if \(!stillFocused\(focus\)\) \{ closed = true; return null; \}/);
  assert.match(ckSrc, /if \(ok !== 'ok' \|\| closed \|\| !stillFocused\(focus\)\) return;/);

  const wtSrc = readJS('worktrees.js');
  assert.match(wtSrc, /if \(!withIgnored\.length \|\| state\.closed \|\| !hostFocused\(state\.hostID\) \|\| state\.project !== originProject\) return;/);
  assert.match(wtSrc, /if \(second !== true \|\| state\.closed \|\| !hostFocused\(state\.hostID\) \|\| state\.project !== originProject\) return;/);

  const raceSrc = readJS('race.js');
  assert.match(raceSrc, /const canPrompt = \(ctl\) => !pickDisposed && !switchedHost && parentOpen\(\) && hostFocused\(openedHost\) && !ctl\?\.background;/);
  assert.match(raceSrc, /败者工作树含有被忽略的文件，请回到同题对比窗口确认后再选定/);
});

test('Spec #6 & #7: scheduled openRun/pickDemo sequencing and agents/quickcommands floating pane routing', () => {
  const schedSrc = readJS('scheduled.js');
  assert.doesNotMatch(schedSrc, /currentWorkspace/);
  assert.match(schedSrc, /if \(!panelVisible\(box\) \|\| !hostFocused\(hostID\)\) return;/);
  assert.match(schedSrc, /if \(seq !== fillSeq\) return;/);

  const agentsSrc = readJS('agents.js');
  assert.match(agentsSrc, /function focusedAgentTarget\(\)/);
  assert.match(agentsSrc, /apiFor\(hostID\)\.cancelAgentContinue\(run\)/);

  const qcSrc = readJS('quickcommands.js');
  assert.match(qcSrc, /请先切到该浮动 Agent 所在的主机再发送常用话术/);
  assert.match(qcSrc, /!alive\(bound\.shell, bound\.shellHost\) \|\| !alive\(bound\.message, bound\.messageHost\)/);
});

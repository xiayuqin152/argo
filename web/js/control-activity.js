// One page-wide snapshot of device control. Producers keep their existing UI
// state; this module only shares the same events with keep-awake without a
// second socket or polling loop.
import { bus } from './util.js';
import { ControlActivity } from './control-activity-model.js';

export const deviceControl = new ControlActivity();
const emit = (changed) => { if (changed) bus.emit('device-control'); return changed; };

export const noteMacControl = (m) => emit(deviceControl.noteMac(m));
export const noteBrowserControl = (m) => emit(deviceControl.noteBrowser(m));
export const setBrowserTakeoverControl = (active) => emit(deviceControl.setBrowserTakeover(active));
export const resetPhoneControl = () => emit(deviceControl.resetPhone());
export const resetBrowserControl = () => emit(deviceControl.resetBrowser());
export const expireBrowserControl = () => emit(deviceControl.expire());
export const deviceControlState = () => deviceControl.state();
export const nextBrowserControlExpiry = () => deviceControl.nextExpiry();

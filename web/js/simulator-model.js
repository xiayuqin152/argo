// Session and frame identity stay in memory. A frame is interactive only in
// the workspace and Mac channel that produced it.
export function simulatorTarget({ hostID, ws, session, frame, activeHost, activeWS, visible }) {
  return !!visible && hostID === activeHost && ws === activeWS && !!session &&
    session.id === frame?.session && session.device?.udid === frame?.udid;
}

export function simulatorPoint(event, rect) {
  if (!rect || rect.width <= 0 || rect.height <= 0) return null;
  const x = (event.clientX - rect.left) / rect.width, y = (event.clientY - rect.top) / rect.height;
  return Number.isFinite(x) && Number.isFinite(y) && x >= 0 && x <= 1 && y >= 0 && y <= 1 ? { x, y } : null;
}

export const deviceLabel = (d) => `${d.name} · iOS ${d.version}${d.available ? d.state === 'Booted' ? ' · 已启动' : '' : ' · 不可用'}`;

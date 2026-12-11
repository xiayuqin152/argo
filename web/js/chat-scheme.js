// The Chat UI Markdown color scheme on screen: independent from terminal
// schemes, picking the dark slot while Argo is dark and the light slot while
// Argo is light (chat-themes.js owns the catalog and validation).
// Publishes the five --chat-* emphasis custom properties on :root and emits
// bus 'chat-scheme' so every open Chat pane repaints live with zero re-render.
import { app } from './state.js';
import { bus } from './util.js';
import { effectiveAppearance } from './appearance.js';
import { CHAT_THEME_TOKENS, chatThemeFor } from './chat-themes.js';

let shown = null;

export const currentChatTheme = () => chatThemeFor(app.settings, effectiveAppearance());

// Idempotent: an event that did not change the active Chat scheme writes nothing.
export function applyChatScheme() {
  const scheme = currentChatTheme();
  if (!scheme || scheme === shown) return;
  shown = scheme;
  const root = document.documentElement;
  for (const [prop, cssVar] of CHAT_THEME_TOKENS) {
    root.style.setProperty(cssVar, scheme[prop]);
  }
  root.setAttribute('data-chat-theme', scheme.id);
  bus.emit('chat-scheme', scheme);
}

let unbind = null;
export function initChatScheme() {
  if (unbind) return unbind;
  applyChatScheme();
  const offAppearance = bus.on('appearance', applyChatScheme);
  const offSettings = bus.on('settings', applyChatScheme);
  const dispose = () => {
    if (unbind !== dispose) return;
    offAppearance();
    offSettings();
    shown = null;
    unbind = null;
  };
  return unbind = dispose;
}

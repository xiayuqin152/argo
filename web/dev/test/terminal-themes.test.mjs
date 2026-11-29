// 内置终端配色: the catalog is well formed, every scheme says where it comes
// from and ships its license, the default dark scheme is exactly the palette
// Argo has always shown, and a slot only holds a scheme of its own mode.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import {
  BUILTIN_THEMES, THEME_SOURCES, TERM_THEME_DEFAULTS, TERM_THEME_KEYS, themesFor, themeById, validTermTheme, termThemeFor, xtermTheme, searchDecorations, luminance, contrastRatio,
} from '../../js/terminal-themes.js';
import { schemeTitle } from '../../js/term-theme-settings.js';
import { appCss, lightCss, darkRoot, lightRoot, reader } from './contrast-helpers.mjs';

const VENDOR = path.join(path.dirname(fileURLToPath(import.meta.url)), '..', '..', 'vendor', 'terminal-themes');
const HEX6 = /^#[0-9a-f]{6}$/i;

test('the catalog: unique ids, complete palettes, the mode matches the canvas', () => {
  assert.equal(new Set(BUILTIN_THEMES.map((t) => t.id)).size, BUILTIN_THEMES.length);
  assert.equal(new Set(BUILTIN_THEMES.map((t) => `${t.mode}:${t.name}`)).size, BUILTIN_THEMES.length, 'a name is unique within its mode');
  for (const t of BUILTIN_THEMES) {
    assert.match(t.id, /^[a-z0-9]+(-[a-z0-9]+)*$/, t.id);
    assert.ok(t.name && ['dark', 'light'].includes(t.mode), t.id);
    assert.equal(t.ansi.length, 16, t.id);
    for (const c of [t.background, t.foreground, t.cursor, t.cursorAccent, ...t.ansi]) assert.match(c, HEX6, `${t.id} ${c}`);
    assert.match(t.selectionBackground, /^#[0-9a-f]{6}([0-9a-f]{2})?$/i, t.id);
    assert.equal(luminance(t.background) > 0.4, t.mode === 'light', `${t.id}: mode ${t.mode} but the canvas is ${t.background}`);
    // xterm's minimum contrast (the 「自动提亮」 switch) lifts anything dimmer; the plain text itself must read.
    assert.ok(contrastRatio(t.foreground, t.background) >= 3.5, `${t.id}: foreground on background ${contrastRatio(t.foreground, t.background).toFixed(2)}`);
  }
});

test('the catalog covers the Orca set, dark and light', () => {
  assert.ok(themesFor('dark').length >= 15 && themesFor('light').length >= 8);
  const named = (mode) => new Set(themesFor(mode).map((t) => t.name));
  for (const name of ['Ghostty Default Style Dark', 'Tango Dark', 'Solarized Dark', 'One Dark', 'Gruvbox Dark', 'Everforest Dark', 'Tokyo Night', 'Ayu Dark', 'Material Dark', 'Horizon Dark', 'Dracula', 'Nord', 'Catppuccin Mocha']) {
    assert.ok(named('dark').has(name), name);
  }
  for (const name of ['Tango Light', 'Solarized Light', 'One Light', 'Gruvbox Light', 'Everforest Light', 'Tokyo Night Light', 'GitHub Light', 'Catppuccin Latte']) {
    assert.ok(named('light').has(name), name);
  }
  // Not redistributable (iTerm2-Color-Schemes licenses.yml: nonfree): never carried.
  for (const name of ['Homebrew', 'Monokai']) assert.ok(![...BUILTIN_THEMES].some((t) => t.name === name), name);
});

test('every scheme names its sources; every source has a permissive license and its text', () => {
  const used = new Set();
  const notice = fs.readFileSync(path.join(VENDOR, 'NOTICE.md'), 'utf8');
  for (const t of BUILTIN_THEMES) {
    const keys = [t.source].flat();
    assert.ok(keys.length, t.id);
    for (const key of keys) { assert.ok(THEME_SOURCES[key], `${t.id}: source ${key}`); used.add(key); }
    assert.ok(notice.includes(`| ${t.name} |`), `${t.id} is missing from NOTICE.md`);
  }
  assert.deepEqual([...used].sort(), Object.keys(THEME_SOURCES).sort(), 'no unused source');
  for (const [key, source] of Object.entries(THEME_SOURCES)) {
    assert.ok(['MIT', 'Apache-2.0'].includes(source.license), `${key}: ${source.license}`);
    assert.match(source.url, /^https:\/\/github\.com\//, key);
    const file = path.join(VENDOR, source.file);
    assert.ok(fs.existsSync(file), `${key}: ${source.file}`);
    const text = fs.readFileSync(file, 'utf8');
    assert.match(text, source.license === 'MIT' ? /Permission is hereby granted, free of charge/ : /Apache License/, `${key}: ${source.file} is not a ${source.license} text`);
    assert.ok(notice.includes(source.file), `${key}: NOTICE.md does not point at ${source.file}`);
  }
  for (const file of ['orca.LICENSE', 'iterm2-color-schemes.LICENSE']) assert.ok(fs.existsSync(path.join(VENDOR, 'licenses', file)), file);
});

// The xterm theme object this page used before schemes existed (terminals.js THEME).
const LEGACY_THEME = {
  background: '#141414', foreground: '#e8e8e8', cursor: '#fafafa', cursorAccent: '#141414',
  selectionBackground: '#5a789880', selectionInactiveBackground: '#5a789850',
  overviewRulerBorder: '#00000000',
  black: '#1d1f21', red: '#cc6666', green: '#b5bd68', yellow: '#f0c674', blue: '#81a2be', magenta: '#b294bb', cyan: '#8abeb7', white: '#c5c8c6',
  brightBlack: '#666666', brightRed: '#d54e53', brightGreen: '#b9ca4a', brightYellow: '#e7c547', brightBlue: '#7aa6da', brightMagenta: '#c397d8', brightCyan: '#70c0b1', brightWhite: '#eaeaea',
};
test('the default dark scheme is exactly the terminal palette Argo always had', () => {
  assert.deepEqual(xtermTheme(themeById(TERM_THEME_DEFAULTS.dark)), LEGACY_THEME);
  assert.equal(TERM_THEME_DEFAULTS.dark, 'argo-dark');
});

test('the default schemes sit on the pane surface of their own appearance', () => {
  assert.equal(themeById('argo-dark').background, reader(darkRoot)('pane'));
  assert.equal(themeById('argo-light').background, reader(lightRoot, reader(darkRoot))('pane'));
  assert.equal(themeById('argo-dark').mode, 'dark');
  assert.equal(themeById('argo-light').mode, 'light');
});

test('a slot holds a scheme of its own mode; anything else shows the slot default', () => {
  assert.equal(validTermTheme('dracula', 'dark'), true);
  assert.equal(validTermTheme('dracula', 'light'), false);
  assert.equal(validTermTheme('github-light', 'dark'), false);
  assert.equal(validTermTheme('no-such', 'dark'), false);
  assert.equal(validTermTheme(undefined, 'light'), false);
  assert.equal(termThemeFor({ termThemeDark: 'nord', termThemeLight: 'github-light' }, 'dark').id, 'nord');
  assert.equal(termThemeFor({ termThemeDark: 'nord', termThemeLight: 'github-light' }, 'light').id, 'github-light');
  assert.equal(termThemeFor({ termThemeDark: 'github-light' }, 'dark').id, 'argo-dark', 'a light scheme in the dark slot');
  assert.equal(termThemeFor({}, 'light').id, 'argo-light');
  assert.equal(termThemeFor(undefined, 'dark').id, 'argo-dark');
  assert.deepEqual(TERM_THEME_KEYS, { dark: 'termThemeDark', light: 'termThemeLight' });
});

test('xtermTheme: the selection of an unfocused terminal and the optional selection text', () => {
  const nord = xtermTheme(themeById('nord'));
  assert.equal(nord.selectionBackground, '#434c5e');
  assert.equal(nord.selectionInactiveBackground, '#434c5e80', 'half-strength when the scheme gives none');
  assert.equal(nord.selectionForeground, '#d8dee9');
  assert.equal(nord.overviewRulerBorder, '#00000000');
  assert.equal(nord.black, '#3b4252');
  assert.equal(nord.brightWhite, '#eceff4');
  assert.ok(!('selectionForeground' in xtermTheme(themeById('argo-dark'))));
});

test('search highlights keep the dark values and get readable light ones', () => {
  assert.deepEqual(searchDecorations(themeById('argo-dark')), {
    matchBackground: '#3f5f2f', matchBorder: '#7aa2f7', matchOverviewRuler: '#7aa2f7',
    activeMatchBackground: '#5a7898', activeMatchBorder: '#7aa2f7', activeMatchColorOverviewRuler: '#7aa2f7',
  });
  const light = searchDecorations(themeById('solarized-light'));
  assert.ok(luminance(light.matchBackground) > 0.4, 'a light match wash on a light canvas');
  assert.ok(contrastRatio(themeById('argo-light').foreground, light.matchBackground) >= 4.5);
  assert.ok(contrastRatio(themeById('argo-light').foreground, light.activeMatchBackground) >= 4.5);
});

test('schemeTitle names the sources and licenses', () => {
  assert.match(schemeTitle(themeById('dracula')), /Dracula · 配色来源：Dracula（MIT）/);
  assert.match(schemeTitle(themeById('argo-dark')), /Ghostty default palette（MIT）、Tomorrow Theme .*（MIT）/);
  assert.match(schemeTitle(themeById('nord')), /（Apache-2\.0）/);
});

test('the command-block and rail marks have dark defaults and light-canvas overrides', () => {
  // theme-light.css carries the marks for a light canvas, whatever the appearance.
  assert.match(lightCss, /:root\[data-term-mode='light'\] \{[^}]*--mark-fail:/);
  for (const name of ['mark-prompt', 'mark-run', 'mark-ok', 'mark-fail', 'mark-sel', 'mark-run-wash', 'mark-fail-wash']) {
    assert.ok(appCss.includes(`--${name}:`), `app.css defines --${name}`);
    assert.match(lightCss.slice(lightCss.indexOf(":root[data-term-mode='light']")), new RegExp(`--${name}:`), `light --${name}`);
  }
});

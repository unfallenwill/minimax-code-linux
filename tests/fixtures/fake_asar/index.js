// Offline test fixture: a fake @electron/asar module (used by tests/run.sh).
//
// scripts/asar_extract.js only needs two APIs:
//   getRawHeader(asar) -> { headerString }   the JSON directory header
//   extractFile(asar, relPath) -> Buffer     one file's payload
// This fixture serves a small canned "archive" so the full install.sh pipeline
// can run without the real @electron/asar package or a real DMG.
//
// The payload mirrors the 3.1.27 layout: package.json#main points at the
// self-contained main bundle, and the bundle carries every pattern
// scripts/patch_linux.js requires (the isPackaged marker line, the dev-SQLite
// predicate, the tray setContextMenu(null) call, and the login/onboarding
// window factories with resizable: false). If upstream changes the main entry
// or one of those patterns, patch_linux.js now fails the build and this
// fixture has to be updated with it.
"use strict";
const BUNDLE = [
  'const __mavisModule = require("node:module");',
  'function createContextMenu() { return null; }',
  'function applyTrayBehavior(t) {',
  '  t.removeAllListeners("click");',
  '  t.removeAllListeners("right-click");',
  '  t.removeAllListeners("double-click");',
  '  t.setContextMenu(null);',
  '  t.on("click", () => {',
  '    bringToFront();',
  '  });',
  '  t.on("right-click", () => {',
  '    t.popUpContextMenu(createContextMenu());',
  '  });',
  '}',
  'function shouldUseDevNativeSqlite(entryPoint, electronApp) {',
  '  if (entryPoint.kind === "typescript") return true;',
  '  if (electronApp.isPackaged === false) return true;',
  '  return !electronApp.getAppPath().includes("app.asar");',
  '}',
  'async function createOnboardingWindow(context) {',
  '  const window = createDesktopRendererWindow("onboarding", {',
  '    width: 800,',
  '    height: 600,',
  '    resizable: false,',
  '    show: false,',
  '  });',
  '  return window;',
  '}',
  'async function createLoginWindow(context) {',
  '  const window = createDesktopRendererWindow("login", {',
  '    width: 800,',
  '    height: 600,',
  '    resizable: false,',
  '    show: false,',
  '  });',
  '  return window;',
  '}',
  '// an unrelated fixed-size window that must NOT be touched',
  'function createCaptureWindow() { return { resizable: false }; }',
  '',
].join("\n");

const FILES = {
  "package.json":
    JSON.stringify({
      name: "@mmx-agent/electron",
      version: "9.9.9-test",
      main: "dist/main/bundle/index.cjs",
    }) + "\n",
  "dist/main/bundle/index.cjs": BUNDLE,
};

module.exports = {
  // Exported so tests/run.sh can write the same bundle shape into a temp app.
  BUNDLE,
  getRawHeader() {
    const files = {};
    for (const k of Object.keys(FILES)) {
      files[k] = { offset: "0", size: Buffer.byteLength(FILES[k]) };
    }
    return { headerString: JSON.stringify({ files }) };
  },
  extractFile(_asar, rel) {
    if (!(rel in FILES)) throw new Error("no such archive entry: " + rel);
    return Buffer.from(FILES[rel], "utf8");
  },
};

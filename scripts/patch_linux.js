#!/usr/bin/env node
// Linux adaptation patches for the extracted MiniMax Code app.
//
// These are small, surgical, idempotent edits to make the macOS-origin app
// behave on Linux. We deliberately avoid importing any upstream "patch
// framework" — each transform is a literal, commented change to a known file.
//
// Since 3.1.27 the main process is ONE self-contained esbuild bundle
// (package.json#main = dist/main/bundle/index.cjs). The separate
// dist/main/**/*.js files are still emitted, but the main process never loads
// them (the utility/CUA child processes load a few of their own files, none of
// which are patched here). So every transform below targets the bundle, and
// every transform is REQUIRED: if the file is missing, the pattern no longer
// matches, or the patch was not applied, the build fails instead of silently
// shipping an unpatched app. A patch that silently stops matching is how the
// tray menu and the login/onboarding windows regressed in 3.1.27.
//
// Usage: node patch_linux.js <path-to-extracted-app-dir> [linux-package-id]
"use strict";
const fs = require("node:fs");
const path = require("node:path");

const root = process.argv[2];
if (!root || !fs.existsSync(root)) {
  console.error("[patch] usage: patch_linux.js <app-dir> [pkg-name]");
  process.exit(2);
}
const log = (m) => console.error("[patch] " + m);
let changed = 0;
const failures = [];
const fail = (m) => { if (!failures.includes(m)) failures.push(m); };

// patchFile(rel, [[name, regex, replacement, doneRegex], ...]) applies each
// transform once.
//
//   doneRegex  when it already matches, the transform is treated as applied
//              (keeps re-runs idempotent even if `regex` would match again).
//
// Every transform passed here is required: a missing file or a pattern that
// no longer matches is recorded as a failure and makes the script exit 1.
function patchFile(rel, transforms) {
  const f = path.join(root, rel);
  if (!fs.existsSync(f)) {
    log("MISSING (required): " + rel);
    fail(rel + ": file not found");
    return;
  }
  let s = fs.readFileSync(f, "utf8");
  const orig = s;
  for (const [name, re, repl, done] of transforms) {
    if (done && done.test(s)) { log(rel + ": " + name + " (already applied)"); continue; }
    if (re.test(s)) { s = s.replace(re, repl); log(rel + ": " + name); changed++; continue; }
    log("NO MATCH (required): " + rel + ": " + name);
    fail(rel + ": pattern not found — " + name);
  }
  if (s !== orig) fs.writeFileSync(f, s);
}

const BUNDLE = "dist/main/bundle/index.cjs";

// 1) Rewrite the app's package.json "name". On Linux the Chromium Wayland
//    app_id (and the X11 WM_CLASS captured at process startup) lock to the
//    INITIAL app.name, which defaults to package.json#name. The upstream value
//    "@mmx-agent/electron" therefore becomes the app_id, so GNOME/KDE cannot
//    associate the window with our .desktop (which keys off StartupWMClass and
//    the desktop-file basename). The visible symptom is a generic gear icon in
//    the taskbar plus a "@mmx-agent/electron" tooltip. Neither app.setName()
//    (runs after the id is locked) nor the electron `--class` flag (ignored by
//    ozone-wayland) can override it, so the package name itself is the only
//    lever. This does NOT change userData: the app calls setName("MiniMax")
//    before getPath("userData"), so the data dir stays ~/.config/MiniMax.
//    argv[3] = the linux package id (defaults to "minimax-code").
const pkgName = process.argv[3] || "minimax-code";
{
  // Rewrite whatever the upstream package name is (currently
  // "@mmx-agent/electron") so a future rename does not silently change the
  // app_id. Only the first "name" key is touched (it also works for a
  // single-line package.json), and the result is verified by re-parsing the
  // JSON.
  const f = path.join(root, "package.json");
  if (!fs.existsSync(f)) {
    log("MISSING (required): package.json");
    fail("package.json: file not found");
  } else {
    const name = `package name -> "${pkgName}" (Wayland app_id / X11 WM_CLASS)`;
    const orig = fs.readFileSync(f, "utf8");
    let current = "";
    try { current = JSON.parse(orig).name || ""; } catch (e) { current = ""; }
    if (current === pkgName) {
      log("package.json: " + name + " (already applied)");
    } else {
      const next = orig.replace(/"name":\s*"[^"]*"/, `"name": "${pkgName}"`);
      let applied = "";
      try { applied = JSON.parse(next).name || ""; } catch (e) { applied = ""; }
      if (applied === pkgName) {
        fs.writeFileSync(f, next);
        log("package.json: " + name);
        changed++;
      } else {
        log("NO MATCH (required): package.json: " + name);
        fail("package.json: could not rewrite the package name");
      }
    }
  }
}

// 2) Force app.isPackaged = true before anything reads it.
//
//    Electron derives isPackaged from its own install layout, not from argv:
//    a stock Electron binary paired with an external resources tree (unpacked
//    resources/app/ or resources/app.asar) always reports false. Upstream gates
//    on it and the unpackaged branches assume a development checkout:
//      a) the mcode-tools module runs a development-only resource helper that
//         is not in the package, so startup settled on ready_degraded;
//      b) shouldUseDevNativeSqlite() kicks off a from-source better-sqlite3
//         rebuild through a prebuild-install binary that does not exist here.
//
//    The define is guarded: when the bundle is ever loaded under
//    ELECTRON_RUN_AS_NODE (utility/child processes) require("electron") returns
//    a PATH STRING, so electron.app is undefined and an unguarded
//    defineProperty would throw at module load.
patchFile(BUNDLE, [
  ["force app.isPackaged = true (guarded)",
   /^const __mavisModule = require\("node:module"\);/m,
   'const __mmxLinuxElectron = require("electron");\n' +
   'if (__mmxLinuxElectron && __mmxLinuxElectron.app) {\n' +
   '  Object.defineProperty(__mmxLinuxElectron.app, "isPackaged", { value: true, configurable: true });\n' +
   '}\n$&',
   /Object\.defineProperty\((?:require\("electron"\)\.app|__mmxLinuxElectron\.app), "isPackaged"/],
]);

// 3) shouldUseDevNativeSqlite: only a real app.asar app path counts as a
//    packaged build. The compiled Linux app already ships the Electron build of
//    better-sqlite3, and a from-source rebuild needs prebuild-install, which
//    this package does not ship.
patchFile(BUNDLE, [
  ["skip development SQLite rebuild for the compiled Linux bundle",
   /function shouldUseDevNativeSqlite\(entryPoint, electronApp\) \{\s*if \(entryPoint\.kind === "typescript"\) return true;\s*if \(electronApp\.isPackaged === false\) return true;\s*return !electronApp\.getAppPath\(\)\.includes\("app\.asar"\);\s*\}/,
   'function shouldUseDevNativeSqlite(entryPoint, electronApp) {\n  return entryPoint.kind === "typescript";\n}',
   /function shouldUseDevNativeSqlite\(entryPoint, electronApp\) \{\s*return entryPoint\.kind === "typescript";\s*\}/],
]);

// 4) Tray context menu. Upstream avoids setContextMenu (it intercepts
//    left-click on macOS) and instead binds `right-click` to popUpContextMenu.
//    Neither half works on Linux under StatusNotifierItem (AppIndicator on
//    GNOME, native on KDE):
//
//    a) With setContextMenu(null) the shell has no DBusMenu to render, so no
//       menu appears at all. The menu has to be registered with
//       setContextMenu so the host owns it.
//    b) Keeping the right-click handler is worse than useless: the host DOES
//       forward right-click (org.kde.StatusNotifierItem.ContextMenu), so the
//       app pops up a second, self-built menu and re-exports its DBus objects
//       on the paths that are already exported. Chromium logs
//       "org.kde.StatusNotifierItem.* / com.canonical.dbusmenu.* is already
//       exported" and the item dies: every property read answers
//       "Method is no longer available", the shell keeps rendering the menu
//       from its cached layout, and clicks reach nothing. That is exactly the
//       "menu pops up but clicking does nothing" report.
//
//    So: register the menu once per tray instance and drop the right-click
//    popup. "Once" matters because refreshTrayMenu() re-applies this function
//    (language change); building a new Menu every time would re-export the
//    DBusMenu the same way. A language change therefore only updates the tray
//    labels after a restart. Left-click still fires 'click' (bring-to-front).
patchFile(BUNDLE, [
  ["tray: register the menu once and drop the right-click popup (the SNI host owns the menu)",
   /function applyTrayBehavior\(t\) \{\s*t\.removeAllListeners\("click"\);\s*t\.removeAllListeners\("right-click"\);\s*t\.removeAllListeners\("double-click"\);\s*t\.setContextMenu\(null\);\s*t\.on\("click", \(\) => \{\s*bringToFront\(\);\s*\}\);\s*t\.on\("right-click", \(\) => \{\s*t\.popUpContextMenu\(createContextMenu\(\)\);\s*\}\);\s*\}/,
   'function applyTrayBehavior(t) {\n' +
   '  t.removeAllListeners("click");\n' +
   '  t.removeAllListeners("right-click");\n' +
   '  t.removeAllListeners("double-click");\n' +
   '  if (!t.__mmxTrayMenu) {\n' +
   '    t.__mmxTrayMenu = createContextMenu();\n' +
   '    t.setContextMenu(t.__mmxTrayMenu);\n' +
   '  }\n' +
   '  t.on("click", () => {\n' +
   '    bringToFront();\n' +
   '  });\n' +
   '}',
   /t\.__mmxTrayMenu/],
]);

// 5) Login & onboarding windows are fixed-size on macOS (resizable: false). On
//    Linux a non-resizable window is also non-maximizable, so "maximize" does
//    nothing. Make them resizable. The match is scoped to each window factory
//    so it cannot hit the unrelated `resizable: false` options elsewhere in
//    the bundle (capture windows, popups, ...).
for (const [label, fn] of [["onboarding", "createOnboardingWindow"], ["login", "createLoginWindow"]]) {
  patchFile(BUNDLE, [
    [`${label} window resizable:false -> true`,
     new RegExp(`(async function ${fn}\\(([^)]*)\\) \\{)([\\s\\S]{0,400}?)resizable: false`),
     (_m, head, _args, mid) => `${head}${mid}resizable: true`,
     new RegExp(`async function ${fn}\\(([^)]*)\\) \\{[\\s\\S]{0,400}?resizable: true`)],
  ]);
}

// Computer Use is NOT supported on Linux in this package.
//
// Upstream 3.1.27 has an embedded Linux driver design (EMBEDDED_LINUX_COMPONENT,
// createCuaDriverRuntime({embedded:true})) but it is not wired into the desktop
// build: both the main process and the CUA child resolve the component through
// prepareInstalledPackagedComponent(), which rejects anything that is not
// darwin/win32, and the packaged release token and resources only cover
// darwin. Relaxing the per-module allowlists does not change that, so we do not
// pretend to enable the feature here. See AGENTS.md.

if (failures.length) {
  for (const f of failures) log("FAILED: " + f);
  log(`aborting: ${failures.length} required patch(es) could not be applied`);
  process.exit(1);
}
log(changed ? `done (${changed} transform(s))` : "no changes needed");

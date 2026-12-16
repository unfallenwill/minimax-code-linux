#!/usr/bin/env bash
# Native-addons stage 1 (offline): strip macOS/Windows-only packages and
# prebuilds from a node_modules tree, and stub the one macOS-only module that
# has no Linux equivalent. Pure filesystem work — no network, no npm.
#
# Companion modules:
#   scripts/lib_native_pkgs.sh   platform packages fetched from npm
#   scripts/lib_native_build.sh  addons compiled from source
#
# Survey of the bundled native modules (verified against Electron 38.3.0 =
# Node 22, ABI 139):
#   - @nut-tree/libnut-linux     : N-API prebuild, LOAD OK -> untouched.
#   - fs-native-extensions       : N-API prebuild, LOAD OK -> untouched.
#   - @nut-tree/node-mac-permissions : macOS-only TCC API -> STUB (below).
#   - Squirrel / Mantle          : live in Contents/Frameworks, never copied -> N/A.
#
# Ordering: install.sh runs the missing-platform-package sweep BEFORE this
# stage, so the darwin/win32 directories deleted here are still visible to the
# sweep and a newly bundled native dependency is still reported at build time.
#
# Scope: node_modules only. The mirrored runtime resources
# (resources/resources) are swept but never stripped — see the note below
# native_strip_macos.
# shellcheck shell=bash

# Delete every directory below <root> whose name carries a darwin/win32 segment
# (see _native_foreign_dir_args in lib_common.sh). -prune keeps the walk from
# descending into a directory it is about to delete.
# _native_strip_foreign_dirs <root>
_native_strip_foreign_dirs() {
  local root="$1"
  [ -d "$root" ] || return 0
  local -a args=()
  mapfile -t args < <(_native_foreign_dir_args)
  local d removed=0
  while IFS= read -r -d '' d; do
    rm -rf "$d" || true
    removed=$((removed + 1))
  done < <(find "$root" "${args[@]}" -prune -print0 2>/dev/null || true)
  if [ "$removed" -gt 0 ]; then
    info "stripped $removed macOS/Windows-only directory(ies) under $root"
  fi
  return 0
}

# Remove darwin/win32-only native packages and prebuilds from a node_modules tree.
# $1 = node_modules dir
native_strip_macos() {
  local nm="$1"
  [ -d "$nm" ] || return 0
  # Known packages the DMG bundles; kept explicit because each of them has a
  # Linux replacement installed by lib_native_pkgs.sh / lib_native_build.sh.
  rm -rf \
    "$nm"/node-screenshots-darwin-* \
    "$nm"/node-screenshots-win32-* \
    "$nm"/@mariozechner/clipboard-darwin-* \
    "$nm"/@mariozechner/clipboard-win32-* \
    "$nm"/@vscode/ripgrep-darwin-* \
    "$nm"/@vscode/ripgrep-win32-* \
    "$nm"/@nut-tree/node-mac-permissions \
    "$nm"/@nut-tree/libnut-darwin \
    "$nm"/@nut-tree/libnut-win32 \
    2>/dev/null || true
  # Generic sweep for everything else that can never load on Linux: platform
  # packages this build does not enumerate (@trycua/cua-driver-darwin-x64,
  # @ubjs/node-darwin-x64, @esbuild/darwin-x64), per-package prebuild
  # directories (bare-url/prebuilds/darwin-x64, bare-fs/prebuilds/win32-arm64)
  # and vendored native dirs (@earendil-works/pi-tui/native/darwin).
  _native_strip_foreign_dirs "$nm"
  # darwin/win32 .node binaries that sit directly inside a kept package.
  find "$nm" -type f \( -name '*darwin*.node' -o -name '*win32*.node' \) \
    -delete 2>/dev/null || true
  # node-pty ships prebuilds for every platform; we only want the linux ones.
  if [ -d "$nm/node-pty/prebuilds" ]; then
    find "$nm/node-pty/prebuilds" -mindepth 1 -maxdepth 1 \
      ! -name 'linux-*' -exec rm -rf {} + 2>/dev/null || true
  fi
  return 0
}

# NOTE: there is deliberately NO strip stage for the mirrored runtime resources
# (resources/resources), only the warning sweep
# (native_warn_missing_linux_resources). Those directories are validated
# embedded resources: mcode-tools' resource-manifest.mjs
# (validateEmbeddedResourceFiles) requires the directory to contain EXACTLY
# manifest.json plus the declared resources, and its manifest declares
# native/win32-{arm64,ia32,x64}/registry.node. Deleting the "dead" win32
# payloads makes mcode-tools fail to initialise at startup
# ("mcode-tools embedded output must contain only declared resources"), which
# takes the whole connector integration down. Same reasoning applies to the
# session-transfer and computer-use payload directories: nothing here is
# verified to tolerate a missing foreign-platform directory, so they are
# reported and left alone.

# Replace @nut-tree/node-mac-permissions with a no-op shim so require() resolves.
# (macOS TCC permission API has no Linux equivalent; return "granted" for all.)
# $1 = node_modules dir
native_stub_mac_permissions() {
  local nm="$1"
  local pkg="$nm/@nut-tree/node-mac-permissions"
  rm -rf "$pkg"; mkdir -p "$pkg"
  cat > "$pkg/package.json" <<'JSON'
{ "name": "@nut-tree/node-mac-permissions", "version": "0.0.0-shim", "main": "index.js" }
JSON
  cat > "$pkg/index.js" <<'JS'
// No-op shim (MiniMax Code Linux build). Any method call returns 0 (granted);
// any property access returns a callable, so callers never throw.
module.exports = new Proxy(function () { return 0; }, {
  get: () => function () { return 0; },
  apply: () => 0,
});
JS
}

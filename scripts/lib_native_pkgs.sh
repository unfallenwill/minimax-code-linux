#!/usr/bin/env bash
# Native-addons stage 2: platform packages that the macOS DMG omits and that
# upstream publishes on npm. Each installer reads the version to pin from the
# bundled main package (so SDK and native binary can never drift), skips when
# the Linux package is already present, and degrades to a warning (never a
# hard failure) when the fetch fails.
#
# A failed fetch is additionally recorded through native_degraded_note
# (lib_common.sh): "critical" for modules with no runtime fallback
# (@napi-rs/keyring), "optional" for the rest. install.sh writes the list into
# build-info.json and packaging/build.sh refuses to publish a build with a
# degraded critical feature.
#
# Shared helpers:
#   _native_pkg_version   read a package's version from its package.json
#   _native_fetch_pkg     `npm pack` + extract into place, atomically enough
#                         that a failed fetch never leaves a partial package
#
# Companion modules: lib_native_strip.sh (offline strip/stub) and
# lib_native_build.sh (addons compiled from source).
# shellcheck shell=bash

# native_degraded_note lives in lib_common.sh; keep these installers usable
# (degradation is then only logged, not recorded) if the library is sourced on
# its own.
if ! command -v native_degraded_note >/dev/null 2>&1; then
  native_degraded_note() { printf '[warn] degraded: %s\n' "$*" >&2; }
fi

# Read the version of the npm package at <dir> from its package.json.
# Echoes the version, or the empty string if it cannot be read.
_native_pkg_version() {
  node -e 'try{console.log(require(process.argv[1]+"/package.json").version)}catch(e){console.log("")}' "$1" 2>/dev/null || true
}

# Fetch an npm package tarball with `npm pack` and extract it into <dest>.
#   _native_fetch_pkg <name@version> <dest-dir> <consequence-note>
# The download happens in an isolated temp dir (never inside the target
# node_modules) and <dest> is removed again on any failure, so a broken fetch
# never leaves a half-populated package behind. Warns (with <note>) and
# returns non-zero on failure; never dies — callers degrade gracefully.
_native_fetch_pkg() {
  local spec="$1" dest="$2" note="$3"
  local work tgz rc=1
  work="$(mktemp -d)"
  tgz="$( cd "$work" && npm pack "$spec" 2>/dev/null | tail -1 || true )"
  if [ -n "$tgz" ] && [ -s "$work/$tgz" ]; then
    mkdir -p "$dest"
    if tar -xzf "$work/$tgz" -C "$dest" --strip-components=1; then
      rc=0
    fi
  fi
  rm -rf "$work"
  if [ "$rc" -ne 0 ]; then
    rm -rf "$dest"
    warn "Could not fetch $spec; $note"
  fi
  return "$rc"
}

# Install the Linux platform package for node-screenshots (napi-rs, ABI-stable).
# The DMG bundles only a darwin platform package; swap in the linux-<libc> one.
# $1 = node_modules dir, $2 = npm arch (x64)
native_swap_screenshots() {
  local nm="$1" arch="$2"
  local main="$nm/node-screenshots"
  [ -d "$main" ] || return 0
  local libc="${MMX_LIBC:-gnu}"                       # gnu (glibc) | musl (Alpine)
  local pkg="node-screenshots-linux-${arch}-${libc}"
  [ -d "$nm/$pkg" ] && { info "$pkg already present"; return 0; }
  local ver
  ver="$(_native_pkg_version "$main")"
  [ -n "$ver" ] || ver="0.2.8"
  info "Installing $pkg@$ver ..."
  if _native_fetch_pkg "$pkg@$ver" "$nm/$pkg" "screenshot capture may be unavailable"; then
    info "Installed $pkg"
  else
    native_degraded_note optional node-screenshots
  fi
  return 0
}

# Install the Linux platform package for @mariozechner/clipboard. Upstream ships
# only the darwin platform subpackage (clipboard-darwin-arm64 + darwin-universal)
# in the asar, so require('@mariozechner/clipboard') fails to find a binary on
# Linux. The Linux variant is optionalDependencies in the main package, so
# pull it from npm at the bundled main package's version.
# $1 = node_modules dir, $2 = npm arch (x64)
native_install_mariozechner_clipboard() {
  local nm="$1" arch="$2"
  local main="$nm/@mariozechner/clipboard"
  [ -d "$main" ] || { info "no @mariozechner/clipboard in $nm; skipping"; return 0; }
  local ver
  ver="$(_native_pkg_version "$main")"
  [ -n "$ver" ] || ver="0.3.9"
  local libc="${MMX_LIBC:-gnu}"
  local pkg="@mariozechner/clipboard-linux-${arch}-${libc}"
  [ -d "$nm/$pkg" ] && { info "$pkg already present"; return 0; }
  info "Installing $pkg@$ver ..."
  if _native_fetch_pkg "$pkg@$ver" "$nm/$pkg" "clipboard integration may be unavailable"; then
    info "Installed $pkg"
  else
    native_degraded_note optional "@mariozechner/clipboard"
  fi
  return 0
}

# Install the Linux platform package for @vscode/ripgrep. The DMG bundles only
# @vscode/ripgrep-darwin-{x64,arm64}; the linux binary has to come from npm.
# We pin to the same version that ships in the asar to keep any API surface in
# sync (@vscode/ripgrep is a thin wrapper that just spawns the bin/rg binary).
# $1 = node_modules dir, $2 = npm arch (x64)
native_install_vscode_ripgrep() {
  local nm="$1" arch="$2"
  local main="$nm/@vscode/ripgrep"
  [ -d "$main" ] || { info "no @vscode/ripgrep in $nm; skipping"; return 0; }
  local ver
  ver="$(_native_pkg_version "$main")"
  [ -n "$ver" ] || ver="1.18.0"
  local pkg="@vscode/ripgrep-linux-${arch}"
  [ -d "$nm/$pkg" ] && { info "$pkg already present"; return 0; }
  info "Installing $pkg@$ver ..."
  if _native_fetch_pkg "$pkg@$ver" "$nm/$pkg" "ripgrep-based search may be unavailable"; then
    info "Installed $pkg"
  else
    native_degraded_note optional "@vscode/ripgrep"
  fi
  return 0
}

# True when <dir> is a package directory that contains at least one *.node
# binary (any depth). Used to decide "already present" / "fetch worked".
_native_has_node_file() {
  local dir="$1"
  [ -d "$dir" ] || return 1
  find "$dir" -type f -name '*.node' -print -quit 2>/dev/null | grep -q .
}

# Install the Linux platform package for @napi-rs/keyring. The DMG bundles the
# JS-only main package plus an EMPTY @napi-rs/keyring-darwin-arm64, so
# require('@napi-rs/keyring') in
# local-runtime-v2/dist/service/model-access-extension/credentials/os-secret-store.adapter.js
# throws `secret_store_unavailable` on Linux. That adapter has no fallback, so
# model-access credential storage is dead without this package.
# $1 = node_modules dir, $2 = npm arch (x64)
native_install_napi_keyring() {
  local nm="$1" arch="$2"
  local main="$nm/@napi-rs/keyring"
  [ -d "$main" ] || { info "no @napi-rs/keyring in $nm; skipping"; return 0; }

  local ver
  ver="$(_native_pkg_version "$main")"
  [ -n "$ver" ] || ver="2.1.1"

  local libc="${MMX_LIBC:-gnu}"
  local pkg="@napi-rs/keyring-linux-${arch}-${libc}"
  local dir="$nm/$pkg"
  if _native_has_node_file "$dir"; then
    info "$pkg already present"; return 0
  fi

  info "Installing $pkg@$ver (model-access credential storage) ..."
  if _native_fetch_pkg "$pkg@$ver" "$dir" "model-access credential storage will be unavailable"; then
    if _native_has_node_file "$dir"; then
      info "Installed $pkg"
      return 0
    fi
    rm -rf "$dir"
    warn "$pkg contains no *.node binary; model-access credential storage will be unavailable"
  fi
  # No fallback exists: without this package the model-access credential store
  # throws secret_store_unavailable at runtime.
  native_degraded_note critical "@napi-rs/keyring"
  return 0
}

# Install the Linux platform package for esbuild. The DMG bundles esbuild plus
# @esbuild/darwin-{arm64,x64} only; without @esbuild/linux-<arch>,
# local-runtime-v2/dist/service/plugin-extension/workspace/esbuild-binary.js
# returns {ok:false, detail:"esbuild is unavailable ..."} and plugin workspace
# compilation is dead. The app ships unpacked (no asar), so the binary is used
# from its real path and needs the executable bit.
# $1 = node_modules dir, $2 = npm arch (x64)
native_install_esbuild_linux() {
  local nm="$1" arch="$2"
  local main="$nm/esbuild"
  [ -d "$main" ] || { info "no esbuild in $nm; skipping"; return 0; }

  local ver
  ver="$(_native_pkg_version "$main")"
  [ -n "$ver" ] || ver="0.25.12"

  local pkg="@esbuild/linux-${arch}"
  local dir="$nm/$pkg"
  if [ -f "$dir/bin/esbuild" ]; then
    info "$pkg already present"; return 0
  fi

  info "Installing $pkg@$ver (plugin workspace compilation) ..."
  if _native_fetch_pkg "$pkg@$ver" "$dir" "plugin workspace compilation will be unavailable"; then
    if [ -f "$dir/bin/esbuild" ]; then
      if chmod 0755 "$dir/bin/esbuild" 2>/dev/null; then
        info "Installed $pkg"
        return 0
      fi
      rm -rf "$dir"
      warn "could not mark $pkg/bin/esbuild executable; plugin workspace compilation will be unavailable"
      native_degraded_note optional esbuild
      return 0
    fi
    rm -rf "$dir"
    warn "$pkg is missing bin/esbuild; plugin workspace compilation will be unavailable"
  fi
  native_degraded_note optional esbuild
  return 0
}

# Install the Linux platform package for @ubjs/node (the N-API runtime backend
# of uniffi-bindgen-react-native). The DMG bundles the JS-only main package
# plus @ubjs/node-darwin-x64 only, and the main package resolves its native
# binding by platform, so without @ubjs/node-linux-<arch>-<libc> every
# uniffi-backed binding fails to load. Upstream publishes all platforms as
# optionalDependencies of the main package; pin to the bundled version.
# $1 = node_modules dir, $2 = npm arch (x64)
native_install_ubjs_node() {
  local nm="$1" arch="$2"
  local main="$nm/@ubjs/node"
  [ -d "$main" ] || { info "no @ubjs/node in $nm; skipping"; return 0; }

  local ver
  ver="$(_native_pkg_version "$main")"
  [ -n "$ver" ] || ver="0.31.0-3"

  local libc="${MMX_LIBC:-gnu}"
  local pkg="node-linux-${arch}-${libc}"
  local dir="$nm/@ubjs/$pkg"
  if _native_has_node_file "$dir"; then
    info "@ubjs/$pkg already present"; return 0
  fi

  info "Installing @ubjs/$pkg@$ver (uniffi N-API runtime) ..."
  if _native_fetch_pkg "@ubjs/$pkg@$ver" "$dir" "uniffi-backed bindings will be unavailable"; then
    if _native_has_node_file "$dir"; then
      info "Installed @ubjs/$pkg"
      return 0
    fi
    rm -rf "$dir"
    warn "@ubjs/$pkg contains no *.node binary; uniffi-backed bindings will be unavailable"
  fi
  native_degraded_note optional "@ubjs/node"
  return 0
}

# Build-time safety net: warn about bundled platform packages and prebuild
# directories that have no Linux counterpart, instead of failing silently at
# runtime. Upstream prunes optionalDependencies to the macOS host, so every
# new native dependency shows up here as a `*-darwin-*` / `*-win32-*` sibling
# with no `*-linux-<arch>` one.
#
# The sweep is generic: it walks <root> (up to 6 levels deep) and reports every
# directory whose name carries a `darwin`/`win32` segment and whose sibling
# `<base>-linux-<arch>` / `<base>-linux-<arch>-<libc>` (libc in gnu/musl) does
# not exist. That covers scoped packages (`@esbuild/darwin-x64` ->
# `@esbuild/linux-x64`), unscoped packages (`node-screenshots-darwin-x64` ->
# `node-screenshots-linux-x64-gnu`), per-package prebuild directories
# (`bare-url/prebuilds/darwin-x64` -> `bare-url/prebuilds/linux-x64`) and
# vendored native dirs (`@earendil-works/pi-tui/native/darwin`). The TARGET
# arch is used, never the arch in the directory name, and each prefix is
# reported at most once. Never fails the build.
#   _native_scan_foreign_dirs <root> <arch> <label>
_native_scan_foreign_dirs() {
  local root="$1" arch="$2" label="$3"
  [ -d "$root" ] || return 0
  local -a args=()
  mapfile -t args < <(_native_foreign_dir_args)
  local seen=" " dir parent parent_rel name rest seg head found ok candidate libc prefix rel
  while IFS= read -r -d '' dir; do
    [ "$dir" != "$root" ] || continue
    name="${dir##*/}"
    parent="${dir%/*}"
    # Split <name> on '-' and stop at the first darwin/win32 segment.
    head=""; found=0; rest="$name"
    while [ -n "$rest" ]; do
      case "$rest" in
        *-*) seg="${rest%%-*}"; rest="${rest#*-}" ;;
        *)   seg="$rest"; rest="" ;;
      esac
      if [ "$seg" = darwin ] || [ "$seg" = win32 ]; then found=1; break; fi
      head="${head:+$head-}$seg"
    done
    [ "$found" -eq 1 ] || continue

    parent_rel="${parent#"$root"}"
    parent_rel="${parent_rel#/}"
    if [ -n "$parent_rel" ]; then
      prefix="$parent_rel${head:+/$head}"
    else
      [ -n "$head" ] || continue
      prefix="$head"
    fi
    case "$seen" in *" $prefix "*) continue ;; esac
    seen="$seen$prefix "

    ok=0
    for libc in gnu musl; do
      # <head> carries no trailing '-', so re-add the separator when present;
      # an empty head (e.g. @esbuild/darwin-x64) yields @esbuild/linux-<arch>.
      for candidate in "${head:+$head-}linux-${arch}" "${head:+$head-}linux-${arch}-${libc}"; do
        if [ -d "$parent/$candidate" ]; then ok=1; fi
      done
    done
    if [ "$ok" -eq 1 ]; then continue; fi
    rel="${dir#"$root"}"
    rel="${rel#/}"
    warn "no Linux $label for $prefix (found $rel); features that need it will be unavailable on Linux"
  done < <(find "$root" -maxdepth 6 "${args[@]}" -prune -print0 2>/dev/null || true)
  return 0
}

# Sweep a node_modules tree for platform packages without a Linux counterpart.
# $1 = node_modules dir, $2 = npm arch (x64)
native_warn_missing_linux_platform_pkgs() {
  _native_scan_foreign_dirs "$1" "$2" "platform package"
}

# Sweep the mirrored runtime resources (resources/resources), where the DMG
# ships platform payload directories too (session-transfer/darwin-x64,
# computer-use/<version>/darwin-x64, mcode-tools/native/win32-*).
# $1 = resources/resources dir, $2 = npm arch (x64)
native_warn_missing_linux_resources() {
  _native_scan_foreign_dirs "$1" "$2" "build"
}

# Install the Linux Cua Driver native package used by the computer-use skill.
#
# The macOS DMG ships only @trycua/cua-driver-darwin-{x64,arm64}: npm prunes
# optionalDependencies to the host platform, so the Linux build is absent even
# though upstream PUBLISHES it. cua-driver's own optionalDependencies list all
# six platforms (linux-x64-gnu / linux-arm64-gnu / linux-*-musl included), and
# its resolveLibPath() already derives `linux-<arch>-<libc>` from
# process.platform + glibc, so no code change is needed on the SDK side -- the
# only missing piece is the native library itself.
#
# We pin the version to whatever the bundled darwin package declares, so the
# SDK and the native lib can never drift apart.
# $1 = node_modules dir, $2 = npm arch (x64)
native_install_cua_driver() {
  local nm="$1" arch="$2"
  local sdk="$nm/@trycua/cua-driver"
  [ -d "$sdk" ] || { info "no @trycua/cua-driver in $nm; skipping"; return 0; }

  local ver
  ver="$(_native_pkg_version "$sdk")"
  [ -n "$ver" ] || ver="0.22.1"

  local libc="${MMX_LIBC:-gnu}"
  local pkg="cua-driver-linux-${arch}-${libc}"
  local dir="$nm/@trycua/$pkg"
  if [ -f "$dir/libcua_driver_sdk.so" ] && [ -f "$dir/cua_driver_node_runtime.node" ]; then
    info "$pkg already present"; return 0
  fi

  info "Installing @trycua/$pkg@$ver (computer-use native driver) ..."
  local work ok=0
  work="$(mktemp -d)"
  if _native_fetch_pkg "@trycua/$pkg@$ver" "$work/package" "computer-use will be unavailable"; then
    if [ -f "$work/package/libcua_driver_sdk.so" ] && [ -f "$work/package/cua_driver_node_runtime.node" ]; then
      rm -rf "$dir"; mkdir -p "$dir"
      cp -a "$work/package/." "$dir/"
      chmod 0755 "$dir/libcua_driver_sdk.so" "$dir/cua_driver_node_runtime.node"
      info "@trycua/$pkg installed"
      ok=1
    else
      warn "@trycua/$pkg tarball is missing the expected native files"
    fi
  fi
  rm -rf "$work"
  # Computer Use is not supported on Linux (the app gates its component
  # discovery on darwin/win32), so a missing driver only costs dead weight.
  if [ "$ok" -ne 1 ]; then
    native_degraded_note optional "@trycua/cua-driver"
  fi
  return 0
}

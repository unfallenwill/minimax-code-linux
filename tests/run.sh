#!/usr/bin/env bash
# Offline regression tests for the destructive boundaries of the MiniMax Code
# Linux build pipeline. No network, no DMG, no GUI: every external effect is
# produced by stub commands on PATH and fixture files under a mktemp sandbox,
# so the suite is safe to run anywhere (also useful in CI).
#
#   tests/run.sh
#
# Covered:
#   1. install.sh argument/output validation refuses dangerous --install-dir
#      values (/, system dirs, $HOME, the repo and its ancestors, non-
#      directories) and bad --dmg usage, BEFORE any work runs.
#   2. install.sh builds into a sibling staging dir and atomically replaces an
#      old installation only on success (end-to-end, fully stubbed pipeline).
#   3. A mid-build failure (stubbed unzip) leaves the old installation byte-
#      for-byte intact and removes the staging directory.
#   4. publish_staged_dir unit behaviour, including the restore path when the
#      final rename fails (stubbed mv), and the mv -T no-nesting guarantee when
#      the destination appears mid-publish.
#   5. fetch_to_cache never publishes partial/empty/unvalidated downloads and
#      preserves a previous cache entry on failure; interruption leaves no temp
#      file and does not pollute the caller's traps.
#   6. Electron cache validation: a corrupt cached archive is detected and re-
#      downloaded; a valid one is reused without any network call.
#   7. The split native modules (lib_native_strip.sh / _pkgs.sh / _build.sh)
#      expose the API install.sh expects, and the strip/stub stage keeps its
#      behaviour on a synthetic node_modules tree; the generic darwin/win32
#      sweep (node_modules + resources/resources), the extended
#      missing-platform-package sweep (unscoped packages, nested prebuilds,
#      runtime resources), the @ubjs/node installer and the degradation
#      bookkeeping (build-info.json + critical-feature gate).
#   8. patch_linux.js: every required patch applies to the 3.1.27 bundle layout,
#      re-runs are idempotent, and a missing file or a drifted pattern fails the
#      build instead of shipping an unpatched app.
#   9. The launch checks reject broken native addons, invalid lifecycle records
#      and processes that exit just after reporting ready, all without Xvfb.
#  10. The test run itself does not dirty the repository (git status snapshot).
set -u
cd "$(dirname "$0")/.."
ROOT="$(pwd)"

for cmd in bash python3 node unzip mktemp timeout; do
  command -v "$cmd" >/dev/null 2>&1 || { echo "tests: missing command: $cmd" >&2; exit 2; }
done

PASS=0 FAIL=0
pass() { PASS=$((PASS + 1)); printf 'ok   - %s\n' "$*"; }
fl()   { FAIL=$((FAIL + 1)); printf 'FAIL - %s\n' "$*"; }
run_case() { # run_case <name> <function...>
  local name="$1"; shift
  if "$@"; then pass "$name"; else fl "$name"; fi
}
expect_die() { # expect_die <name> <stderr-pattern> <cmd...>
  local name="$1" pattern="$2"; shift 2
  local out rc
  out="$("$@" 2>&1 1>/dev/null)"; rc=$?
  if [ "$rc" -ne 0 ] && printf '%s\n' "$out" | grep -q "$pattern"; then
    pass "$name"
  else
    fl "$name"
    printf '%s\n' "$out" | sed 's/^/       /' >&2
  fi
}
assert_ok()  { [ "$1" -eq 0 ] && [ "$2" -eq 0 ]; }   # helper for command -v style checks

SBOX="$(mktemp -d /tmp/minimax-code-tests.XXXXXX)"
trap 'rm -rf "$SBOX"' EXIT

# Snapshot for the final check that the test run did not dirty the repository.
REPO_STATUS_BEFORE="$(git -C "$ROOT" status --porcelain 2>/dev/null || true)"
case_repo_untouched() {
  local now
  now="$(git -C "$ROOT" status --porcelain 2>/dev/null || true)"
  [ "$now" = "$REPO_STATUS_BEFORE" ]
}

REAL_MV="$(command -v mv)"
REAL_UNZIP="$(command -v unzip)"

# ---- Sandbox assembly --------------------------------------------------------
mkdir -p "$SBOX/stub-bin" "$SBOX/stub-unzip" "$SBOX/stub-mv" "$SBOX/out"
cp "$ROOT/tests/stubs/curl" "$SBOX/stub-bin/curl"
cp "$ROOT/tests/stubs/7z" "$SBOX/stub-bin/7z"
cp "$ROOT/tests/stubs/7z" "$SBOX/stub-bin/7zz"   # seven_zip_pick prefers 7zz
cp "$ROOT/tests/stubs/unzip-fail" "$SBOX/stub-unzip/unzip"
cp "$ROOT/tests/stubs/mv-block-first" "$SBOX/stub-mv/mv"
chmod +x "$SBOX/stub-bin/"* "$SBOX/stub-unzip/unzip" "$SBOX/stub-mv/mv"

ELECTRON_ZIP="$SBOX/electron-fixture.zip"
python3 "$ROOT/tests/fixtures/make_electron_zip.py" "$ELECTRON_ZIP" >/dev/null

: > "$SBOX/curl-pipeline.log"
: > "$SBOX/curl-units.log"

# A fake repository root for install.sh's ROOT-dependent lookups: the REAL
# asar extractor script plus a fake @electron/asar module (no npm/network).
FAKEROOT="$SBOX/fakeroot"
mkdir -p "$FAKEROOT/scripts" "$FAKEROOT/build/asar-tools/node_modules/@electron/asar"
cp "$ROOT/scripts/asar_extract.js" "$FAKEROOT/scripts/asar_extract.js"
cp "$ROOT/tests/fixtures/fake_asar/package.json" \
   "$FAKEROOT/build/asar-tools/node_modules/@electron/asar/package.json"
cp "$ROOT/tests/fixtures/fake_asar/index.js" \
   "$FAKEROOT/build/asar-tools/node_modules/@electron/asar/index.js"

printf 'stub-dmg\n' > "$SBOX/fake.dmg"

# ============================================================================
# Group 1: argument / output-directory validation (before any work runs)
# ============================================================================
t_val() { bash "$ROOT/install.sh" "$@"; }
expect_die "1a rejects --install-dir /" \
  "refusing unsafe path '/'" t_val --dmg "$SBOX/fake.dmg" --install-dir /
expect_die "1b rejects --install-dir \$HOME" \
  "refusing unsafe path" t_val --dmg "$SBOX/fake.dmg" --install-dir "${HOME:-/root}"
expect_die "1c rejects --install-dir <repo root>" \
  "would delete the repository" t_val --dmg "$SBOX/fake.dmg" --install-dir "$ROOT"
expect_die "1d rejects an ancestor of the repo" \
  "would delete the repository" t_val --dmg "$SBOX/fake.dmg" --install-dir "$(dirname "$ROOT")"
expect_die "1e rejects system dir /usr" \
  "refusing unsafe system path '/usr'" t_val --dmg "$SBOX/fake.dmg" --install-dir /usr
printf 'not a dir\n' > "$SBOX/plain-file"
expect_die "1f rejects an existing non-directory" \
  "not a directory" t_val --dmg "$SBOX/fake.dmg" --install-dir "$SBOX/plain-file"
expect_die "1f2 rejects tracked repo dirs (scripts/)" \
  "inside the repository" t_val --dmg "$SBOX/fake.dmg" --install-dir "$ROOT/scripts"
expect_die "1f3 rejects the repo build dir itself" \
  "inside the repository" t_val --dmg "$SBOX/fake.dmg" --install-dir "$ROOT/build"
expect_die "1g rejects missing --dmg value" \
  "requires a path argument" t_val --dmg
expect_die "1h rejects missing --install-dir value" \
  "requires a directory argument" t_val --install-dir
expect_die "1i rejects unknown argument" \
  "Unknown argument" t_val --bogus x
expect_die "1j rejects nonexistent --dmg file" \
  "file not found" t_val --dmg "$SBOX/nope.dmg" --install-dir "$SBOX/out/app-validate"
[ ! -e "$SBOX/out/app-validate" ] && pass "1k nothing created for rejected runs" \
  || fl "1k nothing created for rejected runs"
[ -d / ] && [ -d "$ROOT/scripts" ] && pass "1l critical paths untouched" \
  || fl "1l critical paths untouched"

# ============================================================================
# Group 2: full pipeline (stubbed 7z/curl/asar) — staging + atomic publish
# ============================================================================
case_pipeline_success() {
  mkdir -p "$SBOX/out/app"
  echo "previous install" > "$SBOX/out/app/old-install.marker"
  # shellcheck disable=SC2016
  if env \
      PATH="$SBOX/stub-bin:$PATH" \
      ROOT="$FAKEROOT" \
      MMX_CACHE_DIR="$SBOX/cache" \
      MMX_TEST_CURL_LOG="$SBOX/curl-pipeline.log" \
      MMX_TEST_SERVE_FILE="$ELECTRON_ZIP" \
      bash "$ROOT/install.sh" --dmg "$SBOX/fake.dmg" --install-dir "$SBOX/out/app" \
      >"$SBOX/install-success.log" 2>&1; then
    :
  else
    echo "install.sh exited non-zero; log:" >&2
    tail -30 "$SBOX/install-success.log" >&2
    return 1
  fi
  local app="$SBOX/out/app"
  [ -x "$app/start.sh" ]            || { echo "start.sh missing/not exec" >&2; return 1; }
  [ -x "$app/electron" ]            || { echo "electron missing/not exec" >&2; return 1; }
  [ -f "$app/build-info.json" ]     || { echo "build-info.json missing" >&2; return 1; }
  grep -q '"upstream_version": "9.9.9"' "$app/build-info.json" \
                                    || { echo "wrong upstream version" >&2; return 1; }
  grep -q '"electron_version": "38.3.0"' "$app/build-info.json" \
                                    || { echo "wrong electron version" >&2; return 1; }
  grep -q '"minimax-code"' "$app/resources/app/package.json" \
                                    || { echo "patch_linux did not rewrite package name" >&2; return 1; }
  # The main entry is package.json#main, i.e. the bundle - not dist/main/index.js.
  local main_entry
  main_entry="$(node -e 'console.log(require(process.argv[1]).main)' "$app/resources/app/package.json")"
  [ "$main_entry" = "dist/main/bundle/index.cjs" ] \
                                    || { echo "unexpected main entry: $main_entry" >&2; return 1; }
  grep -q '__mmxLinuxElectron.app, "isPackaged"' "$app/resources/app/$main_entry" \
                                    || { echo "patch_linux did not patch the main entry" >&2; return 1; }
  grep -q 't.setContextMenu(t.__mmxTrayMenu)' "$app/resources/app/$main_entry" \
                                    || { echo "patch_linux did not register the tray menu" >&2; return 1; }
  ! grep -q 'popUpContextMenu' "$app/resources/app/$main_entry" \
                                    || { echo "patch_linux left the right-click popup in place" >&2; return 1; }
  [ "$(grep -c 'resizable: true' "$app/resources/app/$main_entry")" -eq 2 ] \
                                    || { echo "patch_linux did not make login/onboarding resizable" >&2; return 1; }
  [ -f "$app/resources/resources/pptx-core/runtime.json" ] \
                                    || { echo "runtime resources not staged" >&2; return 1; }
  node -e 'const j = require(process.argv[1]); if (!Array.isArray(j.degraded_features)) process.exit(1)' \
      "$app/build-info.json" \
                                    || { echo "build-info.json has no degraded_features array" >&2; return 1; }
  [ ! -e "$app/old-install.marker" ] || { echo "old install not replaced" >&2; return 1; }
  # no staging / backup leftovers in the output parent
  if find "$SBOX/out" -maxdepth 1 \( -name '.minimax-code-staging.*' -o -name '.mmx-publish-old.*' \) \
      | grep -q .; then
    echo "staging leftovers in $(dirname "$app")" >&2; return 1
  fi
  # exactly one download happened (the electron zip), and the cache entry is a
  # valid zip
  [ "$(wc -l < "$SBOX/curl-pipeline.log")" -eq 1 ] \
                                    || { echo "unexpected curl call count" >&2; return 1; }
  unzip -tqq "$SBOX/cache/electron/electron-v38.3.0-linux-x64.zip" >/dev/null 2>&1 \
                                    || { echo "cached electron zip invalid" >&2; return 1; }
  return 0
}
run_case "2  pipeline publishes staged build, replacing old install" case_pipeline_success

# The same bundle shape the fake asar serves, written into a temp app dir.
bundle_fixture() {
  node -e 'process.stdout.write(require(process.argv[1]).BUNDLE)' \
    "$ROOT/tests/fixtures/fake_asar/index.js"
}

write_bundle_app() { # write_bundle_app <app-dir>
  local app="$1"
  mkdir -p "$app/dist/main/bundle" || return 1
  printf '{"name":"@mmx-agent/electron","version":"9.9.9-test","main":"dist/main/bundle/index.cjs"}\n' \
    > "$app/package.json" || return 1
  bundle_fixture > "$app/dist/main/bundle/index.cjs" || return 1
}

case_bundled_runtime() {
  local app="$SBOX/bundled-app" entry="dist/main/bundle/index.cjs"
  write_bundle_app "$app" || return 1
  printf 'if (shouldUseDevNativeSqlite({ kind: "compiled" }, require("electron").app)) throw Error("unexpected rebuild");\n' \
    >> "$app/$entry" || return 1
  node scripts/patch_linux.js "$app" 2>"$SBOX/bundle.log" || { cat "$SBOX/bundle.log" >&2; return 1; }
  cp "$app/$entry" "$SBOX/once.cjs" || return 1
  node scripts/patch_linux.js "$app" 2>>"$SBOX/bundle.log" || return 1
  cmp "$app/$entry" "$SBOX/once.cjs" || return 1
  node - "$app/$entry" <<'JS'
const electron = { app: { isPackaged: false, getAppPath: () => "/opt/minimax-code/resources/app" } };
const source = require("node:fs").readFileSync(process.argv[2], "utf8");
require("node:vm").runInNewContext(source, {
  require: id => id === "electron" ? electron : require(id),
});
if (!electron.app.isPackaged) throw Error("isPackaged was not forced");
JS
}
run_case "2a bundled runtime uses packaged resources and prebuilt SQLite on repeat patch" case_bundled_runtime

case_is_packaged_guard() {
  local app="$SBOX/guard-app" entry="dist/main/bundle/index.cjs"
  write_bundle_app "$app" || return 1
  node scripts/patch_linux.js "$app" 2>"$SBOX/guard.log" || return 1
  # ELECTRON_RUN_AS_NODE: require("electron") is a path string and electron.app
  # is undefined, so loading the patched bundle must not throw.
  node - "$app/$entry" <<'JS'
const source = require("node:fs").readFileSync(process.argv[2], "utf8");
require("node:vm").runInNewContext(source, {
  require: id => id === "electron" ? "/opt/minimax-code/electron" : require(id),
});
JS
}
run_case "2a2 isPackaged patch is safe under ELECTRON_RUN_AS_NODE" case_is_packaged_guard

case_required_patches() {
  local app="$SBOX/patch-app" b
  write_bundle_app "$app" || return 1
  b="$app/dist/main/bundle/index.cjs"
  node scripts/patch_linux.js "$app" 2>"$SBOX/patch.log" || { cat "$SBOX/patch.log" >&2; return 1; }
  cp -r "$app" "$SBOX/patch-once" || return 1
  node scripts/patch_linux.js "$app" 2>>"$SBOX/patch.log" || return 1
  diff -r "$app" "$SBOX/patch-once" || return 1
  grep -q '"name": "minimax-code"' "$app/package.json" || { echo "package name not rewritten" >&2; return 1; }
  grep -q '__mmxLinuxElectron.app, "isPackaged"' "$b" || { echo "isPackaged guard missing" >&2; return 1; }
  grep -q 't.setContextMenu(t.__mmxTrayMenu)' "$b" || { echo "tray menu not registered" >&2; return 1; }
  ! grep -q 'setContextMenu(null)' "$b" || { echo "tray still calls setContextMenu(null)" >&2; return 1; }
  ! grep -q 'popUpContextMenu' "$b" || { echo "right-click popup left in place" >&2; return 1; }
  grep -q 'if (!t.__mmxTrayMenu) {' "$b" || { echo "tray menu is not registered only once" >&2; return 1; }
  [ "$(grep -c 'resizable: true' "$b")" -eq 2 ] || { echo "expected exactly two resizable windows" >&2; return 1; }
  grep -q 'function createCaptureWindow() { return { resizable: false }; }' "$b" \
    || { echo "an unrelated fixed-size window was modified" >&2; return 1; }
  return 0
}
run_case "2b every required patch applies to the bundle and is idempotent" case_required_patches

case_required_patch_failure() {
  local app="$SBOX/patch-fail" app2="$SBOX/patch-fail2"
  write_bundle_app "$app" || return 1
  # Upstream drift: the tray call disappears -> the build must fail, not ship.
  sed -i 's/t\.setContextMenu(null);//' "$app/dist/main/bundle/index.cjs"
  if node scripts/patch_linux.js "$app" >"$SBOX/patch-fail.log" 2>&1; then
    echo "patch_linux succeeded although a required pattern was missing" >&2; return 1
  fi
  grep -q 'pattern not found' "$SBOX/patch-fail.log" \
    || { echo "wrong failure reason" >&2; cat "$SBOX/patch-fail.log" >&2; return 1; }
  # A missing bundle is a failure too.
  mkdir -p "$app2" && printf '{"name":"@mmx-agent/electron"}\n' > "$app2/package.json"
  if node scripts/patch_linux.js "$app2" >"$SBOX/patch-fail2.log" 2>&1; then
    echo "patch_linux succeeded without a bundle" >&2; return 1
  fi
  grep -q 'file not found' "$SBOX/patch-fail2.log" || { echo "wrong failure reason" >&2; return 1; }
  return 0
}
run_case "2c a missing required patch target fails the build" case_required_patch_failure

# ============================================================================
# Group 3: mid-build failure keeps the old installation intact
# ============================================================================
case_pipeline_failure_preserves_old() {
  local app="$SBOX/out/app"
  echo "sentinel-B" > "$app/sentinel-B"
  local before
  before="$(cd "$app" && find . -type f | sort | xargs sha256sum | sha256sum)"
  # shellcheck disable=SC2016
  if env \
      PATH="$SBOX/stub-unzip:$SBOX/stub-bin:$PATH" \
      MMX_TEST_REAL_UNZIP="$REAL_UNZIP" \
      ROOT="$FAKEROOT" \
      MMX_CACHE_DIR="$SBOX/cache" \
      MMX_TEST_CURL_LOG="$SBOX/curl-pipeline.log" \
      MMX_TEST_SERVE_FILE="$ELECTRON_ZIP" \
      bash "$ROOT/install.sh" --dmg "$SBOX/fake.dmg" --install-dir "$SBOX/out/app" \
      >"$SBOX/install-failure.log" 2>&1; then
    echo "expected the stubbed-unzip run to fail" >&2
    return 1
  fi
  grep -q "Electron unzip failed" "$SBOX/install-failure.log" \
    || { echo "failed for the wrong reason; log:" >&2; tail -30 "$SBOX/install-failure.log" >&2; return 1; }
  local after
  after="$(cd "$app" && find . -type f | sort | xargs sha256sum | sha256sum)"
  [ "$before" = "$after" ] || { echo "old install changed by failed run" >&2; return 1; }
  [ -f "$app/sentinel-B" ] || { echo "sentinel lost" >&2; return 1; }
  if find "$SBOX/out" -maxdepth 1 \( -name '.minimax-code-staging.*' -o -name '.mmx-publish-old.*' \) \
      | grep -q .; then
    echo "failed run left staging leftovers" >&2; return 1
  fi
  return 0
}
run_case "3  failed build leaves old install byte-identical, cleans staging" \
  case_pipeline_failure_preserves_old

# ============================================================================
# Group 4: publish_staged_dir unit behaviour
# ============================================================================
case_pub_replace() {
  (
    set -u
    . "$ROOT/scripts/lib_common.sh"
    local d="$SBOX/pub1"
    rm -rf "$d"; mkdir -p "$d/final" "$d/stage"
    echo old > "$d/final/marker"; echo new > "$d/stage/new"
    publish_staged_dir "$d/stage" "$d/final" || exit 1
    [ "$(cat "$d/final/new")" = new ] || exit 1
    [ ! -e "$d/final/marker" ] || exit 1
    [ ! -e "$d/stage" ] || exit 1
    ! ls -A "$d" | grep -q 'mmx-publish-old' || exit 1
    exit 0
  )
}
case_pub_fresh() {
  (
    set -u
    . "$ROOT/scripts/lib_common.sh"
    local d="$SBOX/pub2"
    rm -rf "$d"; mkdir -p "$d/stage"
    echo new > "$d/stage/new"
    publish_staged_dir "$d/stage" "$d/final" || exit 1
    [ "$(cat "$d/final/new")" = new ] || exit 1
    exit 0
  )
}
case_pub_missing_staging() {
  (
    set -u
    . "$ROOT/scripts/lib_common.sh"
    local d="$SBOX/pub3"
    rm -rf "$d"; mkdir -p "$d/final"
    echo old > "$d/final/marker"
    publish_staged_dir "$d/absent" "$d/final" && exit 1
    [ "$(cat "$d/final/marker")" = old ] || exit 1
    exit 0
  )
}
case_pub_restore_on_mv_failure() {
  (
    set -u
    . "$ROOT/scripts/lib_common.sh"
    local d="$SBOX/pub4"
    rm -rf "$d"; mkdir -p "$d/final" "$d/stage"
    echo old > "$d/final/marker"; echo new > "$d/stage/new"
    export MMX_TEST_BLOCK_MV_SRC="$d/stage"
    export MMX_TEST_REAL_MV="$REAL_MV"
    PATH="$SBOX/stub-mv:$PATH" publish_staged_dir "$d/stage" "$d/final" && exit 1
    [ "$(cat "$d/final/marker")" = old ] || exit 1   # old tree restored
    [ -e "$d/stage" ] || exit 1                       # staging left for caller cleanup
    ! ls -A "$d" | grep -q 'mmx-publish-old' || exit 1
    exit 0
  )
}
# Regression: if <final-dir> appears between the backup rename and the publish
# rename (concurrent publisher), plain mv would nest the staging tree inside
# the existing destination (final/stage/...). mv -T must make the publish fail
# instead of nesting, and the old tree must stay intact in its backup slot.
case_pub_no_nesting_when_dest_appears() {
  (
    set -u
    . "$ROOT/scripts/lib_common.sh"
    local d="$SBOX/pub5"
    rm -rf "$d"; mkdir -p "$d/final" "$d/stage"
    echo old > "$d/final/marker"; echo new > "$d/stage/new"
    # Stub mv: the backup move (final -> old) passes through and then a
    # concurrent publisher re-creates the destination; the publish move
    # (stage -> final) also passes through, so without mv -T it would nest
    # staging inside the existing destination.
    mkdir -p "$SBOX/stub-race-mv"
    cat > "$SBOX/stub-race-mv/mv" <<STUB
#!/bin/sh
if [ "\$1" = -T ] && [ "\$3" = "$d/stage" ]; then
  exec "$REAL_MV" "\$@"
fi
if [ "\$1" = -T ] && [ "\$2" = "$d/final" ]; then
  "$REAL_MV" "\$@" || exit \$?
  if [ ! -e "$d/.raced" ]; then
    touch "$d/.raced"   # only the first move is raced by the publisher
    mkdir "$d/final"
    echo concurrent > "$d/final/racer"   # non-empty: rename cannot replace it
  fi
  exit 0
fi
exec "$REAL_MV" "\$@"
STUB
    chmod +x "$SBOX/stub-race-mv/mv"
    PATH="$SBOX/stub-race-mv:$PATH" publish_staged_dir "$d/stage" "$d/final" && exit 1
    # The racer's tree must be intact, not clobbered, and our staging tree
    # must NOT have been nested inside it (that is what plain mv would do).
    [ "$(cat "$d/final/racer")" = concurrent ] || exit 1
    [ ! -e "$d/final/stage" ] || exit 1
    [ -e "$d/stage" ] || exit 1                       # staging left for caller cleanup
    # The old tree was not destroyed: it lives in the backup dir whose real
    # path publish_staged_dir reports in its warning.
    local backup
    backup="$(ls -d "$d"/.mmx-publish-old.* 2>/dev/null | head -1)"
    [ -n "$backup" ] || exit 1
    [ "$(cat "$backup/marker")" = old ] || exit 1
    exit 0
  )
}
run_case "4a publish replaces existing dir, consumes staging"      case_pub_replace
run_case "4b publish creates missing dir"                          case_pub_fresh
run_case "4c publish fails cleanly when staging is missing"        case_pub_missing_staging
run_case "4d publish restores old dir when final rename fails"     case_pub_restore_on_mv_failure
run_case "4e publish refuses to nest when dest appears mid-publish" case_pub_no_nesting_when_dest_appears

# ============================================================================
# Group 5: fetch_to_cache — partial/empty downloads never pollute the cache
# ============================================================================
case_fetch_units() {
  (
    set -u
    . "$ROOT/scripts/lib_common.sh"
    local d="$SBOX/fetch"
    rm -rf "$d"; mkdir -p "$d"
    export PATH="$SBOX/stub-bin:$PATH"
    export MMX_TEST_CURL_LOG="$SBOX/curl-units.log"
    unset MMX_TEST_SERVE_FILE

    fetch_to_cache "https://unit.test/ok" "$d/dest1" || exit 1
    [ "$(cat "$d/dest1")" = "payload-of https://unit.test/ok" ] || exit 1

    fetch_to_cache "https://unit.test/fail" "$d/dest2" && exit 1
    [ ! -e "$d/dest2" ] || exit 1

    echo keepme > "$d/dest3"
    fetch_to_cache "https://unit.test/fail" "$d/dest3" && exit 1
    [ "$(cat "$d/dest3")" = keepme ] || exit 1

    fetch_to_cache "https://unit.test/empty" "$d/dest4" && exit 1
    [ ! -e "$d/dest4" ] || exit 1

    # Verifier hook: a download that fails validation must not replace the
    # previous cache entry.
    echo keepme > "$d/dest5"
    fetch_to_cache "https://unit.test/ok" "$d/dest5" false && exit 1
    [ "$(cat "$d/dest5")" = keepme ] || exit 1
    fetch_to_cache "https://unit.test/ok" "$d/dest5" test -s || exit 1
    [ "$(cat "$d/dest5")" = "payload-of https://unit.test/ok" ] || exit 1

    # The caller's traps must be untouched and no temp file may survive.
    caller_trap_ran=0
    trap 'caller_trap_ran=1; trap - EXIT INT TERM' EXIT INT TERM
    fetch_to_cache "https://unit.test/fail" "$d/dest6" && : # ignore rc
    rc=$?
    trap - EXIT INT TERM
    [ "$caller_trap_ran" -eq 0 ] || { echo "fetch_to_cache polluted caller traps" >&2; exit 1; }
    [ "$rc" -ne 0 ] || exit 1

    ! ls -A "$d" | grep -qE '\.(tmp\.|fetch-to-cache\.)' || exit 1   # no temp-file leftovers
    exit 0
  )
}
run_case "5  fetch_to_cache: validated atomic publish, old entry preserved on failure, no trap pollution" case_fetch_units

# ============================================================================
# Group 6: Electron cache validation
# ============================================================================
case_electron_cache() {
  (
    set -u
    . "$ROOT/scripts/lib_common.sh"
    . "$ROOT/scripts/lib_electron.sh"
    local d="$SBOX/electron-cache"
    rm -rf "$d"; mkdir -p "$d/cache/electron"
    export PATH="$SBOX/stub-bin:$PATH"           # stub curl; REAL unzip
    export MMX_TEST_CURL_LOG="$d/curl.log"
    export MMX_TEST_SERVE_FILE="$ELECTRON_ZIP"
    export MMX_CACHE_DIR="$d/cache"

    : > "$d/curl.log"
    echo garbage > "$d/cache/electron/electron-v9.9.9-linux-x64.zip"
    electron_install 9.9.9 x64 "$d/dest1" || exit 1
    [ -x "$d/dest1/electron" ] || exit 1
    unzip -tqq "$d/cache/electron/electron-v9.9.9-linux-x64.zip" >/dev/null 2>&1 || exit 1
    [ "$(wc -l < "$d/curl.log")" -eq 1 ] || exit 1   # corrupt cache was re-fetched

    : > "$d/curl.log"
    rm -rf "$d/dest2"
    electron_install 9.9.9 x64 "$d/dest2" || exit 1
    [ -x "$d/dest2/electron" ] || exit 1
    [ ! -s "$d/curl.log" ] || exit 1                 # valid cache: no download at all
    exit 0
  )
}
run_case "6  electron cache: corrupt archive re-downloaded, valid reused offline" \
  case_electron_cache

# ============================================================================
# Group 7: split native modules — API surface + strip/stub behaviour
# ============================================================================
case_native_modules() {
  (
    set -u
    . "$ROOT/scripts/lib_common.sh"
    . "$ROOT/scripts/lib_native_strip.sh"
    . "$ROOT/scripts/lib_native_pkgs.sh"
    . "$ROOT/scripts/lib_native_build.sh"
    local fn
    for fn in native_strip_macos \
              native_stub_mac_permissions \
              native_swap_screenshots native_install_mariozechner_clipboard \
              native_install_vscode_ripgrep native_install_cua_driver \
              native_install_napi_keyring native_install_esbuild_linux \
              native_install_ubjs_node \
              native_warn_missing_linux_platform_pkgs \
              native_warn_missing_linux_resources \
              native_install_better_sqlite3 \
              native_install_node_pty_linux native_build_session_transfer_client; do
      [ "$(type -t "$fn")" = function ] || { echo "missing function: $fn" >&2; exit 1; }
    done
    local nm="$SBOX/nm"
    rm -rf "$nm"
    mkdir -p "$nm/node-screenshots-darwin-x64" \
             "$nm/node-screenshots-win32-x64-msvc" \
             "$nm/@mariozechner/clipboard-darwin-arm64" \
             "$nm/@vscode/ripgrep-darwin-x64" \
             "$nm/@nut-tree/libnut-darwin" \
             "$nm/@nut-tree/libnut-linux" \
             "$nm/@nut-tree/node-mac-permissions" \
             "$nm/node-pty/prebuilds/darwin-x64" \
             "$nm/node-pty/prebuilds/linux-x64"
    echo x > "$nm/node-pty/prebuilds/linux-x64/pty.node"
    echo x > "$nm/node-pty/prebuilds/darwin-x64/pty.node"

    native_strip_macos "$nm" || exit 1
    native_stub_mac_permissions "$nm" || exit 1

    [ ! -e "$nm/node-screenshots-darwin-x64" ] || exit 1
    [ ! -e "$nm/node-screenshots-win32-x64-msvc" ] || exit 1
    [ ! -e "$nm/@mariozechner/clipboard-darwin-arm64" ] || exit 1
    [ ! -e "$nm/@vscode/ripgrep-darwin-x64" ] || exit 1
    [ ! -e "$nm/@nut-tree/libnut-darwin" ] || exit 1
    [ ! -e "$nm/node-pty/prebuilds/darwin-x64" ] || exit 1
    [ -f "$nm/node-pty/prebuilds/linux-x64/pty.node" ] || exit 1   # linux kept
    [ -d "$nm/@nut-tree/libnut-linux" ] || exit 1                  # N-API prebuild kept
    node -e '
      const m = require(process.argv[1]);
      if (typeof m.anything !== "function") process.exit(1);
      if (m.call() !== 0) process.exit(1);
    ' "$nm/@nut-tree/node-mac-permissions" || { echo "mac-permissions shim broken" >&2; exit 1; }
    exit 0
  )
}
run_case "7 native modules expose the expected API + strip/stub" \
  case_native_modules

# ----------------------------------------------------------------------------
# Group 7b: @napi-rs/keyring + esbuild Linux platform packages (fully offline).
# Every npm call is a stub on PATH; MMX_TEST_NPM_MODE selects its behaviour and
# MMX_TEST_NPM_MARK records that it was invoked at all.
# ----------------------------------------------------------------------------
mk_npm_stub() { # mk_npm_stub <dir>
  local d="$1"
  mkdir -p "$d"
  cat > "$d/npm" <<'STUB'
#!/bin/sh
# Offline `npm pack <spec>` stub. Builds a tiny tarball in the CWD.
[ "${1:-}" = pack ] || exit 1
: > "${MMX_TEST_NPM_MARK:?}"
[ "${MMX_TEST_NPM_MODE:-fail}" = fail ] && exit 1
tmp="$(mktemp -d)"
mkdir -p "$tmp/package"
printf '{"name":"%s","version":"0.0.0"}\n' "$2" > "$tmp/package/package.json"
case "${MMX_TEST_NPM_MODE}" in
  node) echo x > "$tmp/package/keyring.linux-x64-gnu.node" ;;
  bin)  mkdir -p "$tmp/package/bin"
        printf '#!/bin/sh\n' > "$tmp/package/bin/esbuild"
        chmod 0644 "$tmp/package/bin/esbuild" ;;
esac
tar -czf stub-pkg.tgz -C "$tmp" package || exit 1
rm -rf "$tmp"
echo stub-pkg.tgz
STUB
  chmod +x "$d/npm"
}

case_native_pkgs_keyring_esbuild() {
  (
    set -u
    . "$ROOT/scripts/lib_common.sh"
    . "$ROOT/scripts/lib_native_pkgs.sh"
    local stub="$SBOX/stub-npm"
    mk_npm_stub "$stub"
    export PATH="$stub:$PATH"
    export MMX_TEST_NPM_MARK="$SBOX/npm-invoked.mark"
    unset MMX_LIBC || true

    # --- main package missing => no-op, npm never touched -------------------
    local nm="$SBOX/nm-pkgs-empty"
    rm -rf "$nm"; mkdir -p "$nm"
    : > "$MMX_TEST_NPM_MARK"
    native_install_napi_keyring "$nm" x64 >"$SBOX/kr-empty.log" 2>&1 || exit 1
    native_install_esbuild_linux  "$nm" x64 >>"$SBOX/kr-empty.log" 2>&1 || exit 1
    [ ! -s "$MMX_TEST_NPM_MARK" ] || { echo "npm called with no main package" >&2; exit 1; }
    [ -z "$(ls -A "$nm")" ] || { echo "no-op run created files" >&2; exit 1; }

    # --- already present => no npm call ------------------------------------
    local nm2="$SBOX/nm-pkgs-present"
    rm -rf "$nm2"
    mkdir -p "$nm2/@napi-rs/keyring" "$nm2/@napi-rs/keyring-linux-x64-gnu" \
             "$nm2/esbuild" "$nm2/@esbuild/linux-x64/bin"
    printf '{"name":"@napi-rs/keyring","version":"2.1.1"}\n' > "$nm2/@napi-rs/keyring/package.json"
    printf '{"name":"esbuild","version":"0.25.12"}\n'         > "$nm2/esbuild/package.json"
    echo x > "$nm2/@napi-rs/keyring-linux-x64-gnu/keyring.linux-x64-gnu.node"
    echo x > "$nm2/@esbuild/linux-x64/bin/esbuild"
    : > "$MMX_TEST_NPM_MARK"
    native_install_napi_keyring "$nm2" x64 >"$SBOX/kr-present.log" 2>&1 || exit 1
    native_install_esbuild_linux  "$nm2" x64 >>"$SBOX/kr-present.log" 2>&1 || exit 1
    [ ! -s "$MMX_TEST_NPM_MARK" ] || { echo "npm called although package was present" >&2; exit 1; }
    grep -q 'already present' "$SBOX/kr-present.log" || { echo "no 'already present' note" >&2; exit 1; }

    # --- failing npm => warn, no partial dir, rc 0 --------------------------
    local nm3="$SBOX/nm-pkgs-fail"
    rm -rf "$nm3"
    mkdir -p "$nm3/@napi-rs/keyring" "$nm3/esbuild"
    printf '{"name":"@napi-rs/keyring","version":"2.1.1"}\n' > "$nm3/@napi-rs/keyring/package.json"
    printf '{"name":"esbuild","version":"0.25.12"}\n'         > "$nm3/esbuild/package.json"
    export MMX_TEST_NPM_MODE=fail
    native_install_napi_keyring "$nm3" x64 >"$SBOX/kr-fail.log" 2>&1 || exit 1
    native_install_esbuild_linux  "$nm3" x64 >>"$SBOX/kr-fail.log" 2>&1 || exit 1
    [ ! -e "$nm3/@napi-rs/keyring-linux-x64-gnu" ] || { echo "keyring left a partial dir" >&2; exit 1; }
    [ ! -e "$nm3/@esbuild/linux-x64" ]              || { echo "esbuild left a partial dir" >&2; exit 1; }
    grep -q 'model-access credential storage will be unavailable' "$SBOX/kr-fail.log" \
      || { echo "missing keyring consequence warning" >&2; cat "$SBOX/kr-fail.log" >&2; exit 1; }
    grep -q 'plugin workspace compilation will be unavailable' "$SBOX/kr-fail.log" \
      || { echo "missing esbuild consequence warning" >&2; cat "$SBOX/kr-fail.log" >&2; exit 1; }

    # --- tarball without the expected binary => dir removed + warn ----------
    local nm4="$SBOX/nm-pkgs-nobin"
    rm -rf "$nm4"
    mkdir -p "$nm4/@napi-rs/keyring" "$nm4/esbuild"
    printf '{"name":"@napi-rs/keyring","version":"2.1.1"}\n' > "$nm4/@napi-rs/keyring/package.json"
    printf '{"name":"esbuild","version":"0.25.12"}\n'         > "$nm4/esbuild/package.json"
    export MMX_TEST_NPM_MODE=empty
    native_install_napi_keyring "$nm4" x64 >"$SBOX/kr-nobin.log" 2>&1 || exit 1
    native_install_esbuild_linux  "$nm4" x64 >>"$SBOX/kr-nobin.log" 2>&1 || exit 1
    [ ! -e "$nm4/@napi-rs/keyring-linux-x64-gnu" ] || { echo "incomplete keyring dir kept" >&2; exit 1; }
    [ ! -e "$nm4/@esbuild/linux-x64" ]              || { echo "incomplete esbuild dir kept" >&2; exit 1; }
    grep -q 'model-access credential storage will be unavailable' "$SBOX/kr-nobin.log" || exit 1
    grep -q 'plugin workspace compilation will be unavailable' "$SBOX/kr-nobin.log" || exit 1

    # --- happy path: fetched, verified, executable bit set ------------------
    local nm5="$SBOX/nm-pkgs-ok"
    rm -rf "$nm5"
    mkdir -p "$nm5/@napi-rs/keyring" "$nm5/esbuild"
    printf '{"name":"@napi-rs/keyring","version":"2.1.1"}\n' > "$nm5/@napi-rs/keyring/package.json"
    printf '{"name":"esbuild","version":"0.25.12"}\n'         > "$nm5/esbuild/package.json"
    export MMX_TEST_NPM_MODE=node
    native_install_napi_keyring "$nm5" x64 >"$SBOX/kr-ok.log" 2>&1 || exit 1
    export MMX_TEST_NPM_MODE=bin
    native_install_esbuild_linux "$nm5" x64 >>"$SBOX/kr-ok.log" 2>&1 || exit 1
    find "$nm5/@napi-rs/keyring-linux-x64-gnu" -type f -name '*.node' -print -quit \
      | grep -q . || { echo "keyring .node not installed" >&2; exit 1; }
    [ -x "$nm5/@esbuild/linux-x64/bin/esbuild" ] \
      || { echo "esbuild binary not installed/executable" >&2; exit 1; }
    exit 0
  )
}
run_case "7b keyring/esbuild installers: no-op, skip, degrade, install (offline)" \
  case_native_pkgs_keyring_esbuild

case_warn_missing_linux_pkgs() {
  (
    set -u
    . "$ROOT/scripts/lib_common.sh"
    . "$ROOT/scripts/lib_native_pkgs.sh"
    local nm="$SBOX/nm-warn"
    rm -rf "$nm"
    mkdir -p "$nm/@napi-rs/keyring-darwin-arm64" \
             "$nm/@esbuild/darwin-x64" \
             "$nm/@esbuild/darwin-arm64" \
             "$nm/@good/pkg-darwin-x64" \
             "$nm/@good/pkg-linux-x64" \
             "$nm/@good/pkg-win32-x64" \
             "$nm/@unrelated/thing"
    # Missing counterparts must be reported once per prefix.
    native_warn_missing_linux_platform_pkgs "$nm" x64 >"$SBOX/warn-missing.log" 2>&1 \
      || { echo "warning sweep returned non-zero" >&2; exit 1; }
    grep -q 'no Linux platform package for @napi-rs/keyring (found @napi-rs/keyring-darwin-arm64)' \
      "$SBOX/warn-missing.log" || { echo "keyring not reported" >&2; cat "$SBOX/warn-missing.log" >&2; exit 1; }
    grep -q 'no Linux platform package for @esbuild (found @esbuild/darwin-' \
      "$SBOX/warn-missing.log" || { echo "esbuild not reported" >&2; cat "$SBOX/warn-missing.log" >&2; exit 1; }
    # ...and exactly once, even though @esbuild has two darwin siblings.
    [ "$(grep -c 'no Linux platform package for @esbuild' "$SBOX/warn-missing.log")" -eq 1 ] \
      || { echo "esbuild reported more than once" >&2; cat "$SBOX/warn-missing.log" >&2; exit 1; }
    # A scope with a linux-<arch> sibling stays silent (also for its win32 dir).
    ! grep -q '@good' "$SBOX/warn-missing.log" \
      || { echo "false positive for a scope with a linux sibling" >&2; cat "$SBOX/warn-missing.log" >&2; exit 1; }
    # A directory with no darwin/win32 segment is ignored, and an empty tree is fine.
    native_warn_missing_linux_platform_pkgs "$SBOX/nm-nonexistent" x64 >/dev/null 2>&1 || exit 1
    exit 0
  )
}
run_case "7c missing-Linux-platform-package sweep warns once per prefix, silent otherwise" \
  case_warn_missing_linux_pkgs

# ----------------------------------------------------------------------------
# Group 7d: generic darwin/win32 sweep (node_modules + resources/resources)
# ----------------------------------------------------------------------------
case_generic_strip() {
  (
    set -u
    . "$ROOT/scripts/lib_common.sh"
    . "$ROOT/scripts/lib_native_strip.sh"
    local nm="$SBOX/nm-generic" res="$SBOX/res-generic" d
    rm -rf "$nm" "$res"
    mkdir -p "$nm/@trycua/cua-driver-darwin-x64" \
             "$nm/@ubjs/node-darwin-x64" \
             "$nm/@esbuild/darwin-x64" \
             "$nm/@esbuild/linux-x64" \
             "$nm/bare-url/prebuilds/darwin-x64" \
             "$nm/bare-url/prebuilds/win32-arm64" \
             "$nm/bare-url/prebuilds/linux-x64" \
             "$nm/@earendil-works/pi-tui/native/darwin" \
             "$nm/keep-me"
    printf 'x\n' > "$nm/keep-me/index.js"
    printf 'x\n' > "$nm/keep-me/lib.darwin-x64.node"
    mkdir -p "$res/session-transfer/darwin-x64" \
             "$res/session-transfer/linux-x64" \
             "$res/mcode-tools/native/win32-x64" \
             "$res/computer-use/0.47.9/darwin-x64"
    native_strip_macos "$nm" >"$SBOX/generic-strip.log" 2>&1 || exit 1
    [ "$(type -t native_strip_macos_resources)" = function ] \
      && { echo "a resources strip stage must not exist" >&2; exit 1; }
    for d in "@trycua/cua-driver-darwin-x64" "@ubjs/node-darwin-x64" "@esbuild/darwin-x64" \
             "bare-url/prebuilds/darwin-x64" "bare-url/prebuilds/win32-arm64" \
             "@earendil-works/pi-tui/native/darwin"; do
      [ ! -e "$nm/$d" ] || { echo "not stripped: $d" >&2; exit 1; }
    done
    [ -d "$nm/@esbuild/linux-x64" ] || { echo "linux platform package removed" >&2; exit 1; }
    [ -d "$nm/bare-url/prebuilds/linux-x64" ] || { echo "linux prebuild removed" >&2; exit 1; }
    [ -f "$nm/keep-me/index.js" ] || { echo "unrelated package damaged" >&2; exit 1; }
    [ ! -e "$nm/keep-me/lib.darwin-x64.node" ] || { echo "darwin .node kept" >&2; exit 1; }
    # resources/resources is deliberately NOT stripped: it holds
    # manifest-validated embedded resources (mcode-tools declares its win32
    # native payloads), so a missing foreign-platform directory breaks
    # startup. The foreign directories must survive untouched.
    [ -d "$res/session-transfer/darwin-x64" ] || { echo "darwin session-transfer was stripped" >&2; exit 1; }
    [ -d "$res/session-transfer/linux-x64" ] || { echo "linux session-transfer missing" >&2; exit 1; }
    [ -d "$res/mcode-tools/native/win32-x64" ] || { echo "declared win32 native dir was stripped" >&2; exit 1; }
    [ -d "$res/computer-use/0.47.9/darwin-x64" ] || { echo "darwin computer-use was stripped" >&2; exit 1; }
    exit 0
  )
}
run_case "7d generic sweep strips darwin/win32 dirs in node_modules, leaves resources alone" \
  case_generic_strip

# ----------------------------------------------------------------------------
# Group 7e: the sweep covers unscoped packages, nested prebuilds and resources
# ----------------------------------------------------------------------------
case_sweep_coverage() {
  (
    set -u
    . "$ROOT/scripts/lib_common.sh"
    . "$ROOT/scripts/lib_native_pkgs.sh"
    local nm="$SBOX/nm-sweep" res="$SBOX/res-sweep"
    rm -rf "$nm" "$res"
    mkdir -p "$nm/node-screenshots-darwin-x64" \
             "$nm/node-screenshots-linux-x64-gnu" \
             "$nm/bare-url/prebuilds/darwin-x64" \
             "$nm/bare-fs/prebuilds/linux-x64" \
             "$nm/@ubjs/node-darwin-x64" \
             "$nm/@ubjs/node-linux-x64-gnu"
    mkdir -p "$res/session-transfer/darwin-x64" \
             "$res/session-transfer/linux-x64" \
             "$res/mcode-tools/native/win32-x64"
    native_warn_missing_linux_platform_pkgs "$nm" x64 >"$SBOX/sweep-nm.log" 2>&1 || exit 1
    native_warn_missing_linux_resources "$res" x64 >"$SBOX/sweep-res.log" 2>&1 || exit 1
    grep -q 'no Linux platform package for bare-url/prebuilds (found bare-url/prebuilds/darwin-x64)' \
      "$SBOX/sweep-nm.log" || { echo "nested prebuild dir not reported" >&2; cat "$SBOX/sweep-nm.log" >&2; exit 1; }
    ! grep -q 'node-screenshots' "$SBOX/sweep-nm.log" \
      || { echo "unscoped package with a linux sibling reported" >&2; exit 1; }
    ! grep -q '@ubjs' "$SBOX/sweep-nm.log" \
      || { echo "scoped package with a linux sibling reported" >&2; exit 1; }
    ! grep -q 'bare-fs' "$SBOX/sweep-nm.log" \
      || { echo "package without a darwin sibling reported" >&2; exit 1; }
    grep -q 'no Linux build for mcode-tools/native (found mcode-tools/native/win32-x64)' \
      "$SBOX/sweep-res.log" || { echo "resource payload dir not reported" >&2; cat "$SBOX/sweep-res.log" >&2; exit 1; }
    ! grep -q 'session-transfer' "$SBOX/sweep-res.log" \
      || { echo "resource dir with a linux sibling reported" >&2; exit 1; }
    exit 0
  )
}
run_case "7e sweep covers unscoped packages, nested prebuilds and runtime resources" \
  case_sweep_coverage

# ----------------------------------------------------------------------------
# Group 7f: @ubjs/node installer (offline, stubbed npm)
# ----------------------------------------------------------------------------
case_native_pkgs_ubjs() {
  (
    set -u
    . "$ROOT/scripts/lib_common.sh"
    . "$ROOT/scripts/lib_native_pkgs.sh"
    local stub="$SBOX/stub-npm"
    mk_npm_stub "$stub"
    export PATH="$stub:$PATH"
    export MMX_TEST_NPM_MARK="$SBOX/npm-ubjs.mark"
    unset MMX_LIBC || true

    # no main package => no-op, npm never touched
    local nm="$SBOX/nm-ubjs-empty"
    rm -rf "$nm"; mkdir -p "$nm"
    : > "$MMX_TEST_NPM_MARK"
    native_install_ubjs_node "$nm" x64 >"$SBOX/ubjs-empty.log" 2>&1 || exit 1
    [ ! -s "$MMX_TEST_NPM_MARK" ] || { echo "npm called with no main package" >&2; exit 1; }

    # failing npm => warn, no partial dir, recorded as an optional degradation
    local nm2="$SBOX/nm-ubjs-fail"
    rm -rf "$nm2"; mkdir -p "$nm2/@ubjs/node"
    printf '{"name":"@ubjs/node","version":"0.31.0-3"}\n' > "$nm2/@ubjs/node/package.json"
    export MMX_TEST_NPM_MODE=fail
    native_install_ubjs_node "$nm2" x64 >"$SBOX/ubjs-fail.log" 2>&1 || exit 1
    [ ! -e "$nm2/@ubjs/node-linux-x64-gnu" ] || { echo "partial dir left behind" >&2; exit 1; }
    grep -q 'degraded (optional): @ubjs/node' "$SBOX/ubjs-fail.log" \
      || { echo "no degradation note" >&2; cat "$SBOX/ubjs-fail.log" >&2; exit 1; }

    # happy path
    local nm3="$SBOX/nm-ubjs-ok"
    rm -rf "$nm3"; mkdir -p "$nm3/@ubjs/node"
    printf '{"name":"@ubjs/node","version":"0.31.0-3"}\n' > "$nm3/@ubjs/node/package.json"
    export MMX_TEST_NPM_MODE=node
    native_install_ubjs_node "$nm3" x64 >"$SBOX/ubjs-ok.log" 2>&1 || exit 1
    find "$nm3/@ubjs/node-linux-x64-gnu" -type f -name '*.node' -print -quit | grep -q . \
      || { echo "ubjs .node not installed" >&2; exit 1; }
    exit 0
  )
}
run_case "7f @ubjs/node installer: no-op, degrade, install (offline)" case_native_pkgs_ubjs

# ----------------------------------------------------------------------------
# Group 7g: degradation bookkeeping (build-info.json + critical-feature gate)
# ----------------------------------------------------------------------------
case_degradation_bookkeeping() {
  (
    set -u
    . "$ROOT/scripts/lib_common.sh"
    [ -z "$(native_degraded_json)" ] || { echo "empty list produced JSON" >&2; exit 1; }
    assert_no_critical_degradation || { echo "clean build reported as degraded" >&2; exit 1; }

    native_degraded_note optional a
    native_degraded_note critical b
    native_degraded_note optional c
    printf '[\n%s\n]\n' "$(native_degraded_json)" > "$SBOX/degraded.json"
    node -e '
      const d = require(process.argv[1]);
      const want = ["optional:a", "critical:b", "optional:c"];
      if (JSON.stringify(d) !== JSON.stringify(want)) process.exit(1);
    ' "$SBOX/degraded.json" || { echo "degraded_features JSON is wrong" >&2; cat "$SBOX/degraded.json" >&2; exit 1; }

    assert_no_critical_degradation && { echo "critical degradation not detected" >&2; exit 1; }

    printf '{"degraded_features":["optional:a","critical:b"]}\n' > "$SBOX/info-crit.json"
    assert_no_critical_degradation "$SBOX/info-crit.json" \
      && { echo "critical entry in build-info.json not detected" >&2; exit 1; }
    printf '{"degraded_features":["optional:a"]}\n' > "$SBOX/info-ok.json"
    assert_no_critical_degradation "$SBOX/info-ok.json" \
      || { echo "optional-only build-info.json rejected" >&2; exit 1; }
    exit 0
  )
}
run_case "7g degradation bookkeeping: JSON list + critical gate (in-memory and build-info.json)" \
  case_degradation_bookkeeping

# ----------------------------------------------------------------------------
# Group 7h: Electron version detection must fail loudly without a fallback
# ----------------------------------------------------------------------------
case_electron_detection() {
  (
    set -u
    . "$ROOT/scripts/lib_common.sh"
    . "$ROOT/scripts/lib_dmg.sh"
    local app="$SBOX/app-no-plist" out rc=0
    rm -rf "$app"; mkdir -p "$app/Contents"
    out="$(dmg_detect_electron "$app" 2>&1)"; rc=$?
    [ "$rc" -ne 0 ] || { echo "undetectable Electron version did not fail the build" >&2; exit 1; }
    printf '%s\n' "$out" | grep -q 'MMX_ELECTRON_FALLBACK' \
      || { echo "unexpected error text: $out" >&2; exit 1; }
    MMX_ELECTRON_FALLBACK=41.0.0
    [ "$(dmg_detect_electron "$app" 2>/dev/null)" = "41.0.0" ] \
      || { echo "explicit fallback was not used" >&2; exit 1; }
    exit 0
  )
}
run_case "7h Electron detection dies without a fallback, honours an explicit one" \
  case_electron_detection

# ============================================================================
# Group 8: launch checks with a fixture Electron and no display
# ============================================================================
. "$ROOT/tests/lib_smoke.sh" || exit 2

case_smoke_native() {
  local app="$SBOX/smoke payload" log="$SBOX/native.log" pkg
  local nm="$app/resources/app/node_modules"
  mkdir -p "$nm/better-sqlite3" "$nm/node-pty" "$nm/@napi-rs/keyring"
  cat > "$app/electron" <<'EOF'
#!/bin/sh
[ "$ELECTRON_RUN_AS_NODE" = 1 ] || exit 2
exec node "$@"
EOF
  chmod +x "$app/electron"
  echo 'exports.spawn = () => {};' > "$nm/node-pty/index.js"
  echo 'exports.Entry = class {};' > "$nm/@napi-rs/keyring/index.js"
  # Requiring the JS package succeeds even when opening the database fails.
  cat > "$nm/better-sqlite3/index.js" <<'EOF'
module.exports = class {
  constructor(path) {
    if (path !== ":memory:") throw Error("expected an in-memory database");
    this.value = require("./binding");
  }
  prepare(sql) {
    if (!/^SELECT 1/i.test(sql)) throw Error("expected a query");
    return { get: () => ({ value: this.value }) };
  }
  close() {}
};
EOF
  if smoke_check_native "$app" >"$log" 2>&1; then return 1; fi
  grep -q "Cannot find module './binding'" "$log" || { cat "$log" >&2; return 1; }
  echo 'module.exports = 0;' > "$nm/better-sqlite3/binding.js"
  if smoke_check_native "$app" >"$log" 2>&1; then return 1; fi
  echo 'module.exports = 1;' > "$nm/better-sqlite3/binding.js"
  smoke_check_native "$app" || return 1
  for pkg in node-pty @napi-rs/keyring; do
    mv "$nm/$pkg/index.js" "$nm/$pkg/hidden.js" || return 1
    if smoke_check_native "$app" >"$log" 2>&1; then return 1; fi
    mv "$nm/$pkg/hidden.js" "$nm/$pkg/index.js" || return 1
  done
  # The interpreter itself must actually execute the probe.
  printf '#!/bin/sh\nexit 0\n' > "$app/electron"
  if smoke_check_native "$app" >"$log" 2>&1; then return 1; fi
  grep -q 'did not confirm' "$log"
}
run_case "8a smoke probes SQLite at open and query time, plus PTY and keyring imports" case_smoke_native

case_smoke_lifecycle() {
  local file="$SBOX/lifecycle.log" invalid rc
  local ready='{"outcome":"ready","failed_count":0}'
  printf '%s\n' "[Other] Startup timings $ready" "echo [Lifecycle] Startup timings $ready" > "$file"
  smoke_read_lifecycle "$file" 2>/dev/null; rc=$?
  [ "$rc" -eq 3 ] || return 1
  echo '[Lifecycle] Startup timings {"outcome":"ready_degraded","failed_count":1}' >> "$file"
  smoke_read_lifecycle "$file" 2>/dev/null; rc=$?
  [ "$rc" -eq 1 ] || return 1

  for invalid in \
    '{"outcome":"ready","failed_count":0' \
    '{"outcome":"ready","failed_count":0} extra' \
    '{"outcome":"ready","failed_count":"0"}' \
    '{"outcome":"ready","failed_count":1,"nested":{"failed_count":0}}' \
    '{"outcome":"ready","failed_count":0,"blocked_count":1}' \
    '{"nested":{"outcome":"ready","failed_count":0}}'; do
    echo "[Lifecycle] Startup timings $invalid" > "$file"
    smoke_read_lifecycle "$file" 2>/dev/null; rc=$?
    [ "$rc" -eq 1 ] || { echo "unexpected status $rc for $invalid" >&2; return 1; }
  done

  # A split write may already look like valid JSON before the newline arrives.
  printf '[2027-01-02 00:17:28] [info]  [Lifecycle] Startup timings %s' \
    '{"failed_count": 0, "blocked_count": 0, "outcome": "ready"}' > "$file"
  smoke_read_lifecycle "$file" 2>/dev/null; rc=$?
  [ "$rc" -eq 3 ] || return 1
  printf '\n' >> "$file"
  smoke_read_lifecycle "$file" || return 1
}
run_case "8b smoke parses complete lifecycle JSON and ignores unrelated logs" case_smoke_lifecycle

case_smoke_exit() {
  local file="$SBOX/crash.log" pid verdict rc
  echo '[Lifecycle] Startup timings {"outcome":"ready","failed_count":0}' > "$file"
  ( sleep 1; exit 42 ) &
  pid=$!
  smoke_wait_ready "$pid" "$file" 3 >"$SBOX/crash-check.log" 2>&1; verdict=$?
  wait "$pid"; rc=$?
  [ "$verdict" -eq 1 ] && [ "$rc" -eq 42 ] && grep -q 'exited' "$SBOX/crash-check.log"
}
run_case "8c smoke fails if the launcher exits just after ready" case_smoke_exit

case_smoke_alive() {
  local file="$SBOX/alive.log"
  echo '[Other] Startup timings {"outcome":"ready","failed_count":0}' > "$file"
  if smoke_wait_ready "$BASHPID" "$file" 1 2>/dev/null; then return 1; fi
  echo '[Lifecycle] Startup timings {"outcome":"ready","failed_count":0}' >> "$file"
  smoke_wait_ready "$BASHPID" "$file" 3
}
run_case "8d smoke times out without a lifecycle record and accepts a stable process" case_smoke_alive

# ============================================================================
# Group 9: the test run did not dirty the repository
# ============================================================================
run_case "9  test run left the repository status unchanged" case_repo_untouched

# ============================================================================
# Summary
# ============================================================================
printf '\n%d passed, %d failed\n' "$PASS" "$FAIL"
[ "$FAIL" -eq 0 ] || exit 1

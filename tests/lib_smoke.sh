#!/usr/bin/env bash
# Sourced by smoke-launch.sh and the offline regression suite.

# A signed-out launch can reach ready without starting the local runtime.
# Exercise its critical addons under the staged Electron ABI. Use absolute
# package paths so a developer's node_modules cannot hide a missing addon.
smoke_check_native() {
  local payload="$1" result
  result="$(ELECTRON_RUN_AS_NODE=1 timeout -k 2s 30s "$payload/electron" - \
    "$payload/resources/app/node_modules" <<'NODE'
const assert = require("node:assert/strict");
const modules = process.argv[2];
const Database = require(modules + "/better-sqlite3");
// better-sqlite3 loads its native binding on the first open.
const db = new Database(":memory:");
try {
  assert.equal(db.prepare("SELECT 1 AS value").get().value, 1);
} finally {
  db.close();
}
// Both packages load their bindings at import. Leave the user's keychain alone.
assert.equal(typeof require(modules + "/node-pty").spawn, "function");
assert.equal(typeof require(modules + "/@napi-rs/keyring").Entry, "function");
console.log("native checks complete");
NODE
  )" || return $?
  # A zero exit alone does not prove that Electron ran the probe to completion.
  if ! grep -Fxq 'native checks complete' <<<"$result"; then
    echo "Electron did not confirm the native checks" >&2
    return 1
  fi
}

# Return 0 for ready, 3 for pending and 1 for a bad record. Even a closing
# brace can be followed by more output until the writer sends a newline.
smoke_read_lifecycle() {
  # Skip starting a JS runtime on every poll while the app is still loading.
  [ -s "$1" ] || return 3
  grep -qF '[Lifecycle] Startup timings' "$1" || return 3
  node - "$1" <<'NODE'
const fs = require("node:fs");
const lines = fs.readFileSync(process.argv[2], "utf8").split("\n");
lines.pop(); // trailing fragment, or empty after a newline
const record = /^(?:\[\d{4}-\d\d-\d\d \d\d:\d\d:\d\d(?:\.\d+)?\]\s+)?(?:\[info\]\s+)?\[Lifecycle\] Startup timings\s+(.*)$/;
for (const line of lines) {
  const match = record.exec(line.trim());
  if (!match) continue;
  let result;
  try {
    result = JSON.parse(match[1]);
  } catch {
    console.error("Malformed lifecycle JSON:", line);
    process.exit(1);
  }
  console.error(line);
  if (result?.outcome !== "ready" || result.failed_count !== 0 ||
      (Object.hasOwn(result, "blocked_count") && result.blocked_count !== 0)) {
    process.exit(1);
  }
  process.exit(0);
}
process.exit(3); // no complete lifecycle line yet
NODE
}

# The launcher execs Electron, so the original PID must survive the entire
# observation period. A ready line buffered before a crash cannot pass.
smoke_wait_ready() {
  local pid="$1" output="$2" timeout="$3" start=$SECONDS i
  while kill -0 "$pid" 2>/dev/null; do
    if smoke_read_lifecycle "$output"; then
      for i in 1 2 3 4 5; do
        sleep 1
        if ! kill -0 "$pid" 2>/dev/null; then
          echo "smoke-launch: FAIL: app exited within 5s of ready" >&2
          return 1
        fi
      done
      return 0
    elif [ "$?" -ne 3 ]; then
      echo "smoke-launch: FAIL: invalid or unhealthy lifecycle record" >&2
      return 1
    fi
    if [ $((SECONDS - start)) -ge "$timeout" ]; then
      echo "smoke-launch: FAIL: no complete lifecycle line within ${timeout}s" >&2
      return 1
    fi
    sleep 1
  done
  echo "smoke-launch: FAIL: app exited before readiness was confirmed" >&2
  return 1
}

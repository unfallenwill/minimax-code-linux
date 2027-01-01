# MiniMax Code — unofficial Linux packages (.deb / .rpm)

> ⚠️ **Unofficial.** This project is **not** affiliated with, endorsed by, or
> sponsored by **MiniMax**. **MiniMax Code is © MiniMax.** The packages here are
> built from the **official macOS build** by extracting its cross-platform
> payload and running it under the matching Linux Electron runtime. See
> [NOTICE.md](NOTICE.md). If anything here should not be distributed this way,
> please open an issue.

Official product: <https://agent.minimax.io>

This repository produces **unofficial Linux packages** for
[MiniMax Code](https://agent.minimax.io) — MiniMax's AI coding agent — for
**x86-64** Linux, in `.deb` and `.rpm` format.

MiniMax Code ships only for macOS and Windows. Because it is an
[Electron](https://www.electronjs.org/) application, the bulk of it
(`app.asar` plus its bundled runtime resources) is cross-platform JavaScript. This project extracts that payload from the macOS `.dmg`, pairs it
with an official Linux Electron build of the same version, rebuilds the handful
of native addons for Linux, and wraps the result in installable packages.

## Install

Download the files for your distribution and architecture from
[Releases](../../releases) (tagged `minimax-code-v<version>`), then:

```bash
# Debian / Ubuntu / Mint / Pop!_OS (pre- and post-t64 releases)
sudo apt install ./minimax-code_3.0.43_amd64.deb

# Fedora / RHEL
sudo dnf install ./minimax-code-3.0.43.x86_64.rpm
```

The `.deb` declares alternatives for the three libraries Debian renamed in the
64-bit `time_t` (t64) transition, so it installs on both old and new releases.
The `.rpm` dependency names follow Fedora/RHEL; on other rpm distributions
(openSUSE, for example) some names differ, so install with `--nodeps` and make
sure the equivalent libraries are present.

Launch from your application menu, or run `minimax-code` in a terminal. Verify
downloads against the `checksums_*.txt` file in each release.

> The first run may need to install or update the agent's CLI/runtime; follow
> any in-app prompts.

## What the packages do

- Install the app under `/opt/minimax-code` with a `/usr/bin/minimax-code`
  launcher, a `.desktop` entry, and hicolor icons.
- Bundle a Linux Electron runtime and the converted MiniMax Code payload.
- Set the Electron `chrome-sandbox` to setuid root (`chmod 4755`) on install —
  without this the app will not start on most distributions.
- Declare the runtime library dependencies so the package manager pulls in what
  Electron needs (GTK, NSS, ALSA, X11/XCB, etc.).

**Updates:** install a newer package. System-wide installs do not rely on the
app's built-in macOS/Windows auto-updater.

## How new versions get packaged

A GitHub Actions workflow (see [`.github/workflows/build.yml`](.github/workflows/build.yml))
runs on a schedule, discovers the latest MiniMax Code version, and — if that
version is not already released — builds packages for both architectures and
publishes them to a GitHub Release tagged `minimax-code-v<version>`.

The "is it released?" check uses the release tag as the source of truth: each
successful build creates `minimax-code-v<version>`, so the set of tags is the
record of what has been packaged. A build can also be triggered manually with
`workflow_dispatch` (optionally pasting an explicit DMG URL).

## Build locally

Requirements: `curl`, **7-Zip >= 24.01** (`7zz`, or `7z` from p7zip —
upstream DMGs are XZ-compressed and older p7zip builds cannot read them),
`perl`, `python3`, `node`/`npm` (for `asar` and native-addon work), `g++` and
`make` (node-pty), `go` (optional: the session-transfer client), and
[`nfpm`](https://github.com/goreleaser/nfpm)
(`go install github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.49.2`, the version CI
pins).

```bash
# Produce a runnable Linux app tree from a local DMG (into build/minimax-code/):
./install.sh --dmg "MiniMax Code-3.0.43.dmg" --install-dir build/minimax-code
./build/minimax-code/start.sh            # launch it

# Produce .deb + .rpm from a local DMG (into dist/):
PRODUCT_VERSION=3.0.43 DMG="MiniMax Code-3.0.43.dmg" ./packaging/build.sh
```

`ARCH` is `x64`. The DMG is obtained from MiniMax's official download.

Both entry points are **non-destructive on failure**: arguments and the output
directory are validated up front (dangerous targets such as `/`, system
directories, `$HOME`, the repository itself or its tracked directories are
refused), the build runs in a same-filesystem staging directory next to the
target, and the previous output is replaced only after the build succeeds — a
failed run restores an existing installation best-effort (the publish is two
renames, not an atomic exchange). DMG and Electron downloads go through one
helper that validates downloads (and cached Electron archives) before they
enter the cache, so a failed or corrupt download never replaces a good cache
entry.

## Offline tests

```bash
./tests/run.sh
```

Regression tests for the destructive boundaries above. They run fully offline
(no network, no DMG, no GUI): `7z`/`curl`/`unzip`/`mv` are stubbed and the DMG,
`app.asar` and Electron payloads are fixtures, so the suite exercises success,
failure and old-output preservation of the real scripts. See the header of
[`tests/run.sh`](tests/run.sh) for the covered scenarios.

## Launch smoke test

```bash
./tests/smoke-launch.sh build/payload    # or any install.sh output directory
```

CI runs [the launch test](tests/smoke-launch.sh) after packaging and before
uploading artifacts. It requires Node.js, `timeout`, `Xvfb` and the app's
runtime libraries. It uses a temporary home and private display.

1. The bundled Electron opens an in-memory database with `better-sqlite3`,
   runs a query and loads `node-pty` and `@napi-rs/keyring`. This catches
   native failures that a signed-out launch can miss.
2. The test launches the app and parses its first complete
   `[Lifecycle] Startup timings` JSON record. It requires `outcome` to be
   `ready`, `failed_count` to be zero and `blocked_count` to be zero when
   present. Unrelated messages, including D-Bus and GPU warnings, are ignored.
3. The main process must stay alive for five more seconds.

`SMOKE_TIMEOUT` sets the wait for the lifecycle record (180 seconds by
default). The native check has its own 30-second timeout. Use `SMOKE_DISPLAY`
to select the virtual display or `SMOKE_KEEP=1` to retain the logs.

## How it works (conversion pipeline)

1. **Extract** the macOS `.dmg` with `7z` (reads the UDIF/HFS+ format).
2. **Detect** the Electron version from the app bundle's
   `Electron Framework.framework` `Info.plist` (42.11.16 for 3.1.27). A
   failed detection aborts the build instead of falling back to a hard-coded
   version; set `MMX_ELECTRON_FALLBACK=<version>` to override.
3. **Extract** `Contents/Resources/app.asar` (the GUI) and merge in
   `app.asar.unpacked/` (the native addons that cannot live inside an asar).
   Mirror the rest of `Contents/Resources/` (mcode-tools, pptx-core,
   session-transfer, and other runtime resources).
4. **Provide the Linux native modules**, then audit and strip the rest.
   Native-addon handling lives in three focused modules:
   `scripts/lib_native_pkgs.sh` (Linux platform packages fetched from npm),
   `scripts/lib_native_build.sh` (addons compiled from source:
   `better-sqlite3` against the Electron headers, `node-pty`'s `pty.node` +
   `spawn-helper`, and the Go session-transfer client), and
   `scripts/lib_native_strip.sh` (offline strip/stub). A sweep warns about
   every bundled darwin/win32 package or prebuild directory that still has no
   Linux counterpart, then the strip stage deletes that residue in
   `node_modules`. The mirrored runtime resources are only reported, never
   stripped: they are manifest-validated embedded resources (mcode-tools declares
   its win32 native payloads), and deleting them breaks startup.
   A module that cannot be provided is recorded in
   `build-info.json#degraded_features`; a degraded **critical** module
   (`better-sqlite3`, `node-pty`, `@napi-rs/keyring`) makes
   `packaging/build.sh` refuse to publish unless `MMX_ALLOW_DEGRADED=1` is set
   (`MMX_STRICT_NATIVE=1` fails `install.sh` itself).
5. **Download** the official Linux Electron runtime of the detected version
   (cached and CRC-validated) and place the converted payload under
   `resources/app/`.
6. **Wrap** the result with a self-locating `start.sh` launcher and package it
   with `nfpm` (packages are staged and published only once both artifacts and
   their checksums exist).

See [the implementation plan](docs) (and the in-tree scripts) for details.

## Known limitations

- **Computer Use is not available on Linux.** The app gates its component
  discovery and packaged-component preparation on darwin/win32 in both the main
  process and the utility subprocess, so the feature cannot be enabled by
  packaging. The Linux `@trycua/cua-driver` package is still installed so the
  build-time audit stays quiet.
- **The `.rpm` targets Fedora/RHEL** (see the install notes above).
- The packages are **x86-64 only**.

## Disclaimer & license

MiniMax Code is proprietary to MiniMax. The packaging scripts, templates,
build tooling, and CI in this repository are MIT-licensed (see
[LICENSE](LICENSE)). "MiniMax" and "MiniMax Code" are trademarks of MiniMax,
used here for identification only.

# Mora Status

Standalone native macOS 13+ menu-bar companion. It probes through the bundled
`mora-tentacles` collector and reports connection, source, sync, and index
health without changing any of them.

The menu-bar panel opens with compact device rows and expandable channel and
source receipts. Its overall status and icon reflect source health and the
local search index; a dirty index is labelled stale because its last committed
snapshot may not include current source data. It starts a collector check
immediately, refreshes every 60 seconds, and retains the last good result when
a refresh fails.

The Status entry always offers a separate read-only review window, even when
the collector has not reported a pending count. That window uses the bundled `mora` binary
over its private trusted desktop review transport.

It renders the bounded canonical preview as plain text, including the canonical
revision and display digest. The window distinguishes an empty queue, loading,
unavailable binary, command failure, and incomplete preview. Index visibility
is not part of this read-only receipt, so it does not claim that a note is
already searchable.

An ad-hoc build remains read-only: Go verifies the running immediate parent with
the pinned Developer ID requirement and rejects unsigned or wrong-identity apps.
In a future released, signed `com.pyranthus.mora-status` bundle, **Enable desktop
approvals** creates a permanent Secure Enclave P-256 key protected with fresh
user presence. Plain Keep applies the complete displayed revision without owner attribution or signing. **Keep as my own words** and Discard send the Go-issued opaque challenge to that key after the window has rendered the canonical preview. The Go core independently
checks the resulting DER proof, expiry, replay ledger, and a fresh preview before
using its existing mutation kernel. A redacted, truncated, escaped, or
omitted-argument preview still omits Keep. No UI or fixture path invokes
`review-act`, opens a listener, or accepts an imported signing key.

## Build

Requires macOS Swift command-line tools, `iconutil`, an executable collector,
and an executable Mora binary. The build is local and unsigned; it does not
install or launch the app.

```sh
./apps/mora-menubar/build.sh ./path/to/mora-tentacles ./path/to/mora
```

Or set `MORA_TENTACLES` and `MORA_BINARY`. The bundle is written to
`apps/mora-menubar/build/Mora Status.app` by default and contains both binaries
plus the clearly labelled synthetic preview fixture.
Set `MORA_STATUS_VERSION=X.Y.Z` for the bundle version (default `0.0.0`).

## Install

Signed releases are for Apple silicon Macs with macOS 13 or later. Download
`mora-status_1.0.0_arm64.zip` from the
[signed Mora Status 1.0.0 release](https://github.com/pyranthus-hq/mora/releases/tag/mora-status-v1.0.0).
Open the ZIP, move `Mora Status.app` to Applications, and open it there. It
appears in the menu bar. The public Homebrew tap does not include a Mora Status
cask.

Mora Status is a separate download from the
[Mora command-line install](../../README.md#install). It needs a working `mora`
command (see [Finding mora](#finding-mora)). Read
[Preview and checks](#preview-and-checks) before you use it to review a note.

The release lane is `scripts/mora-status-darwin-release.sh`, run by the
`Mora Status release` workflow. It builds the collector and the app, signs the
nested collector and Mora executable and then the bundle with Mora's Developer ID (team
VS8M5VJBZ5, hardened runtime, secure timestamp), notarizes, staples, checks
Gatekeeper on the final zip, and writes `checksums-status.txt` (cosign-signed in
CI). A manual run gives a signed test zip as a workflow artifact; a
`mora-status-vX.Y.Z` tag also creates a draft release that is never marked
latest. The asset is `mora-status_<version>_arm64.zip`, a name that the old
`mora upgrade` matcher and the Mora.app updater both ignore. The Cask comes from
`go run ./cmd/gencask --app status`.

## Finding mora

An app opened from Finder has no shell `PATH`. The collector runs the first
`mora` it finds in this order: `MORA_BIN`, `~/.local/bin/mora`,
`/opt/homebrew/bin/mora`, `/usr/local/bin/mora`,
`/Applications/Mora.app/Contents/MacOS/mora`, then
`~/Applications/Mora.app/Contents/MacOS/mora`. Two optional settings take
absolute paths; anything else is ignored:

```sh
defaults write com.pyranthus.mora-status moraBin /path/to/mora   # sets MORA_BIN
defaults write com.pyranthus.mora-status vault /path/to/vault    # sets MORA_VAULT
```

Open the bundle to run it as a menu-bar utility. The collector is stopped after
30 seconds; the Details view retains its latest raw response or error.

## Preview and checks

`--preview` loads only that bundled fixture; it does not invoke Mora, the
collector, or a vault.

```sh
"apps/mora-menubar/build/Mora Status.app/Contents/MacOS/Mora Status" --preview
"apps/mora-menubar/build/Mora Status.app/Contents/MacOS/Mora Status" --review
```

The older Status 1.0 client uses `mora-tentacles review-act`, which runs
`mora confirm`, `mora undo` and `mora mcp proposals approve` or `reject` without a
terminal. Mora allows these outside an agent session. If the app was started from
the shell of an agent, it has that agent's variables and Mora refuses them: quit
the app and open it from Finder. The native review window described
above uses the trusted desktop transport and its enrolled owner-proof flow.

## Checks

```sh

./apps/mora-menubar/test.sh
```

The automated checks cover the status model, versioned queue/preview receipt
decoders, and source-level Secure Enclave/protocol invariants. Actual installed
app screenshots, production signing validation, and OS-owner gestures remain
separate human acceptance work.

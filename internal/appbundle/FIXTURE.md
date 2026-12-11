# Synthetic packaging fixture

Build cmd/gencask, then explicitly render with:

    gencask --fixture --fixture-url http://127.0.0.1:18743/positive.zip --fixture-sha256 <archive-sha256> --out -

The archive must contain separate Mora.app and Mora Status.app bundles. The
fixture cask is declarative and links Mora.app/Contents/MacOS/mora. Its app and
binary stanzas use the production renderer; production release URLs and golden
bytes remain unchanged. Fixture mode accepts only canonical numeric loopback
HTTP archive URLs with explicit ports and lowercase SHA-256 digests. It never
fetches archives or invokes a package manager.

TestOneInstallHomebrew exercises synthetic install assertion logic, with
injected identity/signature observations and disposable files. It does not run
Homebrew or establish actual signature validity. TestOneInstallInputBoundary
executes the built CLI offline. TestOneInstallSharedRenderer checks the shared
stanza implementation and existing production golden bytes.

Run each portable acceptance test explicitly without caching:

    go test ./internal/appbundle -run '^TestOneInstallHomebrew$' -count=1 -v
    go test ./cmd/gencask -run '^TestOneInstallInputBoundary$' -count=1 -v
    go test ./internal/appbundle -run '^TestOneInstallSharedRenderer$' -count=1 -v

Require the exact top-level PASS marker and package ok for each, with no skips.
The separately reviewed external release producer requires a clean committed
candidate, builds it offline in a detached clone, and verifies its pinned
validator, runner, guest script and supervisor before guest creation. Only its
explicit execution and raw receipt can establish provenance, network isolation,
real installation, and successful installation followed by failed assertions
for the single-app and damaged-signature controls. Portable tests cannot
establish these guest-only criteria. Preserve missing-test controls separately
from real-install negative controls.

This slice is synthetic packaging only. It does not qualify release signing,
publication, permission grants (including FDA), connector behavior, live-data
use, fresh-agent correction, scoped MCP, default executable discovery or
rollback. Those require separate end-to-end acceptance. No public artifact or
tap is created by the generator or portable tests.

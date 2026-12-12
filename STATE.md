Owner: CODE stage
Status: implementation complete; portable checks passed; full suite blocked by sandbox listener denials
Attempt: 1
Admitted base: b180f05514d84b4220fe890225cd132b2c98b03c
Admitted tree: 9d37aaf41a20285999bfad2397cf901e76e1c5f8
Deep-model uses: none

Implementation selectively reuses the read-only reference 5d8230d8.
Existing test files, golden files, and .nightshift were not edited.

Production preparation uses scripts/prepare-homebrew-release.sh, called by
.github/workflows/homebrew.yml. It supplies the downloaded arm64 archive,
checksums and separate pair-manifest/cask paths to go run ./cmd/gencask.
The archive must contain both bundles plus release-pair.json identifying one
40-character source revision and the expected Status backend. Both versions
must match the release. The source claim is archive provenance, not proof
reconstructed from binary bytes. Single-app assets deliberately fail closed.
Explicit --app mora and --app status retain historical rendering.

Regression entry invocation (all file arguments live in t.TempDir()):
go run ./cmd/gencask --tag v1.2.3 --archive <fixture>/archive.zip --checksums <fixture>/checksums-app.txt --pair-manifest <fixture>/pair.json --out <fixture>/mora.rb
TestReleasePreparationPairEntry runs it twice, compares both outputs, then
runs a single-app negative control and requires no cask and a missing Status error.
Fixture source: b180f05514d84b4220fe890225cd132b2c98b03c.
Fixtures contain synthetic Mach-O headers, not runnable or signed release apps.
Generated pair manifests bind archive/cask/CLI digests and report outstanding
qualification. Portable transitions simulate a disposable 0.17.0 layout only.

Validation passed with GOCACHE=/private/tmp/mora-745-go-cache:
go test ./cmd/gencask ./internal/appbundle
go test -count=1 -run '^(TestProductionPairPortable|TestProductionPairChecksumRefusals|TestProductionPairBundleRefusals|TestHistoricalExplicitGolden|TestReleasePreparationPairEntry|TestPairPortableTransitions)$' ./cmd/gencask
go test -count=1 -run '^(TestRunWritesCaskAtomically|TestRunWritesStatusCask|TestHistoricalExplicitGolden)$' ./cmd/gencask
git diff --check

Outstanding release acceptance (AC-002.6, AC-002.7):
- Identify the final integrated commit and exact real paired release assets.
- Genuine Homebrew in a clean isolated macOS guest: bundle identities, CLI
  link/version, Status handshake, upgrade from arm64 0.17.0, uninstall.
- Verify signatures and notarization for the exact paired assets.
- Cross-model candidate review: attempted Claude Sonnet CLI, blocked by
  "Not logged in". No review result claimed.
- Independent blind acceptance on the final candidate head belongs to the
  factory verifier; this Code-stage run does not establish it.
No signing, publication, tap alteration, owner-Mac installation or commit done.
Drona wound recording for review blockage was denied by the sandbox when
writing /Users/adit/.drona/improve/feedback; no feedback ID was saved.

Full-suite self-check:
GOCACHE=/private/tmp/mora-745-go-cache go test ./... exited 1.
Log: /private/tmp/mora-745-tests.log.
Existing tests in companion, embed, eywa, githubissues, google, httpservice,
loopbackhttp, mora and sharing fail when binding loopback listeners:
"operation not permitted". Existing tests were preserved. Packaging tests pass.
AC-004.1 and AC-003.3 therefore remain unverified in this sandbox.

Next step: independent candidate review and factory verification on a runner
permitting loopback listeners. Guest and signing qualification precede release.

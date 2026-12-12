#!/bin/sh
# Factory D2 selector for the two changed Hone test files in the local #744 repair.
# Unlisted files fail closed; full package coverage remains a separate gate.
set -eu
case "${1-}" in
  internal/mora/hone_readback_744_test.go|internal/mora/hone_readback_genuine_probe_test.go)
    selector='^TestHoneReadback744'
    ;;
  internal/mora/hone_native_test.go)
    selector='^TestHone(RunPassAndShowIdentity|ShowArtifactChecksumsStable|ExitContract|WorksWithoutDrona|ContainmentAndIsolation|ImportReplayPreservesHistory|NeverAdopts)$'
    ;;
  internal/mora/hone_general_test.go)
    selector='^TestGeneralHone'
    ;;
  *)
    printf 'unsupported named test file: %s\n' "${1-}" >&2
    exit 127
    ;;
esac
exec go test -count=1 -v -run "$selector" ./internal/mora

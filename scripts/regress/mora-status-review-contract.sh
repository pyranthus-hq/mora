#!/usr/bin/env bash
set -euo pipefail
root="$(cd "$(dirname "$0")/../.." && pwd)"
tmp="$(mktemp -d "${TMPDIR:-/tmp}/status-contract.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin"
export CONTRACT_LOG="$tmp/log" PATH="$tmp/bin:$PATH"
cat > "$tmp/bin/swiftc" <<'MOCK'
#!/bin/sh
while [ "$#" -gt 0 ]; do if [ "$1" = -o ]; then shift; out=$1; fi; shift; done
printf '#!/bin/sh\nexit 0\n' > "$out"; chmod +x "$out"
MOCK
cat > "$tmp/bin/iconutil" <<'MOCK'
#!/bin/sh
while [ "$#" -gt 0 ]; do if [ "$1" = -o ]; then shift; touch "$1"; fi; shift; done
MOCK
cat > "$tmp/bin/go" <<'MOCK'
#!/bin/sh
printf 'go CGO_ENABLED=%s GOOS=%s GOARCH=%s %s\n' "${CGO_ENABLED-}" "${GOOS-}" "${GOARCH-}" "$*" >> "$CONTRACT_LOG"
while [ "$#" -gt 0 ]; do if [ "$1" = -o ]; then shift; out=$1; fi; shift; done
printf '#!/bin/sh\nexit 0\n' > "$out"; chmod +x "$out"
MOCK
cat > "$tmp/bin/lipo" <<'MOCK'
#!/bin/sh
echo arm64
MOCK
cat > "$tmp/bin/plutil" <<'MOCK'
#!/bin/sh
case "$2" in CFBundleIdentifier) echo com.pyranthus.mora-status;; CFBundleExecutable|CFBundleName) echo 'Mora Status';; CFBundlePackageType) echo APPL;; CFBundleShortVersionString|CFBundleVersion) echo 1.2.3;; LSUIElement) echo true;; esac
MOCK
cat > "$tmp/bin/codesign" <<'MOCK'
#!/bin/bash
printf 'codesign %s\n' "$*" >> "$CONTRACT_LOG"
if [[ "$*" == *--display* ]]; then
 path="${@: -1}"
 case "$path" in */mora-tentacles) id=com.pyranthus.mora-status.tentacles;; */mora) id=com.pyranthus.mora-status.mora;; *) id=com.pyranthus.mora-status;; esac
 if [[ "$*" == *--requirements* ]]; then echo "identifier \"$id\" and subject.OU = VS8M5VJBZ5"; else printf 'Identifier=%s\nTeamIdentifier=VS8M5VJBZ5\nAuthority=Developer ID Application: fixture\nCodeDirectory flags=(runtime)\nTimestamp=fixture\n' "$id"; fi
fi
MOCK
cat > "$tmp/bin/ditto" <<'MOCK'
#!/bin/sh
exit 0
MOCK
cat > "$tmp/bin/xcrun" <<'MOCK'
#!/bin/sh
exit 1
MOCK
cat > "$tmp/bin/sleep" <<'MOCK'
#!/bin/sh
exit 0
MOCK
chmod +x "$tmp/bin/"*
printf '#!/bin/sh\nexit 0\n' > "$tmp/collector"; chmod +x "$tmp/collector"
if APP_DIR="$tmp/bad.app" sh "$root/apps/mora-menubar/build.sh" "$tmp/collector" "$tmp/missing" >/dev/null 2>&1; then exit 1; fi
if APP_DIR="$tmp/bad.app" MORA_STATUS_VERSION=invalid sh "$root/apps/mora-menubar/build.sh" "$tmp/collector" "$tmp/collector" >/dev/null 2>&1; then exit 1; fi
APP_DIR="$tmp/test.app" MORA_STATUS_VERSION=1.2.3 sh "$root/apps/mora-menubar/build.sh" "$tmp/collector" "$tmp/collector" >/dev/null
[ -x "$tmp/test.app/Contents/MacOS/mora" ]
grep -Fq '<key>CFBundleVersion</key><string>1.2.3</string>' "$tmp/test.app/Contents/Info.plist"
export APPLE_SIGNING_IDENTITY='Developer ID Application: ADIT ABHIJIT KARODE (VS8M5VJBZ5)' APPLE_TEAM_ID=VS8M5VJBZ5 APPLE_NOTARY_KEYCHAIN_PROFILE=fixture
if bash "$root/scripts/mora-status-darwin-release.sh" "$tmp/out" 1.2.3 >"$tmp/release.log" 2>&1; then echo 'mock notarization unexpectedly succeeded' >&2; exit 1; fi
python3 - "$CONTRACT_LOG" <<'PY'
import sys
s=open(sys.argv[1]).read().splitlines()
go_builds = [x for x in s if x.startswith('go ')]
for package in ('./cmd/mora-tentacles', './cmd/mora'):
    matches = [x for x in go_builds if x.split()[-1] == package]
    assert len(matches) == 1 and 'CGO_ENABLED=0 GOOS=darwin GOARCH=arm64' in matches[0], matches
signs=[x for x in s if x.startswith('codesign --force')]
assert len(signs)==3, signs
assert 'mora-tentacles' in signs[0] and '/MacOS/mora' in signs[1] and signs[2].endswith('Mora Status.app'), signs
assert all('--options runtime --timestamp' in x for x in signs)
assert any('--verify --strict' in x and '/MacOS/mora' in x and 'tentacles' not in x for x in s)
PY
echo 'Mora Status release contract passed'

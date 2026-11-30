#!/bin/sh
set -eu
cd "$(dirname "$0")"
export TMPDIR="${TMPDIR:-/tmp/mora-source-health-tmp}"
mkdir -p "$TMPDIR"
swiftc Sources/StatusData.swift Sources/ReviewReceipt.swift Tests/main.swift -o "$TMPDIR/mora-menubar-status-tests"
"$TMPDIR/mora-menubar-status-tests"
swiftc Sources/ReviewTransport.swift Tests/ReviewTransportTests.swift -o "$TMPDIR/mora-menubar-transport-tests"
"$TMPDIR/mora-menubar-transport-tests"
swiftc Sources/MenuBarIcon.swift Tests/MenuBarIconTests.swift -o "$TMPDIR/mora-menubar-icon-tests"
"$TMPDIR/mora-menubar-icon-tests"
grep -Fq '@State private var expandedSources = false' Sources/MoraStatusApp.swift
grep -Fq '.frame(width: 320)' Sources/MoraStatusApp.swift
grep -Fq '["review", "desktop", "--stdio"]' Sources/OwnerProof.swift
grep -Fq 'touchIDAuthenticationAllowableReuseDuration = 0' Sources/OwnerProof.swift
grep -Fq 'kSecAttrTokenIDSecureEnclave' Sources/OwnerProof.swift
grep -Fq 'Button("Keep as my own words")' Sources/ReviewWindow.swift
grep -Fq 'Status: \(preview.state) · Scope: \(preview.scope) · Type: \(preview.type)' Sources/ReviewWindow.swift
grep -Fq 'Canonical revision: \(preview.canonicalRevision)' Sources/ReviewWindow.swift
grep -Fq 'Display digest: \(preview.displayDigest)' Sources/ReviewWindow.swift
grep -Fq 'preview.authorExplanation' Sources/ReviewWindow.swift
! grep -E 'keyboardShortcut|defaultAction' Sources/ReviewWindow.swift
grep -Fq 'if action == "keep" {' Sources/OwnerProof.swift
grep -Fq 'op: "decision.keep"' Sources/OwnerProof.swift
echo "Compact collapsed panel checks passed"

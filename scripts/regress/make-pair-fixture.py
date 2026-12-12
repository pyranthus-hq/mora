#!/usr/bin/env python3
"""Create a deterministic synthetic app pair for the offline release-script tests."""

import argparse
import io
import json
import plistlib
import struct
import zipfile


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--version", required=True)
    parser.add_argument("--out", required=True)
    args = parser.parse_args()

    # A minimal arm64 Mach-O header suffices for the byte-only release parser.
    macho = struct.pack("<8I", 0xFEEDFACF, 0x0100000C, 0, 2, 0, 0, 0, 0)
    files = {}
    for app, executable, bundle_id in (
        ("Mora.app", "mora", "com.pyranthus.mora"),
        ("Mora Status.app", "Mora Status", "com.pyranthus.mora-status"),
    ):
        files[f"{app}/Contents/Info.plist"] = (
            plistlib.dumps(
                {
                    "CFBundleIdentifier": bundle_id,
                    "CFBundleExecutable": executable,
                    "CFBundleShortVersionString": args.version,
                    "CFBundleVersion": args.version,
                },
                sort_keys=True,
            ),
            0o644,
        )
        files[f"{app}/Contents/MacOS/{executable}"] = (macho, 0o755)
    files["release-pair.json"] = (
        json.dumps(
            {
                "source": "0" * 40,
                "status_backend": "Mora.app/Contents/MacOS/mora",
            },
            sort_keys=True,
        ).encode(),
        0o644,
    )

    out = io.BytesIO()
    with zipfile.ZipFile(out, "w") as archive:
        for name, (data, mode) in sorted(files.items()):
            info = zipfile.ZipInfo(name, date_time=(2020, 1, 1, 0, 0, 0))
            info.compress_type = zipfile.ZIP_STORED
            info.external_attr = (0o100000 | mode) << 16
            archive.writestr(info, data)
    with open(args.out, "wb") as handle:
        handle.write(out.getvalue())


if __name__ == "__main__":
    main()

#!/bin/bash
set -euo pipefail
umask 022
contents="$1/Control.app/Contents"
mkdir -p "$contents/MacOS" "$contents/Resources"
cp scripts/macos/Info.plist "$contents/"
clang -arch arm64 -arch x86_64 -mmacosx-version-min=12.0 -Os -fobjc-arc \
  -framework Foundation -framework CoreServices -framework ServiceManagement \
  scripts/macos/Control.m -o "$contents/MacOS/Control"
sips -s format icns assets/icon.png --out "$contents/Resources/Control.icns" >/dev/null

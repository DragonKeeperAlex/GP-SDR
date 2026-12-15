#!/bin/bash
# Build the native client separately from the receiver service.
set -eu
cd "$(dirname "$0")/.."
arch=${ARCH:-$(uname -m)}
out=${1:-"$PWD/build/GP-SDR Mapper.app"}
contents="$out/Contents"
mkdir -p "$contents/MacOS" "$contents/Resources"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
flags=()
# Some Command Line Tools installs ship two identical SwiftBridging
# definitions. Mask the redundant file only for this compiler process.
headers=/Library/Developer/CommandLineTools/usr/include/swift
if [[ -f "$headers/bridging.modulemap" && -f "$headers/module.modulemap" ]] &&
   grep -q 'module SwiftBridging' "$headers/bridging.modulemap" &&
   grep -q 'module SwiftBridging' "$headers/module.modulemap"; then
    touch "$tmp/empty"
    echo "{\"version\":0,\"roots\":[{\"type\":\"file\",\"name\":\"$headers/module.modulemap\",\"external-contents\":\"$tmp/empty\"}]}" > "$tmp/overlay.json"
    flags=(-vfsoverlay "$tmp/overlay.json" -Xcc -ivfsoverlay -Xcc "$tmp/overlay.json")
fi
swiftc "${flags[@]}" -parse-as-library -target "$arch-apple-macos13.0" macos/MapperStation.swift -o "$contents/MacOS/MapperStation"
cp packaging/macos/GP-SDR.icns "$contents/Resources/"
cat > "$contents/Info.plist" <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>CFBundleIdentifier</key><string>local.gpsdr.mapperstation</string>
<key>CFBundleName</key><string>GP-SDR Mapper</string>
<key>CFBundleIconFile</key><string>GP-SDR.icns</string>
<key>CFBundleExecutable</key><string>MapperStation</string>
<key>CFBundlePackageType</key><string>APPL</string>
<key>CFBundleVersion</key><string>1</string>
<key>CFBundleShortVersionString</key><string>1.0</string>
<key>LSMinimumSystemVersion</key><string>13.0</string>
<key>NSHighResolutionCapable</key><true/>
</dict></plist>
PLIST
codesign --force --sign - "$out"
codesign --verify --strict "$out"

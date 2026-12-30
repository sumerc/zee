#!/bin/bash
set -euo pipefail

# Create a macOS .dmg containing Zee.app with an Applications symlink.
# Usage: packaging/mkdmg.sh <binary> <version> <output.dmg> [output.zip]
# The settings window, zee-settings, is taken from next to <binary>, or from
# $SETTINGS_BINARY.

BINARY="${1:?Usage: mkdmg.sh <binary> <version> <output.dmg>}"
VERSION="${2:?}"
OUTPUT="${3:?}"
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"

STAGING=$(mktemp -d)
trap 'rm -rf "$STAGING"' EXIT
APP="$STAGING/Zee.app"

mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources"

SETTINGS_BINARY="${SETTINGS_BINARY:-$(dirname "$BINARY")/zee-settings}"
test -f "$SETTINGS_BINARY" || { echo "error: $SETTINGS_BINARY not found (build ./cmd/zee-settings)" >&2; exit 1; }

cp "$BINARY" "$APP/Contents/MacOS/zee"
cp "$SETTINGS_BINARY" "$APP/Contents/MacOS/zee-settings"
chmod +x "$APP/Contents/MacOS/zee" "$APP/Contents/MacOS/zee-settings"

CLEAN_VERSION="${VERSION#v}"
sed "s/__VERSION__/$CLEAN_VERSION/g" "$SCRIPT_DIR/Info.plist" > "$APP/Contents/Info.plist"

if [ -f "$SCRIPT_DIR/Zee.icns" ]; then
	cp "$SCRIPT_DIR/Zee.icns" "$APP/Contents/Resources/Zee.icns"
else
	echo "warning: $SCRIPT_DIR/Zee.icns not found, DMG will have no app icon" >&2
fi

# Ship the license + third-party attribution with the app (MIT requires the
# notices in distributions; the models are CC-BY-4.0 and need attribution).
for doc in LICENSE THIRD_PARTY_LICENSES; do
	if [ -f "$SCRIPT_DIR/../$doc" ]; then
		cp "$SCRIPT_DIR/../$doc" "$APP/Contents/Resources/$doc"
	else
		echo "warning: $doc not found, not shipped in DMG" >&2
	fi
done

(cd "$SCRIPT_DIR/.." && go run ./cmd/localmodels bundle "$APP")

assets="$SCRIPT_DIR/../models/tinyasr"
cp "$assets"/{TinyASR-LICENSE,Silero-LICENSE} "$APP/Contents/Resources/"

# Nested code first: the bundle signature covers zee-settings only once it is
# signed itself.
codesign --force --sign - --identifier com.zee.app.settings "$APP/Contents/MacOS/zee-settings"
codesign --force --sign - --identifier com.zee.app "$APP"
codesign --verify --deep --strict "$APP"

if [[ -n "${4:-}" ]]; then
	ditto -c -k --sequesterRsrc --keepParent "$APP" "$4"
fi

# Write Finder's layout without launching Finder on a release runner.
# Keep the packaging tools outside the signed app and the user's Python.
/usr/bin/python3 -m pip --disable-pip-version-check install --quiet \
	--target "$STAGING/tools" --only-binary=:all: --require-hashes \
	-r "$SCRIPT_DIR/dmg-requirements.txt"
PYTHONPATH="$STAGING/tools" /usr/bin/python3 -s -m dmgbuild \
	-s "$SCRIPT_DIR/dmg-settings.py" \
	-D app="$APP" -D background="$SCRIPT_DIR/installer.png" \
	"Zee $VERSION" "$OUTPUT"

echo "Created $OUTPUT"

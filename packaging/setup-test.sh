#!/bin/bash
# Install a disposable copy under Applications. Dragging an app from a
# checkout on the Desktop would add a Files and Folders prompt to setup.
set -euo pipefail

app="/Applications/Zee Setup Test.app"
if [[ -L "$app" ]] || { [[ -e "$app" ]] && [[ "$(plutil -extract CFBundleIdentifier raw "$app/Contents/Info.plist")" != com.zee.setup-test ]]; }; then
    echo "Refusing to replace an unrelated app at $app." >&2
    exit 1
fi
if pgrep -f "^$app/Contents/MacOS/zee-setup-test( |$)" >/dev/null; then
    echo "Quit Zee Setup Test before rebuilding it." >&2
    exit 1
fi

stage=$(mktemp -d /Applications/.zee-setup-test.XXXXXXXX)
cleanup() {
    if [[ -d "$stage/previous" && ! -e "$app" ]]; then
        mv "$stage/previous" "$app" || return
    fi
    rm -rf "$stage"
}
trap cleanup EXIT
bundle="$stage/Zee Setup Test.app"
mkdir -p "$bundle/Contents/MacOS" "$bundle/Contents/Resources"
go build -ldflags="-X main.setupTest=yes" -o "$bundle/Contents/MacOS/zee-setup-test" .
go build -tags production -o "$bundle/Contents/MacOS/zee-settings" ./cmd/zee-settings
sed -e 's/__VERSION__/1.0/g' -e 's/com\.zee\.app/com.zee.setup-test/' \
    -e 's|<string>zee</string>|<string>zee-setup-test</string>|' \
    -e 's|<string>Zee</string>|<string>Zee Setup Test</string>|' \
    -e 's/Zee needs/Zee Setup Test needs/' packaging/Info.plist > "$bundle/Contents/Info.plist"
cp packaging/Zee.icns "$bundle/Contents/Resources/Zee Setup Test.icns"
cp LICENSE THIRD_PARTY_LICENSES "$bundle/Contents/Resources/"
go run ./cmd/localmodels bundle "$bundle"
codesign --force --sign - --identifier com.zee.setup-test.settings "$bundle/Contents/MacOS/zee-settings"
codesign --force --sign - --identifier com.zee.setup-test "$bundle"
codesign --verify --deep --strict "$bundle"

if [[ -d "$app" ]]; then
    mv "$app" "$stage/previous"
fi
mv "$bundle" "$app"
if [[ "${1:-}" == --update-preview ]]; then
    open "$app" --args --update-preview
else
    open "$app"
fi

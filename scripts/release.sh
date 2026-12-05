#!/bin/sh
# Ships a Lungo release: builds the app for Apple silicon and Intel, signs it with the
# Developer ID, packs a DMG (for people) and a zip (for the app's own updater), has Apple
# notarize them, writes latest.json, tags the commit and publishes it all as a GitHub release.
# Running copies of Lungo pick it up within a few hours (desktop/update.go reads latest.json).
#
#   scripts/release.sh 0.1.4 "What changed, in a line or two."
#
# Notarizing uses a notarytool keychain profile (an App Store Connect API key), made once:
#   xcrun notarytool store-credentials lungo-notary --key AuthKey_<id>.p8 --key-id <id> --issuer <uuid>
#
# Signing needs the Developer ID's private key. When this Mac's keychain doesn't have it, the
# signing (and the DMG, which is signed too) happens on a Mac that does, over ssh:
# LUNGO_SIGN_HOST (default macmini). That Mac's keychain is unlocked in the same ssh command
# (each ssh connection has its own keychain session), with its login password from this Mac's
# keychain item macmini-screen-sharing when there is one, else typed in this terminal. The key
# never leaves that Mac. Building and notarizing stay here.
set -eu

V=${1:?usage: scripts/release.sh X.Y.Z "notes"}
NOTES=${2:-}
V=${V#v}
IDENTITY=${LUNGO_SIGN_IDENTITY:-"Developer ID Application: Teddy Oweh (W5M7LV7263)"}
NOTARY=${LUNGO_NOTARY_PROFILE:-lungo-notary}
REPO=owehx/lungo
cd "$(dirname "$0")/.."
ROOT=$PWD
export PATH="$HOME/go/bin:$PATH"

case $V in *[!0-9.]* | "" ) echo "version must look like 1.2.3" >&2; exit 1 ;; esac
if git rev-parse "v$V" >/dev/null 2>&1; then echo "v$V is already tagged" >&2; exit 1; fi
if [ -n "$(git status --porcelain -- desktop/wails.json)" ]; then
	echo "desktop/wails.json has changes of its own: commit or undo them first" >&2
	exit 1
fi
# Checked before anything is committed or tagged, so a missing login can't leave a half-made release.
if ! xcrun notarytool history --keychain-profile "$NOTARY" >/dev/null 2>&1; then
	echo "notarytool profile \"$NOTARY\" is missing or can't sign in (see the top of this script)" >&2
	exit 1
fi
SIGN_HOST=${LUNGO_SIGN_HOST:-}
if [ -z "$SIGN_HOST" ] && ! security find-identity -v -p codesigning | grep -qF "$IDENTITY"; then
	SIGN_HOST=macmini
fi
if [ -n "$SIGN_HOST" ] && ! ssh -o ConnectTimeout=15 "$SIGN_HOST" "security find-identity -v -p codesigning | grep -qF '$IDENTITY'"; then
	echo "no \"$IDENTITY\" here, and $SIGN_HOST can't be reached or doesn't have it either" >&2
	echo "(bring $SIGN_HOST online: it has the key; or LUNGO_SIGN_HOST=<another Mac with it>. A new certificate needs the Account Holder and a free slot: the team is at Apple's 5 Developer ID limit)" >&2
	exit 1
fi

# The version goes in wails.json (Info.plist) and in the binary. Only that file is committed:
# other sessions may have work in progress in this checkout, and none of it ships.
sed -i '' "s/\"productVersion\": \"[^\"]*\"/\"productVersion\": \"$V\"/" desktop/wails.json
git commit -q -m "Lungo $V" -- desktop/wails.json
git tag -a "v$V" -m "Lungo $V"

# The build is made from a clean copy of what is committed (a worktree of the tag), never
# from this checkout's files.
SRC=$(mktemp -d)
git worktree add -q --detach "$SRC" "v$V"
trap 'git worktree remove --force "$SRC" 2>/dev/null' EXIT
ln -s "$ROOT/desktop/frontend/node_modules" "$SRC/desktop/frontend/node_modules"
# wails checks this to decide whether to run npm install; the packages are the same ones.
[ -f "$ROOT/desktop/frontend/package.json.md5" ] && cp "$ROOT/desktop/frontend/package.json.md5" "$SRC/desktop/frontend/"
(cd "$SRC/desktop" && wails build -clean -platform darwin/universal -ldflags "-X main.Version=$V")
rm -rf desktop/build/bin && mkdir -p desktop/build && cp -R "$SRC/desktop/build/bin" desktop/build/bin
APP=desktop/build/bin/Lungo.app
# tmux for Macs that have none (macOS doesn't come with it; see scripts/build-tmux.sh). It is
# signed on its own, without the app's entitlements, before the app that holds it.
mkdir -p "$APP/Contents/Helpers"
cp "$("$ROOT/scripts/build-tmux.sh")" "$APP/Contents/Helpers/tmux"
[ -z "$SIGN_HOST" ] && codesign --force --options runtime --timestamp --sign "$IDENTITY" "$APP/Contents/Helpers/tmux"
# The agent synced folders run on machines (cmd/sky-agent, internal/wsync): Linux for cloud
# machines, macOS for Macs (signed like tmux; the Linux ones are plain files to macOS).
mkdir -p "$APP/Contents/Resources/agents"
for t in linux/amd64 linux/arm64 darwin/arm64 darwin/amd64; do
	os=${t%/*} arch=${t#*/} cgo=0
	[ "$os" = darwin ] && cgo=1
	(cd "$SRC" && GOOS=$os GOARCH=$arch CGO_ENABLED=$cgo go build -trimpath -ldflags="-s -w" -o "$ROOT/$APP/Contents/Resources/agents/sky-agent-$os-$arch" ./cmd/sky-agent)
	[ "$os" = darwin ] && [ -z "$SIGN_HOST" ] && codesign --force --options runtime --timestamp --sign "$IDENTITY" "$APP/Contents/Resources/agents/sky-agent-$os-$arch"
done

mkdir -p dist
ZIP=dist/Lungo-$V-mac.zip
DMG=dist/Lungo-$V.dmg
rm -f "$ZIP" "$DMG"
# Signs the helpers, then the app, packs it in a DMG and signs that, in the current folder
# (Lungo.app, entitlements.plist → Lungo.dmg). Here, or on SIGN_HOST.
SIGN='set -e
codesign --force --options runtime --timestamp --sign "$IDENTITY" Lungo.app/Contents/Helpers/tmux
for a in Lungo.app/Contents/Resources/agents/sky-agent-darwin-*; do codesign --force --options runtime --timestamp --sign "$IDENTITY" "$a"; done
codesign --force --options runtime --timestamp --entitlements entitlements.plist --sign "$IDENTITY" Lungo.app
codesign --verify --deep --strict Lungo.app
STAGE=$(mktemp -d)
ditto Lungo.app "$STAGE/Lungo.app"
ln -s /Applications "$STAGE/Applications"
hdiutil create -quiet -volname Lungo -srcfolder "$STAGE" -ov -format UDZO Lungo.dmg
rm -rf "$STAGE"
codesign --timestamp --sign "$IDENTITY" Lungo.dmg'
WORK=$(mktemp -d)
ditto "$APP" "$WORK/Lungo.app"
cp desktop/build/darwin/entitlements.plist "$WORK/"
if [ -z "$SIGN_HOST" ]; then
	(cd "$WORK" && IDENTITY=$IDENTITY sh -c "$SIGN")
else
	R=lungo-sign-$V
	(cd "$WORK" && ditto -c -k --keepParent Lungo.app app.zip)
	ssh "$SIGN_HOST" "rm -rf $R && mkdir -p $R"
	scp -q "$WORK/app.zip" "$WORK/entitlements.plist" "$SIGN_HOST:$R/"
	REMOTE="cd $R && ditto -x -k app.zip . && IDENTITY='$IDENTITY' sh -c '$(printf %s "$SIGN" | sed "s/'/'\\\\''/g")' && ditto -c -k --keepParent Lungo.app signed.zip"
	if PW=$(security find-generic-password -s macmini-screen-sharing -w 2>/dev/null); then
		printf '%s\n' "$PW" | ssh "$SIGN_HOST" "read -r pw; security unlock-keychain -p \"\$pw\" ~/Library/Keychains/login.keychain-db && $REMOTE"
	else
		ssh -t "$SIGN_HOST" "security unlock-keychain ~/Library/Keychains/login.keychain-db && $REMOTE"
	fi
	unset PW
	scp -q "$SIGN_HOST:$R/signed.zip" "$SIGN_HOST:$R/Lungo.dmg" "$WORK/"
	ssh "$SIGN_HOST" "rm -rf $R"
	rm -rf "$WORK/Lungo.app"
	(cd "$WORK" && ditto -x -k signed.zip .)
	codesign --verify --deep --strict "$WORK/Lungo.app"
fi
rm -rf "$APP"
ditto "$WORK/Lungo.app" "$APP"
mv "$WORK/Lungo.dmg" "$DMG"
rm -rf "$WORK"

# Without notarization, macOS 15 and later refuse a downloaded Lungo outright ("Apple could not
# verify…", with only a Done button). One submission of the DMG covers the app inside it; the
# ticket is then stapled to both, so they open even offline. The zip is packed after that.
xcrun notarytool submit "$DMG" --keychain-profile "$NOTARY" --wait --timeout 30m
xcrun stapler staple "$DMG"
xcrun stapler staple "$APP"
spctl -a -t install "$DMG"
spctl -a -t exec "$APP"
ditto -c -k --keepParent "$APP" "$ZIP"

SUM=$(shasum -a 256 "$ZIP" | cut -d' ' -f1)
SIZE=$(stat -f%z "$ZIP")
python3 -I - "$V" "$NOTES" "https://github.com/$REPO/releases/download/v$V/Lungo-$V-mac.zip" "$SUM" "$SIZE" > dist/latest.json <<'PY'
import json, sys
v, notes, url, sha, size = sys.argv[1:]
print(json.dumps({"version": v, "notes": notes, "mac": {"url": url, "sha256": sha, "size": int(size)}}, indent=2))
PY

git push -q origin HEAD "v$V"
gh release create "v$V" "$DMG" "$ZIP" dist/latest.json -R "$REPO" --title "Lungo $V" --notes "${NOTES:-Lungo $V}

Universal (Apple silicon and Intel), signed with Developer ID and notarized by Apple. Running copies of Lungo update themselves; to install by hand, open the DMG and drag Lungo to Applications."
echo "released Lungo $V: https://github.com/$REPO/releases/tag/v$V"

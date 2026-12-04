#!/usr/bin/env bash
# Candidate-to-+1 in-app upgrade test for the signed Fennec release artifact.
# Usage: fennec-upgrade-self.sh CANDIDATE_DIR OUT_DIR
# Needs APPLE_CERTIFICATE_BASE64 and APPLE_CERTIFICATE_PASSWORD (Developer ID).
# The +1 bundle is signed but never notarized and never leaves this host.
set -euo pipefail
umask 077
set +x

cand_dir=${1:?candidate dir}; out=${2:?out dir}
app=/Applications/Fennec.app
fen=$app/Contents/MacOS/fen
sock=$HOME/.config/fennec/ipc/control.sock
work=$(mktemp -d "${RUNNER_TEMP:-/tmp}/upgrade-self.XXXXXX")
kc=$work/signing.keychain-db
p12=$work/cert.p12
mkdir -p "$out"
result=fail; previous=; plus=; server=; orig_kcs=; kcs_saved=

fail() { echo "::error::$*"; exit 1; }
drop_keys() {
  # Restore the original user keychain search list before deleting the ephemeral keychain.
  # shellcheck disable=SC2086
  [ -z "$kcs_saved" ] || [ -z "$orig_kcs" ] || security list-keychains -d user -s $orig_kcs >/dev/null 2>&1 || true
  security delete-keychain "$kc" >/dev/null 2>&1 || true
  rm -f "$p12" "$kc"
}
cleanup() {
  drop_keys
  launchctl unsetenv FENNEC_UPDATE_FEED || true
  osascript -e 'quit app "Fennec"' >/dev/null 2>&1 || true; pkill -x Fennec || true
  [ -z "$server" ] || kill "$server" 2>/dev/null || true
  launchctl print "gui/$UID/com.runta.fennec.daemon" > "$out/daemon-launchctl.txt" 2>&1 || true
  find "$HOME/.config/fennec" "$HOME/Library/Logs/Fennec" -name '*.log' -type f 2>/dev/null |
    while read -r f; do cp "$f" "$out/daemon-$(basename "$f")" || true; done
  src=$(jq -r '.source_sha // empty' "$cand_dir/provenance.json" 2>/dev/null || true)
  jq -n --arg p "$previous" --arg n "$plus" --arg s "$src" --arg r "$result" \
    '{previous:$p, plus_one:$n, source_sha:$s, result:$r} | with_entries(select(.value != ""))' > "$out/upgrade-self.json"
}
trap cleanup EXIT
started() { date -j -f '%a %b %e %T %Y' "$(ps -o lstart= -p "$1")" +%s; }

# 1-2. Verify and install the signed/notarized candidate.
zips=()
for f in "$cand_dir"/Fennec-*-macos-arm64.zip; do
  # Only Fennec-<ver>-macos-arm64.zip; suffixed zips (-core, -symbols, ...) are not the candidate.
  if [[ $(basename "$f") =~ ^Fennec-[0-9]+(\.[0-9]+)+-macos-arm64\.zip$ ]]; then zips+=("$f"); fi
done
[ "${#zips[@]}" = 1 ] || fail 'expected one candidate zip'
zip=${zips[0]}
sumline=$(cd "$cand_dir" && awk -v n="$(basename "$zip")" '$2 == n' SHA256SUMS)
[ -n "$sumline" ] && [ "$(printf '%s\n' "$sumline" | awk 'END {print NR}')" -eq 1 ] || fail 'expected one SHA256SUMS entry for the candidate zip'
(cd "$cand_dir" && printf '%s\n' "$sumline" | shasum -a 256 -c -)
xattr -dr com.apple.quarantine "$cand_dir" || true
ditto -x -k "$zip" "$work/cand"
rm -rf "$app"; ditto "$work/cand/Fennec.app" "$app"
xattr -dr com.apple.quarantine "$app" || true
plist() { /usr/libexec/PlistBuddy "$@"; }
previous=$(plist -c 'Print :CFBundleShortVersionString' "$app/Contents/Info.plist")
[[ $previous =~ ^[0-9]+(\.[0-9]+)+$ ]] || fail "unexpected candidate version $previous"
plus=${previous%.*}.$((10#${previous##*.} + 1))

# 3. Re-stamp a throwaway +1 bundle and sign it with an ephemeral keychain.
set +x
kcpw=$(uuidgen)
printf '%s' "$APPLE_CERTIFICATE_BASE64" | base64 --decode > "$p12"
security create-keychain -p "$kcpw" "$kc"
security set-keychain-settings -lut 3600 "$kc"
security unlock-keychain -p "$kcpw" "$kc"
security import "$p12" -k "$kc" -P "$APPLE_CERTIFICATE_PASSWORD" -T /usr/bin/codesign -T /usr/bin/security >/dev/null
security set-key-partition-list -S apple-tool:,apple:,codesign: -s -k "$kcpw" "$kc" >/dev/null
orig_kcs=$(security list-keychains -d user | tr -d '"'); kcs_saved=1
# shellcheck disable=SC2086
security list-keychains -d user -s "$kc" $orig_kcs
unset APPLE_CERTIFICATE_BASE64 APPLE_CERTIFICATE_PASSWORD kcpw
id=$(security find-identity -v -p codesigning "$kc" | awk '/Developer ID Application/ {print $2; exit}')
[ -n "$id" ] || fail 'no Developer ID Application identity'

new=$work/plus/Fennec.app; mkdir -p "$work/plus"; ditto "$app" "$new"
for k in CFBundleShortVersionString CFBundleVersion; do plist -c "Set :$k $plus" "$new/Contents/Info.plist"; done
sign() { codesign --force --sign "$id" --keychain "$kc" --options runtime --timestamp "$@"; }
for f in "$new"/Contents/MacOS/*; do [ "$(basename "$f")" = fen ] || sign "$f"; done
sign --identifier com.runta.fennec "$new/Contents/MacOS/fen"
bid=$new/Contents/Resources/control-build-id
nl=; [ -n "$(tail -c1 "$bid")" ] || nl=1 # keep the candidate's trailing-newline style
shasum -a 256 "$new/Contents/MacOS/fen" | awk '{printf "%s", $1}' > "$bid"
[ -z "$nl" ] || echo >> "$bid"
sign "$new"
codesign --verify --deep --strict "$new"
team() { codesign -dv "$1" 2>&1 | sed -n 's/^TeamIdentifier=//p'; }
[ -n "$(team "$new")" ] && [ "$(team "$new")" = "$(team "$app")" ] || fail 'Team ID mismatch between candidate and +1'

# 4. Remove signing material before any app runs; serve only the +1 zip.
mkdir "$work/feed"
ditto -c -k --keepParent "$new" "$work/feed/Fennec-$plus-macos-arm64.zip"
(cd "$work/feed" && shasum -a 256 "Fennec-$plus-macos-arm64.zip" > SHA256SUMS)
drop_keys
! security list-keychains -d user | grep -q "$kc" || fail 'signing keychain still listed'
rm -rf "$work/plus"

# 5. Local feed in the public R2 schema.
port=$(python3 -c 'import socket;s=socket.socket();s.bind(("127.0.0.1",0));print(s.getsockname()[1])')
base=http://127.0.0.1:$port
jq -n --arg v "$plus" --arg b "$base" --arg z "Fennec-$plus-macos-arm64.zip" \
  '{version:$v, url:"\($b)/\($z)", assets:{($z):{url:"\($b)/\($z)"}, SHA256SUMS:{url:"\($b)/SHA256SUMS"}}}' > "$work/feed/latest.json"
python3 -m http.server "$port" --bind 127.0.0.1 --directory "$work/feed" >"$work/http.log" 2>&1 & server=$!
launchctl setenv FENNEC_UPDATE_FEED "$base/latest.json"

# 6. Launch the real app so GUI prewarm and Warm run.
open -a "$app"
for _ in $(seq 90); do [ -S "$sock" ] && break; sleep 2; done
[ -S "$sock" ] || fail 'control socket did not appear'
t0=$(date +%s)

# 7. Trigger the in-app update (15 minute timebox).
"$fen" update > "$out/update.log" 2>&1 & up=$!
deadline=$((SECONDS + 900))
while :; do
  grep -Eq 'Could not (download|install)' "$out/update.log" && fail 'update reported a download/install failure'
  s=$("$fen" update status 2>/dev/null || true)
  [ "$(jq -r .current <<<"$s" 2>/dev/null)" = "$plus" ] && break
  state=$(jq -r .state <<<"$s" 2>/dev/null || true)
  [ "$state" != error ] || fail 'update state=error'
  if ! kill -0 "$up" 2>/dev/null && [ "$state" = available ]; then fail 'update finished but state=available'; fi
  (( SECONDS < deadline )) || fail 'update timed out'
  sleep 5
done

# 8. Assert +1 is installed and running.
[ "$(plist -c 'Print :CFBundleShortVersionString' "$app/Contents/Info.plist")" = "$plus" ] || fail 'Info.plist is not +1'
dprog=$(launchctl print "gui/$UID/com.runta.fennec.daemon" | awk -F' = ' '$1 ~ /^[ \t]*program$/ {print $2; exit}')
dpid=$(launchctl print "gui/$UID/com.runta.fennec.daemon" | awk -F' = ' '$1 ~ /^[ \t]*pid$/ {print $2; exit}')
case $dprog in "$app"/*) ;; *) fail "daemon runs outside $app: $dprog";; esac
[ "$(started "$dpid")" -ge "$t0" ] || fail 'daemon was not restarted by the update'
gpid=$(pgrep -x Fennec | head -n1); [ -n "$gpid" ] && [ "$(started "$gpid")" -ge "$t0" ] || fail 'GUI was not relaunched'
codesign --verify --deep --strict "$app"
result=pass

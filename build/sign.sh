#!/usr/bin/env bash
# Signs Windows programs with the publisher's certificate (Authenticode, SHA-256, with a timestamp).
#   build/sign.sh file.exe...     signs the files in place
#   build/sign.sh --configured    only tells by its exit code whether signing is set up here
# The certificate lives in Azure Artifact Signing and never leaves it: the service signs what Jsign
# sends. The settings come from the environment or from ~/.config/furkvpn/signing.env (outside the
# repository, mode 600; another path: FURKVPN_SIGNING_ENV):
#   FURKVPN_SIGN_ENDPOINT      eus.codesigning.azure.net — the region of the signing account
#   FURKVPN_SIGN_PROFILE       <signing account>/<certificate profile>
#   FURKVPN_SIGN_CREDENTIALS   <tenant id>|<client id>|<client secret> of the app registration that
#                              has the "Artifact Signing Certificate Profile Signer" role
# Needs Java, curl and osslsigncode. Jsign is downloaded once and checked by SHA-256.
set -euo pipefail
ROOT=$(cd "$(dirname "$0")/.." && pwd)
JSIGN_VERSION=7.6
JSIGN_SHA256=6cf58aa080e7ff82656f320cff8d4a3bff30408df8766806dcba3740dd839fa5
JSIGN="$ROOT/build/.cache/jsign-$JSIGN_VERSION.jar"

ENVFILE=${FURKVPN_SIGNING_ENV:-$HOME/.config/furkvpn/signing.env}
if [ -z "${FURKVPN_SIGN_CREDENTIALS:-}" ] && [ -f "$ENVFILE" ]; then
  # shellcheck disable=SC1090
  . "$ENVFILE"
fi
configured() {
  [ -n "${FURKVPN_SIGN_ENDPOINT:-}" ] && [ -n "${FURKVPN_SIGN_PROFILE:-}" ] && [ -n "${FURKVPN_SIGN_CREDENTIALS:-}" ]
}
if [ "${1:-}" = "--configured" ]; then
  configured; exit
fi
configured || { echo "sign.sh: signing is not set up (see the head of build/sign.sh)" >&2; exit 1; }
[ $# -gt 0 ] || { echo "usage: build/sign.sh file.exe..." >&2; exit 1; }

if [ ! -f "$JSIGN" ]; then
  mkdir -p "$(dirname "$JSIGN")"
  curl -fsSL -o "$JSIGN.part" "https://github.com/ebourg/jsign/releases/download/$JSIGN_VERSION/jsign-$JSIGN_VERSION.jar"
  mv "$JSIGN.part" "$JSIGN"
fi
echo "$JSIGN_SHA256  $JSIGN" | sha256sum -c --quiet

# The secret goes to Jsign through the environment, not the command line.
export FURKVPN_SIGN_CREDENTIALS
for file in "$@"; do
  [ -f "$file" ] || { echo "sign.sh: no file $file" >&2; exit 1; }
  # NSIS hands over its uninstaller as a temporary file without ".exe"; Jsign picks the format by
  # the name, so such a file is signed under a name it understands.
  target=$file
  case "$file" in
    *.exe|*.dll) ;;
    *) target=$(mktemp --suffix=.exe); cp "$file" "$target" ;;
  esac
  java -jar "$JSIGN" --storetype TRUSTEDSIGNING \
    --keystore "$FURKVPN_SIGN_ENDPOINT" --storepass env:FURKVPN_SIGN_CREDENTIALS \
    --alias "$FURKVPN_SIGN_PROFILE" \
    --name "FurkVPN" --url "https://furkapp.net" --replace "$target" >/dev/null
  if [ "$target" != "$file" ]; then
    cat "$target" > "$file" # keeps the file NSIS is holding on to
    rm -f "$target"
  fi
  # The chain is checked on Windows; here it is enough to see who signed and that the time is stamped.
  report=$(osslsigncode verify -in "$file" 2>&1 || true)
  signer=$(grep -m1 -oE "Subject: .*" <<<"$report" || true)
  [ -n "$signer" ] || { echo "sign.sh: $file came back without a signature" >&2; exit 1; }
  grep -q "Timestamp time:" <<<"$report" || { echo "sign.sh: $file has no timestamp, the signature would expire in three days" >&2; exit 1; }
  echo "signed $(basename "$file"): ${signer#Subject: }"
done

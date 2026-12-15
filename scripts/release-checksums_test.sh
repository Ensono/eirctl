#!/usr/bin/env bash
set -euo pipefail

scripts="$(cd "$(dirname "$0")" && pwd)"
fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
cd "$fixture"
mkdir bin
for file in eirctl-{linux,darwin}-{amd64,arm64} eirctl-windows-{386,amd64,arm64}.exe; do
  echo "$file" > "bin/$file"
done

validate() { bash "$scripts/release-checksums.sh" bin; }
reject() {
  if "$@" >/dev/null 2>&1; then
    echo "Unexpected success: $*" >&2
    exit 1
  fi
}
validate > SHA256SUMS
touch bin/.unexpected
reject validate
rm bin/.unexpected
mv bin/eirctl-linux-arm64 original
reject validate
ln -s ../original bin/eirctl-linux-arm64
reject validate
unlink bin/eirctl-linux-arm64
touch bin/eirctl-linux-arm64
reject validate
mv original bin/eirctl-linux-arm64

# Stub only the remote signature check; exercise the real signed subject comparison.
export GITHUB_REPOSITORY=example/project VALIDATED_HEAD_SHA=fixture
gh() {
  [[ "$*" == *"--signer-workflow example/project/.github/workflows/release.yml --source-ref refs/heads/main --source-digest fixture" ]]
}
export -f gh
jq -Rn '[inputs | split("  ") | {name: .[1], digest: {sha256: .[0]}}] |
  {dsseEnvelope: {payloadType:"application/vnd.in-toto+json", signatures:[{}],
    payload: ({subject: reverse} | @base64)}}' < SHA256SUMS > bundle
verify() { bash "$scripts/check-release-provenance.sh" "$1" SHA256SUMS; }
verify bundle | jq -e '.payload' >/dev/null
VALIDATED_HEAD_SHA=wrong reject verify bundle
GITHUB_REPOSITORY=other/project reject verify bundle
jq 'del(.dsseEnvelope.signatures)' bundle > malformed
reject verify malformed
echo changed > bin/eirctl-linux-arm64
validate > SHA256SUMS
reject verify bundle

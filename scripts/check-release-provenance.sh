#!/usr/bin/env bash
set -euo pipefail

bundle=$1
checksums=$2
while read -r _ file; do
  gh attestation verify "bin/$file" --bundle "$bundle" \
    --repo "$GITHUB_REPOSITORY" \
    --signer-workflow "$GITHUB_REPOSITORY/.github/workflows/release.yml" \
    --source-ref refs/heads/main --source-digest "$VALIDATED_HEAD_SHA" >&2
done < "$checksums"

# Verification covers each digest. Also require the exact names and no extra subjects.
jq -ce --rawfile sums "$checksums" '
  ($sums | split("\n") | map(select(length > 0) | split("  ") |
    {name: .[1], digest: {sha256: .[0]}})) as $expected |
  .dsseEnvelope |
  select(.payloadType == "application/vnd.in-toto+json" and (.signatures | length > 0)) |
  select((.payload | @base64d | fromjson | .subject | sort_by(.name)) == $expected)
' "$bundle"

#!/usr/bin/env bash
set -euo pipefail

cd "$1"
shopt -s nullglob dotglob
expected=(
  eirctl-darwin-amd64 eirctl-darwin-arm64
  eirctl-linux-amd64 eirctl-linux-arm64
  eirctl-windows-386.exe eirctl-windows-amd64.exe eirctl-windows-arm64.exe
)
actual=(*)
if (( ${#actual[@]} != ${#expected[@]} )); then
  printf 'Unexpected release contents: %q\n' "${actual[@]}" >&2
  exit 1
fi
for file in "${expected[@]}"; do
  if [[ ! -f "$file" || -L "$file" || ! -s "$file" ]]; then
    echo "Missing or invalid release binary: $file" >&2
    exit 1
  fi
done
sha256sum -- "${expected[@]}"

#!/usr/bin/env bash
# Reject mutable selections in the maintained CI/release task contexts and
# workflow-installed tools. Keep this list scoped to configuration executed by
# the repository's lint, test, and release paths.
set -euo pipefail

fail() {
  printf 'immutable CI dependency check failed: %s\n' "$*" >&2
  exit 1
}

go_version=$(awk '$1 == "go" {print $2}' go.mod)
[[ "$go_version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail 'go.mod must select an exact Go patch'
check_go_pin() {
  local file=$1 pattern=$2 pins pin
  pins=$(grep -Eo "$pattern" "$file") || fail "missing Go pin in $file"
  while read -r pin; do
    [[ "$pin" =~ ([0-9]+\.[0-9]+\.[0-9]+)$ && "${BASH_REMATCH[1]}" == "$go_version" ]] ||
      fail "$file selects $pin; expected Go $go_version"
  done <<< "$pins"
}
for file in .github/workflows/*.yml .github/workflows/*.yaml; do
  if [[ -f "$file" ]] && grep -q 'uses: actions/setup-go@' "$file"; then
    check_go_pin "$file" 'go-version:[[:space:]]*"?[^"[:space:]]+'
  fi
done
for file in Dockerfile Dockerfile.pwsh shared/build/go/eirctl.yaml docs/ci-security.adoc; do
  check_go_pin "$file" 'golang:[^-@[:space:]]+'
done
for file in README.md CONTRIBUTING.md docs/ci-security.adoc; do
  check_go_pin "$file" 'Go `?[0-9]+\.[0-9]+(\.[0-9]+)?'
done

context_files=(eirctl.yaml shared/build/go/eirctl.yaml)
for file in "${context_files[@]}"; do
  while IFS= read -r image; do
    [[ "$image" =~ :.+@sha256:[0-9a-f]{64}$ ]] || fail "$file has a tag-only or malformed context image: $image"
  done < <(awk '
    /^contexts:/ { in_contexts=1; next }
    /^(tasks|pipelines):/ { in_contexts=0 }
    in_contexts && /^[[:space:]]+name:[[:space:]]/ { print $2 }
  ' "$file")
done

while IFS= read -r entry; do
  selector="${entry##*:}"
  [[ "$selector" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "floating GitVersion selector: $entry"
done < <(grep -RHE "versionSpec:[[:space:]]*['\"]?" .github/workflows | sed -E "s/.*versionSpec:[[:space:]]*['\"]?([^'\"]+).*/GitVersion:\1/")

if grep -RInE 'govulncheck@latest|govulncheck@v?[0-9]+\.[0-9]+$' eirctl.yaml shared/build/go/eirctl.yaml >/dev/null; then
  fail "govulncheck must use an exact reviewed module version"
fi
if ! grep -RInE 'govulncheck@v[0-9]+\.[0-9]+\.[0-9]+' eirctl.yaml shared/build/go/eirctl.yaml >/dev/null; then
  fail "missing exact govulncheck module version"
fi

if ! grep -Eq 'go install github\.com/boumenot/gocover-cobertura@v[0-9]+\.[0-9]+\.[0-9]+$' shared/build/go/eirctl.yaml; then
  fail "gocover-cobertura must use an exact reviewed module version"
fi

printf 'immutable CI dependency checks passed\n'

#!/usr/bin/env bash
# Usage: scripts/store-tests.sh
# Runs, without the race detector, the tests of the packages that open a store (their tests import
# internal/store/storetest) and are not in the coverage floor's list, so that their write transactions meet the
# non-race guard (Hallpass HP-DB-004, SM_TEST_TX_MAX) too: the race run's guard is relaxed (ADR-0062). The list is
# computed, so a new package is included without editing anything. The coverage floor runs on hosted CI at 3 s, so
# the packages in STRICT_PACKAGES are on the floor's list and run here too, at the strict 1 s limit.
set -euo pipefail

cd "$(dirname "$0")/.."
GO="${GO:-go}"
# Floor packages that must also meet the strict non-race limit on hosted CI (ADR-0062, update 2026-12-27).
STRICT_PACKAGES=(internal/approvals)

module=$("$GO" list -m)
floor=$(./scripts/coverage-floor.sh --list)
users=$("$GO" list -f '{{.ImportPath}}: {{join .TestImports " "}} {{join .XTestImports " "}} ' ./... |
  awk -v s="$module/internal/store/storetest " 'index($0, s) { sub(/:.*/, ""); print }')

packages=()
while IFS= read -r pkg; do
  [[ -n "$pkg" ]] || continue
  rel="${pkg#"$module"/}"
  grep -qxF -- "$rel" <<<"$floor" || packages+=("./$rel")
done <<<"$users"
for rel in "${STRICT_PACKAGES[@]}"; do
  [[ " ${packages[*]:-} " == *" ./$rel "* ]] || packages+=("./$rel")
done
[[ ${#packages[@]} -gt 0 ]] || { echo "FAIL  no store-backed package found"; exit 1; }

echo "store tests: ${#packages[@]} packages: ${packages[*]}"
# One package at a time, as the coverage floor in CI: more at once on a 4-core runner adds lock-hold noise.
# -count=1: every test runs, never a cached pass from a restored build cache.
"$GO" test -p 1 -count=1 -timeout 20m "${packages[@]}"

#!/usr/bin/env bash
# Usage: scripts/store-tests.sh
# Runs, without the race detector, the tests of every package that opens a store (their tests import
# internal/store/storetest, which nothing but test files may import: gate-scripts-test.sh checks that), so that their write transactions meet the non-race guard (Hallpass HP-DB-004,
# SM_TEST_TX_MAX): on hosted CI the race run and the coverage floor allow 3 s, and ci's store-tests job sets the strict
# 1 s limit (ADR-0062). The list is computed, so a new package is included without editing anything.
set -euo pipefail

cd "$(dirname "$0")/.."
GO="${GO:-go}"
module=$("$GO" list -m)
users=$("$GO" list -f '{{.ImportPath}}: {{join .TestImports " "}} {{join .XTestImports " "}} ' ./... |
  awk -v s="$module/internal/store/storetest " 'index($0, s) { sub(/:.*/, ""); print }')

packages=()
while IFS= read -r pkg; do
  [[ -n "$pkg" ]] || continue
  packages+=("./${pkg#"$module"/}")
done <<<"$users"
[[ ${#packages[@]} -gt 0 ]] || { echo "FAIL  no store-backed package found"; exit 1; }

echo "store tests: ${#packages[@]} packages: ${packages[*]}"
# One package at a time, as the coverage floor in CI: more at once on a 4-core runner adds lock-hold noise.
# -count=1: every test runs, never a cached pass from a restored build cache.
"$GO" test -p 1 -count=1 -timeout 20m "${packages[@]}"

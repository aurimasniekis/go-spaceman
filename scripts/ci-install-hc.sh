#!/usr/bin/env bash
# Installs herdr-core for the CI jobs that need a real core: downloads release HC_VERSION for linux/x86_64, checks it
# against HC_SHA256 and puts it, as herdr-core and hc, on the PATH of the job's later steps. It also names it in their
# SM_SMOKE_HC, for the deploy smoke scripts.
set -euo pipefail

: "${HC_VERSION:?}" "${HC_SHA256:?}" "${RUNNER_TEMP:?}" "${GITHUB_PATH:?}" "${GITHUB_ENV:?}"

dir="$RUNNER_TEMP/hc"
mkdir -p "$dir"
curl -fsSL --retry 5 --retry-all-errors -o "$dir/hc.tar.gz" \
  "https://releases.herdr.dev/core/$HC_VERSION/herdr-core-linux-x86_64.tar.gz"
echo "$HC_SHA256  $dir/hc.tar.gz" | sha256sum -c -
tar -xzf "$dir/hc.tar.gz" -C "$dir" herdr-core
ln -s herdr-core "$dir/hc"
"$dir/hc" --version
echo "$dir" >>"$GITHUB_PATH"
echo "SM_SMOKE_HC=$dir/hc" >>"$GITHUB_ENV"

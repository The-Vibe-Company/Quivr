#!/usr/bin/env bash
# Run from the repository root with GOMODCACHE pointing at a dedicated cache.
set -euo pipefail
: "${GOMODCACHE:?Set GOMODCACHE to the release Go cache}"
export GOWORK=off GOTOOLCHAIN=local
repo_root=$PWD

for mod in go.mod deploy/plugins/go.mod plugins/*/go.mod; do
    module_dir=$(dirname "$mod")
    echo "Preparing locked modules for $module_dir"
    (
        cd "$module_dir"
        python3 "$repo_root/scripts/ci_fetch.py" -- go mod download
        go mod verify
    )
done

# Downloads must be verifiable against the locks that image builders get.
git diff --exit-code HEAD -- '*.mod' '*.sum'

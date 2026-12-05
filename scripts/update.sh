#!/usr/bin/env bash
# Update the current production branch and deploy it.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
exec 9> .git/firefly-deploy.lock
flock 9

if ! git symbolic-ref --quiet HEAD >/dev/null; then
    echo "The release checkout is detached. Use GitHub Actions to deploy a release." >&2
    exit 1
fi
if ! git diff HEAD --quiet; then
    echo "Tracked deployment files have local changes." >&2
    exit 1
fi

git pull --ff-only
bash scripts/deploy-backend.sh

#!/usr/bin/env bash
# Runs the console's checks in the pinned Playwright image (Node, Chromium),
# so the host needs neither Node nor a browser:
#   console/test/e2e/run-in-docker.sh
# The repository is mounted (the mock server reads deploy/console/nginx.conf
# for the real CSP); node_modules lives in a container-only volume so the
# host's own install, if any, is never used or overwritten.
set -euo pipefail
IMAGE="mcr.microsoft.com/playwright:v1.66.1-noble@sha256:6e51ecafc37cbc4a35e851b5610767561f89e7f0de7d2e91032b74a24f854199"
repo="$(cd "$(dirname "$0")/../../.." && pwd)"
exec docker run --rm --init --ipc=host \
  -v "$repo:/repo" -v mizan-console-node-modules:/repo/console/node_modules \
  -w /repo/console -e CI=1 -e npm_config_update_notifier=false \
  "$IMAGE" bash -c 'node --version && npm ci --no-audit && npx tsc --noEmit -p . && npm test && npm run build && npm run e2e'

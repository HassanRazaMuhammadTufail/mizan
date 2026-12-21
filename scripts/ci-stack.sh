#!/usr/bin/env bash
# CI only (.github/workflows/stack.yml): helpers for running the real stack
# on a throwaway GitHub Linux runner.
#
#   scripts/ci-stack.sh prepare     secrets, certificates, rendered edge config;
#                                   make them readable by the containers' users
#   scripts/ci-stack.sh logs NAME   every compose service's log into
#                                   bin/stack-logs/NAME.log (for the artifact)
#
# Why prepare exists: `make secrets certs` writes keys and passwords 0600,
# owned by the user who ran make. Docker Desktop on macOS hides this; on Linux
# a container running as another uid (the services run as 65532, Kafka,
# Keycloak and Kong as their own users) cannot read its bind-mounted files
# (docs/runbooks/ledger.md). On a laptop the advice is to chmod the few files
# a service mounts. A CI runner is thrown away after the job and its secrets
# are generated for that job only, so here every file is made world-readable,
# and a default ACL on .secrets/ and .certs/ makes the files rendered later
# (make edge-up renders Kong's config and Keycloak's realm again, umask 077)
# readable too. bin/statements is written by the jobs as uid 65532.
#
# It refuses to run outside CI: on a laptop it would widen the secrets'
# permissions.
set -euo pipefail
cd "$(dirname "$0")/.."

[ "${CI:-}" = true ] || { echo "ci-stack: CI only (it makes .secrets/ world-readable); see docs/runbooks/services.md" >&2; exit 1; }

case "${1:-}" in
prepare)
  for tool in setfacl xxd; do
    command -v "$tool" >/dev/null || { sudo apt-get update -qq && sudo apt-get install -y -qq acl xxd; break; }
  done
  docker version --format 'docker {{.Server.Version}}'
  docker compose version
  make --no-print-directory secrets certs edge-config
  for d in .secrets .certs; do
    chmod -R a+rX "$d"
    setfacl -d -m u::rwX,g::rX,o::rX "$d"
  done
  mkdir -p bin/smoke bin/statements bin/stack-logs
  chmod 0777 bin/statements
  ;;
logs)
  name=${2:?usage: ci-stack.sh logs NAME}
  mkdir -p bin/stack-logs
  docker compose --profile core --profile cards --profile jobs --profile events --profile ai --profile edge \
    ps -a > "bin/stack-logs/$name.ps.txt" 2>&1 || true
  docker compose --profile core --profile cards --profile jobs --profile events --profile ai --profile edge \
    logs --no-color --timestamps > "bin/stack-logs/$name.log" 2>&1 || true
  docker stats --no-stream > "bin/stack-logs/$name.stats.txt" 2>&1 || true
  free -m >> "bin/stack-logs/$name.stats.txt" 2>&1 || true
  ;;
*)
  echo "usage: ci-stack.sh prepare | logs NAME" >&2
  exit 2
  ;;
esac

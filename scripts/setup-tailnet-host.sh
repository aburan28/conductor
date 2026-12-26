#!/usr/bin/env bash
# Install/join Tailscale, then publish a loopback-bound conductord privately.
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib/tailscale-setup.sh"

usage() {
  cat <<'EOF'
Usage: scripts/setup-tailnet-host.sh [--endpoint http[s]://127.0.0.1:PORT]

Installs Tailscale on Linux (official installer) or macOS (signed standalone package),
starts it, and opens the interactive sign-in flow when needed. The Conductor
daemon must already be listening on the specified loopback endpoint (default:
https://127.0.0.1:8443). This script publishes only to the private tailnet.
EOF
}

endpoint=https://127.0.0.1:8443
while (($#)); do
  case $1 in
    --endpoint)
      if (($# < 2)); then usage >&2; exit 2; fi
      endpoint=$2; shift 2 ;;
    --help|-h) usage; exit 0 ;;
    *) usage >&2; exit 2 ;;
  esac
done
endpoint=${endpoint%/}
if [[ ! $endpoint =~ ^https?://(127\.0\.0\.1|localhost|\[::1\]):[0-9]+$ ]]; then
  echo 'endpoint must be a loopback HTTP(S) URL with an explicit port' >&2
  exit 2
fi

for cmd in conductor curl; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "$cmd is required" >&2
    exit 1
  fi
done
ensure_tailscale
if [[ $endpoint == https:* ]]; then
  curl -kfsS --connect-timeout 3 --max-time 8 -o /dev/null "$endpoint/v1/health"
else
  curl -fsS --connect-timeout 3 --max-time 8 -o /dev/null "$endpoint/v1/health"
fi

# Conductor selects the full backend URL, runs Serve, and verifies its root route.
conductor publish --endpoint "$endpoint"

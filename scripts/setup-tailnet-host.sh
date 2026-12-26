#!/usr/bin/env bash
# Publish a running, loopback-bound conductord to the private tailnet.
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: scripts/setup-tailnet-host.sh [--endpoint http[s]://127.0.0.1:PORT]

Tailscale must already be installed, running, and signed in. The Conductor
daemon must be listening on the specified loopback endpoint (default:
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

if command -v tailscale >/dev/null 2>&1; then
  ts_cli=$(command -v tailscale)
elif [[ -x /Applications/Tailscale.app/Contents/MacOS/Tailscale ]]; then
  ts_cli=/Applications/Tailscale.app/Contents/MacOS/Tailscale
else
  echo 'Tailscale is not installed; install it, sign in, then rerun this script' >&2
  exit 1
fi
for cmd in conductor curl; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "$cmd is required" >&2
    exit 1
  fi
done
if [[ -z $("$ts_cli" ip -4) ]]; then
  echo 'Tailscale is not connected; sign in to the intended tailnet first' >&2
  exit 1
fi
if [[ $endpoint == https:* ]]; then
  curl -kfsS --connect-timeout 3 --max-time 8 -o /dev/null "$endpoint/v1/health"
else
  curl -fsS --connect-timeout 3 --max-time 8 -o /dev/null "$endpoint/v1/health"
fi

# Conductor selects the full backend URL, runs Serve, and verifies its root route.
conductor publish --endpoint "$endpoint"

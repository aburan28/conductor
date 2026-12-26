#!/usr/bin/env bash
# Connect this machine's Conductor CLI and one coding tool to a tailnet leader.
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: scripts/setup-tailnet-client.sh --endpoint https://HOST --project SLUG
       [--tool codex|claude|cursor] [--sso]

Tailscale must already be installed, running, and signed in. Without --sso,
Conductor must already have a saved token for this leader. To get one, accept
an invite or run conductor login separately. No token is accepted by this
script or placed in command arguments.
EOF
}

endpoint= project= tool=codex sso=false
while (($#)); do
  case $1 in
    --endpoint|--project|--tool)
      if (($# < 2)); then usage >&2; exit 2; fi
      case $1 in
        --endpoint) endpoint=$2 ;;
        --project) project=$2 ;;
        --tool) tool=$2 ;;
      esac
      shift 2 ;;
    --sso) sso=true; shift ;;
    --help|-h) usage; exit 0 ;;
    *) usage >&2; exit 2 ;;
  esac
done
endpoint=${endpoint%/}
if [[ ! $endpoint =~ ^https://[A-Za-z0-9.-]+(:[0-9]+)?$ || -z $project ]]; then
  usage >&2
  exit 2
fi
case $tool in codex|claude|cursor) ;; *) usage >&2; exit 2 ;; esac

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
curl -fsS --connect-timeout 3 --max-time 8 -o /dev/null "$endpoint/v1/health"

login=(conductor login --endpoint "$endpoint" --project "$project")
if [[ $sso == true ]]; then login+=(--sso); fi
"${login[@]}"
conductor integrate "$tool" --transport http --endpoint "$endpoint"
printf 'Connected %s to %s (project %s).\n' "$tool" "$endpoint" "$project"

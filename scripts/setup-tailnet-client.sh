#!/usr/bin/env bash
# Install/join Tailscale, then connect Conductor and one coding tool to a leader.
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib/tailscale-setup.sh"

usage() {
  cat <<'EOF'
Usage: scripts/setup-tailnet-client.sh --endpoint https://HOST --project SLUG
       [--tool codex|claude|cursor] [--sso]

Installs Tailscale on Linux or macOS and opens sign-in when needed. Without
--sso, Conductor must already have a saved token for this leader. To get one,
accept an invite or run conductor login separately. No token is accepted by
this script or placed in command arguments.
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

for cmd in conductor curl; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "$cmd is required" >&2
    exit 1
  fi
done
ensure_tailscale
curl -fsS --connect-timeout 3 --max-time 8 -o /dev/null "$endpoint/v1/health"

login=(conductor login --endpoint "$endpoint" --project "$project")
if [[ $sso == true ]]; then login+=(--sso); fi
"${login[@]}"
conductor integrate "$tool" --transport http --endpoint "$endpoint"
printf 'Connected %s to %s (project %s).\n' "$tool" "$endpoint" "$project"

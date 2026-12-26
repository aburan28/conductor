#!/usr/bin/env bash
# Offline checks for the setup wrappers; no Tailscale or Conductor service needed.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
tmp=$(mktemp -d "$root/.tailnet-test.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin"
export TEST_CALLS="$tmp/calls"
export PATH="$tmp/bin:$PATH"

cat >"$tmp/bin/tailscale" <<'EOF'
#!/usr/bin/env bash
if [[ $* == 'ip -4' ]]; then printf '%s\n' "${TEST_TS_IP-100.100.100.1}"; fi
EOF
cat >"$tmp/bin/curl" <<'EOF'
#!/usr/bin/env bash
printf 'curl %s\n' "$*" >>"$TEST_CALLS"
EOF
cat >"$tmp/bin/conductor" <<'EOF'
#!/usr/bin/env bash
printf 'conductor %s\n' "$*" >>"$TEST_CALLS"
EOF
chmod +x "$tmp/bin/"*

"$root/scripts/setup-tailnet-host.sh" --endpoint https://127.0.0.1:8443
calls=$(<"$TEST_CALLS")
[[ $calls == *'conductor publish --endpoint https://127.0.0.1:8443'* ]]
[[ $calls == *'curl -kfsS'* ]]

: >"$TEST_CALLS"
if "$root/scripts/setup-tailnet-host.sh" --endpoint https://public.example:8443 >"$tmp/out" 2>&1; then
  echo 'host accepted a non-loopback backend' >&2
  exit 1
fi
[[ ! -s $TEST_CALLS ]]

if TEST_TS_IP='' "$root/scripts/setup-tailnet-host.sh" >"$tmp/out" 2>&1; then
  echo 'host published without a connected tailnet' >&2
  exit 1
fi
[[ ! -s $TEST_CALLS ]]

"$root/scripts/setup-tailnet-client.sh" --endpoint https://leader.tailnet.ts.net \
  --project example --tool codex --sso
calls=$(<"$TEST_CALLS")
[[ $calls == *'curl -fsS'* ]]
[[ $calls == *'conductor login --endpoint https://leader.tailnet.ts.net --project example --sso'* ]]
[[ $calls == *'conductor integrate codex --transport http --endpoint https://leader.tailnet.ts.net'* ]]

echo 'tailnet setup checks passed'

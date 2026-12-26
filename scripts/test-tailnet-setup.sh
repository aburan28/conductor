#!/usr/bin/env bash
# Offline checks for the setup wrappers; no Tailscale or Conductor service needed.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
tmp=$(mktemp -d "$root/.tailnet-test.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin"
export TEST_CALLS="$tmp/calls"
export TEST_BIN="$tmp/bin"
export PATH="$tmp/bin:$PATH"

cat >"$tmp/bin/uname" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "${TEST_PLATFORM-Linux}"
EOF
cat >"$tmp/bin/tailscale" <<'EOF'
#!/usr/bin/env bash
if [[ $* == 'ip -4' ]]; then
  if [[ -n ${TEST_TS_STATE_FILE-} && -f $TEST_TS_STATE_FILE ]]; then
    cat "$TEST_TS_STATE_FILE"
  else
    printf '%s\n' "${TEST_TS_IP-100.100.100.1}"
  fi
fi
if [[ $* == 'up' ]]; then
  printf 'tailscale up\n' >>"$TEST_CALLS"
  if [[ -n ${TEST_TS_STATE_FILE-} ]]; then printf '100.100.100.1\n' >"$TEST_TS_STATE_FILE"; fi
fi
EOF
cp "$tmp/bin/tailscale" "$tmp/tailscale-stub"
cat >"$tmp/bin/curl" <<'EOF'
#!/usr/bin/env bash
printf 'curl %s\n' "$*" >>"$TEST_CALLS"
if [[ $* == *'https://tailscale.com/install.sh'* ]]; then
  while (($#)); do
    if [[ $1 == -o ]]; then
      cat >"$2" <<'INSTALL'
cp "$TEST_TS_STUB" "$TEST_BIN/tailscale"
chmod +x "$TEST_BIN/tailscale"
INSTALL
      break
    fi
    shift
  done
fi
if [[ $* == *'Tailscale-latest-macos.pkg'* ]]; then
  while (($#)); do
    if [[ $1 == -o ]]; then printf 'package fixture\n' >"$2"; break; fi
    shift
  done
fi
EOF
cat >"$tmp/bin/conductor" <<'EOF'
#!/usr/bin/env bash
printf 'conductor %s\n' "$*" >>"$TEST_CALLS"
EOF
cat >"$tmp/bin/sudo" <<'EOF'
#!/usr/bin/env bash
printf 'sudo %s\n' "$*" >>"$TEST_CALLS"
"$@"
EOF
cat >"$tmp/bin/systemctl" <<'EOF'
#!/usr/bin/env bash
exit 0
EOF
cat >"$tmp/bin/pkgutil" <<'EOF'
#!/usr/bin/env bash
if [[ ${TEST_BAD_SIGNATURE-} == 1 ]]; then
  printf 'Status: unsigned\n'
  exit 0
fi
printf 'Status: signed by a certificate trusted by macOS\nDeveloper ID Installer: Tailscale Inc. (W5364U7YZB)\n'
EOF
cat >"$tmp/bin/installer" <<'EOF'
#!/usr/bin/env bash
cp "$TEST_TS_STUB" "$TAILSCALE_APP_CLI"
chmod +x "$TAILSCALE_APP_CLI"
EOF
cat >"$tmp/bin/open" <<'EOF'
#!/usr/bin/env bash
printf 'open %s\n' "$*" >>"$TEST_CALLS"
EOF
export TEST_TS_STUB="$tmp/tailscale-stub"
chmod +x "$tmp/bin/"*

"$root/scripts/setup-tailnet-host.sh" --endpoint https://127.0.0.1:8443
calls=$(<"$TEST_CALLS")
[[ $calls == *'conductor publish --endpoint https://127.0.0.1:8443'* ]]
[[ $calls == *'curl -kfsS'* ]]
[[ $calls == *'sudo systemctl enable --now tailscaled'* ]]
[[ $calls != *'tailscale up'* ]]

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
calls=$(<"$TEST_CALLS")
[[ $calls != *'conductor publish'* ]]

# A disconnected Linux host prompts for interactive sign-in before publishing.
: >"$TEST_CALLS"
TEST_TS_IP='' TEST_TS_STATE_FILE="$tmp/connected" "$root/scripts/setup-tailnet-host.sh"
calls=$(<"$TEST_CALLS")
[[ $calls == *'tailscale up'* ]]
[[ $calls == *'conductor publish'* ]]
rm "$tmp/connected"

# A fresh Linux host downloads and runs the official installer, then joins.
: >"$TEST_CALLS"
rm "$tmp/bin/tailscale"
"$root/scripts/setup-tailnet-host.sh" --endpoint http://127.0.0.1:8080
calls=$(<"$TEST_CALLS")
[[ $calls == *'https://tailscale.com/install.sh'* ]]
[[ $calls == *'sudo sh '* ]]
[[ $calls == *'conductor publish --endpoint http://127.0.0.1:8080'* ]]

# On macOS verify and install the standalone package, then open its UI.
: >"$TEST_CALLS"
rm "$tmp/bin/tailscale"
TEST_PLATFORM=Darwin TAILSCALE_APP_CLI="$tmp/bin/tailscale-app" "$root/scripts/setup-tailnet-host.sh"
calls=$(<"$TEST_CALLS")
[[ $calls == *'Tailscale-latest-macos.pkg'* ]]
[[ $calls == *'sudo installer -pkg '* ]]
[[ $calls == *'open -a Tailscale'* ]]

: >"$TEST_CALLS"
rm "$tmp/bin/tailscale-app"
if TEST_PLATFORM=Darwin TAILSCALE_APP_CLI="$tmp/bin/tailscale-app" \
  TEST_BAD_SIGNATURE=1 "$root/scripts/setup-tailnet-host.sh" >"$tmp/out" 2>&1; then
  echo 'macOS installer accepted an untrusted package' >&2
  exit 1
fi
calls=$(<"$TEST_CALLS")
[[ $calls != *'sudo installer'* ]]
[[ $calls != *'conductor publish'* ]]

cp "$TEST_TS_STUB" "$TEST_BIN/tailscale"
chmod +x "$TEST_BIN/tailscale"
"$root/scripts/setup-tailnet-client.sh" --endpoint https://leader.tailnet.ts.net \
  --project example --tool codex --sso
calls=$(<"$TEST_CALLS")
[[ $calls == *'curl -fsS'* ]]
[[ $calls == *'conductor login --endpoint https://leader.tailnet.ts.net --project example --sso'* ]]
[[ $calls == *'conductor integrate codex --transport http --endpoint https://leader.tailnet.ts.net'* ]]

echo 'tailnet setup checks passed'

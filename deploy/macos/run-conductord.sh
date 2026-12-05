#!/bin/sh
# launchd entry point for the control plane (com.conductor.control-plane).
#
# launchd starts a job with a bare environment, but conductord reads provider keys and PATH
# from its environment and hands both to the harness processes it starts. That environment
# lives in conductord.env (mode 0600) in the state directory, so the plist holds no keys.
# Everything after this script is the daemon's own argument list.
#
#   CONDUCTOR_STATE_DIR  where conductord.env is (default ~/.conductor)
#   CONDUCTOR_DAEMON     the conductord binary (default ~/.local/bin/conductord)
set -eu

ENV_FILE="${CONDUCTOR_STATE_DIR:-$HOME/.conductor}/conductord.env"
if [ ! -r "$ENV_FILE" ]; then
  echo "run-conductord: $ENV_FILE is missing; see deploy/macos/SUPERVISION.md" >&2
  exit 78
fi
set -a
# The file is written by the operator at install time; there is nothing here to follow.
# shellcheck source=/dev/null
. "$ENV_FILE"
set +a
exec "${CONDUCTOR_DAEMON:-$HOME/.local/bin/conductord}" "$@"

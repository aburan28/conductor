#!/usr/bin/env bash
# Shared, interactive Tailscale setup for Conductor's host/client CLI wrappers.

tailscale_cli() {
  # On macOS the app binary needs its bundle path; a plain symlink can crash.
  if [[ $(uname -s) == Darwin ]]; then
    local app_cli=${TAILSCALE_APP_CLI:-/Applications/Tailscale.app/Contents/MacOS/Tailscale}
    if [[ -x $app_cli ]]; then
      printf '%s\n' "$app_cli"
    else
      return 1
    fi
  else
    command -v tailscale
  fi
}

install_tailscale() {
  case $(uname -s) in
    Darwin)
      if [[ $EUID -eq 0 ]]; then
        echo 'Run as your normal user; this script uses sudo only for Tailscale installation' >&2
        return 1
      fi
      if ! command -v sudo >/dev/null 2>&1 || ! command -v pkgutil >/dev/null 2>&1; then
        echo 'sudo and pkgutil are required for macOS installation' >&2
        return 1
      fi
      local install_dir package signature
      install_dir=$(mktemp -d)
      package="$install_dir/Tailscale.pkg"
      if ! curl -fsSL https://pkgs.tailscale.com/stable/Tailscale-latest-macos.pkg -o "$package"; then
        rm -rf "$install_dir"
        return 1
      fi
      if ! signature=$(pkgutil --check-signature "$package"); then
        rm -rf "$install_dir"
        echo 'Tailscale package signature check failed' >&2
        return 1
      fi
      if [[ $signature != *'Status: signed by a certificate trusted'* ||
            $signature != *'Developer ID Installer: Tailscale Inc.'* ]]; then
        rm -rf "$install_dir"
        echo 'Tailscale package is not signed by the expected developer' >&2
        return 1
      fi
      if ! sudo installer -pkg "$package" -target /; then
        rm -rf "$install_dir"
        return 1
      fi
      rm -rf "$install_dir"
      ;;
    Linux)
      if [[ $EUID -eq 0 ]]; then
        echo 'Run as your normal user; this script uses sudo only for Tailscale setup' >&2
        return 1
      fi
      if ! command -v sudo >/dev/null 2>&1; then
        echo 'sudo is required to install Tailscale on Linux' >&2
        return 1
      fi
      # Use the same official installer as deploy/aws/prepare-host.sh, saved
      # locally before execution so download errors cannot be piped to a shell.
      local installer
      installer=$(mktemp)
      if ! curl -fsSL https://tailscale.com/install.sh -o "$installer"; then
        rm -f "$installer"
        return 1
      fi
      if ! sudo sh "$installer"; then
        rm -f "$installer"
        return 1
      fi
      rm -f "$installer"
      ;;
    *)
      echo 'Automated installation supports Linux and macOS only' >&2
      return 1
      ;;
  esac
}

ensure_tailscale() {
  local cli
  if ! cli=$(tailscale_cli); then
    echo 'Installing Tailscale...'
    install_tailscale
    cli=$(tailscale_cli) || {
      echo 'Tailscale was installed but its CLI could not be found' >&2
      return 1
    }
  fi

  case $(uname -s) in
    Darwin)
      # The GUI owns macOS network-extension approval and browser sign-in.
      open -a Tailscale
      local attempt
      for attempt in 1 2 3 4 5 6 7 8 9 10; do
        if "$cli" status --json >/dev/null 2>&1; then break; fi
        sleep 1
      done
      ;;
    Linux)
      if [[ $EUID -eq 0 ]]; then
        echo 'Run as your normal user; Conductor must keep your user credentials' >&2
        return 1
      fi
      if ! command -v sudo >/dev/null 2>&1; then
        echo 'sudo is required to start tailscaled and join the tailnet' >&2
        return 1
      fi
      if command -v systemctl >/dev/null 2>&1; then
        sudo systemctl enable --now tailscaled
      elif command -v service >/dev/null 2>&1; then
        sudo service tailscaled start
      else
        echo 'Start tailscaled with your service manager, then rerun this script' >&2
        return 1
      fi
      ;;
  esac

  if [[ -z $("$cli" ip -4 2>/dev/null) ]]; then
    echo 'Sign in to the intended tailnet in the browser or Tailscale app...'
    if [[ $(uname -s) == Linux ]]; then
      sudo "$cli" up
    else
      "$cli" up
    fi
  fi
  if [[ -z $("$cli" ip -4 2>/dev/null) ]]; then
    echo 'Tailscale is not connected; finish sign-in and rerun this script' >&2
    return 1
  fi
}

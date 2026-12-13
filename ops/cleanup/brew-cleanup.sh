#!/usr/bin/env bash
# Runs Homebrew cache clean-up as the hubadmin user (Master Plan 12.4, Part 20 C21; Dev Plan §5.2).
# Invoked by /Users/hubadmin/Library/LaunchAgents/com.guildhall.brew-cleanup.plist on Sunday or when
# guildd updates $GH/run/brew-cleanup.trigger during a Level 2/3 clean-up pass.
set -euo pipefail

TRIGGER_PATH="${1:-/Users/guildhall/GuildHall/run/brew-cleanup.trigger}"
PRUNE_DAYS=14

if [[ -f "${TRIGGER_PATH}" ]]; then
  parsed="$(sed -n 's/.*"prune_days":[[:space:]]*\([0-9][0-9]*\).*/\1/p' "${TRIGGER_PATH}" | head -n 1 || true)"
  if [[ -n "${parsed}" && "${parsed}" -gt 0 ]]; then
    PRUNE_DAYS="${parsed}"
  fi
fi

if ! command -v brew >/dev/null 2>&1; then
  exit 0
fi

brew cleanup --prune="${PRUNE_DAYS}"

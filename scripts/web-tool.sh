#!/bin/sh
# web-tool.sh — run node or pnpm for the web make targets, through a mise home
# kept in this checkout (.tools/mise, or $WEB_TOOLS).
#
# That mise home reads your own mise installs but never writes to them, and
# installs only what they lack. Run against your own mise home, `mise exec`
# deletes every version that `mise upgrade` replaced once upgrade.prune_after
# (24h by default) has passed, though other projects may still use it.
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
tools=${WEB_TOOLS:-$root/.tools/mise}

export MISE_SHARED_INSTALL_DIRS="${MISE_SHARED_INSTALL_DIRS:+$MISE_SHARED_INSTALL_DIRS:}${MISE_DATA_DIR:-${XDG_DATA_HOME:-$HOME/.local/share}/mise}/installs"
export MISE_DATA_DIR="$tools/data"
export MISE_STATE_DIR="$tools/state"
export MISE_CACHE_DIR="$tools/cache"
export MISE_CONFIG_DIR="$tools/config"
export MISE_GLOBAL_CONFIG_FILE="$tools/config/config.toml"
# Without a ceiling, mise also loads config files in the directories above
# this checkout and adds the tools they list to every web command.
export MISE_CEILING_PATHS="$(dirname "$root")"

exec mise exec node@26 pnpm@12 -- "$@"

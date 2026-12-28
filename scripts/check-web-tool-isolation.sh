#!/usr/bin/env bash
# check-web-tool-isolation.sh — show that the web make targets leave your own
# mise home alone.
#
# A mise command such as `mise exec`, run against your mise home, deletes each
# version that `mise upgrade` replaced once upgrade.prune_after has passed.
# When the web targets ran `mise exec -- pnpm` there, a test run deleted tool
# versions other projects were using. This builds a throwaway mise home holding
# node 26, pnpm 12 and a jq version due for that deletion, runs
# `make web-tools` as the home's owner, and checks that nothing in the home
# changed. It then runs `mise exec` in that home to show the deletion really
# was due: if mise stops deleting, this exits 2 rather than passing.
# Downloads jq, node and pnpm.
# Exit 0 = home unchanged, 1 = home changed, 2 = could not set up the home.
set -u

root=$(cd "$(dirname "$0")/.." && pwd)
mise_bin=$(command -v mise) || { echo "mise is not on PATH" >&2; exit 2; }
tmp=$(mktemp -d)
trap 'chmod -R u+w "$tmp" 2>/dev/null; rm -rf "$tmp"' EXIT
home=$tmp/home
mkdir -p "$home/.config/mise" "$tmp/work"

# Runs a command as the owner of $home, with nothing else from this shell.
# The ceilings keep mise from loading config files above $tmp or this checkout.
# Either can sit in the real $HOME, whose ~/.config/mise/config.toml a launcher
# that ignores its own ceiling would otherwise load, installing every tool it
# lists into $home before the check can fail.
as_owner() {
  (cd "$tmp/work" && env -i HOME="$home" PATH="$(dirname "$mise_bin"):/usr/bin:/bin" \
    TERM=dumb MISE_CEILING_PATHS="$tmp:$(dirname "$root")" "$@")
}

config=$home/.config/mise/config.toml
jq_old=$home/.local/share/mise/installs/jq/1.7.1
printf '[tools]\nnode = "26"\npnpm = "12"\njq = "1.7.1"\n' > "$config"
as_owner mise install >/dev/null 2>&1 || { echo "could not install node 26, pnpm 12 and jq 1.7.1" >&2; exit 2; }
printf '[tools]\nnode = "26"\npnpm = "12"\njq = "1"\n' > "$config"
as_owner env MISE_UPGRADE_PRUNE_AFTER=0s mise upgrade jq >/dev/null 2>&1 || { echo "mise upgrade jq failed" >&2; exit 2; }
[ -d "$jq_old" ] || { echo "mise upgrade removed jq 1.7.1 at once instead of scheduling it" >&2; exit 2; }

mise_dirs=()
for d in .local/share/mise .local/state/mise .config/mise .cache/mise Library/Caches/mise; do
  [ -d "$home/$d" ] && mise_dirs+=("$home/$d")
done
listing() { find "${mise_dirs[@]}" -print | LC_ALL=C sort; }
listing > "$tmp/before"
touch "$tmp/marker"

if ! out=$(as_owner env WEB_TOOLS="$tmp/tools" make -s -C "$root" web-tools 2>&1); then
  printf '%s\n' "$out" >&2
  echo "make web-tools failed" >&2
  exit 1
fi
printf '%s\n' "$out"

status=0
listing > "$tmp/after"
diff "$tmp/before" "$tmp/after" > "$tmp/diff"
if [ -s "$tmp/diff" ]; then
  head -n 40 "$tmp/diff"
  echo "FAIL  make web-tools added or removed files in the owner's mise home ('<' removed, '>' added)"
  status=1
fi
changed=$(find "${mise_dirs[@]}" -newer "$tmp/marker" -print)
if [ -n "$changed" ]; then
  printf '%s\n' "$changed" | head -n 40
  echo "FAIL  make web-tools changed files in the owner's mise home"
  status=1
fi
[ "$status" = 0 ] || exit 1

as_owner mise exec -- true >/dev/null 2>&1
if [ -d "$jq_old" ]; then
  echo "mise exec in the owner's home kept jq 1.7.1, so its deletion was never due and this check shows nothing" >&2
  exit 2
fi
echo "OK  make web-tools left the owner's mise home unchanged, though mise exec there deletes the version mise upgrade replaced"

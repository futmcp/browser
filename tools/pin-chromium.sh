#!/usr/bin/env bash
# Pin the Chromium snapshot that the futmcp browser server installs.
#
# 1. Reads the Stable revision from Chrome for Testing (last-known-good-versions.json).
# 2. Lists the Mac_Arm/ and Mac/ snapshot prefixes near that revision in the public
#    chromium-browser-snapshots bucket and, for each CPU type, takes the nearest revision that has
#    chrome-mac.zip (the nearest earlier one first, a later one only if there is no earlier one).
# 3. Downloads both zips into dist/chromium/ of this module (gitignored; CHROMIUM_OUT overrides it)
#    under the names of our release:
#    futmcp-chromium-<revision>-mac-arm64.zip and futmcp-chromium-<revision>-mac-x64.zip.
# 4. Prints revision, sha256 and Google URL of each, and a Go snippet for revisions.go.
#
# Usage: tools/pin-chromium.sh [stable-revision]
# The zips are about 180 MB each. They are the unchanged Google files; upload them as assets of the
# release chromium-<revision> in futmcp/browser.
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
out="${CHROMIUM_OUT:-$root/dist/chromium}"
bucket="https://www.googleapis.com/storage/v1/b/chromium-browser-snapshots/o"
window=3000

stable="${1:-}"
if [ -z "$stable" ]; then
  stable="$(curl -fsSL https://googlechromelabs.github.io/chrome-for-testing/last-known-good-versions.json |
    jq -r '.channels.Stable.revision')"
fi
case "$stable" in '' | *[!0-9]*) echo "no stable revision: '$stable'" >&2; exit 1 ;; esac
echo "Stable revision: $stable" >&2

# nearest <Mac_Arm|Mac>: prints the revision near $stable that has chrome-mac.zip.
nearest() {
  local dir="$1" lo hi token="" revs=""
  lo=$((stable - window))
  hi=$((stable + window))
  while :; do
    local page
    page="$(curl -fsSL -G "$bucket" \
      --data-urlencode "prefix=$dir/" \
      --data-urlencode "startOffset=$dir/$lo" \
      --data-urlencode "endOffset=$dir/$hi" \
      --data-urlencode "matchGlob=$dir/*/chrome-mac.zip" \
      --data-urlencode "fields=items(name),nextPageToken" \
      ${token:+--data-urlencode "pageToken=$token"})"
    revs="$revs $(jq -r '.items[]?.name | split("/")[1]' <<<"$page" | tr '\n' ' ')"
    token="$(jq -r '.nextPageToken // empty' <<<"$page")"
    [ -n "$token" ] || break
  done
  local best="" r
  for r in $revs; do
    case "$r" in '' | *[!0-9]*) continue ;; esac
    if [ "$r" -le "$stable" ] && { [ -z "$best" ] || [ "$best" -gt "$stable" ] || [ "$r" -gt "$best" ]; }; then
      best="$r"
    elif [ "$r" -gt "$stable" ] && { [ -z "$best" ] || { [ "$best" -gt "$stable" ] && [ "$r" -lt "$best" ]; }; }; then
      best="$r"
    fi
  done
  [ -n "$best" ] || { echo "no $dir snapshot with chrome-mac.zip within $window of $stable" >&2; return 1; }
  echo "$best"
}

mkdir -p "$out"
snippet=""
for pair in "arm64 Mac_Arm mac-arm64" "amd64 Mac mac-x64"; do
  set -- $pair
  goarch="$1" dir="$2" suffix="$3"
  rev="$(nearest "$dir")"
  url="https://storage.googleapis.com/chromium-browser-snapshots/$dir/$rev/chrome-mac.zip"
  zip="futmcp-chromium-$rev-$suffix.zip"
  if [ ! -s "$out/$zip" ]; then
    echo "Downloading $url" >&2
    curl -fL --retry 2 -o "$out/$zip.part" "$url"
    mv "$out/$zip.part" "$out/$zip"
  fi
  sum="$(shasum -a 256 "$out/$zip" | cut -d' ' -f1)"
  [ "$rev" = "$stable" ] || echo "$dir: revision $rev (stable is $stable)" >&2
  printf '%s\t%s\t%s\t%s\n' "$goarch" "$rev" "$sum" "$url"
  snippet="$snippet	\"$goarch\": {Revision: \"$rev\", Zip: \"$zip\", SHA256: \"$sum\", GoogleURL: \"$url\"},
"
done
printf '\nvar Pinned = map[string]Build{\n%s}\n' "$snippet"

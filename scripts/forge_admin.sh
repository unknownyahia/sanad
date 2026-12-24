#!/usr/bin/env bash
# Creates the forge's site administrator, whose password is in lab/secrets/forge-admin, and a
# token for the setup programs. Running it again changes nothing. `make services` calls it.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
umask 077
name=platform-operator token=${FORGE_TOKEN:-lab/secrets/forge/platform-operator.token} forge=${FORGE:-http://127.0.0.1:3000}
admin() { docker exec "${FORGE_CONTAINER:-sanad-forge}" forgejo admin user "$@"; }
# A new forge does not know the token of the one before. Its answer decides, and not that the file is there.
works() { [ -s "$token" ] && sed 's/^/Authorization: token /' "$token" | curl -fs -o /dev/null -H @- "$forge/api/v1/user"; }

mkdir -p "$(dirname "$token")"
if ! admin list | awk '{print $2}' | grep -qx "$name"; then
  admin create --admin --username "$name" --email "$name@platform.invalid" --password "$(cat lab/secrets/forge-admin)" --must-change-password=false >/dev/null
  echo "$name: created"
fi
if ! works; then
  admin generate-access-token --username "$name" --token-name "setup-$(date +%s)" --scopes all --raw >"$token.part"
  mv "$token.part" "$token"
  works || { echo "The forge at $forge does not take the new token of $name." >&2; exit 1; }
  echo "$name: has a new token"
fi

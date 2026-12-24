#!/usr/bin/env bash
# Creates the random passwords and the signing key of the lab in lab/secrets, which Git ignores.
# Running it again keeps the ones that exist. `make services` calls it with the name of the lab.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
umask 077
name=${1:-sanad}
[[ $name =~ ^[a-z][a-z0-9-]*$ ]] || { echo "The name of a lab has small letters, digits and hyphens, and begins with a letter." >&2; exit 1; }
if [ -s lab/name ] && [ "$(cat lab/name)" != "$name" ]; then
  echo "This folder belongs to the lab $(cat lab/name) already, so it cannot be used for $name." >&2
  exit 1
fi
# New passwords would not fit data that exists already, and nobody would get in.
if [ ! -s lab/secrets/database ] && docker volume inspect "${name}_database" >/dev/null 2>&1; then
  echo "There is data of a lab with the name $name on this computer, and its passwords are in another folder. Go on in that one," >&2
  echo "or begin a second lab here, with a name of its own: make services LAB=second" >&2
  exit 1
fi
mkdir -p lab/secrets
echo "$name" >lab/name
for name in forge-admin database; do
  [ -s "lab/secrets/$name" ] || openssl rand -hex 20 >"lab/secrets/$name"
done
# Whoever has this key can make images that the platform trusts. In a company, only the build
# service has it. In the lab, scripts/signing.py stands in for that one.
if [ ! -s lab/secrets/cosign/release.key ]; then
  mkdir -p lab/secrets/cosign
  [ -s lab/secrets/cosign/password ] || openssl rand -hex 20 >lab/secrets/cosign/password
  COSIGN_PASSWORD=$(<lab/secrets/cosign/password) cosign generate-key-pair --output-key-prefix lab/secrets/cosign/release
fi
# Keycloak reads its first password only from the environment.
[ -s lab/secrets/keycloak.env ] || echo "KC_BOOTSTRAP_ADMIN_PASSWORD=$(openssl rand -hex 20)" >lab/secrets/keycloak.env

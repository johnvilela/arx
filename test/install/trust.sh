#!/bin/sh
# Make the server trust Pebble, like a real server trusts Let's Encrypt.
# Pebble forgets everything when it stops. So keep the old root certificates,
# and remove the old accounts from the file of Traefik.
set -eu

folder=/usr/local/share/ca-certificates update=update-ca-certificates
if command -v update-ca-trust; then
  folder=/etc/pki/ca-trust/source/anchors update=update-ca-trust
fi
curl -fsS --cacert /pebble/certs/pebble.minica.pem --retry 50 --retry-delay 1 --retry-connrefused \
  https://localhost:15000/roots/0 -o "$folder/pebble-$(date +%s).crt"
$update

storage=/var/lib/arx-proxy/acme.json
if [ -f "$storage" ]; then
  sed -i '/^    "Account": {/,/^    }/d' "$storage"
fi

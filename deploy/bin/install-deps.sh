#!/bin/bash
# Collect the shared libraries the built binary needs, so they can be copied
# into the distroless final image.
set -euo pipefail

# Braces keep the failure branch together. Without them the "&& exit 2" binds
# to the echo alone, and the script exits even when the cd succeeds.
cd /tmp || {
	echo "Can't enter /tmp" >&2
	exit 2
}

apt-get update
apt-get download \
	libc6

mkdir -p /dpkg/var/lib/dpkg/status.d/

for deb in *.deb; do
	package_name=$(dpkg-deb -I "${deb}" | awk '/^ Package: .*$/ {print $2}')
	dpkg --ctrl-tarfile "$deb" | tar -Oxvf - ./control >/dpkg/var/lib/dpkg/status.d/"${package_name}"
	dpkg --extract "$deb" /dpkg || exit 10
done

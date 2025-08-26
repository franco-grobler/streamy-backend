#!/bin/bash

cd /tmp || echo "Can't enter /tmp" && exit 2

apt-get update
apt-get download \
	libc6

mkdir -p /dpkg/var/lib/dpkg/status.d/

for deb in *.deb; do
	package_name=$(dpkg-deb -I "${deb}" | awk '/^ Package: .*$/ {print $2}')
	dpkg --ctrl-tarfile "$deb" | tar -Oxvf - ./control >/dpkg/var/lib/dpkg/status.d/"${package_name}"
	dpkg --extract "$deb" /dpkg || exit 10
done

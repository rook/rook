#!/usr/bin/env bash
set -o errexit
set -o nounset
set -o pipefail
set -o xtrace

if [ -z "${MON_ID:-}" ]; then
	echo "required environment variable MON_ID is not set" >&2
	exit 1
fi

# A race can occur wherein a mon doesn't get an update at key rotation time.
# Mons use this file as a backup when the key in their monmap doesn't work, resolving the race.
KEYRING_FILE=/var/lib/ceph/mon/ceph-"${MON_ID}"/keyring

# If this fails, it still writes to redirected file, so use temp file. mktemp creates it readable
# only by its owner, and mv keeps that mode on the keyring, which is in a directory on the host.
KEYRING_TMP="$(mktemp)"
if ! ceph --name 'mon.' --connect-timeout=15 \
		auth get 'mon.' --out-file "$KEYRING_TMP"; then
	echo "failed to get latest cephx key for mons. continuing mon startup using on-disk key" >/dev/stderr
	# Continue on failure here. Getting the latest key can fail due to system issues that
	# blocking here could make worse. Key rotation is rare, so the on-disk key is likely good.
	# If not, the system isn't worse off than it would be without this script.
	exit 0
fi

echo "got latest cephx key for mons successfully. updating on-disk key" >/dev/stderr
chown ceph:ceph "$KEYRING_TMP" # switch permissions to ceph, used by mon daemon
mv "$KEYRING_TMP" "$KEYRING_FILE"

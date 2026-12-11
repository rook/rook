#!/usr/bin/env bash
# Remove the ceph-volume logs that earlier versions left in the Ceph log directory on the host, given
# as $1: the one in the directory itself, and the one in each directory directly below it, where a
# prepare on a PVC logged, together with that directory once nothing else is left in it. Only
# regular files of that exact name are removed, and find follows no symbolic link. No failure here
# may keep the pod from starting.
set -o xtrace

LOG_DIR="$1"

find "$LOG_DIR" -maxdepth 1 -type f -name ceph-volume.log -delete -print
find "$LOG_DIR" -mindepth 2 -maxdepth 2 -type f -name ceph-volume.log -delete -fprint /dev/stderr -printf '%h\0' |
	xargs --null --no-run-if-empty rmdir --ignore-fail-on-non-empty
exit 0

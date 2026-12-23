#!/usr/bin/env bash
set -xEeuo pipefail

cat << EOF > /etc/ceph/ceph.conf
[global]
mon_host = ${ROOK_CEPH_MON_HOST}
log_to_stderr = true
keyring = /etc/ceph/keyring
EOF

cp /tmp/ceph/keyring /etc/ceph
# [gateway] encryption_key points here; the gateway encrypts the host keys it stores with it.
cp /tmp/nvmeof-encryption/encryption.key /etc/ceph/encryption.key

chmod 444 /etc/ceph/ceph.conf
chmod 440 /etc/ceph/keyring
chmod 400 /etc/ceph/encryption.key

# Mounted only when [gateway] enable_auth is on; [mtls] points here.
if [ -d /tmp/nvmeof-mtls ]; then
    mkdir -p /etc/ceph/mtls
    for f in server.key server.crt client.key client.crt; do
        cp "/tmp/nvmeof-mtls/${f}" "/etc/ceph/mtls/${f}"
    done
    chmod 400 /etc/ceph/mtls/*
fi

# ARGS: all args are assumed to be 'ceph' CLI args
# Use "$@" to pass through Ceph CLI arguments (e.g., --connect-timeout, --mon-host, --keyring, etc.)
# This allows easy passthru of arguments set by Rook's methods for Ceph CLI options

sed -e "s/@@POD_NAME@@/${GATEWAY_NAME}/g" \
    -e "s/@@ANA_GROUP@@/${ANA_GROUP}/g" \
    -e "s/@@POD_IP@@/${POD_IP}/g" \
    < /config/nvmeof.conf > /etc/ceph/nvmeof.conf

ceph "$@" nvme-gw create "${GATEWAY_NAME}" "${POOL_NAME}" "${ANA_GROUP}" || true
ceph "$@" nvme-gw show ${POOL_NAME} ${ANA_GROUP} || true

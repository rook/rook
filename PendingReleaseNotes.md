# v1.22 Pending Release Notes

Notes for the v1.22.0 release, including breaking changes and new features.

> **Do not update this file by default.** Most Rook pull requests are backported to previous
> releases, and backported changes must *not* be listed here. Only add a note when a change targets
> **this minor release only** (it is not backported) **and** is a breaking change or a notable new
> feature. Bug fixes, refactors, test changes, documentation, dependency bumps, and anything
> backported do not belong here. If you are unsure whether your change will be backported, leave this
> file unchanged — a maintainer will add a note if one is needed.

## Breaking Changes

- A CephObjectStore no longer serves the `swift` and `swift_auth` APIs unless `spec.protocols.swift` is set or
  `spec.protocols.enableAPIs` lists them, and `protocols.s3.enabled: false` no longer enables Swift on its own. A
  store that uses Swift through neither setting must add one of them before upgrading. The RGW pods of stores that do
  not set `enableAPIs` restart during the upgrade, because their arguments change.
- Rook now always passes `--rgw-enable-apis` to RGW on the command line, which takes precedence over the Ceph config
  database. An `rgw_enable_apis` value set through Ceph config (the CephObjectStore `gateway.rgwConfig` or
  `gateway.rgwConfigFromSecret`, the CephCluster `cephConfig`, `ceph config set`, or the config-override ConfigMap) no
  longer takes effect. Set `spec.protocols.enableAPIs` instead.

## Features

- `CephObjectStoreUser` gained `spec.secretTemplate`, which adds labels and annotations to the Secret that holds the
  user's credentials, for example to opt the Secret in to a tool that copies Secrets into other namespaces. Keys that
  Rook sets or acts on are reserved.
- RGW SSE-S3 accepts `VAULT_TRANSIT_BACKEND_PATH` in `security.s3.connectionDetails` for a Vault transit engine that is
  not mounted at the default `transit` path. RGW SSE-KMS with the `transit` engine accepts it in
  `security.kms.connectionDetails` too.
- When updating OSDs in parallel, Rook now restricts each batch to a single bucket of the minimum failure domain of the
  pools defined by CephBlockPools, CephFilesystems and CephObjectStores (typically `host`), which is also the failure
  domain that the OSD PDBs allow to be disrupted. Batches may be smaller than before, in particular for OSDs on portable
  PVCs, which each have their own `host` bucket. Set `storage.osdUpdateFailureDomain` to choose another failure domain,
  or to `root` to only restrict batches to a single CRUSH root, which in most clusters matches the previous behavior.
- The OSD PDBs now count pools without a `failureDomain` or with the `osd` failure domain as `host`, and take into
  account the `subFailureDomain` of replicated pools with more than one replica per failure domain. In clusters with
  such pools, for example stretch clusters, the PDBs may allow fewer OSDs to be disrupted at the same time.
- Pool creation now sets explicit initial PG counts: data pools at 32 PGs, CephFS metadata pools at 16 PGs,
  and special metadata pools (.mgr, .nfs, .nvmeof) start from 0 (Ceph's default) since they don't require many PGs.
  This prevents pools from getting stuck at 1 PG when the autoscaler is blocked.

# v1.22 Pending Release Notes

Notes for the v1.22.0 release, including breaking changes and new features.

> **Do not update this file by default.** Most Rook pull requests are backported to previous
> releases, and backported changes must *not* be listed here. Only add a note when a change targets
> **this minor release only** (it is not backported) **and** is a breaking change or a notable new
> feature. Bug fixes, refactors, test changes, documentation, dependency bumps, and anything
> backported do not belong here. If you are unsure whether your change will be backported, leave this
> file unchanged — a maintainer will add a note if one is needed.

## Breaking Changes

- Rook now enforces consistent deviceClass usage across all pools in a cluster. All pools must either specify a `deviceClass` or all must omit it. Existing clusters with mixed pools (some with deviceClass, some without) will fail pool reconciles with the error "pool must specify a deviceClass since the cluster is using device classes; omitting deviceClass causes overlapping CRUSH roots". To resolve, either add deviceClass to all pools that lack it, or remove deviceClass from all pools that specify it.

- NVMe-oF gateway management traffic (gRPC port 5500) is now served by a shared service
  `rook-ceph-nvmeof-<cr>-mgmt` instead of per-gateway services. Existing StorageClasses that set
  `nvmeofGatewayAddress` to a per-gateway service (e.g. `rook-ceph-nvmeof-nvmeof-a...`) must be
  deleted and recreated with the new `-mgmt` service address before upgrading.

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
- `CephFilesystem` gained `spec.name`, which sets the name of the filesystem in Ceph when it differs from the name of
  the resource, for example to manage an existing filesystem with an underscore in its name.

---
title: Ceph Upgrades
---

This guide will walk through the steps to upgrade the version of Ceph in a Rook cluster.
Rook and Ceph upgrades are designed to ensure data remains available even while
the upgrade is proceeding. Rook will perform the upgrades in a rolling fashion
such that application pods are not disrupted.

Rook is cautious when performing upgrades. When an upgrade is requested (the Ceph image has been
updated in the CR), Rook will go through all the daemons one by one and will individually perform
checks on them. It will make sure a particular daemon can be stopped before performing the upgrade.
Once the deployment has been updated, it checks if this is ok to continue. After each daemon is
updated we wait for things to settle (monitors to be in a quorum, PGs to be clean for OSDs, up for
MDSes, etc.), then only when the condition is met we move to the next daemon. We repeat this process
until all the daemons have been updated.

## Considerations

* **WARNING**: Upgrading a Rook cluster is not without risk. There may be unexpected issues or
    obstacles that damage the integrity and health of the storage cluster, including data loss.
* The Rook cluster's storage may be unavailable for short periods during the upgrade process.
* Read this document in full before undertaking a Rook cluster upgrade.

## Supported Versions

The following Ceph versions are supported in this release of Rook:

* Ceph Squid v19.2.0 or newer
* Ceph Tentacle v20.2.1 or newer
    * Recommended: [Disable the rook mgr module](#disable-the-rook-mgr-module) before upgrading to Tentacle.
* Ceph Squid v19.2.6 and Tentacle v20.2.4: Multisite deployments need RGW settings applied **before** upgrading
    * The SigV4 hardening in these releases (CVE-2026-54330) rejects the requests RGW's own multisite
    forwarding generates ([tracker 79698](https://tracker.ceph.com/issues/79698)).
    See the [multisite documentation](../Storage-Configuration/Object-Storage-RGW/ceph-object-multisite.md)
    for the required settings and when to revert them.
* Ceph Tentacle v20.2.0: Not recommended
    * IMPORTANT: **There is a known data corruption issue in v20.2.0**, if the "read affinity" feature is enabled.
    Read affinity is disabled by default, and is enabled by the CephCluster setting `csi.readAffinity.enabled: true`.
    If read affinity is enabled in your cluster, upgrade to v20.2.2+.
    If read affinity is enabled with v20.2.0, Rook automatically disables read affinity internally to help avoid this corruption.
    After the upgrade, existing applications must be restarted to fully disable the read affinity in existing volumes.
    See [this issue](https://github.com/rook/rook/issues/16839) for more details.
* Ceph Umbrella v21.2.0 or newer

!!! important
    When an update is requested, the operator will check Ceph's status,
    **if it is in `HEALTH_ERR` the operator will refuse to proceed with the upgrade.**

### Ceph Images

Official Ceph container images can be found on [Quay](https://quay.io/repository/ceph/ceph?tab=tags).

These images are tagged in a few ways:

* The most explicit form of tags are full-ceph-version-and-build tags (e.g., `v20.2.2-20260616`).
    These tags are recommended for production clusters, as there is no possibility for the cluster to
    be heterogeneous with respect to the version of Ceph running in containers.
* Ceph major version tags (e.g., `v20`) are useful for development and test clusters so that the
    latest version of Ceph is always available.

**Ceph containers other than the official images from the registry above will not be supported.**

### Example Upgrade to Ceph Tentacle

#### **1. Update the Ceph daemons**

The upgrade will be automated by the Rook operator after the desired Ceph image is changed in the
CephCluster CRD (`spec.cephVersion.image`).

```console
ROOK_CLUSTER_NAMESPACE=rook-ceph
NEW_CEPH_IMAGE='quay.io/ceph/ceph:v20.2.4-20260818'
kubectl -n $ROOK_CLUSTER_NAMESPACE patch CephCluster $ROOK_CLUSTER_NAMESPACE --type=merge -p "{\"spec\": {\"cephVersion\": {\"image\": \"$NEW_CEPH_IMAGE\"}}}"
```

#### **2. Update the toolbox image**

Since the [Rook toolbox](https://rook.io/docs/rook/latest/Troubleshooting/ceph-toolbox/) is not controlled by
the Rook operator, users must perform a manual upgrade by modifying the `image` to match the ceph version
employed by the new Rook operator release. Employing an outdated Ceph version within the toolbox may result
in unexpected behaviour.

```console
kubectl -n rook-ceph set image deploy/rook-ceph-tools rook-ceph-tools=quay.io/ceph/ceph:v20.2.4-20260818
```

#### **3. Wait for the pod updates**

As with upgrading Rook, now wait for the upgrade to complete. Status can be determined in a similar
way to the Rook upgrade as well.

```console
watch --exec kubectl -n $ROOK_CLUSTER_NAMESPACE get deployments -l rook_cluster=$ROOK_CLUSTER_NAMESPACE -o jsonpath='{range .items[*]}{.metadata.name}{"  \treq/upd/avl: "}{.spec.replicas}{"/"}{.status.updatedReplicas}{"/"}{.status.readyReplicas}{"  \tceph-version="}{.metadata.labels.ceph-version}{"\n"}{end}'
```

Confirm the upgrade is completed when the versions are all on the desired Ceph version.

```console
kubectl -n $ROOK_CLUSTER_NAMESPACE get deployment -l rook_cluster=$ROOK_CLUSTER_NAMESPACE -o jsonpath='{range .items[*]}{"ceph-version="}{.metadata.labels.ceph-version}{"\n"}{end}' | sort | uniq
This cluster is not yet finished:
    ceph-version=v19.2.3-0
    ceph-version=v20.2.2-0
This cluster is finished:
    ceph-version=v20.2.2-0
```

#### **4. Verify cluster health**

Verify the Ceph cluster's health using the [health verification](health-verification.md).

### Disable the Rook mgr module

The Rook mgr module is recommended to be disabled before upgrading to Ceph Tentacle (v20).
The module has several known stability issues that are best to avoid by disabling it.
The only side effect is that several pages in the Ceph dashboard will be disabled, which are
anyway not used by Rook users to configure the cluster.

In the cephcluster CR, update the module to be `enabled: false`:

```yaml
spec:
  mgr:
    modules:
    - name: rook
      enabled: false
```

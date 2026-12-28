---
title: Access Control and Security Boundaries for Rook Resources
target-version: release-1.22
---

# Access Control and Security Boundaries for Rook Resources

## Summary

Rook is responsible for configuring the Ceph cluster. As such, it requires Ceph administrative
permissions to create, edit or delete the cluster. Rook's custom resources extend these permissions
to anyone who can create, edit or delete one, so Rook supports granting that access only to trusted
administrators (see
[Admin Access](../../Documentation/Getting-Started/Prerequisites/prerequisites.md#admin-access)).

This document draws the line between administrative access, which Rook trusts, and every other kind
of access, which Rook must contain. It names the resources and permissions that are administrative
and what holding one amounts to, and the boundaries that Rook defends. A defect in Rook that lets a
principal cross one of those boundaries, or that leaves a credential or permission with more
privilege than its function needs, is a vulnerability, with the exceptions that
[Least privilege](#least-privilege) names.

## Terms

* **Administrative grant**: a resource or permission that Rook supports granting only to trusted
    administrators.
* **Root on the node**: its holder can run code in, or choose the image or host paths of, a
    container that runs privileged or with access to the host.
* **Ceph admin**: its holder can obtain the `client.admin` key, or a key with the same capabilities.
* **Object store admin**: its holder can obtain a credential with admin authority over every user
    and bucket of a CephObjectStore, such as its RGW admin ops user.
* **Secrets in the namespace**: its holder can read any Secret in the resource's namespace.
* **Operator ServiceAccount**: its holder can obtain the permissions of the operator's
    ServiceAccount, `rook-ceph-system`, which by default can read Secrets in every namespace.
* **Cluster namespace**: the Kubernetes namespace of a CephCluster.
* **Rook namespaces**: the operator namespace and every cluster namespace. In the default install
    both are `rook-ceph`. Any other Kubernetes namespace is an **application namespace**.
* **Provider**: the Ceph cluster that external mode shares, whether or not Rook deploys it.
* **Consumer**: a Kubernetes cluster whose Rook operator uses a provider through external mode,
    with the credentials that the provider's administrator exported. A client of the provider that
    no Rook operator manages, such as a host that maps an RBD image itself, is not a consumer.
* **Administrative domain**: administrators that Rook does not separate from each other.

## Administrative grants

Every resource and permission in this section is an administrative grant. Custom resources that
Rook installs and that this document does not list, including ones added later, are administrative
until this document says otherwise.

In the tables, "Equivalent to" names the least that a holder of the grant can obtain, where Rook's
design makes that certain, and "Why" explains the row. A dash means that the grant is administrative
for what it configures, not that it is harmless. The same holds for the resources that are listed
after the first table. Permission to delete a resource is administrative but carries no
equivalence. That a setting of an administrative resource can configure the cluster or its nodes in
a damaging way is expected: the principal that can change it is already trusted with the cluster.

### Resources

| Resource | Equivalent to | Why |
| -------- | ------------- | --- |
| [CephCluster](../../Documentation/CRDs/Cluster/ceph-cluster-crd.md) | Root on the node, Ceph admin, Operator ServiceAccount | `cephVersion.image` is the image of the privileged OSD pods, which hold the admin keyring. `dataDirHostPath` and `storage` choose the host paths and devices that privileged pods use, and `cleanupPolicy` lets privileged jobs wipe them. The operator can connect to the key management service that `security.kms` configures; see [Key Management System](../../Documentation/Storage-Configuration/Advanced/key-management-system.md) |
| [CephNFS](../../Documentation/CRDs/ceph-nfs-crd.md) | Root on the node, Ceph admin, Secrets in the namespace | Every `volumeSource` under `security` accepts a writable `hostPath` and any Secret in its namespace, including `rook-ceph-admin-keyring`. `server.image` and `security.sssd.sidecar.image` set the images of the containers that mount those volumes |
| [CephNVMeOFGateway](../../Documentation/Storage-Configuration/Block-Storage-RBD/nvme-of.md) | Root on the node, Ceph admin | `image` runs in a privileged container that holds the admin keyring |
| [CephObjectStore](../../Documentation/CRDs/Object-Storage/ceph-object-store-crd.md) | Root on the node, Ceph admin, Secrets in the namespace, Operator ServiceAccount | `gateway.additionalVolumeMounts` accepts a writable `hostPath` and any Secret in its namespace. `gateway.rgwConfig`, `gateway.rgwConfigFromSecret` and `gateway.rgwCommandFlags` set the options of the RGW daemon. The operator can connect to the key management service that `security.kms` or `security.s3` configures; see [Key Management System](../../Documentation/Storage-Configuration/Advanced/key-management-system.md) |
| [CephClient](../../Documentation/CRDs/ceph-client-crd.md) | Ceph admin | `caps` define the key's access |
| [CephObjectStoreUser](../../Documentation/CRDs/Object-Storage/ceph-object-store-user-crd.md) | Object store admin | `capabilities` grants the user RGW admin capabilities, such as `user` and `buckets`. Administrative also in the namespaces that a CephObjectStore's `allowUsersInNamespaces` opens |

These resources are administrative for what they configure, with no equivalence named:

* [ObjectBucketClaim](../../Documentation/Storage-Configuration/Object-Storage-RGW/ceph-object-bucket-claim.md)
    and ObjectBucket. The `additionalConfig` allowlist, `ROOK_OBC_ALLOW_ADDITIONAL_CONFIG_FIELDS`,
    and the check that refuses to relink a bucket owned by another user guard against mistakes;
    they are not security boundaries.
* A Bucket StorageClass. One whose `bucketName` parameter names an existing bucket gives every
    ObjectBucketClaim that selects it read and write access to that bucket, through credentials
    that Rook writes into the claim's namespace. Kubernetes does not limit which namespaces may
    select a StorageClass.
* COSI BucketClass and BucketAccessClass. They name the Secret of the privileged
    CephObjectStoreUser that the COSI driver uses. Rook does not install their CRDs.
* Ceph-CSI operator resources in the `csi.ceph.io` group. They configure the CSI drivers. Rook
    installs their CRDs.
* The Rook custom resources
    [CephFilesystem](../../Documentation/CRDs/Shared-Filesystem/ceph-filesystem-crd.md),
    [CephBlockPool](../../Documentation/CRDs/Block-Storage/ceph-block-pool-crd.md),
    [CephBlockPoolRadosNamespace](../../Documentation/CRDs/Block-Storage/ceph-block-pool-rados-namespace-crd.md),
    [CephFilesystemSubVolumeGroup](../../Documentation/CRDs/Shared-Filesystem/ceph-fs-subvolumegroup-crd.md),
    [CephCOSIDriver](../../Documentation/Storage-Configuration/Object-Storage-RGW/cosi.md),
    [CephBucketTopic](../../Documentation/Storage-Configuration/Object-Storage-RGW/ceph-object-bucket-notifications.md),
    [CephBucketNotification](../../Documentation/Storage-Configuration/Object-Storage-RGW/ceph-object-bucket-notifications.md),
    [CephObjectStoreAccount](../../Documentation/Storage-Configuration/Object-Storage-RGW/ceph-object-accounts.md),
    [CephObjectRealm](../../Documentation/CRDs/Object-Storage/ceph-object-realm-crd.md),
    [CephObjectZoneGroup](../../Documentation/CRDs/Object-Storage/ceph-object-zonegroup-crd.md),
    [CephObjectZone](../../Documentation/CRDs/Object-Storage/ceph-object-zone-crd.md),
    [CephFilesystemMirror](../../Documentation/CRDs/Shared-Filesystem/ceph-fs-mirror-crd.md) and
    [CephRBDMirror](../../Documentation/CRDs/Block-Storage/ceph-rbd-mirror-crd.md).

### Namespace permissions

| Permission | Equivalent to | Why |
| ---------- | ------------- | --- |
| Read Secrets in the cluster namespace | Ceph admin | `rook-ceph-admin-keyring` and `rook-ceph-mon` hold the admin key |
| Write ConfigMaps in the cluster namespace | Root on the node, Ceph admin | The `rook-ceph-osd-env-override` ConfigMap sets environment variables in the privileged OSD pods, which hold the admin keyring |
| Write ConfigMaps in the operator namespace | — | They hold the operator's settings, such as `rook-ceph-operator-config`, which can change what the other rows grant |
| Create pods, or workloads that create pods, or use `pods/exec`, in the operator namespace | Ceph admin, Operator ServiceAccount | A pod in the operator namespace can use the operator's ServiceAccount |
| Create pods, or workloads that create pods, or use `pods/exec`, in the cluster namespace | Root on the node, Ceph admin | The cluster namespace must admit privileged pods for the OSDs, and the OSD pods hold the admin keyring. See also [OpenShift](../../Documentation/Getting-Started/ceph-openshift.md) |

Every other permission to read Secrets or to change resources in the Rook namespaces is
administrative too, such as reading Secrets in the operator namespace, creating, updating or
deleting Secrets, creating, patching or deleting PersistentVolumeClaims, requesting ServiceAccount
tokens and impersonating ServiceAccounts.

### External clusters

For an external cluster, Rook deploys no monitors or OSDs, and the cluster namespace holds the
credentials that the provider's administrator exported and the consumer imported (`rook-ceph-mon`
and the CSI and RGW Secrets that the import creates) and the keys that the operator creates with
them, such as the crash collector's. The [resources](#resources) and
[namespace permissions](#namespace-permissions) listed above are administrative in a consumer
cluster too, but the "Root on the node" and "Ceph admin" equivalences assume a cluster that Rook
deploys: in a consumer cluster, the Ceph access that a holder obtains directly is what those
credentials allow.

An external provider and its consumers are nevertheless one administrative domain. It takes in the
provider, the Kubernetes cluster that runs it where Rook deploys it, and every consumer. Rook does
not separate the administrators of the provider from the administrators of a consumer, in either
direction:

* The provider's administrators control the storage that a consumer's workloads use and the Ceph
    configuration that the consumer's clients receive. Rook treats what a provider supplies to a
    consumer as trusted, and does not defend a consumer against the provider's administrators.
* A consumer's administrators hold the Ceph keys that the provider's administrator exported. Rook
    does not treat the limits on those keys as a security boundary: neither the export nor the
    capabilities that Ceph offers confine a key to one consumer's share of the provider in every
    respect. The RGW admin ops user below is one example.
* The consumers of one provider are therefore one administrative domain with each other, with or
    without `--restricted-auth-permission`. The flag narrows what a consumer's CSI keys reach,
    which limits the effect of a mistake or of a leaked key. It does not isolate consumers from
    each other.
* An operator that connects to more than one Ceph cluster joins them in one domain, because Rook
    does not separate the CephClusters of one Kubernetes cluster, external ones included.

Separate administrative domains therefore need separate Ceph clusters as well as separate
Kubernetes clusters. The users of the storage are unaffected: an application that uses a consumer
cluster's storage through a PersistentVolumeClaim holds no administrative grant in either cluster.

The least-privilege rule does not apply to the credentials of external mode; see
[Least privilege](#least-privilege). Whoever obtains one of the keys that a consumer holds, for
example through a compromised pod or node of a consumer cluster, obtains what that key reaches in
the provider and in its other consumers. A compromise of one consumer cluster is therefore to be
treated as a compromise of the provider and of all of its consumers. A defect that lets a principal
without an administrative grant obtain one of these keys is still a vulnerability; only how far the
key reaches is not.

When the provider is exported with `--rgw-endpoint`, every consumer cluster receives the same RGW
admin ops user. An administrator of any such consumer cluster is then an Object store admin for the
provider's object store, with admin authority over every user and bucket in that RGW realm; see
[Multi-tenancy](../../Documentation/CRDs/Cluster/external-cluster/provider-export.md#multi-tenancy).

### RBAC roles that carry administrative grants

Rook's custom resources are not aggregated into the built-in `admin`, `edit` and `view`
ClusterRoles, so binding those roles in an application namespace does not grant them. There are
exceptions:

* The `rook-ceph` chart setting `rbacAggregate.enableOBCs`, `false` by default, aggregates
    permission to create, edit and delete ObjectBucketClaims into `edit`, and through it `admin`,
    and read access into `view`. Enabling it grants an administrative resource to every principal
    bound to `admin` or `edit`.
* The Ceph-CSI operator manifest that Rook ships, `csi-operator.yaml`, includes editor and admin
    ClusterRoles for that operator's resources, such as `ceph-csi-driver-editor-role` and
    `ceph-csi-clientprofilereplication-admin-role`. Binding one of them is an administrative grant.
* Binding `admin` or `edit` in a Rook namespace grants the namespace permissions above.

## What is not administrative

Data-plane access is not an administrative grant. This covers PersistentVolumeClaims, COSI
BucketClaims and BucketAccesses in application namespaces, and the S3, NFS, RBD and CephFS clients
of the storage that Rook provides.

## Security boundaries

A defect in Rook that lets a principal cross one of these boundaries is a vulnerability.

* **Users.** A principal without an administrative grant must not be able to obtain one, or to read
    or change more than its own access allows. This covers the limits that Ceph enforces on the
    users of the storage, as Rook configures them, such as the separation of one user's data from
    another's. Within one Kubernetes cluster, administrators are not separated: Rook does not
    separate administrative grants from each other, or the CephClusters in that cluster from each
    other, so reaching one from another is not a vulnerability. Separate administrative domains
    need separate Kubernetes clusters and, where storage is shared through external mode, separate
    Ceph clusters; see [External clusters](#external-clusters).
* **Input that users control.** Input that a principal without an administrative grant controls is
    untrusted, even when an administrative resource references it, as the `keys` of a
    CephObjectStoreUser reference Secrets in its namespace. The effect that the administrator
    configured is expected; any other effect is a vulnerability.
* **Credentials.** The credentials that administrative resources hold or reference must not reach a
    principal that is not authorized to use them, for example through logs, Kubernetes Events, a
    resource's status or the files that Rook writes on a node. Rook must not log a credential or
    other secret at any log level except `TRACE_INSECURE`, which exists for debugging with secrets
    in the log.
* **Daemons.** Code in a daemon's container must not be able to gain root on the node, or to reach
    the files, credentials or Kubernetes permissions of another pod, beyond what Rook gives that
    container by design.
* **Other clusters.** The administrator of a mirroring peer holds a key to the other site's data
    but no administrative grant in the other site's Kubernetes cluster, so reaching that cluster is
    a vulnerability. The administrators of mirroring peers are one administrative domain for the
    data that a peer's key reaches, which for an RBD peer is not limited to the mirrored pools. The
    administrators of the zones of an RGW realm are one administrative domain for that realm,
    because the zones share a system user and its keys. An external provider and its consumers are
    one administrative domain in both directions and among the consumers, with or without
    `--restricted-auth-permission`; see [External clusters](#external-clusters). None of these
    domains is a security boundary: within the scope named for each, reaching one member from
    another's administrative grants is not a vulnerability.

## Least privilege

An excess of privilege is a vulnerability: every credential and permission that Rook creates, or
that its documentation tells an administrator to grant, must allow only what its holder's function
requires. That holds whether or not the excess can be used today, and whether or not it crosses a
boundary above. It covers Kubernetes RBAC, Ceph keys, S3 credentials, tokens for external services
and container privileges. A grant that an administrator opts into, such as
`rbacAggregate.enableOBCs`, is that administrator's choice and not an excess.

This rule has two exceptions:

* The key of an RBD mirroring peer, whose capabilities Ceph defines.
* The credentials of external mode: the Ceph keys and the shared RGW admin ops user that the
    external cluster export creates and a consumer imports, and the keys that a consumer's operator
    creates in the provider with them. The least-privilege rule does not apply to them, with or
    without `--restricted-auth-permission`. An external provider and its consumers are one
    administrative domain, and Rook does not maintain a boundary inside it; see
    [External clusters](#external-clusters). That one of these credentials allows more than a
    consumer needs is not a vulnerability. Narrowing them is hardening.

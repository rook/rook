---
title: External Storage Cluster
---

An external cluster is a Ceph configuration that is managed outside of the local K8s cluster. The external cluster could be managed by cephadm, or it could be another Rook cluster that is configured to allow the access (usually configured with host networking).

In external mode, Rook will provide the configuration for the CSI driver and other basic resources that allows your applications to connect to Ceph in the external cluster.

## External configuration

* Provider cluster: The cluster providing the data, usually configured by [cephadm](https://docs.ceph.com/en/pacific/cephadm/#cephadm)

* Consumer cluster: The K8s cluster that will be consuming the external provider cluster

## Security boundary

The provider cluster and every consumer cluster that connects to it are a single administrative domain. Rook does not provide a security boundary between them:

* Administrators of the provider Ceph cluster control the storage of every consumer cluster and the Ceph configuration that its clients receive. Trust them as administrators of each consumer cluster.
* Administrators of a consumer cluster hold Ceph keys for the provider cluster. Trust them as administrators of the provider cluster, and with the data of every other consumer cluster, with or without the `--restricted-auth-permission` flag.
* A Rook operator that manages more than one Ceph cluster, external or its own, joins all of them in the same administrative domain.

Rook does not limit the Ceph keys of external mode to the least that a consumer cluster needs. Anyone who obtains one of them, for example through a compromised pod or node of a consumer cluster, obtains whatever that key reaches in the provider cluster, which can include the data of other consumer clusters. Treat a compromise of any consumer cluster as a compromise of the provider cluster and of all of its consumer clusters.

Connect a Kubernetes cluster to an external Ceph cluster only when the same administrators, or administrators who fully trust each other, operate the provider cluster and all of its consumer clusters. Where consumer clusters must be isolated from each other, give each one its own Ceph cluster.

Applications that use the storage, for example through PersistentVolumeClaims, are not administrators of either cluster. See [Admin Access](../../../Getting-Started/Prerequisites/prerequisites.md#admin-access) for who is an administrator.

## Prerequisites

Create the desired types of storage in the provider Ceph cluster:

* [RBD pools](https://docs.ceph.com/en/latest/rados/operations/pools/#create-a-pool)
* [CephFS filesystem](https://docs.ceph.com/en/latest/cephfs/createfs/)

## Connect the external Ceph Provider cluster to the Rook consumer cluster

1) [Export config from the Provider Ceph cluster](provider-export.md). Configuration must be exported by the Ceph admin, such as a Ceph keyring and mon endpoints, that allows connection to the Ceph cluster.

2) [Import config to the Rook consumer cluster](consumer-import.md). The configuration exported from the Ceph cluster is imported to Rook to provide the needed connection details.

## Advanced Options

* [NFS storage](advance-external.md#nfs-storage)

* [Exporting Rook to another cluster](advance-external.md#exporting-rook-to-another-cluster)

* [Run consumer Rook cluster with Admin privileges](advance-external.md#admin-privileges)

* [Connect to an External Object Store](advance-external.md#connect-to-an-external-object-store)

## Upgrades

* [Upgrade external cluster](upgrade-external.md#upgrade-the-cluster-to-consume-latest-ceph-user-caps-mandatory)

* [Utilize new features in upgrade](upgrade-external.md#upgrade-cluster-to-utilize-a-new-feature-optional)

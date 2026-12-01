---
title: Object Store with Keystone and Swift
---

!!! note
    The Object Store with Keystone and Swift is currently in experimental mode.

Ceph RGW can integrate natively with the Swift API and Keystone via the CephObjectStore CRD. This allows native integration of Rook-operated Ceph RGWs into [OpenStack](https://www.openstack.org/) clouds.

!!! note
    Authentication via the OBC and COSI features is not affected by this configuration.

## Create a Local Object Store with Keystone and Swift

This example will create a `CephObjectStore` that starts the RGW service in the cluster providing a Swift API.
Using Swift requires the use of [OpenStack Keystone](https://docs.openstack.org/keystone/latest/) as an authentication provider.

The OSDs must be located on different nodes, because the [`failureDomain`](../../CRDs/Block-Storage/ceph-block-pool-crd.md#spec) is set to `host` and the `erasureCoded` chunk settings require at least 3 different OSDs (2 `dataChunks` + 1 `codingChunks`).

More details on the settings available for a `CephObjectStore` (including the `Auth` section) can be found in the [Object Store CRD](../../CRDs/Object-Storage/ceph-object-store-crd.md#object-store-settings) document.

Set the url in the auth section to point to the keystone service url.

Prior to using keystone as authentication provider an admin user for rook to access and configure the keystone admin api is required.

The user credentials for this admin user are provided by a secret in the same namespace which is referenced via the `serviceUserSecretName` property.
The secret contains the credentials with names analogue to the environment variables used in an OpenStack `openrc` file.

!!! note
    This example requires *at least 3 bluestore OSDs*, with each OSD located on a *different node*.
    This example assumes an existing OpenStack Keystone instance ready to use for authentication.

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: usersecret
data:
  OS_AUTH_TYPE: cGFzc3dvcmQ=
  OS_IDENTITY_API_VERSION: Mw==
  OS_PASSWORD: c2VjcmV0
  OS_PROJECT_DOMAIN_NAME: RGVmYXVsdA==
  OS_PROJECT_NAME: YWRtaW4=
  OS_USER_DOMAIN_NAME: RGVmYXVsdA==
  OS_USERNAME: YWRtaW4=
type: Opaque
```

```yaml
apiVersion: ceph.rook.io/v1
kind: CephObjectStore
metadata:
  name: my-store
  namespace: rook-ceph
spec:
  metadataPool:
    failureDomain: host
    replicated:
      size: 3
  dataPool:
    failureDomain: host
    erasureCoded:
      dataChunks: 2
      codingChunks: 1
  auth:
    keystone:
      acceptedRoles:
        - admin
        - member
        - service
      implicitTenants: "swift"
      revocationInterval: 1200
      serviceUserSecretName: usersecret
      tokenCacheSize: 1000
      url: https://keystone.rook-ceph.svc/
  protocols:
    swift:
      accountInUrl: true
      urlPrefix: swift
    # note that s3 is enabled by default if protocols.s3.enabled is not explicitly set to false
  preservePoolsOnDelete: true
  gateway:
    sslCertificateRef:
    port: 80
    # securePort: 443
    instances: 1
```

After the `CephObjectStore` is created, the Rook operator will create all the pools and other resources necessary to start the service. This may take a minute to complete.

```console
kubectl create -f object.yaml
```

The start of the RGW pod(s) confirms that the object store is configured.

```console
kubectl -n rook-ceph get pod -l app=rook-ceph-rgw
```

The swift service endpoint in OpenStack/Keystone must be created, in order to use the object store in Swift using for example the [OpenStack CLI](https://docs.openstack.org/python-openstackclient/latest/).
The endpoint url should be set to the service endpoint of the created rgw instance.

```sh
openstack service create --name swift object-store
openstack endpoint create --region default --enable swift admin https://rook-ceph-rgw-default.rook-ceph.svc/swift/v1
openstack endpoint create --region default --enable swift internal https://rook-ceph-rgw-default.rook-ceph.svc/swift/v1
```

Afterwards any user which has the rights to access the projects resources (as defined in the OpenStack Keystone instance) can access the object store and create container and objects.
Here the username and project are explicitly set to reflect use of the (non-admin) user.

```sh
export OS_USERNAME=alice
export OS_PROJECT=exampleProject
openstack container create exampleContainer
# put /etc/hosts in the new created container
openstack object create exampleContainer /etc/hosts
# retrieve and save the file
openstack object save --file /tmp/hosts.saved exampleContainer /etc/hosts
openstack object delete exampleContainer /etc/hosts
openstack container delete exampleContainer
```

## Basic concepts

When using Keystone as an authentication provider, Ceph uses the credentials of an admin user (provided in the secret references by `serviceUserSecretName`) to access Keystone.

For each user accessing the object store using Swift, Ceph implicitly creates a user which must be represented in Keystone with an authorized counterpart.
Keystone checks for a user of the same name. Based on the name and other parameters ((OpenStack Keystone) project, (OpenStack Keystone) role) Keystone allows or disallows access to a swift container or object. Note that the implicitly created users are creaded in addition to any users that are created through other means, so Keystone authentication is not exclusive.

It is not necessary to create any users in OpenStack Keystone (except for the admin user provided in the `serviceUserSecretName`).

## Keystone admin password

Rook copies `OS_PASSWORD` from the secret referenced by `serviceUserSecretName` into a secret it owns,
`rook-ceph-rgw-<store>-keystone-password`, which the gateways mount as a file. Rook gives the gateways the path of
that file, `rgw_keystone_admin_password_path`, in their section of the Ceph mon config store, `client.rgw.<store>.a`,
where in a section name `<store>` is the name of the object store with each `-` replaced by `.`, such as
`client.rgw.my.store.a` for `my-store`. The mount reaches every gateway before Rook switches that section from the
password to the path: a new object store gets the path at once, and an existing one once the rollout of gateways
that mount the file completes. Until then, Rook stores the password there as earlier versions of Rook did.

Rook updates the copy whenever it reconciles the object store, which a change to the referenced secret triggers.
RGW trims the password file, so leading and trailing whitespace in `OS_PASSWORD` is not preserved. If `OS_PASSWORD`
is missing, empty or only whitespace, the reconcile fails and the gateways keep the last password Rook accepted.
The Rook-owned secret stays until the object store is deleted.

As for any option Rook sets, a password path set through `rgwConfig`, `rgwConfigFromSecret` or `rgwCommandFlags` in
the [object store gateway settings](../../CRDs/Object-Storage/ceph-object-store-crd.md#advanced-configuration), or
in the [`rook-config-override` ConfigMap](../Advanced/ceph-configuration.md#custom-cephconf-settings), takes
precedence over the one Rook sets. A password path set in a less specific section, such as `global` or `client.rgw`,
through `cephConfig` or `cephConfigFromSecret` in the [CephCluster](../../CRDs/Cluster/ceph-cluster-crd.md#ceph-config)
or with `ceph config set`, does not: the one Rook sets in the gateways' own section outranks it. Set such a path in
the object store gateway settings instead. If the password path that `rgwConfig`, `rgwConfigFromSecret` or
`rgwCommandFlags` give the gateways is empty, RGW reads a password instead, so Rook keeps storing `OS_PASSWORD` in
the gateways' section, as earlier versions of Rook did.

A Keystone admin password (`rgw_keystone_admin_password`) set through `rgwConfig`, `rgwConfigFromSecret` or
`rgwCommandFlags` keeps working: Rook then sets the password path to an empty value, so that RGW reads that password
instead of the file. RGW reads a password path in preference to any password, so a password set anywhere else, such
as in `cephConfig`, with `ceph config set` or in the `rook-config-override` ConfigMap, is not used while the gateways
receive the path Rook sets. Once Rook no longer stores the password itself, the gateways' own section holds the
non-empty password path that replaces it or `rgwCommandFlags` set the password, and every gateway runs the current
pod template, Rook removes the password from that section, unless `rgwConfig` or `rgwConfigFromSecret`, or the
CephCluster's `cephConfig` or `cephConfigFromSecret` for exactly that section, set it.

When Keystone authentication is disabled on an object store whose gateways read the password file, Rook leaves
`rgw_keystone_admin_password_path` in `client.rgw.<store>.a`, although the gateways no longer mount the file, and
RGW reads that path in preference to a password set later, such as through `rgwConfig`. Remove it with the
following command:

```console
ceph config rm client.rgw.<store>.a rgw_keystone_admin_password_path
```

### Upgrading from an earlier Rook version

Earlier versions of Rook stored the password in the Ceph mon config store, as the
`rgw_keystone_admin_password` option of `client.rgw.<store>.a`, from where the gateways logged it.
Rook removes that option when it switches the gateways to the password file, or when `rgwCommandFlags`
set the password, once the rollout of the object store's gateways completes. The old value remains in the history that `ceph config log` shows,
and gateways that ran during the upgrade may keep it in memory until they restart, so rotate the
Keystone admin password after upgrading. Rook does not support downgrades, but after a downgrade to an
earlier version, which neither mounts the password file nor removes its path, run
`ceph config rm client.rgw.<store>.a rgw_keystone_admin_password_path`, or Keystone authentication fails.

Rook does not remove the option from an object store whose Keystone authentication was disabled
before the upgrade. As before, the store's other `rgw_keystone_*` options are left in place too, and
may still enable Keystone on its gateways. Remove the password with the following command, where
`<store>` is the name of the object store with each `-` replaced by `.`:

```console
ceph config rm client.rgw.<store>.a rgw_keystone_admin_password
```

## Keystone setup

Keystone must support the v3-API-Version to be used with Rook. Other API versions are not supported.

The admin user and all users accessing the Object store must exist and their authorizations configured accordingly in Keystone.

## Openstack setup

To use the Object Store in OpenStack using Swift the Swift service must be set and the endpoint urls for the Swift service created.
The example configuration "Create a Local Object Store with Keystone and Swift" above contains more details and the corresponding CLI calls.

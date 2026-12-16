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
`rook-ceph-rgw-<store>-keystone-password`, where `<store>` is the name of the object store. The gateways mount that
secret as a file, and Rook passes them its path on their command line, as
`--rgw-keystone-admin-password-path=/etc/ceph/keystone/password`. Both are part of the pod template, so a gateway
has the path only if it has the file.

Rook updates the copy whenever it reconciles the object store, which a change to the referenced secret triggers.
RGW trims the password file, so leading and trailing whitespace in `OS_PASSWORD` is not preserved. If `OS_PASSWORD`
is missing, empty or only whitespace, the reconcile fails and the gateways keep the last password Rook accepted.
The Rook-owned secret stays until the object store is deleted.

A command line flag takes precedence over the Ceph mon config store and the
[`rook-config-override` ConfigMap](../Advanced/ceph-configuration.md#custom-cephconf-settings), and RGW reads a
non-empty password path in preference to any password. Rook therefore leaves its flag out when `rgwConfig` or
`rgwConfigFromSecret` in the
[object store gateway settings](../../CRDs/Object-Storage/ceph-object-store-crd.md#advanced-configuration) set the
password path (`rgw_keystone_admin_password_path`), whatever its value, or the Keystone admin password
(`rgw_keystone_admin_password`), or when `rgwCommandFlags` set the password. A password path set through
`rgwCommandFlags` takes precedence without that, since those flags follow the one Rook passes and RGW uses the
last.

If the password path that the gateway settings give the gateways is empty, RGW reads the password instead. Unless
those settings set the password too, Rook then stores `OS_PASSWORD` in the gateways' section of the Ceph mon config
store, `client.rgw.<store>.a`, as earlier versions of Rook did. In a section name, `<store>` is the name of the
object store with each `-` replaced by `.`, such as `client.rgw.my.store.a` for `my-store`. Ceph trims the values
of `rgwConfig` and `rgwConfigFromSecret` when it stores them, so a password path of only whitespace there counts as
empty.

A password path or password set anywhere else, such as through `cephConfig` or `cephConfigFromSecret` in the
[CephCluster](../../CRDs/Cluster/ceph-cluster-crd.md#ceph-config), in the `rook-config-override` ConfigMap, with
`ceph config set` or in the Ceph dashboard, does not keep the flag out: the flag outranks such a path, and RGW reads
the file it names rather than such a password. Set them in the object store gateway settings instead.

When Keystone authentication is disabled, the gateways lose the flag and the mount of the password file together.
Rook never stores the path in the mon config store, so it leaves none there.

### Upgrading from an earlier Rook version

Earlier versions of Rook stored the password in the Ceph mon config store, as the
`rgw_keystone_admin_password` option of `client.rgw.<store>.a`, from where the gateways logged it.
The option stays there, for the gateways of the earlier pod template, until every gateway of the
object store runs the pod template of the current Rook version. After the operator starts, Rook then
removes it from the gateways' own section, unless `rgwConfig` or `rgwConfigFromSecret`, or the
CephCluster's `cephConfig` or `cephConfigFromSecret` for exactly that section, set the password, or
Rook still stores the password because the gateway settings give an empty password path. When the
gateways get the password path from `rgwConfig` or `rgwConfigFromSecret` and `rgwCommandFlags` set
neither the path nor the password, Rook also waits until the gateways' section holds that path. The
old value remains in the history that `ceph config log` shows, and gateways that ran during the
upgrade may keep it in memory until they restart, so rotate the Keystone admin password after
upgrading.

Rook does not support downgrades, but an earlier version of Rook drops the flag and the mount and
stores the password in the mon config store again, so Keystone authentication keeps working without
a manual step.

Rook removes the option from each object store once. It does not remove it from an object store
whose Keystone authentication is disabled when Rook checks the store, including one disabled before
the upgrade, or whose settings then keep the option as described above. As before, the store's other
`rgw_keystone_*` options are left in place too, and may still enable Keystone on its gateways.
Remove the password with the following command:

```console
ceph config rm client.rgw.<store>.a rgw_keystone_admin_password
```

## Keystone setup

Keystone must support the v3-API-Version to be used with Rook. Other API versions are not supported.

The admin user and all users accessing the Object store must exist and their authorizations configured accordingly in Keystone.

## Openstack setup

To use the Object Store in OpenStack using Swift the Swift service must be set and the endpoint urls for the Swift service created.
The example configuration "Create a Local Object Store with Keystone and Swift" above contains more details and the corresponding CLI calls.

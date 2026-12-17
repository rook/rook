---
title: Bucket Claim
---

Rook supports the creation of new buckets and access to existing buckets via two custom resources:

* an `Object Bucket Claim (OBC)` is custom resource which requests a bucket (new or existing) and is described by a Custom Resource Definition (CRD) shown below.
* an `Object Bucket (OB)` is a custom resource automatically generated when a bucket is provisioned. It is a global resource, typically not visible to non-admin users, and contains information specific to the bucket. It is described by an OB CRD, also shown below.

An OBC references a storage class which is created by an administrator. The storage class defines whether the bucket requested is a new bucket or an existing bucket. It also defines the bucket retention policy.
Users request a new or existing bucket by creating an OBC which is shown below. The ceph provisioner detects the OBC and creates a new bucket or grants access to an existing bucket, depending the storage class referenced in the OBC. It also generates a Secret which provides credentials to access the bucket, and a ConfigMap which contains the bucket's endpoint. Application pods consume the information in the Secret and ConfigMap to access the bucket. Please note that to make provisioner watch the cluster namespace only you need to set `ROOK_OBC_WATCH_OPERATOR_NAMESPACE` to `true` in the operator manifest, otherwise it watches all namespaces.

The OBC provisioner name found in the storage class by default includes the operator namespace as a prefix. A custom prefix can be applied by the operator setting in the `rook-ceph-operator-config` configmap: `ROOK_OBC_PROVISIONER_NAME_PREFIX`.

!!! Note
    Changing the prefix is not supported on existing clusters. This may impact the function of existing OBCs.

## Multisite provisioning

The OBC's StorageClass selects a `CephObjectStore` in the Rook cluster through
`objectStoreName`. Rook uses the store's advertised endpoint for RGW Admin Ops and, by
default, for the bucket's S3 endpoint. No StorageClass parameter sends Admin Ops to any store
other than the one `objectStoreName` selects. In an
[RGW multisite configuration](ceph-object-multisite.md),
Ceph creates RGW users in the master zone of the realm's master zone group. When an OBC uses a
secondary-zone store, automatic RGW user creation can fail with `AccessDenied` and leave the
claim pending.

If [`bucketOwner`](#obc-custom-resource) is already allowed, an administrator can create a
dedicated RGW user with S3 credentials in the master zone, wait for the user to replicate to
the secondary zone, and set the OBC's `spec.additionalConfig.bucketOwner` to that username.
Rook then uses the existing user instead of creating one. This field is disabled by default.
Allow it only when all OBC authors are trusted with every object store in the realm, because
it lets them obtain credentials for any RGW user they can name.

An `AccessDenied` error during S3 bucket creation can also result from the separate
[SigV4 restriction on forwarded S3 requests](ceph-object-multisite.md#prerequisites).

## Example

### OBC Custom Resource

```yaml
apiVersion: objectbucket.io/v1alpha1
kind: ObjectBucketClaim
metadata:
  name: ceph-bucket [1]
  namespace: rook-ceph [2]
spec:
  bucketName: [3]
  generateBucketName: photo-booth [4]
  storageClassName: rook-ceph-bucket [5]
  additionalConfig: [6]
    maxObjects: "1000"
    maxSize: "2G"
    bucketMaxObjects: "3000"
    bucketMaxSize: "4G"
    bucketPolicy: |
      {
          "Version": "2012-10-17",
          "Statement": [
              {
                  "Effect": "Allow",
                  "Principal": {
                      "AWS": "arn:aws:iam:::user/bar"
                  },
                  "Action": [
                      "s3:GetObject",
                      "s3:ListBucket",
                      "s3:GetBucketLocation"
                  ],
                  "Resource": [
                      "arn:aws:s3:::bucket-policy-test/*"
                  ]
              }
          ]
      }
    bucketLifecycle: |
      {
        "Rules": [
          {
            "ID": "AbortIncompleteMultipartUploads",
            "Status": "Enabled",
            "Prefix": "",
            "AbortIncompleteMultipartUpload": {
              "DaysAfterInitiation": 1
            }
          },
          {
            "ID": "ExpireAfter30Days",
            "Status": "Enabled",
            "Prefix": "",
            "Expiration": {
              "Days": 30
            }
          }
        ]
      }
    bucketOwner: "rgw-user"
    bucketPlacement: "europe"
    bucketStorageClass: "REDUCED_REDUNDANCY"
```

1. `name` of the `ObjectBucketClaim`. This name becomes the name of the Secret and ConfigMap.
2. `namespace`(optional) of the `ObjectBucketClaim`, which is also the namespace of the ConfigMap and Secret.
3. `bucketName` name of the `bucket`.
**Not** recommended for new buckets since names must be unique within
an entire object store. If a bucket with this name already exists and is owned
by another user, the OBC fails to provision and stays `Pending`; the reason is
reported in the operator log.
4. `generateBucketName` value becomes the prefix for a randomly generated name, if supplied then `bucketName` must be empty.
If both `bucketName` and `generateBucketName` are supplied then `BucketName` has precedence and `GenerateBucketName` is ignored.
If both `bucketName` and `generateBucketName` are blank or omitted then the storage class is expected to contain the name of an _existing_ bucket. It's an error if all three bucket related names are blank or omitted.
5. `storageClassName` which defines the StorageClass which contains the names of the bucket provisioner, the object-store and specifies the bucket retention policy.
6. `additionalConfig` is an optional list of key-value pairs used to define attributes specific to the bucket being provisioned by this OBC. This information is typically tuned to a particular bucket provisioner and may limit application portability. Options supported:

    * `maxObjects`: The maximum number of objects in the bucket as a quota on the user account automatically created for the bucket.
    * `maxSize`: The maximum size of the bucket as a quota on the user account automatically created for the bucket. Please note minimum recommended value is 4K.
    * `bucketMaxObjects`: (disabled by default) The maximum number of objects in the bucket as an individual bucket quota. This is useful when the bucket is shared among multiple users.
    * `bucketMaxSize`: (disabled by default) The maximum size of the bucket as an individual bucket quota.
    * `bucketPolicy`: (disabled by default) A raw JSON format string that defines an AWS S3 format the bucket policy. If set, the policy string will override any existing policy set on the bucket and any default bucket policy that the bucket provisioner potentially would have automatically generated.
    * `bucketLifecycle`: (disabled by default) A raw JSON format string that defines an AWS S3 format bucket lifecycle configuration. Note that the rules must be sorted by `ID` in order to be idempotent.
    * `bucketOwner`: (disabled by default)  The name of a pre-existing ceph rgw user account that will own the bucket. A `CephObjectStoreUser` resource may be used to create an ceph rgw user account. If the bucket already exists and is owned by the user this OBC previously used, such as when `bucketOwner` is added to or changed on an existing OBC, the bucket will be re-linked to the specified user; a bucket owned by any other user is not re-linked, and the OBC fails to provision. Allowing this field lets OBC authors obtain the credentials of, and act as, any ceph rgw user they can name, including users that Rook manages internally, so allow it only when every OBC author is trusted with the whole object store, and in a multisite configuration with every object store in its realm.
    * `bucketPlacement`: (disabled by default) The name of the placement target to create the bucket in, matching `^[a-zA-Z0-9._-]+$`. Placement targets are configured on the `CephObjectStore` via [pool placements](object-storage.md#create-local-object-stores-with-pool-placements) or externally via `radosgw-admin`; RGW validates the name when the bucket is created, and an unknown or disallowed placement fails provisioning. The value only applies when the provisioner creates the bucket, as RGW bucket placement cannot be changed after creation: if the bucket already exists (a brownfield bucket, a bucket re-linked via `bucketOwner`, or a bound OBC whose value was edited) with a different placement, the reconcile fails until the value is corrected or removed. A placement requested without `bucketStorageClass` gets the `STANDARD` storage class. A value Rook rejects, a placement or storage class RGW refuses, and a mismatch with an existing bucket are each reported as a Warning Event on the OBC.
    * `bucketStorageClass`: (disabled by default) The default storage class for objects in the bucket, one of the storage classes of the bucket's placement target (every placement target has `STANDARD`), matching `^[a-zA-Z0-9._-]+$`. Objects written without an explicit `x-amz-storage-class` use it. It may be set without `bucketPlacement`, in which case the bucket's placement target is the owner's default (or the zonegroup's). Like `bucketPlacement`, it only applies when the provisioner creates the bucket, a value that differs from an existing bucket's storage class fails the reconcile, and failures are reported the same way.

Several OBC `additionalConfig` fields are disabled by default. Default-disabled additional config
fields may be risky for administrators to allow users control over, and they should be enabled only
with caution.

The default allowed fields are `maxObjects` and `maxSize`. These are designed to fit into the OBC
framework's original design goals. Other fields can be allowed but exert control outside of OBC's
original design goals and should be considered risky. At best, users may be able to break their own
OBCs in unexpected ways. At worst, users may brick the whole S3 object store for all users
(`bucketPolicy` in particular). Administrators should take care to enable features only when they
are personally willing to take on the risks.

OBC `additionalConfig` fields can be enabled and disabled using the `rook-ceph-operator-config`
configmap value `ROOK_OBC_ALLOW_ADDITIONAL_CONFIG_FIELDS`.

### OBC Custom Resource after Bucket Provisioning

```yaml
apiVersion: objectbucket.io/v1alpha1
kind: ObjectBucketClaim
metadata:
  creationTimestamp: "2019-10-18T09:54:01Z"
  generation: 2
  name: ceph-bucket
  namespace: default [1]
  resourceVersion: "559491"
spec:
  ObjectBucketName: obc-default-ceph-bucket [2]
  additionalConfig: null
  bucketName: photo-booth-c1178d61-1517-431f-8408-ec4c9fa50bee [3]
  storageClassName: rook-ceph-bucket [4]
status:
  phase: Bound [5]
```

1. `namespace` where OBC got created.
2. `ObjectBucketName` generated OB name created using name space and OBC name.
3. the generated (in this case), unique `bucket name` for the new bucket.
4. name of the storage class from OBC got created.
5. phases of bucket creation:
    * _Pending_: the operator is processing the request.
    * _Bound_: the operator finished processing the request and linked the OBC and OB
    * _Released_: the OB has been deleted, leaving the OBC unclaimed but unavailable.
    * _Failed_: not currently set.

### App Pod

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: app-pod
  namespace: dev-user
spec:
  containers:
  - name: mycontainer
    image: redis
    envFrom: [1]
    - configMapRef:
        name: ceph-bucket [2]
    - secretRef:
        name: ceph-bucket [3]
```

1. use `env:` if mapping of the defined key names to the env var names used by the app is needed.
2. makes available to the pod as env variables: `BUCKET_HOST`, `BUCKET_PORT`, `BUCKET_NAME`
3. makes available to the pod as env variables: `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`

### StorageClass

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: rook-ceph-bucket
  labels:
    aws-s3/object [1]
provisioner: rook-ceph.ceph.rook.io/bucket [2]
parameters: [3]
  objectStoreName: my-store
  objectStoreNamespace: rook-ceph
  bucketName: ceph-bucket [4]
reclaimPolicy: Delete [5]
```

1. `label`(optional) here associates this `StorageClass` to a specific provisioner.
2. `provisioner` responsible for handling `OBCs` referencing this `StorageClass`.
3. **all** `parameter` required.
4. `bucketName` is required for access to existing buckets but is omitted when provisioning new buckets.
    Unlike greenfield provisioning, the brownfield bucket name appears in the `StorageClass`, not the `OBC`.
5. rook-ceph provisioner decides how to treat the `reclaimPolicy` when an `OBC` is deleted for the bucket. See explanation as [specified in Kubernetes](https://kubernetes.io/docs/concepts/storage/persistent-volumes/#retain)

    * _Delete_ = physically delete the bucket.
    * _Retain_ = do not physically delete the bucket.

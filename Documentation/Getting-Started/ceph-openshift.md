---
title: OpenShift
---

# OpenShift

[OpenShift](https://www.openshift.com/) adds a number of security and other enhancements to Kubernetes. In particular, [security context constraints](https://blog.openshift.com/understanding-service-accounts-sccs/) allow the cluster admin to define exactly which permissions are allowed to pods running in the cluster. You will need to define those permissions that allow the Rook pods to run.

The settings for Rook in OpenShift are described below, and are also included in the [example yaml files](https://github.com/rook/rook/blob/master/deploy/examples):

* [`operator-openshift.yaml`](https://github.com/rook/rook/blob/master/deploy/examples/operator-openshift.yaml): Creates the security context constraints and starts the operator deployment
* [`object-openshift.yaml`](https://github.com/rook/rook/blob/master/deploy/examples/object-openshift.yaml): Creates an object store with rgw listening on a valid port number for OpenShift

## TL;DR

To create an OpenShift cluster, the commands basically include:

```console
oc create -f crds.yaml -f common.yaml
oc create -f operator-openshift.yaml
oc create -f cluster.yaml
```

## Helm Installation

Configuration required for Openshift is automatically created by the Helm charts, such as the SecurityContextConstraints. See the [Rook Helm Charts](../Helm-Charts/helm-charts.md).

## Rook Privileges

To orchestrate the storage platform, Rook requires the following access in the cluster:

* Create `hostPath` volumes, for persistence by the Ceph mon and osd pods
* Run pods in `privileged` mode, for access to `/dev` and `hostPath` volumes
* Host networking for the Rook agent and clusters that require host networking
* Ceph OSDs require host PIDs for communication on the same node

## Security Context Constraints

Before starting the Rook operator or cluster, create the security context constraints needed by the Rook pods. The following yaml is found in `operator-openshift.yaml` under `/deploy/examples`.

!!! hint
    Older versions of OpenShift may require `apiVersion: v1`.

Important to note is that if you plan on running Rook in namespaces other than the default `rook-ceph`, the example scc will need to be modified to accommodate for your namespaces where the Rook pods are running.

To create the scc you will need a privileged account:

```console
oc login -u system:admin
```

We will create the security context constraints with the operator in the next section.

## Rook Settings

There are some Rook settings that also need to be adjusted to work in OpenShift.

### Operator Settings

There is an environment variable that needs to be set in the operator spec that will allow Rook to run in OpenShift clusters.

* `ROOK_HOSTPATH_REQUIRES_PRIVILEGED`: Must be set to `true`. Writing to the hostPath is required for the Ceph mon, osd pods and csi provisioners(if logrotation is on). Given the restricted permissions in OpenShift with SELinux, the pod must be running privileged in order to write to the hostPath volume.

```yaml
- name: ROOK_HOSTPATH_REQUIRES_PRIVILEGED
  value: "true"
```

Optionally, the Ceph mon, mgr, rgw, exporter and crash collector daemons can run as the `ceph` user
(uid/gid 167). `operator-openshift.yaml` enables this:

* `ROOK_CEPH_DAEMONS_RUN_AS_CEPH_USER`: When `true`, Rook does not add the root init container that
    changes the ownership of the daemon data directories on every start. Instead, a non-root init
    container checks that the directories are writable, and the daemon containers run as the `ceph`
    user. If the rgw port is below 1024, the rgw pods set the `net.ipv4.ip_unprivileged_port_start`
    sysctl. OSD pods are not affected and still need the privileged security context constraints.

```yaml
- name: ROOK_CEPH_DAEMONS_RUN_AS_CEPH_USER
  value: "true"
```

While `ROOK_HOSTPATH_REQUIRES_PRIVILEGED` is `true`, these pods are still privileged. To run them
unprivileged, set it to `false` and prepare `dataDirHostPath` on every node first. The kubelet creates
missing hostPath directories as root with the SELinux type `container_var_lib_t`, which an
unprivileged container cannot write, and with mode `0755`. This includes directories created later,
for example for a new mon after a failover. One way is a `MachineConfig` with a script that labels
the directory tree `container_file_t` and gives every directory not owned by the `ceph` user write
access for it. A path unit runs the script as soon as an entry in the directory changes, and a timer
runs it every minute for directories that are nested deeper or were removed. The script only changes
what is not right yet, so it does not trigger the path unit again:

```sh
#!/bin/sh
d=/var/lib/rook
mkdir -p "$d"
stat -c %C "$d" | grep -q :container_file_t: || chcon -R -t container_file_t "$d"
find "$d" -xdev -maxdepth 4 -type d ! -user 167 | while read -r p; do
  a=$(getfacl -cpn "$p")
  echo "$a" | grep -qx mask::rwx && echo "$a" | grep -qx default:user:167:rwx ||
    setfacl -m u:167:rwx,g:167:rwx,m::rwx,d:u:167:rwx,d:g:167:rwx,d:m::rwx "$p"
done
```

```yaml
apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  name: 99-worker-rook-hostdirs
  labels:
    machineconfiguration.openshift.io/role: worker # repeat for every pool that runs Ceph daemons
spec:
  config:
    ignition:
      version: 3.4.0
    storage:
      files:
        - path: /usr/local/bin/rook-hostdirs
          mode: 0755
          contents:
            source: data:,<the script above, URL-encoded>
    systemd:
      units:
        - name: rook-hostdirs.service
          enabled: true
          contents: |
            [Unit]
            Description=Let the ceph user write the Rook hostPath directories
            Before=kubelet.service crio.service
            [Service]
            Type=oneshot
            ExecStart=/usr/local/bin/rook-hostdirs
            [Install]
            WantedBy=multi-user.target
        - name: rook-hostdirs.path
          enabled: true
          contents: |
            [Path]
            PathChanged=/var/lib/rook
            Unit=rook-hostdirs.service
            [Install]
            WantedBy=paths.target
        - name: rook-hostdirs.timer
          enabled: true
          contents: |
            [Timer]
            OnBootSec=1min
            OnUnitInactiveSec=1min
            Unit=rook-hostdirs.service
            [Install]
            WantedBy=timers.target
```

Applying a `MachineConfig` reboots the nodes of the pool one at a time. In an existing cluster, apply
it and wait for the pool to finish updating before changing `ROOK_HOSTPATH_REQUIRES_PRIVILEGED`.

Now create the security context constraints and the operator:

```console
oc create -f operator-openshift.yaml
```

### Cluster Settings

The cluster settings in `cluster.yaml` are largely isolated from the differences in OpenShift. There is perhaps just one to take note of:

* `dataDirHostPath`: Ensure that it points to a valid, writable path on the host systems.

### Object Store Settings

In OpenShift, ports less than 1024 cannot be bound. In the [object store CRD](../Storage-Configuration/Object-Storage-RGW/object-storage.md), ensure the port is modified to meet this requirement.

```yaml
gateway:
  port: 8080
```

You can expose a different port such as `80` by creating a service.

A sample object store can be created with these settings:

```console
oc create -f object-openshift.yaml
```

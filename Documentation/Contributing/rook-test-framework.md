---
title: Rook Test Framework
---

# Integration Tests

The integration tests run end-to-end tests on Rook in a running instance of Kubernetes.
The framework includes scripts for starting Kubernetes so users can
quickly spin up a Kubernetes cluster. The tests are generally designed to install Rook, run tests, and uninstall Rook.

The CI runs the integration tests with each PR and each master or release branch build.
If the tests fail in a PR, [access](development-flow.md#ssh-session) the CI runner with ssh for debugging.

This document will outline the steps to run the integration tests locally in a minikube environment, should the CI
not be sufficient to troubleshoot.

!!! hint
    The CI is generally much simpler to troubleshoot than running these tests locally. Running the tests locally is rarely necessary.

!!! warning
    A risk of running the tests locally is that a local disk is required during the tests. If not running
    in a VM, your laptop or other test machine could be destroyed.

## Install Minikube

Follow Rook's [developer guide](https://rook.io/docs/rook/latest/Contributing/development-environment/) to install Minikube.

## Build Rook image

Now that the Kubernetes cluster is running we need to populate the Docker registry to allow local image builds
to be easily used inside Minikube.

```console
eval $(minikube docker-env -p minikube)
```

`make build` will now build and push the images to the Docker registry **inside** the Minikube
virtual machine.

```console
make build
```

Tag the newly built images to `rook/ceph:local-build` for running tests, or `rook/ceph:master` if creating example manifests::

```console
docker tag $(docker images|awk '/build-/ {print $1}') rook/ceph:local-build
docker tag rook/ceph:local-build rook/ceph:master
```

## Run integration tests

Some settings are available to run the tests under different environments. The settings are all configured with environment variables.
See [environment.go](https://github.com/rook/rook/blob/master/tests/framework/installer/environment.go) for the available environment variables.

Set the following variables:

```console
export TEST_HELM_PATH=/tmp/rook-tests-scripts-helm/helm
export TEST_BASE_DIR=WORKING_DIR
export TEST_SCRATCH_DEVICE=/dev/vdb
```

The `helm` tool is expected to be installed on the system. If it is not available in the `$PATH`, set the variable `TEST_HELM_PATH`.
otherwise, it should be set to the non-standard location of the  `helm` binary.

Set `TEST_SCRATCH_DEVICE` to the correct block device name based on the driver that's being used.

!!! hint
    If using the `virtualbox` minikube driver, the device should be `/dev/sdb`

!!! warning
    The integration tests erase the contents of `TEST_SCRATCH_DEVICE` when the test is completed

To run a specific suite, specify the suite name:

```console
go test -v -timeout 1800s -run CephSmokeSuite github.com/rook/rook/tests/integration
```

After running tests, see test logs under `tests/integration/_output`.

To run specific tests inside a suite:

```console
go test -v -timeout 1800s -run CephSmokeSuite github.com/rook/rook/tests/integration -testify.m TestARookClusterInstallation_SmokeTest
```

!!! info
    Only the golang test suites are documented to run locally. Canary and other tests have only ever been supported in the CI.

## Leak guard

Every integration suite runs the leak guard. From the install of Rook it captures what the cluster
writes, and after the uninstall it searches the capture for the cluster's secrets, so that a test
fails when Rook leaks one.

### What the leak guard searches

It watches the operator and cluster namespaces of the suite; `default`, where the bucket client
creates ObjectBucketClaims and Kubernetes records the Events of cluster-scoped objects such as nodes;
and the namespaces a test adds, such as the ones the object tests create and the external cluster's
namespace of the multi-cluster suite. In those namespaces it captures, from the install of Rook until
the check:

* **Container logs**: the log of every container, init and ephemeral containers included, followed
    from the moment the container starts. After a restart the log of the instance before it is
    fetched as well.
* **Pod specs**: the annotations of each pod and, for each of its containers, the command, args,
    literal env values (not those from a Secret or ConfigMap reference), and the exec command and
    HTTP header values of its liveness, readiness and startup probes and of its postStart and preStop
    hooks. The spec is recorded again on every update, which is how ephemeral containers are seen.
* **ConfigMaps**: every `data` and `binaryData` value.
* **Events**: the message of each Event.
* **Ceph custom resources**: every field under `status`, conditions included, of every resource of
    every `ceph.rook.io` kind.

ConfigMaps, Events and Ceph resource status are recorded each time they change, so an object deleted
before the end of the test, such as the OSD orchestration status ConfigMap, or an Event that expired,
is still searched.

It searches that capture for:

* **The cluster's secrets, by exact match**: the value of each key of every Kubernetes Secret it sees
    in those namespaces, each key of a keyring separately; the cephx keys `ceph auth ls` lists in the
    toolbox before the teardown; and the values a test registers. Each value is searched raw, base64
    and hex encoded, query escaped, as the body of the string Go's `%q` or JSON renders, and as Go
    renders its bytes; the lines of a value spanning lines, such as a PEM key's body, are searched
    too. Secret values shorter than 16 bytes, other values shorter than 8 bytes, and keys that are
    identifiers by design (see below), are not searched for.
* **Credential patterns**: the default rules of [betterleaks](https://github.com/betterleaks/betterleaks)
    and Rook's own rules for cephx keys and S3 secret keys.

It does not search other namespaces, such as `kube-system`, the fields of an Event other than its
message, the pod spec fields not listed above, or the test's own output.

### Results

An exact-match or pattern finding fails the test, unless `LEAK_GUARD_MODE=report` is set, which
only reports it. The test fails in either mode if the guard captured no container log, collected no
secret from the cluster, found no cephx keys in the toolbox of a namespace, or hit an error.

The evidence is under `tests/integration/_output/tests/leakguard-<test>/`, which CI uploads as the
job artifact on failure:

* `logs/<namespace>_<pod>_<pod UID>_<container>_<restart count>.log` holds each container log,
    `specs/<namespace>_<pod>_<pod UID>.txt` each pod spec, and `snapshots/<namespace>_<kind>_<name>.txt`
    each ConfigMap, Event and Ceph resource status.
* `findings.txt` lists every finding.

The report in the test log groups the findings by secret and shows a few locations of each.
Neither the report nor `findings.txt` prints a secret value, only the name of the secret, or the
name of the rule for a pattern finding, and the `file:line` of the finding.

When the test had otherwise passed, a leak fails it after the uninstall, so the cluster is already
torn down and the usual failure-time log gathering finds nothing of it. When the test had already
failed, the uninstall skips the teardown and leaves the cluster as it is, and the guard still checks
what it captured. Either way the `leakguard-<test>/` directory is the evidence. A `go test -timeout`
that expires during the teardown loses the verdict.

### Handling a finding

The captured files hold the test cluster's real credentials. Look at a finding's line where it is,
and never copy a captured value into a commit, a pull request, an issue, a chat or a log: name it by
the secret and the `file:line`, as the report does.

Open the named file at the named line and decide what the value is, then take the first of these
that applies:

1. **A leak Rook can fix: fix it.** The lists below are never a way to pass a test that a change to
    Rook could make pass.
2. **A leak a test makes on purpose**: register the value with `Register(name, value)` on the guard
    the installer's `LeakGuard()` returns and mark its exact-match findings expected with
    `Expect(name)`; for a value of a pattern's shape, also call `ExpectPattern(rule, files...)`,
    naming only the files the test writes. `TestLeakGuardSelfTest` in
    [ceph_smoke_test.go](https://github.com/rook/rook/blob/master/tests/integration/ceph_smoke_test.go)
    does both.
3. **A Secret key whose value is public by design**, such as the cluster FSID, or that only
    identifies a credential, such as an S3 access key ID: add the key to `k8sSecretKeysSkipped` in
    [sources.go](https://github.com/rook/rook/blob/master/tests/framework/leakguard/sources.go). The
    key is skipped in every Secret, so never add one that could hold key material, a password or a
    token in any Secret.
4. **A pattern finding on a value that is not a secret**: add a clause to the `filter` in
    [betterleaks.toml](https://github.com/rook/rook/blob/master/tests/framework/leakguard/betterleaks.toml)
    that names the rule (`finding["rule_id"]`), the shape of the value (`finding["secret"]`) and the
    text around it (`finding["line"]`), never a whole line, which a real secret can share. Only a
    value that can hold no part of a secret, such as Rook's `_REDACTED-<n>-bytes_` marker, may be
    exempted by its shape alone. Add tests to `betterleaks_test.go` that the clause drops the match
    and that a near miss, such as the same line carrying a real secret, is still reported.
5. **A real leak that the change exposing it cannot fix**, such as one in Ceph: list it in
    `knownLeaks` in
    [known_leaks.go](https://github.com/rook/rook/blob/master/tests/framework/installer/known_leaks.go).
    An entry names what it covers as `findings.txt` does (`k8s-secret/<namespace>/<secret>:<key>`,
    `cephx/<entity>`, `registered/<name>`, or the rule of a pattern finding), the file as a pattern of
    its path under `leakguard-<test>/`, and sets of constant text on the line, never part of a secret.
    Its reason says where the leak comes from, with a link to the upstream issue where there is one.
    Add a case with the line, its value replaced, to `TestKnownLeaksMatchTheirEvidence` in
    `known_leaks_test.go`.

A known leak's findings do not fail the test, but the report and `findings.txt` still list them under
the entry's name and reason. The report also lists each entry that matched nothing in that test as
unused. A suite that never exercises an entry's leak, such as one without RGW users or keystone,
lists it as unused on every run, so an entry is stale only once no suite uses it; remove it then.

## Assertions

The tests use [testify](https://github.com/stretchr/testify), which offers two families of checks.
`require` stops the current test immediately on failure. `assert` records the failure and keeps
going. Which one to reach for depends on what the check is doing:

* Use `require` for anything the rest of the test cannot proceed without: creating a resource,
    fetching the object that is about to be inspected, decoding a response, waiting for setup to
    finish. Continuing past one of these failures produces a nil dereference or a cascade of
    confusing errors that hide the original one.
* Use `assert` for the properties the test exists to verify, so that a single run reports every
    property that is wrong rather than only the first. Use it for cleanup as well, so one failed
    deletion does not strand the deletions after it.

Never call `assert` or `require` inside the closure of a poll or retry helper. A failed assertion
there defeats the retry, and testify's `Eventually` runs the closure on another goroutine, where
`require` cannot safely stop the test. Have the closure return false while the condition is unmet,
capture the value once it is met, and assert on it after the wait returns.

!!! note
    `FailNow`, and therefore `require`, only aborts the test goroutine it is called on. A `require`
    inside a `t.Run` closure stops that subtest, not its siblings or its parent.

## Running tests on OpenShift

1. Setup OpenShift environment and export KUBECONFIG
2. Make sure `oc` executable file is in the PATH.
3. Only the `CephSmokeSuite` is currently supported on OpenShift.
4. Set the following environment variables depending on the environment:

    ```console
    export TEST_ENV_NAME=openshift
    export TEST_STORAGE_CLASS=gp2-csi
    export TEST_BASE_DIR=/tmp
    ```

5. Run the integration tests

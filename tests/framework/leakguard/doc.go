/*
Copyright 2026 The Rook Authors. All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package leakguard fails an integration test whose cluster leaked a secret.
// From the install of Rook it captures what the cluster writes in the
// namespaces under test, and after the uninstall it searches that capture for
// the cluster's secrets and for credential patterns.
//
// Documentation/Contributing/rook-test-framework.md, "Leak guard", says what
// is searched and how to handle a finding. This comment is for changing the
// guard itself.
//
// # Layout
//
//   - guard.go: the Guard a suite drives (Start, AddNamespace, Register,
//     Expect, ExpectPattern, Prepare, Check, CheckNow), the scan of the
//     capture, and the Result and its report.
//   - follow.go: the Follower, which watches each guarded namespace with
//     informers: it streams every container's log, records each pod's spec
//     and keeps the values of every Secret it sees.
//   - snapshot.go: the Ceph kinds the Follower watches, the probe that starts
//     a kind's watch once its CRD exists, and how ConfigMaps, Events and Ceph
//     status are rendered into snapshot files.
//   - sources.go: the secrets searched for: Secret values, the keys of a
//     keyring, the cephx keys read through the toolbox, and the values a test
//     registers.
//   - exact.go: the exact-match detector and the encoded forms of each value
//     it searches for.
//   - betterleaks.go and betterleaks.toml: the pattern detector, Rook's own
//     rules, and the filter that drops matches that are not secrets.
//   - known.go: known leaks, whose findings are reported but never fail.
//   - finding.go: Finding, Location and Secret.
//
// The installer starts and checks the guard in every suite
// (tests/framework/installer/leak_guard.go) and lists the known leaks
// (tests/framework/installer/known_leaks.go).
//
// # Invariants
//
// A change must keep these:
//
//   - No secret value leaves the guard. A Finding names a secret or a rule,
//     and a file and line; a Secret formats without its value; an error
//     carries namespaces, names and paths, never content read from the
//     cluster.
//   - The guard fails closed. A watch that does not list in time, a log
//     stream that ends while its container still runs, a capture that cannot
//     be written and a toolbox read that fails each become an error in
//     Result.Err, and Result.Failed fails the test on an error in every Mode.
//   - Nothing is written once Follower.Stop returns. Every goroutine starts
//     through the Follower's WaitGroup, under its lock, after checking that it
//     is not stopped, and Stop waits for them all.
//   - Each capture file has one writer. A log file is named by its pod's
//     namespace, name and UID, its container and its restart count; a spec
//     file by its pod's namespace, name and UID; a snapshot file by the
//     namespace, kind and name of its object.
//
// # Tests
//
// The unit tests here and in tests/framework/installer use fake clientsets
// and run under make test. The integration suites run the guard on a real
// cluster, where the smoke suite's TestLeakGuardSelfTest proves that it still
// finds a planted secret, by exact match and by pattern.
package leakguard

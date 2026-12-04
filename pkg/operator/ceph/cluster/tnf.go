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

// Package cluster to manage a Ceph cluster.
//
// This file holds the downstream-only out-of-service node fencing ("TNF") logic. It is kept in a
// single file so the change is self-contained and easy to carry on top of upstream: the upstream
// files (cluster.go, predicate.go, controller.go, watcher.go) only keep the minimal hooks that call
// into the helpers defined here.
package cluster

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	"github.com/rook/rook/pkg/operator/ceph/cluster/osd"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/rook/rook/pkg/util"
	"github.com/rook/rook/pkg/util/log"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// fenceMaxRetries and fenceRetryDelay bound the background retry of out-of-service node fencing.
	// Fencing runs in its own goroutine (started early in the reconcile), retrying rather than
	// returning an error and requeuing through the slow mon/mgr/osd orchestration path.
	fenceMaxRetries = 5
	fenceRetryDelay = 5 * time.Second
)

// fencingInProgress guards the background out-of-service node fencing (keyed by cluster namespace) so
// at most one fence goroutine runs per cluster at a time. It is kept here rather than on
// ClusterController to keep the downstream-only TNF state self-contained in this file.
var fencingInProgress sync.Map // map[string]struct{}

// taintNodeOutOfService is the taint key that an admin (or external tooling) applies to a node
// that has been shut down non-gracefully, to signal that its workloads can be forcefully detached
// and rescheduled elsewhere. The canonical form of the taint is
// `node.kubernetes.io/out-of-service=nodeshutdown:NoExecute`.
// see: https://kubernetes.io/docs/concepts/architecture/nodes/#non-graceful-node-shutdown
const taintNodeOutOfService = "node.kubernetes.io/out-of-service"

// nodeHasOutOfServiceTaint returns true if the given node carries the
// `node.kubernetes.io/out-of-service` taint with the `NoExecute` effect. This taint is applied when
// a node is shut down non-gracefully so that its workloads can be forcefully detached and
// rescheduled elsewhere (e.g. `node.kubernetes.io/out-of-service=nodeshutdown:NoExecute`).
func nodeHasOutOfServiceTaint(node *corev1.Node) bool {
	for _, taint := range node.Spec.Taints {
		if taint.Key == taintNodeOutOfService && taint.Effect == corev1.TaintEffectNoExecute {
			return true
		}
	}
	return false
}

// isTNFCluster reports whether the cluster is a two-node fencing (TNF) cluster. TNF clusters are
// identified by a configured floating mon.
func (c *cluster) isTNFCluster() bool {
	return isTNFSpec(c.Spec)
}

// isTNFSpec reports whether the given cluster spec describes a two-node fencing (TNF) cluster. TNF
// clusters are identified by a configured floating mon.
func isTNFSpec(spec *cephv1.ClusterSpec) bool {
	return spec.Mon.FloatingMon.Name != ""
}

// fenceTaintedNode handles a node watch event for a node that may carry the out-of-service taint
// (e.g. node.kubernetes.io/out-of-service=nodeshutdown:NoExecute). This is the non-graceful node
// shutdown case: the node and its OSD processes are gone.
//
// When the taint is present it starts out-of-service node fencing, marking the node's OSDs down so Ceph
// recovery starts without waiting for the mon heartbeat grace period. It does not enqueue a reconcile:
// fencing is independent of the reconcile, and the rest of the node-loss handling is driven on its own
// (the node going NotReady is reconciled by the normal node-change path, mon failover by the mon health
// checker, daemon cleanup by the nodedaemon controller). Driving fencing directly from the watch is
// what lets it still happen when the reconcile worker is blocked (for example while the mons
// reconfigure after a node loss, which can park a reconcile for minutes and prevent any further
// reconcile of the same cluster from starting).
//
// A node is cluster-scoped, so the owning CephCluster(s) are found by listing them; fencing is a
// no-op for non-TNF clusters. The retry is bounded, but a tainted node keeps producing watch events,
// which re-trigger this until the fence succeeds (the single-flight guard drops overlapping attempts).
func fenceTaintedNode(ctx context.Context, clusterdCtx *clusterd.Context, c client.Client, node *corev1.Node) {
	if !nodeHasOutOfServiceTaint(node) {
		return
	}
	log.NamespacedInfo(node.GetNamespace(), logger, "node %q has the out-of-service taint, fencing its OSDs", node.GetName())

	// Work on a shallow copy of the clusterd context with the watch's own client set, for two reasons.
	// First, we cannot rely on the shared context's Client field being populated: it is set by the
	// reconcile (see controller.go), and the whole reason we fence from the watch is that a reconcile
	// may be blocked or may not have run yet, so that field can be nil or stale. Second, we must not
	// set it on the shared context ourselves, because the reconcile goroutine writes the same field
	// concurrently, which would be a data race on an interface value. The copy lets us supply a valid
	// client without depending on or mutating the shared struct.
	fenceCtx := *clusterdCtx
	fenceCtx.Client = c

	clusters := &cephv1.CephClusterList{}
	if err := c.List(ctx, clusters); err != nil {
		logger.Warningf("failed to list ceph clusters to fence out-of-service node %q. %v", node.GetName(), err)
		return
	}
	for i := range clusters.Items {
		cluster := &clusters.Items[i]
		startFenceOutOfServiceNodes(ctx, &fenceCtx, &cluster.Spec, cluster.Namespace, cluster.Name)
	}
}

// startFenceOutOfServiceNodes launches out-of-service node fencing in the background so it does not
// block its caller (the node watch or the reconcile), which must return promptly. It is a no-op for
// non-TNF clusters.
//
// At most one fence goroutine runs per cluster namespace at a time: a concurrent caller that would
// start another is dropped, since the running goroutine re-lists the current node and OSD state on
// every retry and so already sees any newly tainted node. The goroutine retries against the operator
// context and exits on cancellation.
func startFenceOutOfServiceNodes(ctx context.Context, clusterdCtx *clusterd.Context, spec *cephv1.ClusterSpec, namespace, clusterName string) {
	if !isTNFSpec(spec) {
		return
	}
	if _, inProgress := fencingInProgress.LoadOrStore(namespace, struct{}{}); inProgress {
		return
	}

	// Deep-copy the spec: the caller owns the CephCluster object and may replace or mutate it once this
	// call returns, so the background goroutine must not read it directly.
	specCopy := spec.DeepCopy()
	go func() {
		defer fencingInProgress.Delete(namespace)
		err := util.RetryWithContext(ctx, fenceMaxRetries, fenceRetryDelay, func() error {
			return fenceOutOfServiceNodes(ctx, clusterdCtx, specCopy, namespace, clusterName)
		})
		if err != nil {
			log.NamespacedWarning(namespace, logger, "failed to fence out-of-service nodes: %v", err)
		}
	}()
}

// fenceOutOfServiceNodes is the *cluster entry point for the package-level fenceOutOfServiceNodes;
// see that function for the logic. It is retained for callers (and tests) that already hold a
// *cluster.
func (c *cluster) fenceOutOfServiceNodes() error {
	return fenceOutOfServiceNodes(c.ClusterInfo.Context, c.context, c.Spec, c.Namespace, c.namespacedName.Name)
}

// fenceOutOfServiceNodes marks down the OSDs running on every node that carries the out-of-service
// taint (node.kubernetes.io/out-of-service=nodeshutdown:NoExecute). This is the non-graceful node
// shutdown case: the OSD processes on the node are gone, so marking them down immediately lets Ceph
// start recovery without waiting for the mon heartbeat grace period to expire.
//
// The OSDs on a node are found from the OSD pods pinned to it via their kubernetes.io/hostname
// nodeSelector. This identifies the node even when the pod is Pending (the running pod was evicted by
// the taint and its replacement cannot schedule back onto the tainted node, so spec.nodeName is
// empty). Portable (PVC) OSDs are not node-pinned; they reschedule onto the surviving node and
// recover on their own, so they do not need fencing.
//
// It is a no-op for non-TNF clusters. It is called early in the reconcile, before the slower
// mon/mgr/osd orchestration (which can block for minutes while mons reconfigure after a node loss),
// so recovery starts fast. It is idempotent, so the caller may safely retry it on failure.
func fenceOutOfServiceNodes(ctx context.Context, clusterdCtx *clusterd.Context, spec *cephv1.ClusterSpec, namespace, clusterName string) error {
	if !isTNFSpec(spec) {
		return nil
	}

	nodes := &corev1.NodeList{}
	if err := clusterdCtx.Client.List(ctx, nodes); err != nil {
		return errors.Wrap(err, "failed to list nodes to check for the out-of-service taint")
	}

	// Collect the hostnames of the nodes carrying the out-of-service taint. OSD pods are pinned to
	// their node with a kubernetes.io/hostname nodeSelector, which identifies the node even when the
	// pod is Pending (the running pod was evicted by the taint and the replacement cannot schedule
	// back onto the tainted node).
	outOfServiceHostnames := map[string]bool{}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if !nodeHasOutOfServiceTaint(node) {
			continue
		}
		if hostname := node.Labels[k8sutil.LabelHostname()]; hostname != "" {
			outOfServiceHostnames[hostname] = true
		} else {
			outOfServiceHostnames[node.Name] = true
		}
	}

	if len(outOfServiceHostnames) == 0 {
		return nil
	}

	// List the OSD pods so we can find which OSDs belong to the out-of-service nodes.
	pods := &corev1.PodList{}
	listOpts := []client.ListOption{
		client.InNamespace(namespace),
		client.MatchingLabels{k8sutil.AppAttr: osd.AppName},
	}
	if err := clusterdCtx.Client.List(ctx, pods, listOpts...); err != nil {
		return errors.Wrap(err, "failed to list OSD pods to fence out-of-service nodes")
	}

	clusterInfo := cephclient.AdminClusterInfo(ctx, namespace, clusterName)

	markDownFailed := false
	for i := range pods.Items {
		pod := &pods.Items[i]
		hostname := pod.Spec.NodeSelector[k8sutil.LabelHostname()]
		if !outOfServiceHostnames[hostname] {
			continue
		}

		osdIDStr, ok := pod.Labels[osd.OsdIdLabelKey]
		if !ok {
			logger.Warningf("OSD pod %q on out-of-service node %q has no %q label, skipping", pod.Name, hostname, osd.OsdIdLabelKey)
			continue
		}
		osdID, err := strconv.Atoi(osdIDStr)
		if err != nil {
			logger.Warningf("failed to parse OSD id %q from pod %q. %v", osdIDStr, pod.Name, err)
			continue
		}

		logger.Infof("marking osd.%d down because its node %q has the out-of-service taint", osdID, hostname)
		if err := cephclient.OSDDown(clusterdCtx, clusterInfo, osdID); err != nil {
			logger.Errorf("failed to mark osd.%d down on out-of-service node %q. %v", osdID, hostname, err)
			markDownFailed = true
		}
	}

	if markDownFailed {
		return errors.New("failed to mark down OSDs on one or more out-of-service nodes")
	}

	return nil
}

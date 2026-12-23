/*
Copyright 2025 The Rook Authors. All rights reserved.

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

package mon

import (
	"github.com/pkg/errors"
	"github.com/rook/rook/pkg/operator/ceph/controller"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/rook/rook/pkg/util/log"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	networkPolicyName = "rook-ceph-mon"
)

func (c *Cluster) reconcileMonNetworkPolicy() error {
	ctx := c.ClusterInfo.Context

	if !controller.NetworkPolicyEnabled() {
		return c.deleteOwnedNetworkPolicy()
	}

	if c.spec.Network.IsHost() {
		log.NamespacedInfo(c.Namespace, logger, "host networking is enabled, removing mon network policy since it has no effect")
		return c.deleteOwnedNetworkPolicy()
	}

	np := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      networkPolicyName,
			Namespace: c.Namespace,
		},
	}

	mutateFunc := func() error {
		np.Labels = controller.AppLabels(AppName, c.Namespace)
		np.Spec = networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					k8sutil.AppAttr: AppName,
				},
			},
			PolicyTypes: []networkingv1.PolicyType{
				networkingv1.PolicyTypeEgress,
			},
			Egress: []networkingv1.NetworkPolicyEgressRule{
				{},
			},
		}
		return nil
	}

	if err := c.ownerInfo.SetControllerReference(np); err != nil {
		return errors.Wrapf(err, "failed to set owner reference on mon network policy")
	}

	op, err := controllerutil.CreateOrUpdate(ctx, c.context.Client, np, mutateFunc)
	if err != nil {
		return errors.Wrapf(err, "failed to reconcile mon network policy")
	}

	log.NamespacedInfo(c.Namespace, logger, "mon network policy %q %s", networkPolicyName, op)
	return nil
}

// deleteOwnedNetworkPolicy deletes the mon NetworkPolicy only if it is
// controlled by this CephCluster. Policies created by an admin or from the
// static example YAML are left untouched.
func (c *Cluster) deleteOwnedNetworkPolicy() error {
	ctx := c.ClusterInfo.Context

	existing := &networkingv1.NetworkPolicy{}
	err := c.context.Client.Get(ctx, types.NamespacedName{Name: networkPolicyName, Namespace: c.Namespace}, existing)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return errors.Wrapf(err, "failed to get mon network policy %q", networkPolicyName)
	}

	ref := metav1.GetControllerOf(existing)
	if ref == nil || ref.UID != c.ownerInfo.GetUID() {
		log.NamespacedDebug(c.Namespace, logger, "mon network policy %q exists but is not owned by this CephCluster, skipping deletion", networkPolicyName)
		return nil
	}

	if err := c.context.Client.Delete(ctx, existing); err != nil && !apierrors.IsNotFound(err) {
		return errors.Wrapf(err, "failed to delete mon network policy %q", networkPolicyName)
	}

	log.NamespacedInfo(c.Namespace, logger, "deleted mon network policy %q", networkPolicyName)
	return nil
}

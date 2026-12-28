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
	"testing"

	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/client/clientset/versioned/scheme"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	clienttest "github.com/rook/rook/pkg/daemon/ceph/client/test"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/rook/rook/pkg/operator/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newNetworkPolicyTestCluster(t *testing.T, namespace string) *Cluster {
	t.Helper()
	clientset := test.New(t, 3)
	s := scheme.Scheme
	require.NoError(t, networkingv1.AddToScheme(s))
	cl := fake.NewClientBuilder().WithScheme(s).Build()
	context := &clusterd.Context{
		Clientset: clientset,
		Client:    cl,
	}
	c := newCluster(context, namespace, false, v1.ResourceRequirements{})
	c.ClusterInfo = clienttest.CreateTestClusterInfo(1)
	return c
}

func getMonNetworkPolicy(t *testing.T, c *Cluster) *networkingv1.NetworkPolicy {
	t.Helper()
	np := &networkingv1.NetworkPolicy{}
	err := c.context.Client.Get(c.ClusterInfo.Context,
		types.NamespacedName{Name: networkPolicyName, Namespace: c.Namespace}, np)
	if err != nil {
		return nil
	}
	return np
}

func TestReconcileMonNetworkPolicy_Disabled(t *testing.T) {
	t.Setenv("ROOK_ENABLE_NETWORK_POLICY", "false")

	c := newNetworkPolicyTestCluster(t, "test-ns")

	// Pre-create an owned policy to verify it gets deleted
	c.ownerInfo = cephclient.NewMinimumOwnerInfoWithOwnerRef()
	t.Setenv("ROOK_ENABLE_NETWORK_POLICY", "true")
	require.NoError(t, c.reconcileMonNetworkPolicy())
	require.NotNil(t, getMonNetworkPolicy(t, c))

	// Disable and verify deletion
	t.Setenv("ROOK_ENABLE_NETWORK_POLICY", "false")
	require.NoError(t, c.reconcileMonNetworkPolicy())
	assert.Nil(t, getMonNetworkPolicy(t, c))
}

func TestReconcileMonNetworkPolicy_Created(t *testing.T) {
	t.Setenv("ROOK_ENABLE_NETWORK_POLICY", "true")

	c := newNetworkPolicyTestCluster(t, "test-ns")
	c.ownerInfo = cephclient.NewMinimumOwnerInfoWithOwnerRef()
	require.NoError(t, c.reconcileMonNetworkPolicy())

	np := getMonNetworkPolicy(t, c)
	require.NotNil(t, np)

	assert.Equal(t, networkPolicyName, np.Name)
	assert.Equal(t, "test-ns", np.Namespace)
	assert.Equal(t, map[string]string{k8sutil.AppAttr: AppName}, np.Spec.PodSelector.MatchLabels)
	assert.Equal(t, []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}, np.Spec.PolicyTypes)
	require.Len(t, np.Spec.Egress, 1)
	assert.Empty(t, np.Spec.Egress[0].To)
	assert.Empty(t, np.Spec.Egress[0].Ports)
	// Verify standard labels
	assert.Equal(t, AppName, np.Labels[k8sutil.AppAttr])
	assert.Equal(t, "test-ns", np.Labels[k8sutil.ClusterAttr])
}

func TestReconcileMonNetworkPolicy_Idempotent(t *testing.T) {
	t.Setenv("ROOK_ENABLE_NETWORK_POLICY", "true")

	c := newNetworkPolicyTestCluster(t, "test-ns")
	c.ownerInfo = cephclient.NewMinimumOwnerInfoWithOwnerRef()
	require.NoError(t, c.reconcileMonNetworkPolicy())

	np1 := getMonNetworkPolicy(t, c)
	require.NotNil(t, np1)

	require.NoError(t, c.reconcileMonNetworkPolicy())

	np2 := getMonNetworkPolicy(t, c)
	require.NotNil(t, np2)
	assert.Equal(t, np1.Spec, np2.Spec)
}

func TestReconcileMonNetworkPolicy_DeletedWhenHostNetwork(t *testing.T) {
	t.Setenv("ROOK_ENABLE_NETWORK_POLICY", "true")

	c := newNetworkPolicyTestCluster(t, "test-ns")
	c.ownerInfo = cephclient.NewMinimumOwnerInfoWithOwnerRef()

	require.NoError(t, c.reconcileMonNetworkPolicy())
	require.NotNil(t, getMonNetworkPolicy(t, c))

	c.spec.Network.Provider = cephv1.NetworkProviderHost
	require.NoError(t, c.reconcileMonNetworkPolicy())
	assert.Nil(t, getMonNetworkPolicy(t, c))
}

func TestReconcileMonNetworkPolicy_DeletedWhenDisabled(t *testing.T) {
	t.Setenv("ROOK_ENABLE_NETWORK_POLICY", "true")

	c := newNetworkPolicyTestCluster(t, "test-ns")
	c.ownerInfo = cephclient.NewMinimumOwnerInfoWithOwnerRef()
	require.NoError(t, c.reconcileMonNetworkPolicy())
	require.NotNil(t, getMonNetworkPolicy(t, c))

	t.Setenv("ROOK_ENABLE_NETWORK_POLICY", "false")
	require.NoError(t, c.reconcileMonNetworkPolicy())
	assert.Nil(t, getMonNetworkPolicy(t, c))
}

func TestReconcileMonNetworkPolicy_OwnerReference(t *testing.T) {
	t.Setenv("ROOK_ENABLE_NETWORK_POLICY", "true")

	c := newNetworkPolicyTestCluster(t, "test-ns")
	c.ownerInfo = cephclient.NewMinimumOwnerInfoWithOwnerRef()
	require.NoError(t, c.reconcileMonNetworkPolicy())

	np := getMonNetworkPolicy(t, c)
	require.NotNil(t, np)

	require.Len(t, np.OwnerReferences, 1)
	require.NotNil(t, np.OwnerReferences[0].Controller)
	assert.True(t, *np.OwnerReferences[0].Controller)
}

func TestReconcileMonNetworkPolicy_SkipsNonOwnedPolicyOnDelete(t *testing.T) {
	t.Setenv("ROOK_ENABLE_NETWORK_POLICY", "false")

	c := newNetworkPolicyTestCluster(t, "test-ns")
	c.ownerInfo = cephclient.NewMinimumOwnerInfoWithOwnerRef()

	// Pre-create a policy with no owner reference (admin-applied)
	adminNP := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      networkPolicyName,
			Namespace: c.Namespace,
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{k8sutil.AppAttr: AppName},
			},
		},
	}
	require.NoError(t, c.context.Client.Create(c.ClusterInfo.Context, adminNP))

	// Reconcile with NP disabled — should NOT delete the admin's policy
	require.NoError(t, c.reconcileMonNetworkPolicy())

	np := getMonNetworkPolicy(t, c)
	require.NotNil(t, np, "admin-applied policy should not be deleted")
	assert.Empty(t, np.OwnerReferences, "admin policy should still have no owner references")
}

func TestReconcileMonNetworkPolicy_SkipsNonOwnedPolicyOnHostNetwork(t *testing.T) {
	t.Setenv("ROOK_ENABLE_NETWORK_POLICY", "true")

	c := newNetworkPolicyTestCluster(t, "test-ns")
	c.ownerInfo = cephclient.NewMinimumOwnerInfoWithOwnerRef()
	c.spec.Network.Provider = cephv1.NetworkProviderHost

	// Pre-create a policy with no owner reference
	adminNP := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      networkPolicyName,
			Namespace: c.Namespace,
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{k8sutil.AppAttr: AppName},
			},
		},
	}
	require.NoError(t, c.context.Client.Create(c.ClusterInfo.Context, adminNP))

	// Reconcile with host network — should NOT delete the admin's policy
	require.NoError(t, c.reconcileMonNetworkPolicy())

	np := getMonNetworkPolicy(t, c)
	require.NotNil(t, np, "admin-applied policy should not be deleted")
}

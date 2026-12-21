/*
Copyright 2021 The Rook Authors. All rights reserved.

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

package osd

import (
	"fmt"
	"strings"
	"testing"

	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/client/clientset/versioned/scheme"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	cephver "github.com/rook/rook/pkg/operator/ceph/version"
	"github.com/rook/rook/pkg/operator/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/events"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func Test_createNewOSDsFromStatus(t *testing.T) {
	namespace := "my-namespace"

	clientset := fake.NewClientset()
	// clusterd.Context is created in doSetup()

	// names of status configmaps for nodes
	statusNameNode0 := statusConfigMapName("node0")
	statusNameNode2 := statusConfigMapName("node2")
	statusNamePVC1 := statusConfigMapName("pvc1")
	statusNamePVC2 := statusConfigMapName("pvc2")

	clusterInfo := &cephclient.ClusterInfo{
		Namespace: namespace,
	}
	clusterInfo.SetName("mycluster")
	clusterInfo.OwnerInfo = cephclient.NewMinimumOwnerInfo(t)

	oldCreateDaemonOnNodeFunc := createDaemonOnNodeFunc
	defer func() {
		createDaemonOnNodeFunc = oldCreateDaemonOnNodeFunc
	}()
	createCallsOnNode := []int{}
	induceFailureCreatingOSD := -1 // allow causing the create call to fail for a given OSD ID
	createDaemonOnNodeFunc = func(c *Cluster, osd *OSDInfo, nodeName string, config *provisionConfig) error {
		createCallsOnNode = append(createCallsOnNode, osd.ID)
		if induceFailureCreatingOSD == osd.ID {
			return errors.Errorf("createOSDDaemonOnNode: induced failure on OSD %d", osd.ID)
		}
		return nil
	}

	oldCreateDaemonOnPVCFunc := createDaemonOnPVCFunc
	defer func() {
		createDaemonOnPVCFunc = oldCreateDaemonOnPVCFunc
	}()
	createCallsOnPVC := []int{}
	// reuse induceFailureCreatingOSD from above
	createDaemonOnPVCFunc = func(c *Cluster, osd *OSDInfo, pvcName string, config *provisionConfig) error {
		createCallsOnPVC = append(createCallsOnPVC, osd.ID)
		if induceFailureCreatingOSD == osd.ID {
			return errors.Errorf("createOSDDaemonOnNode: induced failure on OSD %d", osd.ID)
		}
		return nil
	}

	// Simulate an environment where deployments exist for OSDs 3, 4, and 6
	deployments := newExistenceListWithCapacity(5)
	deployments.Add(3)
	deployments.Add(4)
	deployments.Add(6)

	spec := cephv1.ClusterSpec{}
	var status *OrchestrationStatus
	awaitingStatusConfigMaps := sets.New[string]()

	var c *Cluster
	var createConfig *createConfig
	var errs *provisionErrors
	doSetup := func() {
		// none of this code should ever add or remove deployments from the existence list
		assert.Equal(t, 3, deployments.Len())
		// Simulate environment where provision jobs were created for node0, node2, pvc1, and pvc2
		awaitingStatusConfigMaps = sets.New[string]()
		awaitingStatusConfigMaps.Insert(
			statusNameNode0, statusNameNode2,
			statusNamePVC1, statusNamePVC2)
		createCallsOnNode = createCallsOnNode[:0]
		createCallsOnPVC = createCallsOnPVC[:0]
		errs = newProvisionErrors()
		ctx := &clusterd.Context{
			Clientset: clientset,
		}
		c = New(ctx, clusterInfo, spec, "rook/rook:master")
		config := c.newProvisionConfig()
		createConfig = c.newCreateConfig(config, awaitingStatusConfigMaps, deployments)
	}

	t.Run("node: create no OSDs when none are returned from node", func(t *testing.T) {
		doSetup()
		status = &OrchestrationStatus{
			OSDs:         []OSDInfo{},
			PvcBackedOSD: false,
		}
		createConfig.createNewOSDsFromStatus(status, "node0", errs)
		assert.Zero(t, errs.len())
		assert.Len(t, createCallsOnNode, 0)
		assert.Len(t, createCallsOnPVC, 0)
		// status map should have been marked completed
		assert.Equal(t, 4, awaitingStatusConfigMaps.Len())
		assert.Equal(t, 1, createConfig.finishedStatusConfigMaps.Len())
		assert.True(t, createConfig.finishedStatusConfigMaps.Has(statusNameNode0))
	})

	t.Run("test: node: create all OSDs on node when all do not exist", func(t *testing.T) {
		doSetup()
		status = &OrchestrationStatus{
			OSDs: []OSDInfo{
				{ID: 0}, {ID: 1}, {ID: 2},
			},
			PvcBackedOSD: false,
		}
		createConfig.createNewOSDsFromStatus(status, "node2", errs)
		assert.Zero(t, errs.len())
		assert.ElementsMatch(t, createCallsOnNode, []int{0, 1, 2})
		assert.Len(t, createCallsOnPVC, 0)
		// status map should have been marked completed
		assert.Equal(t, 4, awaitingStatusConfigMaps.Len())
		assert.Equal(t, 1, createConfig.finishedStatusConfigMaps.Len())
		assert.True(t, createConfig.finishedStatusConfigMaps.Has(statusNameNode2))
	})

	t.Run("node: create only nonexistent OSDs on node when some already exist", func(t *testing.T) {
		doSetup()
		status = &OrchestrationStatus{
			OSDs: []OSDInfo{
				{ID: 3}, {ID: 4}, // already exist
				{ID: 5}, // does not exist
				{ID: 6}, // already exists
				{ID: 7}, // does not exist
			},
			PvcBackedOSD: false,
		}
		createConfig.createNewOSDsFromStatus(status, "node0", errs)
		assert.Zero(t, errs.len())
		assert.ElementsMatch(t, createCallsOnNode, []int{5, 7})
		assert.Len(t, createCallsOnPVC, 0)
		// status map should have been marked completed
		assert.Equal(t, 4, awaitingStatusConfigMaps.Len())
		assert.Equal(t, 1, createConfig.finishedStatusConfigMaps.Len())
		assert.True(t, createConfig.finishedStatusConfigMaps.Has(statusNameNode0))
	})

	t.Run("node: finished replacement marker is deleted and OSD recreated", func(t *testing.T) {
		// OSD 6 already has a deployment (in the existence list). Make it a finished-replacement
		// marker: scaled to zero, carrying the replace-ready-for-swap annotation. The create path
		// must delete the marker and recreate the OSD from the reprovisioned status.
		marker := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:        fmt.Sprintf(osdAppNameFmt, 6),
				Namespace:   namespace,
				Annotations: map[string]string{cephv1.ReadyForSwapOSDAnnotationKey: ""},
			},
			Spec: appsv1.DeploymentSpec{Replicas: new(int32(0))},
		}
		_, err := clientset.AppsV1().Deployments(namespace).Create(t.Context(), marker, metav1.CreateOptions{})
		require.NoError(t, err)
		defer func() {
			_ = clientset.AppsV1().Deployments(namespace).Delete(t.Context(), marker.Name, metav1.DeleteOptions{})
		}()

		doSetup()
		status = &OrchestrationStatus{
			OSDs: []OSDInfo{
				{ID: 3}, // exists, not a replacement -> skipped
				{ID: 6}, // finished replacement -> marker deleted, recreated
			},
			PvcBackedOSD: false,
		}
		createConfig.createNewOSDsFromStatus(status, "node0", errs)
		assert.Zero(t, errs.len())
		// OSD 6 is recreated; OSD 3 is left to the updater
		assert.ElementsMatch(t, createCallsOnNode, []int{6})
		// the marker deployment was deleted
		_, err = clientset.AppsV1().Deployments(namespace).Get(t.Context(), marker.Name, metav1.GetOptions{})
		assert.True(t, kerrors.IsNotFound(err))
	})

	t.Run("node: skip creating OSDs for status configmaps that weren't created for this reconcile", func(t *testing.T) {
		doSetup()
		status = &OrchestrationStatus{
			OSDs: []OSDInfo{
				{ID: 0}, {ID: 1}, {ID: 2},
			},
			PvcBackedOSD: false,
		}
		createConfig.createNewOSDsFromStatus(status, "node1", errs)
		assert.Zero(t, errs.len())
		assert.ElementsMatch(t, createCallsOnNode, []int{})
		assert.Len(t, createCallsOnPVC, 0)
		// status map should NOT have been marked completed
		assert.Equal(t, 4, awaitingStatusConfigMaps.Len())
		assert.Equal(t, 0, createConfig.finishedStatusConfigMaps.Len())
	})

	t.Run("node: errors reported if OSDs fail to create", func(t *testing.T) {
		induceFailureCreatingOSD = 1 // fail when creating OSD 1
		doSetup()
		status = &OrchestrationStatus{
			OSDs: []OSDInfo{
				{ID: 0}, {ID: 1}, {ID: 2},
			},
			PvcBackedOSD: false,
		}
		createConfig.createNewOSDsFromStatus(status, "node0", errs)
		assert.Equal(t, 1, errs.len())
		assert.ElementsMatch(t, createCallsOnNode, []int{0, 1, 2})
		assert.Len(t, createCallsOnPVC, 0)
		// status map should have been marked completed
		assert.Equal(t, 4, awaitingStatusConfigMaps.Len())
		assert.Equal(t, 1, createConfig.finishedStatusConfigMaps.Len())
		assert.True(t, createConfig.finishedStatusConfigMaps.Has(statusNameNode0))
		induceFailureCreatingOSD = -1 // off
	})

	t.Run("pvc: create no OSDs when none are returned from PVC", func(t *testing.T) {
		doSetup()
		status = &OrchestrationStatus{
			OSDs:         []OSDInfo{},
			PvcBackedOSD: true,
		}
		createConfig.createNewOSDsFromStatus(status, "pvc1", errs)
		assert.Zero(t, errs.len())
		assert.Len(t, createCallsOnNode, 0)
		assert.Len(t, createCallsOnPVC, 0)
		// status map should have been marked completed
		assert.Equal(t, 4, awaitingStatusConfigMaps.Len())
		assert.Equal(t, 1, createConfig.finishedStatusConfigMaps.Len())
		assert.True(t, createConfig.finishedStatusConfigMaps.Has(statusNamePVC1))
	})

	t.Run("pvc: create all OSDs on pvc when all do not exist", func(t *testing.T) {
		doSetup()
		status = &OrchestrationStatus{
			OSDs: []OSDInfo{
				{ID: 0}, {ID: 1}, {ID: 2},
			},
			PvcBackedOSD: true,
		}
		createConfig.createNewOSDsFromStatus(status, "pvc2", errs)
		assert.Zero(t, errs.len())
		assert.ElementsMatch(t, createCallsOnPVC, []int{0, 1, 2})
		assert.Len(t, createCallsOnNode, 0)
		// status map should have been marked completed
		assert.Equal(t, 4, awaitingStatusConfigMaps.Len())
		assert.Equal(t, 1, createConfig.finishedStatusConfigMaps.Len())
		assert.True(t, createConfig.finishedStatusConfigMaps.Has(statusNamePVC2))
	})

	t.Run("pvc: create only nonexistent OSDs on pvc when some already exist", func(t *testing.T) {
		doSetup()
		status = &OrchestrationStatus{
			OSDs: []OSDInfo{
				{ID: 3}, {ID: 4}, // already exist
				{ID: 5}, // does not exist
				{ID: 6}, // already exists
				{ID: 7}, // does not exist
			},
			PvcBackedOSD: true,
		}
		createConfig.createNewOSDsFromStatus(status, "pvc1", errs)
		assert.Zero(t, errs.len())
		assert.ElementsMatch(t, createCallsOnPVC, []int{5, 7})
		assert.Len(t, createCallsOnNode, 0)
		// status map should have been marked completed
		assert.Equal(t, 4, awaitingStatusConfigMaps.Len())
		assert.Equal(t, 1, createConfig.finishedStatusConfigMaps.Len())
		assert.True(t, createConfig.finishedStatusConfigMaps.Has(statusNamePVC1))
	})

	t.Run("pvc: skip creating OSDs for status configmaps that weren't created for this reconcile", func(t *testing.T) {
		doSetup()
		status = &OrchestrationStatus{
			OSDs: []OSDInfo{
				{ID: 0}, {ID: 1}, {ID: 2},
			},
			PvcBackedOSD: true,
		}
		createConfig.createNewOSDsFromStatus(status, "pvc0", errs)
		assert.Zero(t, errs.len())
		assert.ElementsMatch(t, createCallsOnPVC, []int{})
		assert.Len(t, createCallsOnNode, 0)
		// no status maps should have been marked completed
		assert.Equal(t, 4, awaitingStatusConfigMaps.Len())
		assert.Equal(t, 0, createConfig.finishedStatusConfigMaps.Len())
	})

	t.Run("pvc: errors reported if OSDs fail to create", func(t *testing.T) {
		induceFailureCreatingOSD = 1 // fail when creating OSD 1
		doSetup()
		status = &OrchestrationStatus{
			OSDs: []OSDInfo{
				{ID: 0}, {ID: 1}, {ID: 2},
			},
			PvcBackedOSD: true,
		}
		createConfig.createNewOSDsFromStatus(status, "pvc1", errs)
		assert.Equal(t, 1, errs.len())
		assert.ElementsMatch(t, createCallsOnPVC, []int{0, 1, 2})
		assert.Len(t, createCallsOnNode, 0)
		// status map should have been marked completed
		assert.Equal(t, 4, awaitingStatusConfigMaps.Len())
		assert.Equal(t, 1, createConfig.finishedStatusConfigMaps.Len())
		assert.True(t, createConfig.finishedStatusConfigMaps.Has(statusNamePVC1))
		induceFailureCreatingOSD = -1 // off
	})

	t.Run("node: duplicate OSD ID with different UUID is reported as error", func(t *testing.T) {
		doSetup()
		awaitingStatusConfigMaps.Insert(statusConfigMapName("node0"))
		createConfig = c.newCreateConfig(c.newProvisionConfig(), awaitingStatusConfigMaps, deployments)

		deploymentsWithDetails := newExistenceListWithCapacity(3)
		deploymentsWithDetails.AddWithDetail(3, osdIdentity{UUID: "uuid-aaa", NodeOrPVCName: "server175"})
		deploymentsWithDetails.AddWithDetail(4, osdIdentity{UUID: "uuid-bbb", NodeOrPVCName: "server175"})
		deploymentsWithDetails.AddWithDetail(6, osdIdentity{UUID: "uuid-ccc", NodeOrPVCName: "server175"})
		createConfig.deployments = deploymentsWithDetails

		status = &OrchestrationStatus{
			OSDs: []OSDInfo{
				{ID: 3, UUID: "uuid-different"},
				{ID: 5, UUID: "uuid-eee"},
			},
			PvcBackedOSD: false,
		}
		createConfig.createNewOSDsFromStatus(status, "node0", errs)
		assert.Equal(t, 1, errs.len())
		assert.Contains(t, errs.asMessages(), "duplicate OSD ID 3 detected")
		assert.Contains(t, errs.asMessages(), "node0")
		assert.Contains(t, errs.asMessages(), "server175")
		assert.Contains(t, errs.asMessages(), "zapping-devices")
		assert.ElementsMatch(t, createCallsOnNode, []int{5})
		assert.Len(t, createCallsOnPVC, 0)
	})

	t.Run("node: same OSD ID with same UUID is not an error", func(t *testing.T) {
		doSetup()
		awaitingStatusConfigMaps.Insert(statusConfigMapName("node0"))
		createConfig = c.newCreateConfig(c.newProvisionConfig(), awaitingStatusConfigMaps, deployments)

		deploymentsWithDetails := newExistenceListWithCapacity(1)
		deploymentsWithDetails.AddWithDetail(3, osdIdentity{UUID: "uuid-aaa", NodeOrPVCName: "node0"})
		createConfig.deployments = deploymentsWithDetails

		status = &OrchestrationStatus{
			OSDs: []OSDInfo{
				{ID: 3, UUID: "uuid-aaa"},
			},
			PvcBackedOSD: false,
		}
		createConfig.createNewOSDsFromStatus(status, "node0", errs)
		assert.Zero(t, errs.len())
		assert.Len(t, createCallsOnNode, 0)
		assert.Len(t, createCallsOnPVC, 0)
	})

	t.Run("pvc: duplicate OSD ID with different UUID is reported as error", func(t *testing.T) {
		doSetup()
		awaitingStatusConfigMaps.Insert(statusConfigMapName("pvc1"))
		createConfig = c.newCreateConfig(c.newProvisionConfig(), awaitingStatusConfigMaps, deployments)

		deploymentsWithDetails := newExistenceListWithCapacity(1)
		deploymentsWithDetails.AddWithDetail(55, osdIdentity{UUID: "uuid-server175-osd55", NodeOrPVCName: "pvc-original"})
		createConfig.deployments = deploymentsWithDetails

		status = &OrchestrationStatus{
			OSDs: []OSDInfo{
				{ID: 55, UUID: "uuid-server178-sdf"},
			},
			PvcBackedOSD: true,
		}
		createConfig.createNewOSDsFromStatus(status, "pvc1", errs)
		assert.Equal(t, 1, errs.len())
		assert.Contains(t, errs.asMessages(), "duplicate OSD ID 55 detected")
		assert.Contains(t, errs.asMessages(), "pvc1")
		assert.Contains(t, errs.asMessages(), "pvc-original")
		assert.Len(t, createCallsOnNode, 0)
		assert.Len(t, createCallsOnPVC, 0)
	})

	t.Run("node: one event for all encrypted OSDs that wait for security.kms", func(t *testing.T) {
		doSetup()
		cephCluster := &cephv1.CephCluster{ObjectMeta: metav1.ObjectMeta{Name: "mycluster", Namespace: namespace}}
		c.context.Client = clientfake.NewClientBuilder().WithScheme(scheme.Scheme).WithRuntimeObjects(cephCluster).Build()
		recorder := events.NewFakeRecorder(5)
		c.Recorder = recorder
		status = &OrchestrationStatus{
			OSDs: []OSDInfo{
				{ID: 10, UUID: "0b6b0a4e-6d0b-4d55-8f8e-0f5e1c9b2a10", Encrypted: true, CVMode: "raw"},
				{ID: 11, UUID: "0b6b0a4e-6d0b-4d55-8f8e-0f5e1c9b2a11", Encrypted: true, CVMode: "raw"},
				{ID: 12},
			},
		}
		createConfig.createNewOSDsFromStatus(status, "node2", errs)
		// waiting for security.kms is not a reconcile error
		assert.Equal(t, 0, errs.len())
		assert.ElementsMatch(t, createCallsOnNode, []int{12})
		require.Len(t, recorder.Events, 1)
		assert.Equal(t, "Warning OSDKMSNotConfigured not creating encrypted OSDs [10 11]: their keys are kept in a KMS, but security.kms is not configured or not valid", <-recorder.Events)
		assert.Empty(t, recorder.Events)
	})
}

func Test_startProvisioningOverPVCs(t *testing.T) {
	namespace := "rook-ceph"

	clientset := test.NewComplexClientset(t) // fake clientset with generate name functionality

	// clusterd.Context is created in doSetup()

	clusterInfo := &cephclient.ClusterInfo{
		Namespace:   namespace,
		CephVersion: cephver.Squid,
	}
	clusterInfo.SetName("mycluster")
	clusterInfo.OwnerInfo = cephclient.NewMinimumOwnerInfo(t)
	clusterInfo.Context = t.Context()

	spec := cephv1.ClusterSpec{}

	var errs *provisionErrors
	var c *Cluster
	var config *provisionConfig
	var awaitingStatusConfigMaps sets.Set[string]
	var err error
	doSetup := func() {
		errs = newProvisionErrors()
		ctx := &clusterd.Context{
			Clientset: clientset,
		}
		c = New(ctx, clusterInfo, spec, "rook/rook:master")
		config = c.newProvisionConfig()
	}

	t.Run("do nothing if no storage spec is given", func(t *testing.T) {
		spec = cephv1.ClusterSpec{}
		doSetup()
		awaitingStatusConfigMaps, err = c.startProvisioningOverPVCs(config, errs)
		assert.NoError(t, err)
		assert.Zero(t, awaitingStatusConfigMaps.Len())
		assert.Zero(t, errs.len())
		// no result configmaps should have been created
		cms, err := clientset.CoreV1().ConfigMaps(namespace).List(t.Context(), metav1.ListOptions{})
		assert.NoError(t, err)
		assert.Len(t, cms.Items, 0)
	})

	t.Run("do nothing if device set count is zero", func(t *testing.T) {
		spec = cephv1.ClusterSpec{
			Storage: cephv1.StorageScopeSpec{
				StorageClassDeviceSets: []cephv1.StorageClassDeviceSet{
					{
						Name:  "set1",
						Count: 0,
						VolumeClaimTemplates: []cephv1.VolumeClaimTemplate{
							newDummyPVC("data", namespace, "10Gi", "gp2-csi"),
						},
					},
				},
			},
		}
		doSetup()
		awaitingStatusConfigMaps, err = c.startProvisioningOverPVCs(config, errs)
		assert.NoError(t, err)
		assert.Zero(t, awaitingStatusConfigMaps.Len())
		assert.Zero(t, errs.len()) // this was not a problem with a single job but with ALL jobs
		// no result configmaps should have been created
		cms, err := clientset.CoreV1().ConfigMaps(namespace).List(t.Context(), metav1.ListOptions{})
		assert.NoError(t, err)
		assert.Len(t, cms.Items, 0)
	})

	t.Run("one device set with 2 PVCs", func(t *testing.T) {
		spec = cephv1.ClusterSpec{
			Storage: cephv1.StorageScopeSpec{
				StorageClassDeviceSets: []cephv1.StorageClassDeviceSet{
					{
						Name:  "set1",
						Count: 2,
						VolumeClaimTemplates: []cephv1.VolumeClaimTemplate{
							newDummyPVC("data", namespace, "10Gi", "gp2-csi"),
						},
					},
				},
			},
		}
		doSetup()
		awaitingStatusConfigMaps, err = c.startProvisioningOverPVCs(config, errs)
		assert.NoError(t, err)
		assert.Equal(t, 2, awaitingStatusConfigMaps.Len())
		assert.Zero(t, errs.len())
		cms, err := clientset.CoreV1().ConfigMaps(namespace).List(t.Context(), metav1.ListOptions{})
		assert.NoError(t, err)
		assert.Len(t, cms.Items, 2)
	})

	t.Run("repeat same device set with 2 PVCs (before provisioning jobs are done and before OSD deployments are created)", func(t *testing.T) {
		// spec = <working spec from prior test>
		doSetup()
		awaitingStatusConfigMaps, err = c.startProvisioningOverPVCs(config, errs)
		assert.NoError(t, err)
		assert.Equal(t, 2, awaitingStatusConfigMaps.Len())
		assert.Zero(t, errs.len())
		cms, err := clientset.CoreV1().ConfigMaps(namespace).List(t.Context(), metav1.ListOptions{})
		assert.NoError(t, err)
		assert.Len(t, cms.Items, 2) // still just 2 configmaps should exist (the same 2 from before)
	})

	t.Run("error if no volume claim template", func(t *testing.T) {
		spec = cephv1.ClusterSpec{
			Storage: cephv1.StorageScopeSpec{
				StorageClassDeviceSets: []cephv1.StorageClassDeviceSet{
					{
						Name:                 "set1",
						Count:                2,
						VolumeClaimTemplates: []cephv1.VolumeClaimTemplate{},
					},
				},
			},
		}
		clientset = test.NewComplexClientset(t) // reset to empty fake k8s environment
		doSetup()
		awaitingStatusConfigMaps, err = c.startProvisioningOverPVCs(config, errs)
		assert.NoError(t, err)
		assert.Equal(t, 0, awaitingStatusConfigMaps.Len())
		assert.Equal(t, 1, errs.len())
		cms, err := clientset.CoreV1().ConfigMaps(namespace).List(t.Context(), metav1.ListOptions{})
		assert.NoError(t, err)
		assert.Len(t, cms.Items, 0)
	})

	// TODO: should we verify the osdProps set on the job?
}

func Test_startProvisioningOverNodes(t *testing.T) {
	namespace := "rook-ceph"
	dataDirHostPath := "/var/lib/mycluster"

	clientset := test.New(t, 3) // fake clientset with 3 nodes
	// clusterd.Context is created in doSetup()

	// names of status configmaps for nodes
	statusNameNode0 := statusConfigMapName("node0")
	statusNameNode1 := statusConfigMapName("node1")
	statusNameNode2 := statusConfigMapName("node2")
	// statusNameNode3 := statusConfigMapName("node3")

	clusterInfo := &cephclient.ClusterInfo{
		Namespace:   namespace,
		CephVersion: cephver.Squid,
	}
	clusterInfo.SetName("mycluster")
	clusterInfo.OwnerInfo = cephclient.NewMinimumOwnerInfo(t)
	clusterInfo.Context = t.Context()

	var useAllDevices bool
	spec := cephv1.ClusterSpec{}

	var errs *provisionErrors
	var c *Cluster
	var config *provisionConfig
	var prepareJobsRun sets.Set[string]
	var err error
	var cms *corev1.ConfigMapList
	doSetup := func() {
		errs = newProvisionErrors()
		ctx := &clusterd.Context{
			Clientset: clientset,
		}
		c = New(ctx, clusterInfo, spec, "rook/rook:master")
		config = c.newProvisionConfig()
	}

	t.Run("do nothing if no storage spec is given", func(t *testing.T) {
		spec = cephv1.ClusterSpec{}
		doSetup()
		prepareJobsRun, err = c.startProvisioningOverNodes(config, errs)
		assert.NoError(t, err)
		assert.Zero(t, prepareJobsRun.Len())
		assert.Zero(t, errs.len())
		// no result configmaps should have been created
		cms, err = clientset.CoreV1().ConfigMaps(namespace).List(t.Context(), metav1.ListOptions{})
		assert.NoError(t, err)
		assert.Len(t, cms.Items, 0)
	})

	t.Run("error on empty dataDirHostPath", func(t *testing.T) {
		useAllDevices = true
		spec = cephv1.ClusterSpec{
			// this storage spec should cause prepare jobs to run on all (3) nodes
			Storage: cephv1.StorageScopeSpec{
				UseAllNodes: true,
				Selection: cephv1.Selection{
					UseAllDevices: &useAllDevices,
				},
			},
			// BUT empty should not allow any jobs to be created
			DataDirHostPath: "",
		}
		doSetup()
		prepareJobsRun, err = c.startProvisioningOverNodes(config, errs)
		assert.NoError(t, err)
		assert.Zero(t, prepareJobsRun.Len())
		assert.Equal(t, 1, errs.len()) // this was not a problem with a single job but with ALL jobs
		// no result configmaps should have been created
		cms, err = clientset.CoreV1().ConfigMaps(namespace).List(t.Context(), metav1.ListOptions{})
		assert.NoError(t, err)
		assert.Len(t, cms.Items, 0)
	})

	t.Run("use all nodes and devices", func(t *testing.T) {
		// Setting dataDirHostPath non-empty on the previous config should have jobs run for all nodes
		spec.DataDirHostPath = dataDirHostPath
		doSetup()
		prepareJobsRun, err = c.startProvisioningOverNodes(config, errs)
		assert.NoError(t, err)
		assert.Zero(t, errs.len())
		assert.ElementsMatch(t,
			[]string{statusNameNode0, statusNameNode1, statusNameNode2},
			sets.List(prepareJobsRun),
		)
		// all result configmaps should have been created
		cms, err = clientset.CoreV1().ConfigMaps(namespace).List(t.Context(), metav1.ListOptions{})
		assert.NoError(t, err)
		assert.Len(t, cms.Items, 3)
	})

	t.Run("use all nodes and devices when useAllNodes and individual nodes are both set", func(t *testing.T) {
		// this also tests that jobs that currently exist (created in previous test) are handled
		spec.Storage.Nodes = []cephv1.Node{
			{Name: "node0"}, {Name: "node2"},
		}
		doSetup()
		prepareJobsRun, err = c.startProvisioningOverNodes(config, errs)
		assert.NoError(t, err)
		assert.Zero(t, errs.len())
		assert.ElementsMatch(t,
			[]string{statusNameNode0, statusNameNode1, statusNameNode2},
			sets.List(prepareJobsRun),
		)
	})

	t.Run("use individual nodes", func(t *testing.T) {
		// this also tests that existing status configmaps (from the previous tests) don't affect the
		// reported status configmaps from this run
		spec = cephv1.ClusterSpec{
			Storage: cephv1.StorageScopeSpec{
				UseAllNodes: false,
				Nodes: []cephv1.Node{
					// run on only node0 and node2
					{Name: "node0"},
					{Name: "node2"},
				},
				Selection: cephv1.Selection{
					UseAllDevices: &useAllDevices,
				},
			},
			DataDirHostPath: dataDirHostPath,
		}
		doSetup()
		prepareJobsRun, err = c.startProvisioningOverNodes(config, errs)
		assert.NoError(t, err)
		assert.Zero(t, errs.len())
		assert.ElementsMatch(t,
			[]string{statusNameNode0, statusNameNode2},
			sets.List(prepareJobsRun),
		)
	})

	t.Run("use no nodes", func(t *testing.T) {
		spec = cephv1.ClusterSpec{
			Storage: cephv1.StorageScopeSpec{
				UseAllNodes: false,
				Nodes:       []cephv1.Node{
					// empty
				},
				Selection: cephv1.Selection{
					UseAllDevices: &useAllDevices,
				},
			},
			DataDirHostPath: dataDirHostPath,
		}
		doSetup()
		prepareJobsRun, err = c.startProvisioningOverNodes(config, errs)
		assert.NoError(t, err)
		assert.Zero(t, errs.len())
		assert.Zero(t, prepareJobsRun.Len())
	})

	t.Run("failures running prepare jobs", func(t *testing.T) {
		spec = cephv1.ClusterSpec{
			Storage: cephv1.StorageScopeSpec{
				UseAllNodes: false,
				Nodes: []cephv1.Node{
					// run on only node0 and node2
					{Name: "node0"},
					{Name: "node2"},
				},
				Selection: cephv1.Selection{
					UseAllDevices: &useAllDevices,
				},
			},
			DataDirHostPath: dataDirHostPath,
		}
		// re-initialize an empty test clientset with 3 nodes
		clientset = test.New(t, 3)
		// add a job reactor that will cause the node2 job to fail
		var jobReactor k8stesting.ReactionFunc = func(action k8stesting.Action) (handled bool, ret runtime.Object, err error) {
			switch action := action.(type) {
			case k8stesting.CreateActionImpl:
				obj := action.GetObject()
				objMeta, err := meta.Accessor(obj)
				if err != nil {
					panic(err)
				}
				objName := objMeta.GetName()
				if strings.Contains(objName, "node2") {
					return true, nil, errors.Errorf("induced error")
				}
			default:
				panic("this should not happen")
			}
			return false, nil, nil
		}
		clientset.PrependReactor("create", "jobs", jobReactor)
		doSetup()
		prepareJobsRun, err = c.startProvisioningOverNodes(config, errs)
		assert.NoError(t, err)
		assert.Equal(t, 1, errs.len())
		assert.ElementsMatch(t,
			[]string{statusNameNode0},
			sets.List(prepareJobsRun),
		)
		// with a fresh clientset, only the one results ConfigMap should exist
		cms, err = clientset.CoreV1().ConfigMaps(namespace).List(t.Context(), metav1.ListOptions{})
		assert.NoError(t, err)
		assert.Len(t, cms.Items, 1)
		assert.Equal(t, sets.List(prepareJobsRun)[0], cms.Items[0].Name)
	})
}

func Test_startProvisioningOverNodes_deviceClassNodeLabel(t *testing.T) {
	namespace := "rook-ceph"
	dataDirHostPath := "/var/lib/mycluster"
	useAllDevices := true

	clusterInfo := &cephclient.ClusterInfo{
		Namespace:   namespace,
		CephVersion: cephver.Squid,
	}
	clusterInfo.SetName("mycluster")
	clusterInfo.OwnerInfo = cephclient.NewMinimumOwnerInfo(t)
	clusterInfo.Context = t.Context()

	getDeviceClassEnvFromJobs := func(clientset *fake.Clientset) map[string]string {
		jobs, err := clientset.BatchV1().Jobs(namespace).List(t.Context(), metav1.ListOptions{})
		assert.NoError(t, err)
		result := map[string]string{}
		for _, job := range jobs.Items {
			for _, container := range job.Spec.Template.Spec.Containers {
				for _, env := range container.Env {
					if env.Name == CrushDeviceClassVarName {
						nodeName := strings.TrimPrefix(job.Name, "rook-ceph-osd-prepare-")
						result[nodeName] = env.Value
					}
				}
			}
		}
		return result
	}

	t.Run("node label sets device class when CR has none", func(t *testing.T) {
		clientset := fake.NewClientset()
		// Create a node with the deviceclass label
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node0",
				Labels: map[string]string{
					corev1.LabelHostname:    "node0",
					NodeDeviceClassLabelKey: "ssd",
				},
			},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{
					{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
				},
			},
		}
		_, err := clientset.CoreV1().Nodes().Create(t.Context(), node, metav1.CreateOptions{})
		assert.NoError(t, err)

		spec := cephv1.ClusterSpec{
			Storage: cephv1.StorageScopeSpec{
				UseAllNodes: false,
				Nodes:       []cephv1.Node{{Name: "node0"}},
				Selection:   cephv1.Selection{UseAllDevices: &useAllDevices},
			},
			DataDirHostPath: dataDirHostPath,
		}
		ctx := &clusterd.Context{Clientset: clientset}
		c := New(ctx, clusterInfo, spec, "rook/rook:master")
		config := c.newProvisionConfig()
		errs := newProvisionErrors()

		prepareJobsRun, err := c.startProvisioningOverNodes(config, errs)
		assert.NoError(t, err)
		assert.Zero(t, errs.len())
		assert.Equal(t, 1, prepareJobsRun.Len())

		deviceClasses := getDeviceClassEnvFromJobs(clientset)
		assert.Equal(t, "ssd", deviceClasses["node0"])
	})

	t.Run("conflict between CR and node label skips the node", func(t *testing.T) {
		clientset := fake.NewClientset()
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node0",
				Labels: map[string]string{
					corev1.LabelHostname:    "node0",
					NodeDeviceClassLabelKey: "ssd",
				},
			},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{
					{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
				},
			},
		}
		_, err := clientset.CoreV1().Nodes().Create(t.Context(), node, metav1.CreateOptions{})
		assert.NoError(t, err)

		spec := cephv1.ClusterSpec{
			Storage: cephv1.StorageScopeSpec{
				UseAllNodes: false,
				Nodes: []cephv1.Node{{
					Name:   "node0",
					Config: map[string]string{"deviceClass": "hdd"},
				}},
				Selection: cephv1.Selection{UseAllDevices: &useAllDevices},
			},
			DataDirHostPath: dataDirHostPath,
		}
		ctx := &clusterd.Context{Clientset: clientset}
		c := New(ctx, clusterInfo, spec, "rook/rook:master")
		config := c.newProvisionConfig()
		errs := newProvisionErrors()

		prepareJobsRun, err := c.startProvisioningOverNodes(config, errs)
		assert.NoError(t, err)
		assert.Zero(t, errs.len())
		assert.Zero(t, prepareJobsRun.Len())
	})

	t.Run("no label and no CR config results in empty device class", func(t *testing.T) {
		clientset := fake.NewClientset()
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node0",
				Labels: map[string]string{
					corev1.LabelHostname: "node0",
				},
			},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{
					{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
				},
			},
		}
		_, err := clientset.CoreV1().Nodes().Create(t.Context(), node, metav1.CreateOptions{})
		assert.NoError(t, err)

		spec := cephv1.ClusterSpec{
			Storage: cephv1.StorageScopeSpec{
				UseAllNodes: false,
				Nodes:       []cephv1.Node{{Name: "node0"}},
				Selection:   cephv1.Selection{UseAllDevices: &useAllDevices},
			},
			DataDirHostPath: dataDirHostPath,
		}
		ctx := &clusterd.Context{Clientset: clientset}
		c := New(ctx, clusterInfo, spec, "rook/rook:master")
		config := c.newProvisionConfig()
		errs := newProvisionErrors()

		prepareJobsRun, err := c.startProvisioningOverNodes(config, errs)
		assert.NoError(t, err)
		assert.Zero(t, errs.len())
		assert.Equal(t, 1, prepareJobsRun.Len())

		deviceClasses := getDeviceClassEnvFromJobs(clientset)
		assert.Equal(t, "", deviceClasses["node0"])
	})

	t.Run("conflict skips one node but other nodes still provision", func(t *testing.T) {
		clientset := fake.NewClientset()
		// node0 has both CR config and label (conflict)
		node0 := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node0",
				Labels: map[string]string{
					corev1.LabelHostname:    "node0",
					NodeDeviceClassLabelKey: "ssd",
				},
			},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{
					{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
				},
			},
		}
		// node1 has only label (no conflict)
		node1 := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node1",
				Labels: map[string]string{
					corev1.LabelHostname:    "node1",
					NodeDeviceClassLabelKey: "fast",
				},
			},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{
					{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
				},
			},
		}
		_, err := clientset.CoreV1().Nodes().Create(t.Context(), node0, metav1.CreateOptions{})
		assert.NoError(t, err)
		_, err = clientset.CoreV1().Nodes().Create(t.Context(), node1, metav1.CreateOptions{})
		assert.NoError(t, err)

		spec := cephv1.ClusterSpec{
			Storage: cephv1.StorageScopeSpec{
				UseAllNodes: false,
				Nodes: []cephv1.Node{
					{Name: "node0", Config: map[string]string{"deviceClass": "hdd"}},
					{Name: "node1"},
				},
				Selection: cephv1.Selection{UseAllDevices: &useAllDevices},
			},
			DataDirHostPath: dataDirHostPath,
		}
		ctx := &clusterd.Context{Clientset: clientset}
		c := New(ctx, clusterInfo, spec, "rook/rook:master")
		config := c.newProvisionConfig()
		errs := newProvisionErrors()

		prepareJobsRun, err := c.startProvisioningOverNodes(config, errs)
		assert.NoError(t, err)
		assert.Zero(t, errs.len())
		// Only node1 should have a prepare job (node0 skipped due to conflict)
		assert.Equal(t, 1, prepareJobsRun.Len())

		deviceClasses := getDeviceClassEnvFromJobs(clientset)
		assert.Equal(t, "fast", deviceClasses["node1"])
		_, node0HasJob := deviceClasses["node0"]
		assert.False(t, node0HasJob)
	})
}

func newDummyPVC(name, namespace string, capacity string, storageClassName string) cephv1.VolumeClaimTemplate {
	volMode := corev1.PersistentVolumeBlock
	return cephv1.VolumeClaimTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceName(corev1.ResourceStorage): apiresource.MustParse(capacity),
				},
			},
			StorageClassName: &storageClassName,
			VolumeMode:       &volMode,
			AccessModes: []corev1.PersistentVolumeAccessMode{
				corev1.ReadWriteOnce,
			},
		},
	}
}

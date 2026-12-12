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

package nodedaemon

import (
	"fmt"
	"testing"

	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/client/clientset/versioned/scheme"
	"github.com/rook/rook/pkg/clusterd"
	"github.com/rook/rook/pkg/operator/ceph/controller"
	cephver "github.com/rook/rook/pkg/operator/ceph/version"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func TestNodeDaemonsRemoveCephVolumeLogs(t *testing.T) {
	cephCluster := cephv1.CephCluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph"},
		Spec: cephv1.ClusterSpec{
			CephVersion:     cephv1.CephVersionSpec{Image: "quay.io/ceph/ceph:v20"},
			DataDirHostPath: "/var/lib/rook",
		},
	}
	cephVersion := &cephver.CephVersion{Major: 20, Minor: 2, Extra: 0}
	node := corev1.Node{}
	node.SetLabels(map[string]string{corev1.LabelHostname: "testnode"})

	s := scheme.Scheme
	require.NoError(t, appsv1.AddToScheme(s))
	r := &ReconcileNode{
		scheme:           s,
		client:           fake.NewClientBuilder().WithScheme(s).Build(),
		context:          &clusterd.Context{},
		opManagerContext: t.Context(),
	}

	podSpec := func(t *testing.T, appName string) corev1.PodSpec {
		t.Helper()

		deploy := appsv1.Deployment{}
		name := k8sutil.TruncateNodeName(fmt.Sprintf("%s-%%s", appName), "testnode")
		require.NoError(t, r.client.Get(t.Context(), types.NamespacedName{Namespace: "rook-ceph", Name: name}, &deploy))
		return deploy.Spec.Template.Spec
	}

	assertRemovesLogs := func(t *testing.T, podSpec corev1.PodSpec) {
		t.Helper()

		var container *corev1.Container
		for i := range podSpec.InitContainers {
			if podSpec.InitContainers[i].Name == controller.RemoveCephVolumeLogsInitContainerName {
				container = &podSpec.InitContainers[i]
			}
		}
		require.NotNil(t, container, "the pod has no %s init container", controller.RemoveCephVolumeLogsInitContainerName)

		assert.Equal(t, "quay.io/ceph/ceph:v20", container.Image)
		// the root context of the pod's chown init container, compared field by field since the
		// stored deployment turns its empty capability list into a nil one
		want := controller.RootContainerSecurityContext()
		got := container.SecurityContext
		require.NotNil(t, got)
		assert.Equal(t, want.Privileged, got.Privileged)
		assert.Equal(t, want.RunAsUser, got.RunAsUser)
		assert.Equal(t, want.RunAsGroup, got.RunAsGroup)
		require.NotNil(t, got.Capabilities)
		assert.Equal(t, want.Capabilities.Drop, got.Capabilities.Drop)
		assert.Empty(t, got.Capabilities.Add)
		require.Len(t, container.VolumeMounts, 1)
		mount := container.VolumeMounts[0]
		assert.Equal(t, "/var/log/ceph", mount.MountPath)
		hostPaths := map[string]string{}
		for _, v := range podSpec.Volumes {
			if v.HostPath != nil {
				hostPaths[v.Name] = v.HostPath.Path
			}
		}
		assert.Equal(t, "/var/lib/rook/rook-ceph/log", hostPaths[mount.Name])
	}

	t.Run("crash collector", func(t *testing.T) {
		res, err := r.createOrUpdateCephCrash(node, nil, cephCluster, cephVersion)
		require.NoError(t, err)
		require.Equal(t, controllerutil.OperationResultCreated, res)

		assertRemovesLogs(t, podSpec(t, CrashCollectorAppName))
	})

	t.Run("ceph exporter", func(t *testing.T) {
		res, err := r.createOrUpdateCephExporter(node, nil, cephCluster, cephVersion)
		require.NoError(t, err)
		require.Equal(t, controllerutil.OperationResultCreated, res)

		assertRemovesLogs(t, podSpec(t, cephExporterAppName))
	})

	t.Run("as the ceph user when daemons run as it", func(t *testing.T) {
		t.Setenv("ROOK_CEPH_DAEMONS_RUN_AS_CEPH_USER", "true")
		_, err := r.createOrUpdateCephCrash(node, nil, cephCluster, cephVersion)
		require.NoError(t, err)
		_, err = r.createOrUpdateCephExporter(node, nil, cephCluster, cephVersion)
		require.NoError(t, err)

		for _, appName := range []string{CrashCollectorAppName, cephExporterAppName} {
			var found bool
			for _, c := range podSpec(t, appName).InitContainers {
				if c.Name != controller.RemoveCephVolumeLogsInitContainerName {
					continue
				}
				found = true
				require.NotNil(t, c.SecurityContext, appName)
				require.NotNil(t, c.SecurityContext.RunAsUser, appName)
				require.NotNil(t, c.SecurityContext.RunAsGroup, appName)
				assert.Equal(t, controller.CephUserID, *c.SecurityContext.RunAsUser, appName)
				assert.Equal(t, controller.CephUserID, *c.SecurityContext.RunAsGroup, appName)
			}
			assert.True(t, found, "%s has no %s init container", appName, controller.RemoveCephVolumeLogsInitContainerName)
		}
	})
}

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

package osd

import (
	"testing"

	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	opconfig "github.com/rook/rook/pkg/operator/ceph/config"
	opcontroller "github.com/rook/rook/pkg/operator/ceph/controller"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

func TestPreparePodRemovesCephVolumeLogs(t *testing.T) {
	cluster := &Cluster{
		rookVersion: "rook/ceph:myversion",
		clusterInfo: cephclient.AdminTestClusterInfo("rook-ceph"),
		spec: cephv1.ClusterSpec{
			CephVersion:     cephv1.CephVersionSpec{Image: "quay.io/ceph/ceph:v20"},
			DataDirHostPath: "/var/lib/rook",
		},
	}
	cluster.clusterInfo.OwnerInfo = cephclient.NewMinimumOwnerInfo(t)
	provisionConfig := &provisionConfig{
		DataPathMap: opconfig.NewDatalessDaemonDataPathMap(cluster.clusterInfo.Namespace, "/var/lib/rook"),
	}

	tests := []struct {
		name     string
		osdProps osdProperties
	}{
		{name: "node", osdProps: osdProperties{crushHostname: "node1"}},
		{name: "pvc", osdProps: osdProperties{crushHostname: "set1-data-0abcd", pvc: corev1.PersistentVolumeClaimVolumeSource{ClaimName: "set1-data-0abcd"}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			podTemplate, err := cluster.provisionPodTemplateSpec(tc.osdProps, corev1.RestartPolicyOnFailure, provisionConfig)
			require.NoError(t, err)
			podSpec := podTemplate.Spec

			var container *corev1.Container
			for i := range podSpec.InitContainers {
				if podSpec.InitContainers[i].Name == opcontroller.RemoveCephVolumeLogsInitContainerName {
					container = &podSpec.InitContainers[i]
				}
			}
			require.NotNil(t, container, "the prepare pod has no %s init container", opcontroller.RemoveCephVolumeLogsInitContainerName)

			assert.Equal(t, "quay.io/ceph/ceph:v20", container.Image)
			assert.Equal(t, opcontroller.RootContainerSecurityContext(), container.SecurityContext)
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
		})
	}
}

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
package mgr

import (
	"testing"

	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	"github.com/rook/rook/pkg/operator/ceph/config"
	"github.com/rook/rook/pkg/operator/ceph/controller"
	"github.com/rook/rook/pkg/operator/ceph/test"
	optest "github.com/rook/rook/pkg/operator/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
)

func TestMgrRunsAsCephUser(t *testing.T) {
	makePodSpec := func(t *testing.T) v1.PodSpec {
		t.Helper()
		clusterInfo := &cephclient.ClusterInfo{Namespace: "ns", FSID: "myfsid", OwnerInfo: cephclient.NewMinimumOwnerInfoWithOwnerRef()}
		clusterInfo.SetName("test")
		clusterSpec := cephv1.ClusterSpec{
			CephVersion:     cephv1.CephVersionSpec{Image: "quay.io/ceph/ceph:myceph"},
			DataDirHostPath: "/var/lib/rook/",
			Network:         cephv1.NetworkSpec{Provider: "multus"},
			LogCollector:    cephv1.LogCollectorSpec{Enabled: true, Periodicity: "daily"},
			Mgr:             cephv1.MgrSpec{Count: 2},
		}
		c := New(&clusterd.Context{Clientset: optest.New(t, 1)}, clusterInfo, clusterSpec, "rook/rook:myversion")
		d, err := c.makeDeployment(&mgrConfig{
			DaemonID:     "a",
			ResourceName: "rook-ceph-mgr-a",
			DataPathMap:  config.NewStatelessDaemonDataPathMap(config.MgrType, "a", "rook-ceph", "/var/lib/rook/"),
		})
		require.NoError(t, err)
		return d.Spec.Template.Spec
	}

	t.Run("every container runs as the ceph user", func(t *testing.T) {
		t.Setenv("ROOK_CEPH_DAEMONS_RUN_AS_CEPH_USER", "true")
		spec := makePodSpec(t)
		var names []string
		for _, c := range spec.Containers {
			names = append(names, c.Name)
		}
		assert.Contains(t, names, cephclient.CommandProxyInitContainerName)
		assert.Contains(t, names, "log-collector")
		test.AssertAllContainersRunAs(t, spec, controller.CephUserID)
	})

	t.Run("off by default", func(t *testing.T) {
		test.AssertNoContainerRunsAs(t, makePodSpec(t), controller.CephUserID)
	})
}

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
package mon

import (
	"testing"

	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	"github.com/rook/rook/pkg/operator/ceph/controller"
	"github.com/rook/rook/pkg/operator/ceph/test"
	testop "github.com/rook/rook/pkg/operator/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
)

func TestMonRunsAsCephUser(t *testing.T) {
	makePodSpec := func(t *testing.T) v1.PodSpec {
		t.Helper()
		c := New(t.Context(), &clusterd.Context{Clientset: testop.New(t, 1), ConfigDir: "/var/lib/rook"}, "ns", cephv1.ClusterSpec{}, cephclient.NewMinimumOwnerInfoWithOwnerRef())
		setCommonMonProperties(c, 0, cephv1.MonSpec{Count: 3, AllowMultiplePerNode: true}, "rook/rook:myversion")
		c.spec.CephVersion = cephv1.CephVersionSpec{Image: "quay.io/ceph/ceph:myceph"}
		c.spec.DataDirHostPath = "/var/lib/rook"
		c.spec.LogCollector = cephv1.LogCollectorSpec{Enabled: true, Periodicity: "daily"}
		d, err := c.makeDeployment(testGenMonConfig("a"), false)
		require.NoError(t, err)
		return d.Spec.Template.Spec
	}

	t.Run("every container runs as the ceph user", func(t *testing.T) {
		t.Setenv("ROOK_CEPH_DAEMONS_RUN_AS_CEPH_USER", "true")
		spec := makePodSpec(t)
		test.AssertAllContainersRunAs(t, spec, controller.CephUserID)
		assert.Nil(t, spec.SecurityContext.RunAsUser)
	})

	t.Run("ROOK_CEPH_MON_RUN_AS_ROOT takes precedence", func(t *testing.T) {
		t.Setenv("ROOK_CEPH_DAEMONS_RUN_AS_CEPH_USER", "true")
		t.Setenv("ROOK_CEPH_MON_RUN_AS_ROOT", "true")
		assert.False(t, monRunsAsCephUser())
		spec := makePodSpec(t)
		test.AssertNoContainerRunsAs(t, spec, controller.CephUserID)
		require.NotNil(t, spec.SecurityContext.RunAsUser)
		assert.Equal(t, int64(0), *spec.SecurityContext.RunAsUser)

		t.Setenv("ROOK_CEPH_DAEMONS_RUN_AS_CEPH_USER", "")
		assert.Equal(t, makePodSpec(t), spec)
	})

	t.Run("off by default", func(t *testing.T) {
		assert.False(t, monRunsAsCephUser())
		test.AssertNoContainerRunsAs(t, makePodSpec(t), controller.CephUserID)
	})
}

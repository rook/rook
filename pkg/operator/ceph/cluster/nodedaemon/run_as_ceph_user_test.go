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
	"github.com/rook/rook/pkg/operator/ceph/test"
	cephver "github.com/rook/rook/pkg/operator/ceph/version"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestNodeDaemonsRunAsCephUser(t *testing.T) {
	cephCluster := cephv1.CephCluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph"},
		Spec: cephv1.ClusterSpec{
			CephVersion:     cephv1.CephVersionSpec{Image: "quay.io/ceph/ceph:v20"},
			DataDirHostPath: "/var/lib/rook",
			LogCollector:    cephv1.LogCollectorSpec{Enabled: true, Periodicity: "daily"},
		},
	}
	cephVersion := &cephver.CephVersion{Major: 20, Minor: 2, Extra: 0}
	node := corev1.Node{}
	node.SetLabels(map[string]string{corev1.LabelHostname: "testnode"})

	podSpecs := func(t *testing.T) map[string]corev1.PodSpec {
		t.Helper()
		s := scheme.Scheme
		require.NoError(t, appsv1.AddToScheme(s))
		r := &ReconcileNode{
			scheme:           s,
			client:           fake.NewClientBuilder().WithScheme(s).Build(),
			context:          &clusterd.Context{},
			opManagerContext: t.Context(),
		}
		_, err := r.createOrUpdateCephCrash(node, nil, cephCluster, cephVersion)
		require.NoError(t, err)
		_, err = r.createOrUpdateCephExporter(node, nil, cephCluster, cephVersion)
		require.NoError(t, err)

		specs := map[string]corev1.PodSpec{}
		for _, appName := range []string{CrashCollectorAppName, cephExporterAppName} {
			deploy := appsv1.Deployment{}
			name := k8sutil.TruncateNodeName(fmt.Sprintf("%s-%%s", appName), "testnode")
			require.NoError(t, r.client.Get(t.Context(), types.NamespacedName{Namespace: "rook-ceph", Name: name}, &deploy))
			specs[appName] = deploy.Spec.Template.Spec
		}
		return specs
	}

	t.Run("every container runs as the ceph user", func(t *testing.T) {
		t.Setenv("ROOK_CEPH_DAEMONS_RUN_AS_CEPH_USER", "true")
		for appName, spec := range podSpecs(t) {
			t.Run(appName, func(t *testing.T) {
				test.AssertAllContainersRunAs(t, spec, controller.CephUserID)
			})
		}
	})

	t.Run("off by default", func(t *testing.T) {
		for appName, spec := range podSpecs(t) {
			t.Run(appName, func(t *testing.T) {
				// the crash collector daemon itself always runs as the ceph user
				for i := range spec.Containers {
					if spec.Containers[i].Name == "ceph-crash" {
						spec.Containers = append(spec.Containers[:i], spec.Containers[i+1:]...)
						break
					}
				}
				test.AssertNoContainerRunsAs(t, spec, controller.CephUserID)
				assert.NotEmpty(t, spec.InitContainers)
			})
		}
	})
}

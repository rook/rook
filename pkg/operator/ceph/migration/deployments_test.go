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

package migration

import (
	"testing"

	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/rook/rook/pkg/operator/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestDeploymentsRolledOut(t *testing.T) {
	deployment := func(name, app string, byThisRook bool) *appsv1.Deployment {
		d := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, Generation: 1, Labels: map[string]string{"app": app}},
			Status:     appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1},
		}
		if byThisRook {
			k8sutil.AddRookVersionLabelToDeployment(d)
		}
		return d
	}
	tests := []struct {
		name        string
		deployments []*appsv1.Deployment
		want        bool
	}{
		{name: "no deployment"},
		{name: "only other deployments", deployments: []*appsv1.Deployment{deployment("other", "other", true)}},
		{name: "rolled out", deployments: []*appsv1.Deployment{deployment("a", "app", true), deployment("other", "other", false)}, want: true},
		{name: "one is not", deployments: []*appsv1.Deployment{deployment("a", "app", true), deployment("b", "app", false)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientset := test.New(t, 1)
			for _, d := range tt.deployments {
				_, err := clientset.AppsV1().Deployments(testNamespace).Create(t.Context(), d, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			got, err := DeploymentsRolledOut(t.Context(), clientset, testNamespace, "app=app")
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

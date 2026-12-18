/*
Copyright 2016 The Rook Authors. All rights reserved.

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

package mds

import (
	"errors"
	"slices"
	"testing"
	"time"

	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	exectest "github.com/rook/rook/pkg/util/exec/test"
	"github.com/stretchr/testify/assert"
	apps "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestScaleDownDeploymentsReportsErrors(t *testing.T) {
	mdsDeployment := func(name string) *apps.Deployment {
		return &apps.Deployment{ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "ns",
			Labels:    map[string]string{"rook_file_system": "myfs"},
		}}
	}

	clientset := fake.NewSimpleClientset(mdsDeployment("rook-ceph-mds-myfs-a"), mdsDeployment("rook-ceph-mds-myfs-b"))
	clientset.PrependReactor("delete", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})

	// The filesystem already has the desired active rank, so the scale down does not wait.
	cephCommand := func(command string, args ...string) (string, error) {
		if slices.Contains(args, "fs") && slices.Contains(args, "get") {
			return `{"mdsmap":{"fs_name":"myfs","max_mds":1,"up":{"mds_0":4107}}}`, nil
		}
		return "", nil
	}
	executor := &exectest.MockExecutor{
		MockExecuteCommandWithOutput: cephCommand,
		MockExecuteCommandWithTimeout: func(_ time.Duration, command string, args ...string) (string, error) {
			return cephCommand(command, args...)
		},
	}

	c := &Cluster{
		clusterInfo: cephclient.AdminTestClusterInfo("ns"),
		context:     &clusterd.Context{Clientset: clientset, Executor: executor},
		fs:          cephv1.CephFilesystem{ObjectMeta: metav1.ObjectMeta{Name: "myfs", Namespace: "ns"}},
	}

	err := c.scaleDownDeployments(1, 1, map[string]bool{"rook-ceph-mds-myfs-a": true}, true)
	assert.Error(t, err)
}

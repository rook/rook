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

// Package controller provides Kubernetes controller/pod/container spec items used for many Ceph daemons
package controller

import (
	"encoding/base64"
	"reflect"
	"strings"
	"testing"

	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	"github.com/rook/rook/pkg/operator/k8sutil"
	exectest "github.com/rook/rook/pkg/util/exec/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestValidatePeerToken(t *testing.T) {
	// Error: map is empty
	b := &cephv1.CephRBDMirror{}
	data := map[string][]byte{}
	err := ValidatePeerToken(b, data)
	assert.Error(t, err)

	// Error: map is missing pool and site
	data["token"] = []byte("foo")
	err = ValidatePeerToken(b, data)
	assert.Error(t, err)

	// Error: map is missing pool
	data["site"] = []byte("foo")
	err = ValidatePeerToken(b, data)
	assert.Error(t, err)

	// Success CephRBDMirror
	data["pool"] = []byte("foo")
	err = ValidatePeerToken(b, data)
	assert.NoError(t, err)

	// Success CephFilesystem
	// "pool" is not required here
	delete(data, "pool")
	err = ValidatePeerToken(&cephv1.CephFilesystemMirror{}, data)
	assert.NoError(t, err)

	// Success CephFilesystem
	err = ValidatePeerToken(&cephv1.CephFilesystemMirror{}, data)
	assert.NoError(t, err)
}

func TestGenerateStatusInfo(t *testing.T) {
	type args struct {
		object client.Object
	}
	tests := []struct {
		name string
		args args
		want map[string]string
	}{
		// TODO: Add test cases.
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := GenerateStatusInfo(tt.args.object); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("GenerateStatusInfo() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestExpandBootstrapPeerToken(t *testing.T) {
	executor := &exectest.MockExecutor{
		MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
			if reflect.DeepEqual(args[0:5], []string{"osd", "pool", "get", "pool", "all"}) {
				return `{"pool_id":13}`, nil
			}

			return "", errors.Errorf("unknown command args: %s", args[0:5])
		},
	}
	c := &clusterd.Context{
		Executor: executor,
	}

	newToken, err := expandBootstrapPeerToken(c, cephclient.AdminTestClusterInfo("mu-cluster"), []byte(`eyJmc2lkIjoiYzZiMDg3ZjItNzgyOS00ZGJiLWJjZmMtNTNkYzM0ZTBiMzVkIiwiY2xpZW50X2lkIjoicmJkLW1pcnJvci1wZWVyIiwia2V5IjoiQVFBV1lsWmZVQ1Q2RGhBQVBtVnAwbGtubDA5YVZWS3lyRVV1NEE9PSIsIm1vbl9ob3N0IjoiW3YyOjE5Mi4xNjguMTExLjEwOjMzMDAsdjE6MTkyLjE2OC4xMTEuMTA6Njc4OV0sW3YyOjE5Mi4xNjguMTExLjEyOjMzMDAsdjE6MTkyLjE2OC4xMTEuMTI6Njc4OV0sW3YyOjE5Mi4xNjguMTExLjExOjMzMDAsdjE6MTkyLjE2OC4xMTEuMTE6Njc4OV0ifQ==`))
	assert.NoError(t, err)
	newTokenDecoded, err := base64.StdEncoding.DecodeString(string(newToken))
	assert.NoError(t, err)
	assert.Contains(t, string(newTokenDecoded), "namespace")
}

func TestCreateBootstrapPeerSecretClusterKeyStrategy(t *testing.T) {
	sch := scheme.Scheme
	sch.AddKnownTypes(cephv1.SchemeGroupVersion, &cephv1.CephCluster{}, &cephv1.CephClusterList{}, &cephv1.CephBlockPool{}, &cephv1.CephBlockPoolList{})

	// "testing" is the cluster name used by AdminTestClusterInfo
	newCluster := func(strategy cephv1.RBDMirrorPeerKeyStrategy) *cephv1.CephCluster {
		c := &cephv1.CephCluster{}
		c.Name = "testing"
		c.Namespace = "myns"
		c.UID = "cluster-uid"
		c.Spec.Security.CephX.RBDMirrorPeer.KeyStrategy = strategy
		c.Status.Cephx.RBDMirrorPeer = cephv1.CephxStatus{KeyGeneration: 1, KeyCephVersion: "20.2.0-0"}
		return c
	}

	// existing is a Secret that is already in the namespace before the reconcile
	run := func(t *testing.T, strategy cephv1.RBDMirrorPeerKeyStrategy, existing func(t *testing.T, owner *cephv1.CephCluster) *v1.Secret, pools ...runtime.Object) (commands []string, secrets int, status cephv1.CephxStatus, reconcileErr error) {
		cluster := newCluster(strategy)
		executor := &exectest.MockExecutor{
			MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
				cmd := command + " " + strings.Join(args, " ")
				commands = append(commands, cmd)
				if strings.Contains(cmd, "auth del") {
					return "", nil
				}
				return "", errors.Errorf("unexpected command %s %v", command, args)
			},
		}
		clientset := k8sfake.NewSimpleClientset()
		if existing != nil {
			_, err := clientset.CoreV1().Secrets("myns").Create(t.Context(), existing(t, cluster), metav1.CreateOptions{})
			require.NoError(t, err)
		}
		c := &clusterd.Context{
			Executor:  executor,
			Clientset: clientset,
			Client:    fake.NewClientBuilder().WithScheme(sch).WithStatusSubresource(cluster).WithRuntimeObjects(append(pools, cluster)...).Build(),
		}
		_, reconcileErr = CreateBootstrapPeerSecret(c, cephclient.AdminTestClusterInfo("myns"), cluster, k8sutil.NewOwnerInfo(cluster, sch))
		list, err := clientset.CoreV1().Secrets("myns").List(t.Context(), metav1.ListOptions{})
		require.NoError(t, err)
		updated := &cephv1.CephCluster{}
		require.NoError(t, c.Client.Get(t.Context(), client.ObjectKeyFromObject(cluster), updated))
		return commands, len(list.Items), updated.Status.Cephx.RBDMirrorPeer, reconcileErr
	}

	ownedSecret := func(t *testing.T, owner *cephv1.CephCluster) *v1.Secret {
		s := GenerateBootstrapPeerSecret(owner, []byte("token"))
		require.NoError(t, k8sutil.NewOwnerInfo(owner, sch).SetControllerReference(s))
		return s
	}

	pool := func(mirrored bool) *cephv1.CephBlockPool {
		p := &cephv1.CephBlockPool{}
		p.Name = "replicapool"
		p.Namespace = "myns"
		p.Spec.Mirroring.Enabled = mirrored
		return p
	}

	t.Run("Remove deletes the key, the token secret and the status", func(t *testing.T) {
		commands, secrets, status, err := run(t, cephv1.RBDMirrorPeerKeyStrategyRemove, ownedSecret, pool(false))
		require.NoError(t, err)
		require.Len(t, commands, 1)
		assert.Contains(t, commands[0], "auth del client.rbd-mirror-peer")
		assert.Equal(t, 0, secrets)
		assert.Equal(t, cephv1.CephxStatus{}, status)
	})

	t.Run("Remove keeps the key while a pool is mirrored", func(t *testing.T) {
		commands, secrets, status, err := run(t, cephv1.RBDMirrorPeerKeyStrategyRemove, ownedSecret, pool(true))
		require.NoError(t, err)
		assert.Empty(t, commands)
		assert.Equal(t, 0, secrets)
		assert.Equal(t, uint32(1), status.KeyGeneration)
	})

	t.Run("Remove deletes the token secret whoever owns it", func(t *testing.T) {
		unowned := func(t *testing.T, owner *cephv1.CephCluster) *v1.Secret {
			return GenerateBootstrapPeerSecret(owner, []byte("token"))
		}
		_, secrets, _, err := run(t, cephv1.RBDMirrorPeerKeyStrategyRemove, unowned)
		require.NoError(t, err)
		assert.Equal(t, 0, secrets)
	})

	t.Run("Remove with no token secret is not an error", func(t *testing.T) {
		_, secrets, _, err := run(t, cephv1.RBDMirrorPeerKeyStrategyRemove, nil)
		require.NoError(t, err)
		assert.Equal(t, 0, secrets)
	})

	// the default and Manage must still reach Ceph to create the key
	for name, strategy := range map[string]cephv1.RBDMirrorPeerKeyStrategy{
		"unset":  "",
		"Manage": cephv1.RBDMirrorPeerKeyStrategyManage,
	} {
		t.Run(name+" still creates the key", func(t *testing.T) {
			commands, secrets, _, err := run(t, strategy, nil)
			assert.Error(t, err)
			require.NotEmpty(t, commands)
			assert.NotContains(t, commands[0], "auth del")
			assert.Equal(t, 0, secrets)
		})
	}
}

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
	sch.AddKnownTypes(cephv1.SchemeGroupVersion, &cephv1.CephCluster{}, &cephv1.CephClusterList{})

	// "testing" is the cluster name used by AdminTestClusterInfo
	newCluster := func(strategy cephv1.RBDMirrorPeerKeyStrategy) *cephv1.CephCluster {
		c := &cephv1.CephCluster{}
		c.Name = "testing"
		c.Namespace = "myns"
		c.UID = "cluster-uid"
		c.Spec.Security.CephX.RBDMirrorPeer.KeyStrategy = strategy
		return c
	}

	// existing is a Secret that is already in the namespace before the reconcile
	run := func(strategy cephv1.RBDMirrorPeerKeyStrategy, existing func(owner *cephv1.CephCluster) *v1.Secret) (commands []string, secrets int, reconcileErr error) {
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
			_, err := clientset.CoreV1().Secrets("myns").Create(t.Context(), existing(cluster), metav1.CreateOptions{})
			assert.NoError(t, err)
		}
		c := &clusterd.Context{
			Executor:  executor,
			Clientset: clientset,
			Client:    fake.NewClientBuilder().WithScheme(sch).WithRuntimeObjects([]runtime.Object{cluster}...).Build(),
		}
		_, reconcileErr = CreateBootstrapPeerSecret(c, cephclient.AdminTestClusterInfo("myns"), cluster, k8sutil.NewOwnerInfo(cluster, sch))
		list, err := clientset.CoreV1().Secrets("myns").List(t.Context(), metav1.ListOptions{})
		assert.NoError(t, err)
		return commands, len(list.Items), reconcileErr
	}

	ownedSecret := func(owner *cephv1.CephCluster) *v1.Secret {
		s := GenerateBootstrapPeerSecret(owner, []byte("token"))
		assert.NoError(t, k8sutil.NewOwnerInfo(owner, sch).SetControllerReference(s))
		return s
	}

	t.Run("Remove deletes the key and the token secret", func(t *testing.T) {
		commands, secrets, _ := run(cephv1.RBDMirrorPeerKeyStrategyRemove, ownedSecret)
		assert.Len(t, commands, 1)
		assert.Contains(t, commands[0], "auth del client.rbd-mirror-peer")
		assert.Equal(t, 0, secrets)
	})

	t.Run("Remove keeps a token secret that Rook does not own", func(t *testing.T) {
		unowned := func(owner *cephv1.CephCluster) *v1.Secret {
			return GenerateBootstrapPeerSecret(owner, []byte("token"))
		}
		_, secrets, _ := run(cephv1.RBDMirrorPeerKeyStrategyRemove, unowned)
		assert.Equal(t, 1, secrets)
	})

	// the default and Manage must still reach Ceph to create the key
	for name, strategy := range map[string]cephv1.RBDMirrorPeerKeyStrategy{
		"unset":  "",
		"Manage": cephv1.RBDMirrorPeerKeyStrategyManage,
	} {
		t.Run(name+" still creates the key", func(t *testing.T) {
			commands, secrets, err := run(strategy, nil)
			assert.Error(t, err)
			assert.NotEmpty(t, commands)
			assert.NotContains(t, commands[0], "auth del")
			assert.Equal(t, 0, secrets)
		})
	}
}

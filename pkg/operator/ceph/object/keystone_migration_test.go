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

package object

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	rookfake "github.com/rook/rook/pkg/client/clientset/versioned/fake"
	"github.com/rook/rook/pkg/clusterd"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/rook/rook/pkg/operator/test"
	exectest "github.com/rook/rook/pkg/util/exec/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
)

func TestKeystonePasswordMigration(t *testing.T) {
	const password = "s3cr3t-keystone-password"
	const ownSection = "client.rgw.default.a"
	secretRef := v1.SecretKeySelector{LocalObjectReference: v1.LocalObjectReference{Name: "my-secret"}, Key: "key"}
	deployment := func(generation, observedGeneration int64, replicas, updatedReplicas int32, byOtherRook bool) *appsv1.Deployment {
		d := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name: "rook-ceph-rgw-default-a", Namespace: "mycluster", Generation: generation,
				Labels: map[string]string{"rook_object_store": "default"},
			},
			Spec: appsv1.DeploymentSpec{Replicas: new(int32(2))},
			Status: appsv1.DeploymentStatus{
				ObservedGeneration: observedGeneration,
				Replicas:           replicas,
				UpdatedReplicas:    updatedReplicas,
			},
		}
		k8sutil.AddRookVersionLabelToDeployment(d)
		if byOtherRook {
			d.Labels[k8sutil.RookVersionLabelKey] = "v0.0.1"
		}
		return d
	}
	type storedPassword struct{ section, mask, value string }
	dumpOf := func(entries ...storedPassword) string {
		out := `[{"section":"client.rgw.default.a","name":"rgw_zone","value":"default","level":"advanced","can_update_at_runtime":true,"mask":""}`
		for _, e := range entries {
			var location string
			if host, ok := strings.CutPrefix(e.mask, "host:"); ok {
				location = fmt.Sprintf(`,"location_type":"host","location_value":%q`, host)
			}
			out += fmt.Sprintf(`,{"section":%q,"name":"rgw_keystone_admin_password","value":%q,"level":"advanced","can_update_at_runtime":true,"mask":%q%s}`,
				e.section, e.value, e.mask, location)
		}
		return out + "]"
	}
	rooksCopy := dumpOf(storedPassword{ownSection, "", password})
	withPath := func(dump, section, mask, value string) string {
		return strings.TrimSuffix(dump, "]") + fmt.Sprintf(`,{"section":%q,"name":"rgw_keystone_admin_password_path","value":%q,"level":"advanced","can_update_at_runtime":true,"mask":%q}]`,
			section, value, mask)
	}
	pathInRgwConfig := cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw_keystone_admin_password_path": "/etc/pw"}}

	tests := []struct {
		name               string
		keystone           *cephv1.KeystoneSpec
		gateway            cephv1.GatewaySpec
		clusterSpec        cephv1.ClusterSpec
		secretValue        *string
		monConfig          string
		getErr             error
		statusErr          error
		deployment         *appsv1.Deployment
		noDeployment       bool
		rmErr              error
		noCommand          bool
		storeNotReconciled bool
		wantPending        bool
		wantRemoved        bool
		wantErr            string
	}{
		{name: "store without keystone", monConfig: rooksCopy, noCommand: true},
		{
			name: "external gateways", keystone: testKeystoneSpec(),
			gateway:   cephv1.GatewaySpec{ExternalRgwEndpoints: []cephv1.EndpointAddress{{IP: "192.0.2.1"}}},
			monConfig: rooksCopy, noCommand: true,
		},
		{
			name: "password set through rgwConfig", keystone: testKeystoneSpec(),
			gateway:   cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw_keystone_admin_password": "user-set"}},
			monConfig: dumpOf(storedPassword{ownSection, "", "user-set"}), noCommand: true,
		},
		{
			name: "password set through rgwConfig with spaces", keystone: testKeystoneSpec(),
			gateway:   cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw keystone admin password": "user-set"}},
			monConfig: dumpOf(storedPassword{ownSection, "", "user-set"}), noCommand: true,
		},
		{
			name: "password set through rgwConfigFromSecret", keystone: testKeystoneSpec(),
			gateway:   cephv1.GatewaySpec{RgwConfigFromSecret: map[string]v1.SecretKeySelector{"rgw_keystone_admin_password": secretRef}},
			monConfig: dumpOf(storedPassword{ownSection, "", "user-set"}), noCommand: true,
		},
		{
			name: "password set through cephConfig for this gateway", keystone: testKeystoneSpec(),
			clusterSpec: cephv1.ClusterSpec{CephConfig: map[string]map[string]string{"client.rgw.default.a": {"rgw_keystone_admin_password": "user-set"}}},
			monConfig:   dumpOf(storedPassword{ownSection, "", "user-set"}), noCommand: true,
		},
		{
			name: "password set through cephConfigFromSecret for this gateway", keystone: testKeystoneSpec(),
			clusterSpec: cephv1.ClusterSpec{CephConfigFromSecret: map[string]map[string]v1.SecretKeySelector{"client.rgw.default.a": {"rgw keystone admin password": secretRef}}},
			monConfig:   dumpOf(storedPassword{ownSection, "", "user-set"}), noCommand: true,
		},
		{
			name: "empty password path set through rgwCommandFlags", keystone: testKeystoneSpec(),
			gateway:   cephv1.GatewaySpec{RgwCommandFlags: map[string]string{"rgw_keystone_admin_password_path": ""}},
			monConfig: rooksCopy, noCommand: true,
		},
		{
			name: "empty password path set through rgwConfig", keystone: testKeystoneSpec(),
			gateway:   cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw_keystone_admin_password_path": " "}},
			monConfig: rooksCopy, noCommand: true,
		},
		{
			name: "empty password path set through rgwConfigFromSecret", keystone: testKeystoneSpec(),
			gateway:     cephv1.GatewaySpec{RgwConfigFromSecret: map[string]v1.SecretKeySelector{"rgw_keystone_admin_password_path": secretRef}},
			secretValue: new(""), monConfig: rooksCopy, noCommand: true,
		},
		{
			name: "the secret of rgwConfigFromSecret cannot be read", keystone: testKeystoneSpec(),
			gateway:   cephv1.GatewaySpec{RgwConfigFromSecret: map[string]v1.SecretKeySelector{"rgw_keystone_admin_password_path": secretRef}},
			monConfig: rooksCopy, noCommand: true,
			wantErr: `failed to get secret "my-secret" of rgwConfigFromSecret "rgw_keystone_admin_password_path"`,
		},
		{
			name: "password set through cephConfig global", keystone: testKeystoneSpec(),
			clusterSpec: cephv1.ClusterSpec{CephConfig: map[string]map[string]string{"global": {"rgw_keystone_admin_password": "user-set"}}},
			monConfig:   rooksCopy, wantRemoved: true,
		},
		{
			name: "password set through cephConfig for this gateway on one host", keystone: testKeystoneSpec(),
			clusterSpec: cephv1.ClusterSpec{CephConfig: map[string]map[string]string{"client.rgw.default.a/host:node-1": {"rgw_keystone_admin_password": "user-set"}}},
			monConfig:   rooksCopy, wantRemoved: true,
		},
		{
			name: "password set through rgwCommandFlags", keystone: testKeystoneSpec(),
			gateway:   cephv1.GatewaySpec{RgwCommandFlags: map[string]string{"rgw_keystone_admin_password": "user-set"}},
			monConfig: rooksCopy, wantRemoved: true,
		},
		{
			name: "password path set through rgwCommandFlags", keystone: testKeystoneSpec(),
			gateway:   cephv1.GatewaySpec{RgwCommandFlags: map[string]string{"rgw_keystone_admin_password_path": "/etc/pw"}},
			monConfig: rooksCopy, wantRemoved: true,
		},
		{
			name: "password path set through rgwConfig", keystone: testKeystoneSpec(), gateway: pathInRgwConfig,
			monConfig: withPath(rooksCopy, ownSection, "", "/etc/pw"), wantRemoved: true,
		},
		{
			name: "password path set through rgwConfigFromSecret", keystone: testKeystoneSpec(),
			gateway:     cephv1.GatewaySpec{RgwConfigFromSecret: map[string]v1.SecretKeySelector{"rgw keystone admin password path": secretRef}},
			secretValue: new("/etc/pw"), monConfig: withPath(rooksCopy, ownSection, "", "/etc/pw"), wantRemoved: true,
		},
		{
			name: "password path set through rgwConfig but not stored", keystone: testKeystoneSpec(), gateway: pathInRgwConfig,
			monConfig: rooksCopy, wantPending: true,
		},
		{
			name: "password path set through rgwConfigFromSecret but not stored", keystone: testKeystoneSpec(),
			gateway:     cephv1.GatewaySpec{RgwConfigFromSecret: map[string]v1.SecretKeySelector{"rgw keystone admin password path": secretRef}},
			secretValue: new("/etc/pw"), monConfig: rooksCopy, wantPending: true,
		},
		{
			name: "password path set through rgwConfig but stored only for one host", keystone: testKeystoneSpec(), gateway: pathInRgwConfig,
			monConfig: withPath(rooksCopy, ownSection, "host:node-1", "/etc/pw"), wantPending: true,
		},
		{
			name: "password path set through rgwConfig but stored for the whole store", keystone: testKeystoneSpec(), gateway: pathInRgwConfig,
			monConfig: withPath(rooksCopy, "client.rgw.default", "", "/etc/pw"), wantPending: true,
		},
		{
			name: "password path set through rgwConfig while pods with the previous template remain", keystone: testKeystoneSpec(), gateway: pathInRgwConfig,
			monConfig: withPath(rooksCopy, ownSection, "", "/etc/pw"), deployment: deployment(2, 2, 2, 1, false), wantPending: true,
		},
		{
			name: "password path set through rgwConfig and rgwCommandFlags", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{
				RgwConfig:       map[string]string{"rgw_keystone_admin_password_path": "/etc/pw"},
				RgwCommandFlags: map[string]string{"rgw_keystone_admin_password_path": "/etc/pw"},
			},
			monConfig: rooksCopy, wantRemoved: true,
		},
		{name: "nothing to remove", keystone: testKeystoneSpec(), monConfig: dumpOf()},
		{
			name: "the password comes from global", keystone: testKeystoneSpec(),
			monConfig: dumpOf(storedPassword{"global", "", "user-set"}),
		},
		{
			name: "the password comes from the store's section", keystone: testKeystoneSpec(),
			monConfig: dumpOf(storedPassword{"client.rgw.default", "", "user-set"}),
		},
		{
			name: "the password in the gateway's section is masked", keystone: testKeystoneSpec(),
			monConfig: dumpOf(storedPassword{ownSection, "host:node-1", "user-set"}),
		},
		{
			name: "the password in the gateway's section is empty", keystone: testKeystoneSpec(),
			monConfig: dumpOf(storedPassword{ownSection, "", " "}),
		},
		{
			name: "the password is in another gateway's section", keystone: testKeystoneSpec(),
			monConfig: dumpOf(storedPassword{"client.rgw.other.a", "", password}),
		},
		{
			name: "the password is in global and in the gateway's section", keystone: testKeystoneSpec(),
			monConfig: dumpOf(storedPassword{"global", "", "user-set"}, storedPassword{ownSection, "", password}), wantRemoved: true,
		},
		{name: "Rook's copy", keystone: testKeystoneSpec(), monConfig: rooksCopy, wantRemoved: true},
		{name: "no deployment yet", keystone: testKeystoneSpec(), monConfig: rooksCopy, noDeployment: true, wantPending: true},
		{name: "deployment written by another Rook version", keystone: testKeystoneSpec(), monConfig: rooksCopy, deployment: deployment(2, 2, 2, 2, true), wantPending: true},
		{name: "pods with the previous template remain", keystone: testKeystoneSpec(), monConfig: rooksCopy, deployment: deployment(2, 2, 2, 1, false), wantPending: true},
		{name: "the deployment controller has not seen the update", keystone: testKeystoneSpec(), monConfig: rooksCopy, deployment: deployment(3, 2, 2, 2, false), wantPending: true},
		{name: "a replaced pod is not yet created", keystone: testKeystoneSpec(), monConfig: rooksCopy, deployment: deployment(2, 2, 1, 1, false), wantPending: true},
		{name: "nothing to remove still waits for the rollout, without a ceph command", keystone: testKeystoneSpec(), monConfig: dumpOf(), deployment: deployment(2, 2, 2, 1, true), wantPending: true, noCommand: true},
		{name: "the object store's reconcile has not applied its current spec", keystone: testKeystoneSpec(), monConfig: rooksCopy, storeNotReconciled: true, wantPending: true, noCommand: true},
		{name: "the ceph cluster is not reachable yet", keystone: testKeystoneSpec(), monConfig: rooksCopy, statusErr: errors.New("exit status 1"), wantPending: true},
		{
			name: "reading the mon store fails", keystone: testKeystoneSpec(), monConfig: rooksCopy, getErr: errors.New("mon unavailable"),
			wantErr: `failed to check for "rgw_keystone_admin_password" in the mon configuration database: failed to dump the mon configuration database`,
		},
		{
			name: "the dump cannot be parsed", keystone: testKeystoneSpec(), monConfig: `[{"section":"client.rgw.default.a","name":"rgw_keystone_admin_password","value":"` + password,
			wantErr: `failed to parse the dump of the mon configuration database`,
		},
		{
			name: "removing the password fails", keystone: testKeystoneSpec(), monConfig: rooksCopy, rmErr: errors.New("mon unavailable"),
			wantRemoved: true,
			wantErr:     `failed to remove "rgw_keystone_admin_password" for "client.rgw.default.a" from the mon configuration database`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := simpleStore()
			store.Spec.Auth.Keystone = tt.keystone
			store.Spec.Gateway = tt.gateway
			store.Generation = 2
			store.Status = &cephv1.ObjectStoreStatus{ObservedGeneration: 2}
			if tt.storeNotReconciled {
				store.Status.ObservedGeneration = 1
			}
			cluster := &cephv1.CephCluster{ObjectMeta: metav1.ObjectMeta{Name: "my-cluster", Namespace: store.Namespace}, Spec: tt.clusterSpec}
			clientset := test.New(t, 1)
			monSecret := &v1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph-mon", Namespace: store.Namespace},
				Data:       map[string][]byte{"fsid": []byte("fsid"), "mon-secret": []byte("monsecret"), "admin-secret": []byte("adminsecret")},
			}
			_, err := clientset.CoreV1().Secrets(store.Namespace).Create(t.Context(), monSecret, metav1.CreateOptions{})
			require.NoError(t, err)
			if tt.secretValue != nil {
				s := &v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secretRef.Name, Namespace: store.Namespace}, Data: map[string][]byte{secretRef.Key: []byte(*tt.secretValue)}}
				_, err := clientset.CoreV1().Secrets(store.Namespace).Create(t.Context(), s, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			if !tt.noDeployment {
				d := tt.deployment
				if d == nil {
					d = deployment(2, 2, 2, 2, false)
				}
				_, err := clientset.AppsV1().Deployments(store.Namespace).Create(t.Context(), d, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			var allArgs []string
			removed := false
			dumps := 0
			executor := &exectest.MockExecutor{
				MockExecuteCommandWithTimeout: func(_ time.Duration, _ string, args ...string) (string, error) {
					allArgs = append(allArgs, args...)
					switch {
					case args[0] == "status":
						return "{}", tt.statusErr
					case args[0] == "config" && args[1] == "dump":
						dumps++
						return tt.monConfig, tt.getErr
					case args[0] == "config" && args[1] == "rm" && args[3] == "rgw_keystone_admin_password":
						assert.Equal(t, ownSection, args[2])
						removed = true
						return "", tt.rmErr
					}
					return "", errors.Errorf("unexpected command %q", args)
				},
			}
			c := &clusterd.Context{Clientset: clientset, RookClientset: rookfake.NewSimpleClientset(store), Executor: executor}

			done, err := KeystonePasswordMigration.Run(t.Context(), c, cluster)
			if tt.wantErr != "" {
				require.Error(t, err)
				require.False(t, strings.Contains(err.Error(), password), "the password must not appear in an error")
				assert.ErrorContains(t, err, tt.wantErr)
				assert.False(t, done)
			} else {
				require.NoError(t, err)
				assert.Equal(t, !tt.wantPending, done)
			}
			assert.Equal(t, tt.wantRemoved, removed)
			if tt.noCommand {
				assert.Empty(t, allArgs, "no ceph command runs")
			}
			assert.LessOrEqual(t, dumps, 1, "the mon config store is dumped at most once")
			for _, arg := range allArgs {
				assert.False(t, strings.Contains(arg, password), "the password must not appear on a command line")
			}
		})
	}

	t.Run("the object stores cannot be listed", func(t *testing.T) {
		rookClientset := rookfake.NewSimpleClientset()
		rookClientset.PrependReactor("list", "cephobjectstores", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("api unavailable")
		})
		c := &clusterd.Context{Clientset: test.New(t, 1), RookClientset: rookClientset}
		cluster := &cephv1.CephCluster{ObjectMeta: metav1.ObjectMeta{Name: "my-cluster", Namespace: "mycluster"}}
		done, err := KeystonePasswordMigration.Run(t.Context(), c, cluster)
		assert.ErrorContains(t, err, "failed to list object stores")
		assert.False(t, done)
	})
}

func TestKeystonePasswordMigrationOfSeveralStores(t *testing.T) {
	const namespace = "mycluster"
	const password = "s3cr3t-keystone-password"
	store := func(name string) *cephv1.CephObjectStore {
		s := simpleStore()
		s.Name = name
		s.Spec.Auth.Keystone = testKeystoneSpec()
		s.Generation = 1
		s.Status = &cephv1.ObjectStoreStatus{ObservedGeneration: 1}
		return s
	}
	deployment := func(store string, rolledOut bool) *appsv1.Deployment {
		updated := int32(1)
		if !rolledOut {
			updated = 0
		}
		d := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name: "rook-ceph-rgw-" + store + "-a", Namespace: namespace, Generation: 1,
				Labels: map[string]string{"rook_object_store": store},
			},
			Spec:   appsv1.DeploymentSpec{Replicas: new(int32(1))},
			Status: appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: updated},
		}
		k8sutil.AddRookVersionLabelToDeployment(d)
		return d
	}
	dumpOf := func(sections ...string) string {
		entries := []string{}
		for _, section := range sections {
			entries = append(entries, fmt.Sprintf(`{"section":%q,"name":"rgw_keystone_admin_password","value":%q,"level":"advanced","can_update_at_runtime":true,"mask":""}`, section, password))
		}
		return "[" + strings.Join(entries, ",") + "]"
	}
	type commands struct {
		status, dumps int
		removed       []string
	}
	run := func(t *testing.T, stores []*cephv1.CephObjectStore, deployments []*appsv1.Deployment, stored []string, failRemove string, statusErr error) (bool, commands, error) {
		t.Helper()
		clientset := test.New(t, 1)
		monSecret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph-mon", Namespace: namespace},
			Data:       map[string][]byte{"fsid": []byte("fsid"), "mon-secret": []byte("monsecret"), "admin-secret": []byte("adminsecret")},
		}
		_, err := clientset.CoreV1().Secrets(namespace).Create(t.Context(), monSecret, metav1.CreateOptions{})
		require.NoError(t, err)
		for _, d := range deployments {
			_, err := clientset.AppsV1().Deployments(namespace).Create(t.Context(), d, metav1.CreateOptions{})
			require.NoError(t, err)
		}
		objects := []runtime.Object{}
		for _, s := range stores {
			objects = append(objects, s)
		}
		var cmds commands
		executor := &exectest.MockExecutor{
			MockExecuteCommandWithTimeout: func(_ time.Duration, _ string, args ...string) (string, error) {
				for _, arg := range args {
					assert.False(t, strings.Contains(arg, password), "the password must not appear on a command line")
				}
				switch {
				case args[0] == "status":
					cmds.status++
					return "{}", statusErr
				case args[0] == "config" && args[1] == "dump":
					cmds.dumps++
					return dumpOf(stored...), nil
				case args[0] == "config" && args[1] == "rm" && args[3] == "rgw_keystone_admin_password":
					if args[2] == failRemove {
						return "", errors.New("mon unavailable")
					}
					cmds.removed = append(cmds.removed, args[2])
					return "", nil
				}
				return "", errors.Errorf("unexpected command %q", args)
			},
		}
		c := &clusterd.Context{Clientset: clientset, RookClientset: rookfake.NewSimpleClientset(objects...), Executor: executor}
		cluster := &cephv1.CephCluster{ObjectMeta: metav1.ObjectMeta{Name: "my-cluster", Namespace: namespace}}
		done, err := KeystonePasswordMigration.Run(t.Context(), c, cluster)
		if err != nil {
			assert.False(t, strings.Contains(err.Error(), password), "the password must not appear in an error")
		}
		return done, cmds, err
	}
	stores := []*cephv1.CephObjectStore{store("a"), store("b"), store("c")}
	allStored := []string{"client.rgw.a.a", "client.rgw.b.a", "client.rgw.c.a"}

	t.Run("every store is migrated", func(t *testing.T) {
		done, cmds, err := run(t, stores, []*appsv1.Deployment{deployment("a", true), deployment("b", true), deployment("c", true)}, allStored, "", nil)
		require.NoError(t, err)
		assert.True(t, done)
		assert.ElementsMatch(t, allStored, cmds.removed)
		assert.Equal(t, 1, cmds.status, "the cluster is reached once")
		assert.Equal(t, 3, cmds.dumps, "the mon config store is dumped once per store")
	})

	t.Run("a store that is not ready or fails does not block the others", func(t *testing.T) {
		done, cmds, err := run(t, stores, []*appsv1.Deployment{deployment("a", true), deployment("b", false), deployment("c", true)}, allStored, "client.rgw.c.a", nil)
		assert.False(t, done)
		assert.ErrorContains(t, err, `object store "c"`)
		assert.ErrorContains(t, err, `failed to remove "rgw_keystone_admin_password" for "client.rgw.c.a"`)
		assert.NotContains(t, err.Error(), `object store "a"`)
		assert.NotContains(t, err.Error(), `object store "b"`)
		assert.Equal(t, []string{"client.rgw.a.a"}, cmds.removed)
		assert.Equal(t, 2, cmds.dumps, "the store that is not rolled out costs no ceph command")
	})

	t.Run("the errors of several stores are all returned", func(t *testing.T) {
		withSecret := func(s *cephv1.CephObjectStore) *cephv1.CephObjectStore {
			s.Spec.Gateway.RgwConfigFromSecret = map[string]v1.SecretKeySelector{
				"rgw_keystone_admin_password_path": {LocalObjectReference: v1.LocalObjectReference{Name: "missing"}, Key: "key"},
			}
			return s
		}
		done, cmds, err := run(t, []*cephv1.CephObjectStore{withSecret(store("a")), store("b"), withSecret(store("c"))},
			[]*appsv1.Deployment{deployment("b", true)}, allStored, "", nil)
		assert.False(t, done)
		assert.ErrorContains(t, err, `object store "a"`)
		assert.ErrorContains(t, err, `object store "c"`)
		assert.Equal(t, []string{"client.rgw.b.a"}, cmds.removed)
	})

	t.Run("an unreachable cluster is checked once", func(t *testing.T) {
		done, cmds, err := run(t, stores, []*appsv1.Deployment{deployment("a", true), deployment("b", true), deployment("c", true)}, allStored, "", errors.New("exit status 1"))
		require.NoError(t, err)
		assert.False(t, done)
		assert.Equal(t, 1, cmds.status)
		assert.Zero(t, cmds.dumps)
		assert.Empty(t, cmds.removed)
	})

	t.Run("a cluster without object stores is done", func(t *testing.T) {
		done, cmds, err := run(t, nil, nil, nil, "", nil)
		require.NoError(t, err)
		assert.True(t, done)
		assert.Zero(t, cmds.status)
	})
}

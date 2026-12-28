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

package object

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coreos/pkg/capnslog"
	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/client/clientset/versioned/scheme"
	"github.com/rook/rook/pkg/clusterd"
	"github.com/rook/rook/pkg/daemon/ceph/client"
	clienttest "github.com/rook/rook/pkg/daemon/ceph/client/test"
	"github.com/rook/rook/pkg/operator/ceph/config"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/rook/rook/pkg/operator/test"
	exectest "github.com/rook/rook/pkg/util/exec/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fclient "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TestStartRGW(t *testing.T) {
	ctx := t.Context()
	clientset := test.New(t, 3)

	// Store the configuration options applied to gateways through the MockExecutor
	appliedRgwConfigurations := make(map[string]string)

	executor := &exectest.MockExecutor{
		MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
			if args[0] == "auth" && args[1] == "get-or-create-key" {
				return `{"key":"mysecurekey"}`, nil
			}
			return `{"id":"test-id"}`, nil
		},
		MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, args ...string) (string, error) {
			// Answer to `ceph config set ...`
			if args[0] == "config" && args[1] == "set" {
				config_option := args[3]
				value := args[4]
				appliedRgwConfigurations[config_option] = value
			}
			return "", nil
		},
	}

	configDir := t.TempDir()
	info := clienttest.CreateTestClusterInfo(1)
	context := &clusterd.Context{Clientset: clientset, Executor: executor, ConfigDir: configDir}
	store := simpleStore()

	version := "v1.1.0"
	data := config.NewStatelessDaemonDataPathMap(config.RgwType, "my-fs", "rook-ceph", "/var/lib/rook/")

	s := scheme.Scheme
	object := []runtime.Object{&cephv1.CephObjectStore{}}
	cl := fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(object...).Build()
	r := &ReconcileCephObjectStore{client: cl, scheme: s}

	// start a basic cluster
	ownerInfo := client.NewMinimumOwnerInfoWithOwnerRef()
	c := &clusterConfig{context, info, store, version, &cephv1.ClusterSpec{}, ownerInfo, data, r.client, false}

	t.Run("Deployment is created", func(t *testing.T) {
		store.Spec.Gateway.Instances = 1
		_, err := c.startRGWPods(store.Name, store.Name, store.Name, nil)
		assert.Nil(t, err)

		validateStart(ctx, t, c, clientset)
	})
}

func validateStart(ctx context.Context, t *testing.T, c *clusterConfig, clientset *fclient.Clientset) {
	rgwName := instanceName(c.store.Name) + "-a"
	r, err := clientset.AppsV1().Deployments(c.store.Namespace).Get(ctx, rgwName, metav1.GetOptions{})
	assert.Nil(t, err)
	assert.Equal(t, rgwName, r.Name)
}

func TestCreateObjectStore(t *testing.T) {
	commandWithOutputFunc := func(command string, args ...string) (string, error) {
		logger.Infof("Command: %s %v", command, args)
		if command == "ceph" {
			if args[1] == "erasure-code-profile" {
				return `{"k":"2","m":"1","plugin":"jerasure","technique":"reed_sol_van"}`, nil
			}
			if args[0] == "auth" && args[1] == "get-or-create-key" {
				return `{"key":"mykey"}`, nil
			}
		} else {
			return `{"realms": []}`, nil
		}
		return "", nil
	}

	timeoutCommand := func(timeout time.Duration, command string, args ...string) (string, error) {
		logger.Infof("Command: %s %v", command, args)
		for _, arg := range args {
			assert.False(t, strings.Contains(arg, "swift"))
			assert.False(t, strings.Contains(arg, "keystone"))
		}
		return "", nil
	}

	executor := &exectest.MockExecutor{
		MockExecuteCommandWithCombinedOutput: commandWithOutputFunc,
		MockExecuteCommandWithOutput:         commandWithOutputFunc,
		MockExecuteCommandWithTimeout:        timeoutCommand,
	}

	store := simpleStore()
	clientset := test.New(t, 3)
	context := &clusterd.Context{Executor: executor, Clientset: clientset}
	info := clienttest.CreateTestClusterInfo(1)
	data := config.NewStatelessDaemonDataPathMap(config.RgwType, "my-fs", "rook-ceph", "/var/lib/rook/")

	// create the pools
	s := scheme.Scheme
	object := []runtime.Object{&cephv1.CephObjectStore{}}
	cl := fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(object...).Build()
	r := &ReconcileCephObjectStore{client: cl, scheme: s}
	ownerInfo := client.NewMinimumOwnerInfoWithOwnerRef()
	c := &clusterConfig{context, info, store, "1.2.3.4", &cephv1.ClusterSpec{}, ownerInfo, data, r.client, false}
	_, err := c.createOrUpdateStore(store.Name, store.Name, store.Name, nil)
	assert.Nil(t, err)
}

func simpleStore() *cephv1.CephObjectStore {
	return &cephv1.CephObjectStore{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "mycluster"},
		Spec: cephv1.ObjectStoreSpec{
			MetadataPool: cephv1.PoolSpec{Replicated: cephv1.ReplicatedSpec{Size: 1, RequireSafeReplicaSize: false}},
			DataPool:     cephv1.PoolSpec{ErasureCoded: cephv1.ErasureCodedSpec{CodingChunks: 1, DataChunks: 2}},
			Gateway:      cephv1.GatewaySpec{Port: 123},
		},
	}
}

func TestCreateObjectStoreWithKeystoneAndS3(t *testing.T) {
	commandWithOutputFunc := func(command string, args ...string) (string, error) {
		logger.Infof("Command: %s %v", command, args)
		if command == "ceph" {
			if args[1] == "erasure-code-profile" {
				return `{"k":"2","m":"1","plugin":"jerasure","technique":"reed_sol_van"}`, nil
			}
			if args[0] == "auth" && args[1] == "get-or-create-key" {
				return `{"key":"mykey"}`, nil
			}
		} else {
			return `{"realms": []}`, nil
		}
		return "", nil
	}
	executor := &exectest.MockExecutor{
		MockExecuteCommandWithCombinedOutput: commandWithOutputFunc,
		MockExecuteCommandWithOutput:         commandWithOutputFunc,
		MockExecuteCommandWithTimeout: func(_ time.Duration, command string, args ...string) (string, error) {
			// Ceph prints the configuration as a JSON array, if only as [].
			if args[0] == "config" && args[1] == "dump" {
				return "[]", nil
			}
			return "", nil
		},
	}

	store := simpleStoreWithKeystoneAndS3()
	clientset := test.New(t, 3)
	context := &clusterd.Context{Executor: executor, Clientset: clientset}
	info := clienttest.CreateTestClusterInfo(1)
	data := config.NewStatelessDaemonDataPathMap(config.RgwType, "my-fs", "rook-ceph", "/var/lib/rook/")

	// create the pools
	s := scheme.Scheme
	object := []runtime.Object{&cephv1.CephObjectStore{}}
	cl := fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(object...).Build()
	r := &ReconcileCephObjectStore{client: cl, scheme: s}
	ownerInfo := client.NewMinimumOwnerInfoWithOwnerRef()
	c := &clusterConfig{context, info, store, "1.2.3.4", &cephv1.ClusterSpec{}, ownerInfo, data, r.client, false}
	keystoneSecret := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: store.Spec.Auth.Keystone.ServiceUserSecretName, Namespace: store.Namespace},
		Data:       keystoneSecretData("s3cr3t"),
	}
	_, err := c.createOrUpdateStore(store.Name, store.Name, store.Name, keystoneSecret)
	assert.Nil(t, err)
}

func TestStartRGWKeystonePassword(t *testing.T) {
	const password = "s3cr3t-keystone-password"
	const rooksFlag = "--rgw-keystone-admin-password-path=/etc/ceph/keystone/password"
	const emptyPathFlag = "--rgw-keystone-admin-password-path="
	// #nosec G101 -- this is a Kubernetes Secret name (test fixture), not a credential value
	const ownedSecretName = "rook-ceph-rgw-default-keystone-password"
	rolledOut := appsv1.DeploymentStatus{Replicas: 2, UpdatedReplicas: 2, ReadyReplicas: 2}
	rollingOut := appsv1.DeploymentStatus{Replicas: 2, UpdatedReplicas: 1, ReadyReplicas: 2}
	// existingDeployment is the store's deployment before the reconcile; rgwArgs are the arguments
	// of its rgw container.
	type existingDeployment struct {
		rgwArgs []string
		status  appsv1.DeploymentStatus
	}
	// earlierRook is a deployment of an earlier Rook, which neither mounted the password file nor
	// passed its path.
	earlierRook := &existingDeployment{status: rolledOut}
	droppedEmptyPathFlag := &existingDeployment{rgwArgs: []string{rooksFlag, emptyPathFlag}, status: rolledOut}
	emptyPathSecret := map[string]v1.SecretKeySelector{
		"rgw_keystone_admin_password_path": {LocalObjectReference: v1.LocalObjectReference{Name: "path-secret"}, Key: "empty"},
	}

	tests := []struct {
		name         string
		keystone     *cephv1.KeystoneSpec
		gateway      cephv1.GatewaySpec
		userPassword string
		// monPassword and monPath are what the gateway's own section of the mon config store
		// holds for rgw_keystone_admin_password and rgw_keystone_admin_password_path.
		monPassword string
		monPath     string
		// existing is nil when the store has no deployment yet.
		existing        *existingDeployment
		rotateCephxKeys bool
		// assimilateErr fails the writing of the gateway's options to the mon config store, and
		// rejectedOption is an option that assimilate-conf leaves out, every time.
		assimilateErr  error
		rejectedOption string
		// updateErr fails the update of the existing deployment, and statusAfterUpdate is the
		// deployment's status once the update returns, if it changes.
		updateErr         error
		statusAfterUpdate *appsv1.DeploymentStatus
		// wantPassword is whether Rook stores OS_PASSWORD, and wantPathFlags are the password path
		// flags of the rgw container Rook writes, in order.
		wantPassword  bool
		wantPathFlags []string
		wantRemoval   bool
		wantResult    reconcile.Result
		wantErr       string
	}{
		{name: "fresh install", keystone: testKeystoneSpec(), userPassword: password, wantPathFlags: []string{rooksFlag}},
		{
			// Rook removes the password once the gateways it creates are all running.
			name: "fresh install over a stored password", keystone: testKeystoneSpec(), userPassword: password, monPassword: password,
			wantPathFlags: []string{rooksFlag}, wantResult: waitForRequeueIfObjectStoreNotReady,
		},
		{
			// The pods of the earlier template lack the flag and read the stored password.
			name: "upgrade while pods of the earlier template remain", keystone: testKeystoneSpec(), userPassword: password,
			monPassword: password, existing: earlierRook, statusAfterUpdate: &rollingOut,
			wantPathFlags: []string{rooksFlag}, wantResult: waitForRequeueIfObjectStoreNotReady,
		},
		{
			name: "upgrade once every pod runs the template with the flag", keystone: testKeystoneSpec(), userPassword: password,
			monPassword: password, existing: earlierRook, statusAfterUpdate: &rolledOut,
			wantPathFlags: []string{rooksFlag}, wantRemoval: true,
		},
		// A failure to store the options is ignored and does not touch the flag, so the removal
		// does not wait for it.
		{
			name: "the options cannot be stored", keystone: testKeystoneSpec(), userPassword: password,
			monPassword: password, existing: earlierRook, statusAfterUpdate: &rolledOut,
			assimilateErr: errors.New("mon unavailable"), wantPathFlags: []string{rooksFlag}, wantRemoval: true,
		},
		{
			name: "the mon config store rejects an option", keystone: testKeystoneSpec(), userPassword: password,
			monPassword: password, existing: earlierRook, statusAfterUpdate: &rolledOut,
			rejectedOption: "rgw_keystone_api_version", wantPathFlags: []string{rooksFlag}, wantRemoval: true,
		},
		{
			name: "the mon config store rejects an option while pods of the earlier template remain", keystone: testKeystoneSpec(), userPassword: password,
			monPassword: password, existing: earlierRook, statusAfterUpdate: &rollingOut,
			rejectedOption: "rgw_keystone_api_version", wantPathFlags: []string{rooksFlag}, wantResult: waitForRequeueIfObjectStoreNotReady,
		},
		{
			name: "a password the store sets itself", keystone: testKeystoneSpec(), userPassword: password,
			gateway:     cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw_keystone_admin_password": "user-set"}},
			monPassword: "user-set", existing: earlierRook, statusAfterUpdate: &rolledOut,
		},
		{
			name: "a password flag the store sets itself", keystone: testKeystoneSpec(), userPassword: password,
			gateway:     cephv1.GatewaySpec{RgwCommandFlags: map[string]string{"rgw_keystone_admin_password": "user-set"}},
			monPassword: password, existing: earlierRook, statusAfterUpdate: &rolledOut,
			wantRemoval: true,
		},
		// Without Rook's flag, the gateways get the path from the mon config store, so the password
		// is removed only once the path is stored there.
		{
			name: "a path the store sets itself", keystone: testKeystoneSpec(), userPassword: password,
			gateway:     cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw_keystone_admin_password_path": "/etc/pw"}},
			monPassword: password, monPath: "/etc/pw", existing: earlierRook, statusAfterUpdate: &rolledOut,
			wantRemoval: true,
		},
		{
			name: "a path the store sets itself that cannot be stored", keystone: testKeystoneSpec(), userPassword: password,
			gateway:     cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw_keystone_admin_password_path": "/etc/pw"}},
			monPassword: password, existing: earlierRook, statusAfterUpdate: &rolledOut,
			assimilateErr: errors.New("mon unavailable"), wantResult: waitForRequeueIfObjectStoreNotReady,
		},
		{
			name: "a path the store sets itself, stored when the write fails", keystone: testKeystoneSpec(), userPassword: password,
			gateway:     cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw_keystone_admin_password_path": "/etc/pw"}},
			monPassword: password, monPath: "/etc/pw", existing: earlierRook, statusAfterUpdate: &rolledOut,
			assimilateErr: errors.New("mon unavailable"), wantRemoval: true,
		},
		{
			name: "a path flag the store sets itself", keystone: testKeystoneSpec(), userPassword: password,
			gateway:     cephv1.GatewaySpec{RgwCommandFlags: map[string]string{"rgw_keystone_admin_password_path": "/etc/pw"}},
			monPassword: password, existing: earlierRook, statusAfterUpdate: &rolledOut,
			wantPathFlags: []string{rooksFlag, "--rgw-keystone-admin-password-path=/etc/pw"}, wantRemoval: true,
		},
		// RGW reads the password instead of an empty path, so Rook stores OS_PASSWORD as before.
		{
			name: "fresh store with an empty path", keystone: testKeystoneSpec(), userPassword: password,
			gateway:      cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw_keystone_admin_password_path": ""}},
			wantPassword: true,
		},
		{
			name: "empty path set through rgwConfig", keystone: testKeystoneSpec(), userPassword: password,
			gateway:     cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw_keystone_admin_password_path": ""}},
			monPassword: password, existing: earlierRook, statusAfterUpdate: &rolledOut,
			wantPassword: true,
		},
		{
			name: "empty path set through rgwConfigFromSecret", keystone: testKeystoneSpec(), userPassword: password,
			gateway:     cephv1.GatewaySpec{RgwConfigFromSecret: emptyPathSecret},
			monPassword: password, existing: earlierRook, statusAfterUpdate: &rolledOut,
			wantPassword: true,
		},
		{
			name: "empty path set through rgwCommandFlags", keystone: testKeystoneSpec(), userPassword: password,
			gateway:     cephv1.GatewaySpec{RgwCommandFlags: map[string]string{"rgw_keystone_admin_password_path": ""}},
			monPassword: password, existing: earlierRook, statusAfterUpdate: &rolledOut,
			wantPassword: true, wantPathFlags: []string{rooksFlag, emptyPathFlag},
		},
		// Pods started with an empty path flag that the spec has dropped read the password Rook
		// stored, so it is removed only once the update that drops the flag is rolled out.
		{
			name: "an empty path flag the spec has dropped", keystone: testKeystoneSpec(), userPassword: password,
			monPassword: password, existing: droppedEmptyPathFlag, statusAfterUpdate: &rolledOut,
			wantPathFlags: []string{rooksFlag}, wantRemoval: true,
		},
		{
			name: "an empty path flag the spec has dropped while pods with it remain", keystone: testKeystoneSpec(), userPassword: password,
			monPassword: password, existing: droppedEmptyPathFlag, statusAfterUpdate: &rollingOut,
			wantPathFlags: []string{rooksFlag}, wantResult: waitForRequeueIfObjectStoreNotReady,
		},
		{
			name: "the update that drops an empty path flag fails", keystone: testKeystoneSpec(), userPassword: password,
			monPassword: password, existing: droppedEmptyPathFlag, updateErr: errors.New("rollout stalled"),
			wantErr: `failed to update object store "default" deployment "rook-ceph-rgw-default-a": rollout stalled`,
		},
		{
			// Disabling keystone drops the flag in the same pod template as the mount.
			name: "keystone disabled", userPassword: password,
			monPassword: password, existing: &existingDeployment{rgwArgs: []string{rooksFlag}, status: rolledOut}, statusAfterUpdate: &rolledOut,
		},
		{
			name: "unusable password", keystone: testKeystoneSpec(), userPassword: " ", monPassword: password,
			existing: &existingDeployment{rgwArgs: []string{rooksFlag}, status: rolledOut}, rotateCephxKeys: true,
			wantErr: `failed to reconcile the keystone admin password: OS_PASSWORD in keystone secret "keystone-admin" is only whitespace`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := simpleStore()
			store.Spec.Gateway.Instances = 2
			store.Spec.Gateway.RgwConfig = tt.gateway.RgwConfig
			store.Spec.Gateway.RgwConfigFromSecret = tt.gateway.RgwConfigFromSecret
			store.Spec.Gateway.RgwCommandFlags = tt.gateway.RgwCommandFlags
			store.Spec.Auth.Keystone = tt.keystone
			clientset := test.New(t, 3)
			clusterInfo := clienttest.CreateTestClusterInfo(1)
			pathSecret := &v1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "path-secret", Namespace: clusterInfo.Namespace},
				Data:       map[string][]byte{"empty": []byte("")},
			}
			_, err := clientset.CoreV1().Secrets(clusterInfo.Namespace).Create(t.Context(), pathSecret, metav1.CreateOptions{})
			require.NoError(t, err)
			if tt.existing != nil {
				existing := &appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph-rgw-default-a", Namespace: store.Namespace},
					Spec:       appsv1.DeploymentSpec{Replicas: new(int32(2))},
					Status:     tt.existing.status,
				}
				existing.Spec.Template.Spec.Containers = []v1.Container{{Name: rgwContainerName, Args: tt.existing.rgwArgs}}
				_, err := clientset.AppsV1().Deployments(store.Namespace).Create(t.Context(), existing, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			if tt.wantErr != "" {
				lastGood := &v1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: ownedSecretName, Namespace: store.Namespace},
					Data:       map[string][]byte{"password": []byte(password)},
				}
				_, err := clientset.CoreV1().Secrets(store.Namespace).Create(t.Context(), lastGood, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			clientset.ClearActions()
			logs := captureLogsAtLevel(t, capnslog.TRACE)

			var allArgs, assimilated []string
			removals, updatesBeforeRemoval, assimilatedBeforeRemoval, removalsDuringUpdate := 0, -1, -1, 0
			var deploymentsUpdated []*appsv1.Deployment
			origUpdate := updateDeploymentAndWait
			t.Cleanup(func() { updateDeploymentAndWait = origUpdate })
			updateDeploymentAndWait = func(_ *clusterd.Context, _ *client.ClusterInfo, d *appsv1.Deployment, _, _ string, _, _ bool) error {
				deploymentsUpdated = append(deploymentsUpdated, d)
				removalsDuringUpdate = removals
				if tt.updateErr != nil {
					return tt.updateErr
				}
				if tt.statusAfterUpdate != nil {
					current, err := clientset.AppsV1().Deployments(d.Namespace).Get(t.Context(), d.Name, metav1.GetOptions{})
					require.NoError(t, err)
					current.Status = *tt.statusAfterUpdate
					_, err = clientset.AppsV1().Deployments(d.Namespace).Update(t.Context(), current, metav1.UpdateOptions{})
					require.NoError(t, err)
				}
				return nil
			}
			executor := &exectest.MockExecutor{
				MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
					allArgs = append(allArgs, args...)
					if args[0] == "auth" && args[1] == "get-or-create-key" {
						return `{"key":"mysecurekey"}`, nil
					}
					return `{"id":"test-id"}`, nil
				},
				MockExecuteCommandWithTimeout: func(_ time.Duration, command string, args ...string) (string, error) {
					allArgs = append(allArgs, args...)
					switch {
					case args[0] == "config" && args[1] == "assimilate-conf":
						conf, err := os.ReadFile(args[slices.Index(args, "-i")+1])
						require.NoError(t, err)
						assimilated = append(assimilated, string(conf))
						if tt.rejectedOption != "" {
							left := fmt.Sprintf("[client.rgw.default.a]\n%s = 3\n", tt.rejectedOption)
							require.NoError(t, os.WriteFile(args[slices.Index(args, "-o")+1], []byte(left), 0o600))
						}
						return "", tt.assimilateErr
					case args[0] == "config" && args[1] == "dump":
						var entries []string
						if tt.monPassword != "" {
							entries = append(entries, fmt.Sprintf(`{"section":"client.rgw.default.a","name":"rgw_keystone_admin_password","value":%q,"mask":""}`, tt.monPassword))
						}
						if tt.monPath != "" {
							entries = append(entries, fmt.Sprintf(`{"section":"client.rgw.default.a","name":"rgw_keystone_admin_password_path","value":%q,"mask":""}`, tt.monPath))
						}
						return "[" + strings.Join(entries, ",") + "]", nil
					case args[0] == "config" && args[1] == "rm" && args[3] == "rgw_keystone_admin_password":
						assert.Equal(t, "client.rgw.default.a", args[2])
						removals++
						updatesBeforeRemoval = len(deploymentsUpdated)
						assimilatedBeforeRemoval = len(assimilated)
					}
					return "", nil
				},
			}
			c := &clusterConfig{
				context:               &clusterd.Context{Clientset: clientset, Executor: executor, ConfigDir: t.TempDir()},
				clusterInfo:           clusterInfo,
				store:                 store,
				clusterSpec:           &cephv1.ClusterSpec{},
				ownerInfo:             client.NewMinimumOwnerInfoWithOwnerRef(),
				DataPathMap:           config.NewStatelessDaemonDataPathMap(config.RgwType, "default", "rook-ceph", "/var/lib/rook/"),
				shouldRotateCephxKeys: tt.rotateCephxKeys,
			}
			keystoneSecret := &v1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "keystone-admin", Namespace: store.Namespace},
				Data:       keystoneSecretData(tt.userPassword),
			}

			result, err := c.startRGWPods(store.Name, store.Name, store.Name, keystoneSecret)
			for _, arg := range allArgs {
				assert.False(t, strings.Contains(arg, password), "the password must not appear on a command line")
			}
			if err != nil {
				require.False(t, strings.Contains(err.Error(), password), "the password must not appear in an error")
			}
			for _, conf := range assimilated {
				storedPath, ok := assimilatedOption(conf, keystonePasswordPathOption)
				assert.False(t, ok && storedPath == keystonePasswordFilePath(), "Rook must not store the password path")
			}
			// Only where an empty path makes RGW read the password does Rook store it, as it did before.
			if !tt.wantPassword {
				for _, conf := range assimilated {
					assert.False(t, strings.Contains(conf, password), "the password must not be applied to the mon config store")
				}
				assert.False(t, strings.Contains(logs.String(), password), "the password must not be logged")
			}
			if tt.wantErr != "" {
				assert.EqualError(t, err, tt.wantErr)
				assert.Zero(t, result)
				assert.Zero(t, removals)
				if tt.updateErr != nil {
					return
				}
				assert.Empty(t, deploymentsUpdated, "no gateway may be rolled out with a rejected password")
				assert.NotContains(t, allArgs, "auth", "the cephx key must be neither fetched nor rotated with a rejected password")
				for _, action := range clientset.Actions() {
					assert.False(t, action.Matches("create", "deployments"), "no gateway may be created with a rejected password")
					assert.False(t, action.Matches("create", "secrets") || action.Matches("update", "secrets"),
						"no Secret, neither the keyring nor the password, may be written with a rejected password")
				}
				owned, err := clientset.CoreV1().Secrets(store.Namespace).Get(t.Context(), ownedSecretName, metav1.GetOptions{})
				require.NoError(t, err)
				assert.True(t, bytes.Equal([]byte(password), owned.Data["password"]), "running gateways must keep the last good password")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantResult, result)

			storesPassword := false
			for _, conf := range assimilated {
				if value, ok := assimilatedOption(conf, keystonePasswordOption); ok && value == password {
					storesPassword = true
				}
			}
			assert.Equal(t, tt.wantPassword, storesPassword, "whether Rook stores OS_PASSWORD")
			if tt.rejectedOption != "" {
				// MonStore.SetAll writes a rejected option once more and then fails.
				assert.Len(t, assimilated, 2)
			}
			if tt.wantRemoval {
				assert.Equal(t, 1, removals)
				assert.Equal(t, len(assimilated), assimilatedBeforeRemoval, "the password must be removed only after the options are written")
				assert.Positive(t, assimilatedBeforeRemoval)
				assert.Zero(t, removalsDuringUpdate, "the password must be kept while the deployment is updated")
				assert.Equal(t, 1, updatesBeforeRemoval, "the password must be removed only after the deployment is updated")
			} else {
				assert.Zero(t, removals)
			}

			// Rook tries to create the deployment it wants, and updates it if it exists.
			var written *appsv1.Deployment
			secretCreated, deploymentCreated := -1, -1
			for i, action := range clientset.Actions() {
				// An UpdateAction has the same methods, so the verb tells them apart.
				create, ok := action.(k8stesting.CreateAction)
				if !ok || action.GetVerb() != "create" {
					continue
				}
				switch obj := create.GetObject().(type) {
				case *v1.Secret:
					if obj.Name == ownedSecretName {
						secretCreated = i
					}
				case *appsv1.Deployment:
					deploymentCreated, written = i, obj
				}
			}
			require.NotNil(t, written)
			podJSON, err := json.Marshal(written.Spec.Template)
			require.NoError(t, err)
			assert.False(t, strings.Contains(string(podJSON), password), "the password must not appear in the pod template")
			var rgw v1.Container
			for _, container := range written.Spec.Template.Spec.Containers {
				if container.Name == rgwContainerName {
					rgw = container
				}
			}
			var pathFlags []string
			for _, arg := range rgw.Args {
				if strings.HasPrefix(arg, emptyPathFlag) {
					pathFlags = append(pathFlags, arg)
				}
			}
			assert.Equal(t, tt.wantPathFlags, pathFlags)
			mountsPassword := slices.ContainsFunc(rgw.VolumeMounts, func(m v1.VolumeMount) bool { return m.Name == keystonePasswordVolumeName })
			assert.Equal(t, tt.keystone != nil, mountsPassword, "the gateways mount the password file whenever keystone is configured")

			owned, err := clientset.CoreV1().Secrets(store.Namespace).Get(t.Context(), ownedSecretName, metav1.GetOptions{})
			if tt.keystone == nil {
				assert.True(t, kerrors.IsNotFound(err), "got %v", err)
				return
			}
			require.NoError(t, err)
			assert.True(t, bytes.Equal([]byte(password), owned.Data["password"]), "the owned secret must hold OS_PASSWORD")
			// The gateways must find the Secret when they first start.
			require.NotEqual(t, -1, secretCreated)
			assert.Less(t, secretCreated, deploymentCreated)
		})
	}
}

// assimilatedOption returns the value that a file given to assimilate-conf sets for the option.
func assimilatedOption(conf, option string) (string, bool) {
	for line := range strings.Lines(conf) {
		if key, value, ok := strings.Cut(line, "="); ok && strings.TrimSpace(key) == option {
			return strings.TrimSpace(value), true
		}
	}
	return "", false
}

func simpleStoreWithKeystoneAndS3() *cephv1.CephObjectStore {
	authUseKeystone := true
	return &cephv1.CephObjectStore{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "mycluster"},
		Spec: cephv1.ObjectStoreSpec{
			MetadataPool: cephv1.PoolSpec{Replicated: cephv1.ReplicatedSpec{Size: 1, RequireSafeReplicaSize: false}},
			DataPool:     cephv1.PoolSpec{ErasureCoded: cephv1.ErasureCodedSpec{CodingChunks: 1, DataChunks: 2}},
			Gateway:      cephv1.GatewaySpec{Port: 123},
			Auth:         cephv1.AuthSpec{Keystone: &cephv1.KeystoneSpec{Url: "testurl", ServiceUserSecretName: "testname", AcceptedRoles: []string{"testrole"}}},
			Protocols:    cephv1.ProtocolSpec{S3: &cephv1.S3Spec{AuthUseKeystone: &authUseKeystone}},
		},
	}
}

func TestGenerateSecretName(t *testing.T) {
	cl := fake.NewClientBuilder().Build()

	// start a basic cluster
	c := &clusterConfig{
		&clusterd.Context{},
		&client.ClusterInfo{},
		&cephv1.CephObjectStore{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "mycluster"}},
		"v1.1.0",
		&cephv1.ClusterSpec{},
		&k8sutil.OwnerInfo{},
		&config.DataPathMap{},
		cl,
		false,
	}
	secret := c.generateSecretName("a")
	assert.Equal(t, "rook-ceph-rgw-default-a-keyring", secret)
}

func TestDeleteStoreDeletesGatewaysFirst(t *testing.T) {
	ctx := t.Context()
	namespace := "rook-ceph"
	clientset := test.New(t, 1)

	for _, store := range []string{"my-store", "other-store"} {
		d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
			Name:      instanceName(store) + "-a",
			Namespace: namespace,
			Labels:    map[string]string{"app": AppName, "rook_object_store": store},
		}}
		_, err := clientset.AppsV1().Deployments(namespace).Create(ctx, d, metav1.CreateOptions{})
		require.NoError(t, err)
	}

	var authDeleted []string
	gatewaysLeftAtAuthDelete := -1
	mockCeph := func(command string, args ...string) (string, error) {
		if len(args) >= 2 && args[0] == "config" && args[1] == "get" {
			return "{}", nil
		}
		if len(args) >= 3 && args[0] == "auth" && args[1] == "del" {
			authDeleted = append(authDeleted, args[2])
			deps, err := clientset.AppsV1().Deployments(namespace).List(ctx, metav1.ListOptions{LabelSelector: "rook_object_store=my-store"})
			if err != nil {
				return "", err
			}
			gatewaysLeftAtAuthDelete = len(deps.Items)
			return "", nil
		}
		return "", errors.Errorf("unexpected command %q %q", command, args)
	}
	executor := &exectest.MockExecutor{
		MockExecuteCommandWithOutput: mockCeph,
		MockExecuteCommandWithTimeout: func(_ time.Duration, command string, args ...string) (string, error) {
			return mockCeph(command, args...)
		},
	}

	c := &clusterConfig{
		context:     &clusterd.Context{Clientset: clientset, Executor: executor},
		clusterInfo: client.AdminTestClusterInfo(namespace),
		store: &cephv1.CephObjectStore{
			ObjectMeta: metav1.ObjectMeta{Name: "my-store", Namespace: namespace},
			Spec:       cephv1.ObjectStoreSpec{Gateway: cephv1.GatewaySpec{Instances: 1}},
		},
		clusterSpec: &cephv1.ClusterSpec{},
	}
	c.deleteStore()

	assert.Equal(t, []string{"client.rgw.my.store.a"}, authDeleted)
	assert.Equal(t, 0, gatewaysLeftAtAuthDelete, "the store's gateways should be gone before their keys are deleted")
	_, err := clientset.AppsV1().Deployments(namespace).Get(ctx, instanceName("other-store")+"-a", metav1.GetOptions{})
	assert.NoError(t, err, "another store's gateway should not be deleted")
}

func TestEmptyPoolSpec(t *testing.T) {
	assert.True(t, EmptyPool(cephv1.PoolSpec{}))

	p := cephv1.PoolSpec{FailureDomain: "foo"}
	assert.False(t, EmptyPool(p))

	p = cephv1.PoolSpec{Replicated: cephv1.ReplicatedSpec{Size: 1}}
	assert.False(t, EmptyPool(p))

	p = cephv1.PoolSpec{ErasureCoded: cephv1.ErasureCodedSpec{CodingChunks: 1}}
	assert.False(t, EmptyPool(p))
}

func TestBuildDomainNameAndEndpoint(t *testing.T) {
	dns := "rook-ceph-rgw-my-store.rook-ceph.svc"

	// non-secure endpoint
	var port int32 = 80
	ep := BuildDNSEndpoint(dns, port, false)
	assert.Equal(t, "http://rook-ceph-rgw-my-store.rook-ceph.svc:80", ep)

	// Secure endpoint
	var securePort int32 = 443
	ep = BuildDNSEndpoint(dns, securePort, true)
	assert.Equal(t, "https://rook-ceph-rgw-my-store.rook-ceph.svc:443", ep)
}

func TestGetTlsCaCert(t *testing.T) {
	objContext := &Context{
		Context: &clusterd.Context{
			Clientset: test.New(t, 3),
		},
		clusterInfo: client.AdminTestClusterInfo("rook-ceph"),
	}
	objectStore := simpleStore()

	t.Run("no gateway cert ref", func(t *testing.T) {
		tlsCert, insecure, err := GetTlsCaCert(objContext, &objectStore.Spec)
		assert.NoError(t, err)
		assert.False(t, insecure)
		assert.Nil(t, tlsCert)
	})

	t.Run("gateway cert ref but secret no found", func(t *testing.T) {
		objectStore.Spec.Gateway.SSLCertificateRef = "my-secret"
		tlsCert, insecure, err := GetTlsCaCert(objContext, &objectStore.Spec)
		assert.Error(t, err)
		assert.False(t, insecure)
		assert.Nil(t, tlsCert)
	})

	t.Run("gateway cert ref and secret found but no key and wrong type", func(t *testing.T) {
		s := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-secret",
				Namespace: "rook-ceph",
			},
			Type: "Yolo",
		}
		_, err := objContext.Context.Clientset.CoreV1().Secrets(objContext.clusterInfo.Namespace).Create(t.Context(), s, metav1.CreateOptions{})
		assert.NoError(t, err)
		objectStore.Spec.Gateway.SSLCertificateRef = "my-secret"
		tlsCert, insecure, err := GetTlsCaCert(objContext, &objectStore.Spec)
		assert.Error(t, err)
		assert.EqualError(t, err, "failed to get TLS certificate from secret, unknown secret type \"Yolo\"")
		assert.False(t, insecure)
		assert.Nil(t, tlsCert)
		err = objContext.Context.Clientset.CoreV1().Secrets(objContext.clusterInfo.Namespace).Delete(t.Context(), s.Name, metav1.DeleteOptions{})
		assert.NoError(t, err)
	})

	t.Run("gateway cert ref and Opaque secret found and no key is present", func(t *testing.T) {
		s := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-secret",
				Namespace: "rook-ceph",
			},
			Type: "Opaque",
		}
		_, err := objContext.Context.Clientset.CoreV1().Secrets(objContext.clusterInfo.Namespace).Create(t.Context(), s, metav1.CreateOptions{})
		assert.NoError(t, err)
		objectStore.Spec.Gateway.SSLCertificateRef = "my-secret"
		tlsCert, insecure, err := GetTlsCaCert(objContext, &objectStore.Spec)
		assert.Error(t, err)
		assert.EqualError(t, err, "failed to get TLS certificate from secret, token is \"Opaque\" but key \"cert\" does not exist")
		assert.False(t, insecure)
		assert.Nil(t, tlsCert)
		err = objContext.Context.Clientset.CoreV1().Secrets(objContext.clusterInfo.Namespace).Delete(t.Context(), s.Name, metav1.DeleteOptions{})
		assert.NoError(t, err)
	})

	t.Run("gateway cert ref and Opaque secret found and key is present", func(t *testing.T) {
		s := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-secret",
				Namespace: "rook-ceph",
			},
			Data: map[string][]byte{"cert": []byte(`-----BEGIN CERTIFICATE-----
MIIBJTCB0AIJAPNFNz1CNlDOMA0GCSqGSIb3DQEBCwUAMBoxCzAJBgNVBAYTAkZS
MQswCQYDVQQIDAJGUjAeFw0yMTA5MzAwODAzNDBaFw0yNDA2MjYwODAzNDBaMBox
CzAJBgNVBAYTAkZSMQswCQYDVQQIDAJGUjBcMA0GCSqGSIb3DQEBAQUAA0sAMEgC
QQDHeZ47hVBcryl6SCghM8Zj3Q6DQzJzno1J7EjPXef5m+pIVAEylS9sQuwKtFZc
vv3qS/OVFExmMdbrvfKEIfbBAgMBAAEwDQYJKoZIhvcNAQELBQADQQAAnflLuUM3
4Dq0v7If4cgae2mr7jj3U/lIpHVtFbF7kVjC/eqmeN1a9u0UbRHKkUr+X1mVX3rJ
BvjQDN6didwQ
-----END CERTIFICATE-----`)},
			Type: "Opaque",
		}
		_, err := objContext.Context.Clientset.CoreV1().Secrets(objContext.clusterInfo.Namespace).Create(t.Context(), s, metav1.CreateOptions{})
		assert.NoError(t, err)
		objectStore.Spec.Gateway.SSLCertificateRef = "my-secret"
		tlsCert, insecure, err := GetTlsCaCert(objContext, &objectStore.Spec)
		assert.NoError(t, err)
		assert.False(t, insecure)
		assert.NotNil(t, tlsCert)
		err = objContext.Context.Clientset.CoreV1().Secrets(objContext.clusterInfo.Namespace).Delete(t.Context(), s.Name, metav1.DeleteOptions{})
		assert.NoError(t, err)
	})
}

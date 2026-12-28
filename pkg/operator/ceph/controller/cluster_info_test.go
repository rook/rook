/*
Copyright 2022 The Rook Authors. All rights reserved.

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

package controller

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	"github.com/rook/rook/pkg/operator/ceph/version"
	"github.com/rook/rook/pkg/operator/test"
	exectest "github.com/rook/rook/pkg/util/exec/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestCreateClusterSecrets(t *testing.T) {
	ctx := t.Context()
	clientset := test.New(t, 1)
	configDir := "ns"
	err := os.MkdirAll(configDir, 0o755)
	assert.NoError(t, err)
	defer os.RemoveAll(configDir)
	cephVer := &version.CephVersion{Major: 19, Minor: 2, Extra: 3}
	adminSecret := "AQDkLIBd9vLGJxAAnXsIKPrwvUXAmY+D1g0X1Q==" //nolint:gosec // This is just a var name, not a real secret
	executor := &exectest.MockExecutor{
		MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
			logger.Infof("COMMAND: %s %v", command, args)
			if command == "ceph-authtool" && args[0] == "--create-keyring" {
				filename := args[1]
				assert.NoError(t, os.WriteFile(filename, fmt.Appendf(nil, "key = %s", adminSecret), 0o600))
			}
			// with unsupported ceph version, --key-type should default to 'aes'
			assert.Equal(t, "--key-type", args[5])
			assert.Equal(t, "aes", args[6])
			return "", nil
		},
	}
	context := &clusterd.Context{
		Clientset: clientset,
		Executor:  executor,
	}
	cephClusterSpec := &cephv1.ClusterSpec{
		Network: cephv1.NetworkSpec{
			Provider: cephv1.NetworkProviderMultus,
		},
	}
	namespace := "ns"
	ownerInfo := cephclient.NewMinimumOwnerInfoWithOwnerRef()
	info, maxID, mapping, err := CreateOrLoadClusterInfo(context, ctx, namespace, ownerInfo, cephVer, cephClusterSpec)
	assert.NoError(t, err)
	assert.Equal(t, -1, maxID)
	require.NotNil(t, info)
	assert.Equal(t, "client.admin", info.CephCred.Username)
	assert.Equal(t, adminSecret, info.CephCred.Secret)
	assert.NotEqual(t, "", info.FSID)
	assert.NotNil(t, mapping)

	// check for the cluster secret
	secret, err := clientset.CoreV1().Secrets(namespace).Get(ctx, "rook-ceph-mon", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, adminSecret, string(secret.Data["ceph-secret"]))

	// ensure secret owner info can be loaded and is useful
	// this is what the owner info looks like in a live cluster
	ownerController := true
	blockOwnerDel := true
	secret.OwnerReferences[0] = metav1.OwnerReference{
		APIVersion:         "ceph.rook.io/v1",
		Kind:               "CephCluster",
		Name:               "my-cluster",
		UID:                "e55604f2-710c-4353-9a3e-9d23ea2d6eb9", // random uuid
		Controller:         &ownerController,
		BlockOwnerDeletion: &blockOwnerDel,
	}
	_, err = clientset.CoreV1().Secrets(namespace).Update(ctx, secret, metav1.UpdateOptions{})
	assert.NoError(t, err)
	info, _, _, err = CreateOrLoadClusterInfo(context, ctx, namespace, ownerInfo, cephVer, cephClusterSpec)
	assert.NoError(t, err)
	// use the SetOwnerReference() method to ensure that the loaded OwnerInfo is usable and correct
	cm := corev1.ConfigMap{}
	cm.Name = "bob"
	cm.Namespace = namespace
	err = info.OwnerInfo.SetOwnerReference(&cm)
	assert.NoError(t, err)
	cmOwner := cm.OwnerReferences[0]
	assert.Equal(t, "ceph.rook.io/v1", cmOwner.APIVersion)
	assert.Equal(t, "CephCluster", cmOwner.Kind)
	assert.Equal(t, "my-cluster", cmOwner.Name)
	assert.Equal(t, "e55604f2-710c-4353-9a3e-9d23ea2d6eb9", string(cmOwner.UID))
	assert.True(t, *cmOwner.Controller)
	assert.True(t, *cmOwner.BlockOwnerDeletion)

	// For backward compatibility check that the admin secret can be loaded as previously specified
	// Update the secret as if created in an old cluster
	delete(secret.Data, CephUserSecretKey)
	delete(secret.Data, CephUsernameKey)
	secret.Data[AdminSecretNameKey] = []byte(adminSecret)
	_, err = clientset.CoreV1().Secrets(namespace).Update(ctx, secret, metav1.UpdateOptions{})
	assert.NoError(t, err)

	// Check that the cluster info can now be loaded
	info, _, _, err = CreateOrLoadClusterInfo(context, ctx, namespace, ownerInfo, cephVer, cephClusterSpec)
	assert.NoError(t, err)
	assert.Equal(t, "client.admin", info.CephCred.Username)
	assert.Equal(t, adminSecret, info.CephCred.Secret)

	// Fail to load the external cluster if the admin placeholder is specified
	secret.Data[AdminSecretNameKey] = []byte(AdminSecretNameKey)
	_, err = clientset.CoreV1().Secrets(namespace).Update(ctx, secret, metav1.UpdateOptions{})
	assert.NoError(t, err)
	_, _, _, err = CreateOrLoadClusterInfo(context, ctx, namespace, ownerInfo, cephVer, cephClusterSpec)
	assert.Error(t, err)

	// Load the external cluster with the legacy external creds
	secret.Name = OperatorCreds
	secret.Data = map[string][]byte{
		"userID":  []byte("testid"),
		"userKey": []byte("testkey"),
	}
	_, err = clientset.CoreV1().Secrets(namespace).Create(ctx, secret, metav1.CreateOptions{})
	assert.NoError(t, err)
	info, _, _, err = CreateOrLoadClusterInfo(context, ctx, namespace, ownerInfo, cephVer, cephClusterSpec)
	assert.NoError(t, err)
	assert.Equal(t, "testid", info.CephCred.Username)
	assert.Equal(t, "testkey", info.CephCred.Secret)
	assert.Equal(t, "", info.CSIDriverSpec.CephFS.KernelMountOptions)

	// Require msgr2 and verify the csi settings default to prefer-crc if the network is not encrypted
	cephClusterSpec.Network = cephv1.NetworkSpec{
		Connections: &cephv1.ConnectionsSpec{
			RequireMsgr2: true,
		},
	}
	info, _, _, err = CreateOrLoadClusterInfo(context, ctx, namespace, ownerInfo, cephVer, cephClusterSpec)
	assert.NoError(t, err)
	assert.Equal(t, "ms_mode=prefer-crc", info.CSIDriverSpec.CephFS.KernelMountOptions)

	// Verify the csi settings default to secure if the network is encrypted
	cephClusterSpec.Network = cephv1.NetworkSpec{
		Connections: &cephv1.ConnectionsSpec{
			Encryption: &cephv1.EncryptionSpec{
				Enabled: true,
			},
		},
	}
	info, _, _, err = CreateOrLoadClusterInfo(context, ctx, namespace, ownerInfo, cephVer, cephClusterSpec)
	assert.NoError(t, err)
	assert.Equal(t, "ms_mode=secure", info.CSIDriverSpec.CephFS.KernelMountOptions)

	// Verify the csi settings are loaded from an env var
	cephClusterSpec.Network = cephv1.NetworkSpec{}
	t.Setenv("CSI_CEPHFS_KERNEL_MOUNT_OPTIONS", "ms_mode=crc")
	info, _, _, err = CreateOrLoadClusterInfo(context, ctx, namespace, ownerInfo, cephVer, cephClusterSpec)
	assert.NoError(t, err)
	assert.Equal(t, "ms_mode=crc", info.CSIDriverSpec.CephFS.KernelMountOptions)

	// Verify the csi settings are loaded from the cephClusterSpec if specified and override the env var
	cephClusterSpec.CSI = cephv1.CSIDriverSpec{
		ReadAffinity: cephv1.ReadAffinitySpec{
			Enabled:             true,
			CrushLocationLabels: []string{"kubernetes.io/hostname"},
		},
		CephFS: cephv1.CSICephFSSpec{
			KernelMountOptions: "ms_mode=secure",
		},
	}
	info, _, _, err = CreateOrLoadClusterInfo(context, ctx, namespace, ownerInfo, cephVer, cephClusterSpec)
	assert.NoError(t, err)
	assert.Equal(t, "ms_mode=secure", info.CSIDriverSpec.CephFS.KernelMountOptions)
}

func TestCreateClusterSecretsAes256k(t *testing.T) {
	ctx := context.TODO()
	clientset := test.New(t, 1)
	configDir := "ns"
	err := os.MkdirAll(configDir, 0o755)
	assert.NoError(t, err)
	defer os.RemoveAll(configDir)
	cephVer := &version.CephVersion{Major: 20, Minor: 3, Extra: 0}
	adminSecret := "AQDkLIBd9vLGJxAAnXsIKPrwvUXAmY+D1g0X1Q==" //nolint:gosec // This is just a var name, not a real secret
	executor := &exectest.MockExecutor{
		MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
			logger.Infof("COMMAND: %s %v", command, args)
			if command == "ceph-authtool" && args[0] == "--create-keyring" {
				filename := args[1]
				assert.NoError(t, os.WriteFile(filename, fmt.Appendf(nil, "key = %s", adminSecret), 0o600))
			}
			// with supported ceph version, --key-type should not be set so ceph can use its own default
			assert.NotContains(t, args, "--key-type")
			return "", nil
		},
	}
	context := &clusterd.Context{
		Clientset: clientset,
		Executor:  executor,
	}
	cephClusterSpec := &cephv1.ClusterSpec{
		Network: cephv1.NetworkSpec{
			Provider: cephv1.NetworkProviderMultus,
		},
	}
	namespace := "ns"
	ownerInfo := cephclient.NewMinimumOwnerInfoWithOwnerRef()
	info, maxID, mapping, err := CreateOrLoadClusterInfo(context, ctx, namespace, ownerInfo, cephVer, cephClusterSpec)
	assert.NoError(t, err)
	assert.Equal(t, -1, maxID)
	require.NotNil(t, info)
	assert.Equal(t, "client.admin", info.CephCred.Username)
	assert.Equal(t, adminSecret, info.CephCred.Secret)
	assert.NotEqual(t, "", info.FSID)
	assert.NotNil(t, mapping)
}

func TestPopulateExternalClusterInfoMsgr2(t *testing.T) {
	origRetry := externalConnectionRetry
	externalConnectionRetry = 10 * time.Millisecond
	defer func() {
		externalConnectionRetry = origRetry
	}()

	tests := []struct {
		name             string
		endpoints        string
		spec             cephv1.ClusterSpec
		wantRequireMsgr2 bool
		wantMountOptions string
	}{
		{
			name:      "msgr2 monitor sets prefer-crc",
			endpoints: "a=10.0.0.1:3300",
			spec: cephv1.ClusterSpec{
				External: cephv1.ExternalSpec{Enable: true},
			},
			wantRequireMsgr2: true,
			wantMountOptions: "ms_mode=prefer-crc",
		},
		{
			name:      "msgr1 monitor leaves mount options empty",
			endpoints: "a=10.0.0.1:6789",
			spec: cephv1.ClusterSpec{
				External: cephv1.ExternalSpec{Enable: true},
			},
			wantRequireMsgr2: false,
			wantMountOptions: "",
		},
		{
			name:      "explicit kernel mount options are preserved",
			endpoints: "a=10.0.0.1:3300",
			spec: cephv1.ClusterSpec{
				External: cephv1.ExternalSpec{Enable: true},
				CSI: cephv1.CSIDriverSpec{
					CephFS: cephv1.CSICephFSSpec{
						KernelMountOptions: "ms_mode=crc",
					},
				},
			},
			wantRequireMsgr2: true,
			wantMountOptions: "ms_mode=crc",
		},
		{
			name:      "encryption enabled sets secure",
			endpoints: "a=10.0.0.1:3300",
			spec: cephv1.ClusterSpec{
				External: cephv1.ExternalSpec{Enable: true},
				Network: cephv1.NetworkSpec{
					Connections: &cephv1.ConnectionsSpec{
						Encryption: &cephv1.EncryptionSpec{
							Enabled: true,
						},
					},
				},
			},
			wantRequireMsgr2: true,
			wantMountOptions: "ms_mode=secure",
		},
		{
			name:      "internal cluster with msgr2 monitor is unchanged",
			endpoints: "a=10.0.0.1:3300",
			spec: cephv1.ClusterSpec{
				External: cephv1.ExternalSpec{Enable: false},
			},
			wantRequireMsgr2: false,
			wantMountOptions: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			namespace := "ext-ns"
			clientset := test.New(t, 1)
			_, err := clientset.CoreV1().Secrets(namespace).Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: AppName, Namespace: namespace},
				Data: map[string][]byte{
					fsidSecretNameKey: []byte("12345678-1234-1234-1234-1234567890ab"),
					MonSecretNameKey:  []byte("mon-secret"),
					CephUsernameKey:   []byte("client.healthchecker"),
					CephUserSecretKey: []byte("AQDkLIBd9vLGJxAAnXsIKPrwvUXAmY+D1g0X1Q=="),
				},
			}, metav1.CreateOptions{})
			require.NoError(t, err)

			_, err = clientset.CoreV1().ConfigMaps(namespace).Create(ctx, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: EndpointConfigMapName, Namespace: namespace},
				Data: map[string]string{
					EndpointDataKey: tc.endpoints,
				},
			}, metav1.CreateOptions{})
			require.NoError(t, err)

			clusterdCtx := &clusterd.Context{Clientset: clientset}

			popSpec := tc.spec.DeepCopy()
			info, err := PopulateExternalClusterInfo(popSpec, clusterdCtx, ctx, namespace, nil)
			require.NoError(t, err)
			require.NotNil(t, info)
			assert.Equal(t, tc.wantRequireMsgr2, popSpec.RequireMsgr2())
			assert.Equal(t, tc.wantRequireMsgr2, info.NetworkSpec.Connections != nil && info.NetworkSpec.Connections.RequireMsgr2)
			assert.Equal(t, tc.wantMountOptions, info.CSIDriverSpec.CephFS.KernelMountOptions)

			loadSpec := tc.spec.DeepCopy()
			loadInfo, _, _, err := LoadClusterInfo(clusterdCtx, ctx, namespace, loadSpec)
			require.NoError(t, err)
			require.NotNil(t, loadInfo)
			assert.Equal(t, tc.wantRequireMsgr2, loadSpec.RequireMsgr2())
			assert.Equal(t, tc.wantRequireMsgr2, loadInfo.NetworkSpec.Connections != nil && loadInfo.NetworkSpec.Connections.RequireMsgr2)
			assert.Equal(t, tc.wantMountOptions, loadInfo.CSIDriverSpec.CephFS.KernelMountOptions)
		})
	}
}

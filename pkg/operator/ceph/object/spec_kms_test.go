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
	"maps"
	"testing"
	"time"

	"github.com/coreos/pkg/capnslog"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	clienttest "github.com/rook/rook/pkg/daemon/ceph/client/test"
	cephconfig "github.com/rook/rook/pkg/operator/ceph/config"
	"github.com/rook/rook/pkg/operator/test"
	exectest "github.com/rook/rook/pkg/util/exec/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestMakeDaemonContainerLogsKMSKeyNamesOnly(t *testing.T) {
	sseKMS := func(s *cephv1.ObjectStoreSecuritySpec) *cephv1.KeyManagementServiceSpec {
		return &s.KeyManagementService
	}
	sseS3 := func(s *cephv1.ObjectStoreSecuritySpec) *cephv1.KeyManagementServiceSpec {
		return &s.ServerSideEncryptionS3
	}
	vault := cephv1.KeyManagementServiceSpec{
		TokenSecretName: "vault-token",
		ConnectionDetails: map[string]string{
			"KMS_PROVIDER":        "vault",
			"VAULT_ADDR":          "https://1.1.1.1:8200",
			"VAULT_SECRET_ENGINE": "transit",
			"VAULT_NAMESPACE":     "vault-namespace-value",
		},
	}
	// ValidateConnectionDetails copies IBM_KP_SERVICE_API_KEY from the token Secret into the
	// connection details before the debug message is logged.
	ibmKeyProtect := cephv1.KeyManagementServiceSpec{
		TokenSecretName: "ibm-token",
		ConnectionDetails: map[string]string{
			"KMS_PROVIDER":               "ibmkeyprotect",
			"IBM_KP_SERVICE_INSTANCE_ID": "instance-id",
			"VAULT_SECRET_ENGINE":        "transit",
		},
	}
	tokenSecrets := map[string]map[string][]byte{
		"vault-token": {"token": []byte("vault-token-value")},
		"ibm-token":   {"IBM_KP_SERVICE_API_KEY": []byte("ibm-api-key-value")},
	}

	tests := []struct {
		name      string
		field     func(*cephv1.ObjectStoreSecuritySpec) *cephv1.KeyManagementServiceSpec
		kms       cephv1.KeyManagementServiceSpec
		wantKey   string
		hiddenVal string
	}{
		{"sse-kms with vault", sseKMS, vault, "VAULT_NAMESPACE", "vault-namespace-value"},
		{"sse-kms with ibm key protect", sseKMS, ibmKeyProtect, "IBM_KP_SERVICE_API_KEY", "ibm-api-key-value"},
		{"sse-s3 with vault", sseS3, vault, "VAULT_NAMESPACE", "vault-namespace-value"},
		{"sse-s3 with ibm key protect", sseS3, ibmKeyProtect, "IBM_KP_SERVICE_API_KEY", "ibm-api-key-value"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Vault validation sets VAULT_TOKEN in the process environment.
			t.Setenv("VAULT_TOKEN", "")
			logs := captureLogsAtLevel(t, capnslog.DEBUG)

			store := simpleStore()
			info := clienttest.CreateTestClusterInfo(1)
			info.Namespace = store.Namespace
			executor := &exectest.MockExecutor{
				MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) { return "", nil },
				MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, args ...string) (string, error) {
					return "", nil
				},
			}
			c := &clusterConfig{
				clusterInfo: info,
				store:       store,
				context:     &clusterd.Context{Clientset: test.New(t, 3), Executor: executor},
				rookVersion: "rook/rook:myversion",
				clusterSpec: &cephv1.ClusterSpec{CephVersion: cephv1.CephVersionSpec{Image: "quay.io/ceph/ceph:v19.3"}},
				DataPathMap: cephconfig.NewStatelessDaemonDataPathMap(cephconfig.RgwType, "default", "rook-ceph", "/var/lib/rook/"),
			}
			secret := &v1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: tt.kms.TokenSecretName, Namespace: store.Namespace},
				Data:       tokenSecrets[tt.kms.TokenSecretName],
			}
			_, err := c.context.Clientset.CoreV1().Secrets(store.Namespace).Create(info.Context, secret, metav1.CreateOptions{})
			require.NoError(t, err)
			kms := tt.kms
			kms.ConnectionDetails = maps.Clone(tt.kms.ConnectionDetails)
			c.store.Spec.Security = &cephv1.ObjectStoreSecuritySpec{}
			*tt.field(c.store.Spec.Security) = kms

			_, err = c.makeDaemonContainer(&rgwConfig{ResourceName: fmt.Sprintf("%s-%s", AppName, store.Name), DaemonID: "default"})
			require.NoError(t, err)

			assert.Contains(t, logs.String(), tt.wantKey)
			assert.NotContains(t, logs.String(), tt.hiddenVal)
		})
	}
}

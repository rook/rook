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

package kms

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/tests/framework/utils"
	"github.com/rook/rook/tests/integration/object/util/sharedstore"
)

// TestCephObjectStoreKMSConnectionDetails checks the CRD validation of connectionDetails with
// server-side dry-run creates, so no store is persisted and the operator never reconciles one.
func TestCephObjectStoreKMSConnectionDetails(t *testing.T, k8sh *utils.K8sHelper, store *sharedstore.Sharedstore) {
	var (
		defaultName = "test-kms-connection-details"
		objectStore = store.ObjectStore()

		dryRun = metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}

		unlistedKMSKey = objectStoreWithKMS(defaultName+"-kms", objectStore.Namespace,
			map[string]string{"KMS_PROVIDER": "vault", "VAULT_ADDR": "https://vault.example:8200", "VAULT_APPROLE_SECRET_ID": "not-a-secret"},
			nil)
		unlistedS3Key = objectStoreWithKMS(defaultName+"-s3", objectStore.Namespace,
			nil,
			map[string]string{"KMS_PROVIDER": "vault", "VAULT_ADDR": "https://vault.example:8200", "VAULT_SECRET_ENGINE": "transit", "VAULT_TOKEN": "not-a-token"})
		addrUserinfo = objectStoreWithKMS(defaultName+"-addr", objectStore.Namespace,
			map[string]string{"KMS_PROVIDER": "vault", "VAULT_ADDR": "https://user@vault.example:8200"},
			nil)
		proxyUserinfo = objectStoreWithKMS(defaultName+"-proxy", objectStore.Namespace,
			nil,
			map[string]string{"KMS_PROVIDER": "vault", "VAULT_ADDR": "https://vault.example:8200", "VAULT_SECRET_ENGINE": "transit", "VAULT_HTTP_PROXY": "http://user@proxy.example:3128"})
		// libcurl accepts one to three slashes after the scheme and still reads user information
		addrThreeSlashes = objectStoreWithKMS(defaultName+"-slashes", objectStore.Namespace,
			map[string]string{"KMS_PROVIDER": "vault", "VAULT_ADDR": "http:///user@vault.example:8200"},
			nil)
		addrUserBeforeScheme = objectStoreWithKMS(defaultName+"-prefix", objectStore.Namespace,
			map[string]string{"KMS_PROVIDER": "vault", "VAULT_ADDR": "user@vault.example://x"},
			nil)
		kmipUserinfo = objectStoreWithKMS(defaultName+"-kmip", objectStore.Namespace,
			map[string]string{"KMS_PROVIDER": "kmip", "KMIP_ENDPOINT": "user@kmip.example:5696"},
			nil)
		listedKeys = objectStoreWithKMS(defaultName+"-listed", objectStore.Namespace,
			map[string]string{
				"KMS_PROVIDER": "vault", "KMS_SERVICE_NAME": "vault-kms", "VAULT_ADDR": "https://vault.example:8200/v1?x=a@b",
				"VAULT_BACKEND_PATH": "rgw", "VAULT_SECRET_ENGINE": "kv", "VAULT_BACKEND": "v2",
				"VAULT_RGW_AUTH_METHOD": "token", "VAULT_HTTP_PROXY": "http://proxy.example:3128",
			},
			map[string]string{"KMS_PROVIDER": "vault", "VAULT_ADDR": "http://127.0.0.1:8100", "VAULT_SECRET_ENGINE": "transit", "VAULT_AUTH_METHOD": "agent"})

		storeClient = k8sh.RookClientset.CephV1().CephObjectStores(objectStore.Namespace)
	)

	t.Run("CephObjectStore KMS connectionDetails", func(t *testing.T) {
		ctx := t.Context()

		for _, c := range []struct {
			store *cephv1.CephObjectStore
			field string
			msg   string
		}{
			{unlistedKMSKey, "spec.security.kms.connectionDetails", `unsupported keys: ["VAULT_APPROLE_SECRET_ID"]`},
			{unlistedS3Key, "spec.security.s3.connectionDetails", `unsupported keys: ["VAULT_TOKEN"]`},
			{addrUserinfo, "spec.security.kms.connectionDetails", "VAULT_ADDR must not contain user information"},
			{proxyUserinfo, "spec.security.s3.connectionDetails", "VAULT_HTTP_PROXY must not contain user information"},
			{addrThreeSlashes, "spec.security.kms.connectionDetails", "VAULT_ADDR must not contain user information"},
			{addrUserBeforeScheme, "spec.security.kms.connectionDetails", "VAULT_ADDR must not contain user information"},
			{kmipUserinfo, "spec.security.kms.connectionDetails", "KMIP_ENDPOINT must not contain user information"},
		} {
			t.Run(fmt.Sprintf("dry-run create of CephObjectStore %q is rejected with %q", c.store.Name, c.msg), func(t *testing.T) {
				_, err := storeClient.Create(ctx, c.store, dryRun)
				require.Error(t, err)
				assert.True(t, kerrors.IsInvalid(err), err)
				assert.ErrorContains(t, err, c.field)
				assert.ErrorContains(t, err, c.msg)
			})
		}

		t.Run(fmt.Sprintf("dry-run create of CephObjectStore %q with only listed keys is accepted", listedKeys.Name), func(t *testing.T) {
			_, err := storeClient.Create(ctx, listedKeys, dryRun)
			assert.NoError(t, err)
		})
	})
}

func objectStoreWithKMS(name, namespace string, kms, s3 map[string]string) *cephv1.CephObjectStore {
	return &cephv1.CephObjectStore{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: cephv1.ObjectStoreSpec{
			Gateway: cephv1.GatewaySpec{Port: 80, Instances: 1},
			Security: &cephv1.ObjectStoreSecuritySpec{
				SecuritySpec: cephv1.SecuritySpec{
					KeyManagementService: cephv1.KeyManagementServiceSpec{ConnectionDetails: kms},
				},
				ServerSideEncryptionS3: cephv1.KeyManagementServiceSpec{ConnectionDetails: s3},
			},
		},
	}
}

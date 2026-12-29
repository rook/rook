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

package kms

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

<<<<<<< HEAD
	kp "github.com/IBM/keyprotect-go-client"
=======
	kp "github.com/IBM/keyprotect-go-client/ibmkeyprotectapiv2"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	"github.com/rook/rook/pkg/operator/test"
>>>>>>> 9950cc9 (osd: pass kms token secret credentials to the client separately)
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestInitKeyProtect(t *testing.T) {
	config := map[string]string{
		"foo": "1",
	}

	t.Run("IBM_KP_SERVICE_API_KEY not set", func(t *testing.T) {
		_, err := InitKeyProtect(config)
		assert.Error(t, err)
		assert.ErrorIs(t, err, ErrIbmServiceApiKeyNotSet)
		config[IbmKeyProtectServiceApiKey] = "foo"
	})

	t.Run("IBM_KP_SERVICE_INSTANCE_ID not set", func(t *testing.T) {
		_, err := InitKeyProtect(config)
		assert.Error(t, err)
		assert.ErrorIs(t, err, ErrIbmInstanceIdKeyNotSet)
		config[IbmKeyProtectInstanceIdKey] = "foo"
	})

	t.Run("default base URL", func(t *testing.T) {
		c, err := InitKeyProtect(config)
		assert.NoError(t, err)
		assert.Equal(t, kp.DefaultBaseURL, c.Config.BaseURL)
	})

	t.Run("different base URL", func(t *testing.T) {
		config[IbmKeyProtectBaseUrlKey] = "https://us-west.kms.cloud.ibm.com"
		c, err := InitKeyProtect(config)
		assert.NoError(t, err)
		assert.Equal(t, "https://us-west.kms.cloud.ibm.com", c.Config.BaseURL)
	})

	t.Run("default base token URL", func(t *testing.T) {
		c, err := InitKeyProtect(config)
		assert.NoError(t, err)
		assert.Equal(t, kp.DefaultTokenURL, c.Config.TokenURL)
	})

	t.Run("different base URL", func(t *testing.T) {
		config[IbmKeyProtectTokenUrlKey] = "new"
		c, err := InitKeyProtect(config)
		assert.NoError(t, err)
		assert.Equal(t, "new", c.Config.TokenURL)
	})
}

// TestIBMKeyProtectClientCredentials checks that the service API key, kept out of the connection
// details, still reaches the IAM token endpoint when a key is fetched.
func TestIBMKeyProtectClientCredentials(t *testing.T) {
	ctx := t.Context()
	ns := "rook-ceph"

	// The IAM token endpoint records the API key it is given, and the Key Protect endpoint returns
	// the key "key", base64 encoded.
	apiKeys := make(chan string, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/identity/token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		select {
		case apiKeys <- r.PostForm.Get("apikey"):
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"access_token":"access","refresh_token":"refresh","token_type":"Bearer","expires_in":3600,"expiration":%d}`, time.Now().Add(time.Hour).Unix())
	})
	mux.HandleFunc("/api/v2/keys/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"metadata":{"collectionType":"application/vnd.ibm.kms.key+json","collectionTotal":1},"resources":[{"id":"key-id","payload":"a2V5"}]}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	// The token request completes before GetSecret returns, so its API key is already queued
	receivedAPIKey := func() string {
		select {
		case apiKey := <-apiKeys:
			return apiKey
		default:
			return ""
		}
	}

	clusterdContext := &clusterd.Context{Clientset: test.New(t, 3)}
	tokenSecret := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "ibm-token", Namespace: ns},
		Data:       map[string][]byte{IbmKeyProtectServiceApiKey: []byte("token-secret-api-key")},
	}
	_, err := clusterdContext.Clientset.CoreV1().Secrets(ns).Create(ctx, tokenSecret, metav1.CreateOptions{})
	require.NoError(t, err)

	newConfig := func(tokenSecretName string) *Config {
		clusterSpec := &cephv1.ClusterSpec{Security: cephv1.ClusterSecuritySpec{KeyManagementService: cephv1.KeyManagementServiceSpec{
			ConnectionDetails: map[string]string{
				Provider:                   TypeIBM,
				IbmKeyProtectInstanceIdKey: "instance-id",
				IbmKeyProtectBaseUrlKey:    server.URL,
				IbmKeyProtectTokenUrlKey:   server.URL,
			},
			TokenSecretName: tokenSecretName,
		}}}
		return NewConfig(clusterdContext, clusterSpec, &cephclient.ClusterInfo{Namespace: ns, Context: ctx})
	}

	t.Run("api key read from the token Secret", func(t *testing.T) {
		c := newConfig("ibm-token")
		connectionDetails := maps.Clone(c.clusterSpec.Security.KeyManagementService.ConnectionDetails)

		value, err := c.GetSecret("pvc")
		require.NoError(t, err)
		assert.Equal(t, "a2V5", value)
		assert.Equal(t, "token-secret-api-key", receivedAPIKey())
		assert.Equal(t, connectionDetails, c.clusterSpec.Security.KeyManagementService.ConnectionDetails)
	})

	t.Run("api key set on the config", func(t *testing.T) {
		c := newConfig("")
		// #nosec G101 -- this is a test fixture, not real credentials
		c.Credentials = map[string]string{IbmKeyProtectServiceApiKey: "config-api-key"}
		connectionDetails := maps.Clone(c.clusterSpec.Security.KeyManagementService.ConnectionDetails)

		value, err := c.GetSecret("pvc")
		require.NoError(t, err)
		assert.Equal(t, "a2V5", value)
		assert.Equal(t, "config-api-key", receivedAPIKey())
		assert.Equal(t, connectionDetails, c.clusterSpec.Security.KeyManagementService.ConnectionDetails)
	})
}

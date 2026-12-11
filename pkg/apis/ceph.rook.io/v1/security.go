/*
Copyright 2020 The Rook Authors. All rights reserved.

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

package v1

import (
	"strings"

	"github.com/hashicorp/vault/api"
	"github.com/libopenstorage/secrets"
	"github.com/libopenstorage/secrets/vault"
)

var VaultTLSConnectionDetails = []string{api.EnvVaultCACert, api.EnvVaultClientCert, api.EnvVaultClientKey}

// KMSConnectionDetailsKeys lists the KeyManagementServiceSpec.ConnectionDetails keys that the CRDs
// accept: the keys that Rook and its KMS clients read, and a few that they do not. The XValidation
// rules on ConnectionDetails repeat this list because a kubebuilder marker cannot refer to a Go
// value; unit tests check that the generated CRDs and the documentation match it.
var KMSConnectionDetailsKeys = []string{
	"KMS_PROVIDER",

	// Vault
	"VAULT_ADDR",
	"VAULT_BACKEND_PATH",
	"VAULT_BACKEND",
	"VAULT_SECRET_ENGINE",
	"VAULT_TRANSIT_BACKEND_PATH",
	"VAULT_NAMESPACE",
	"VAULT_TLS_SERVER_NAME",
	"VAULT_AUTH_METHOD",
	"VAULT_AUTH_KUBERNETES_ROLE",
	"VAULT_AUTH_MOUNT_PATH",
	"VAULT_AUTH_KUBERNETES_TOKEN_PATH",
	"VAULT_CACERT",
	"VAULT_CLIENT_CERT",
	"VAULT_CLIENT_KEY",
	"VAULT_CACERT_BYTES",
	"VAULT_SKIP_VERIFY",
	"VAULT_CLIENT_TIMEOUT",
	"VAULT_MAX_RETRIES",
	"VAULT_RATE_LIMIT",
	"VAULT_SRV_LOOKUP",
	"VAULT_WRAP_TTL",
	"VAULT_DISABLE_REDIRECTS",
	"VAULT_AGENT_ADDR",
	"VAULT_HTTP_PROXY",
	"VAULT_PROXY_ADDR",

	// Azure Key Vault
	"AZURE_VAULT_URL",
	"AZURE_CLIENT_ID",
	"AZURE_TENANT_ID",
	"AZURE_CERT_SECRET_NAME",
	"AZURE_ENVIRONMENT",

	// IBM Key Protect
	"IBM_KP_SERVICE_INSTANCE_ID",
	"IBM_KP_BASE_URL",
	"IBM_KP_TOKEN_URL",

	// KMIP
	"KMIP_ENDPOINT",
	"TLS_SERVER_NAME",
	"READ_TIMEOUT",
	"WRITE_TIMEOUT",

	// Accepted but not read by Rook, so that tools which copy one KMS configuration into several
	// resources keep working. None of them holds a credential: the *_SECRET_NAME keys name Secrets.
	"KMS_SERVICE_NAME",
	"IBM_KP_SECRET_NAME",
	"KMIP_SECRET_NAME",
	"VAULT_RGW_AUTH_METHOD",
	"VAULT_RGW_ROLE",
	"VAULT_RGW_AUTH_MOUNT_PATH",
	"VAULT_RGW_AGENT_ADDR",
}

// KMSConnectionDetailsURLKeys lists the KMSConnectionDetailsKeys whose values are URLs or
// host:port addresses. The CRDs reject user information in them, one XValidation rule per key.
var KMSConnectionDetailsURLKeys = []string{
	"VAULT_ADDR",
	"VAULT_AGENT_ADDR",
	"VAULT_HTTP_PROXY",
	"VAULT_PROXY_ADDR",
	"VAULT_RGW_AGENT_ADDR",
	"AZURE_VAULT_URL",
	"IBM_KP_BASE_URL",
	"IBM_KP_TOKEN_URL",
	"KMIP_ENDPOINT",
}

// IsEnabled returns whether a KMS is configured
func (kms *KeyManagementServiceSpec) IsEnabled() bool {
	return len(kms.ConnectionDetails) != 0
}

// IsTokenAuthEnabled returns whether KMS token auth is enabled
func (kms *KeyManagementServiceSpec) IsTokenAuthEnabled() bool {
	return kms.TokenSecretName != ""
}

// IsK8sAuthEnabled returns whether KMS Kubernetes auth is enabled
func (kms *KeyManagementServiceSpec) IsK8sAuthEnabled() bool {
	return getParam(kms.ConnectionDetails, vault.AuthMethod) == vault.AuthMethodKubernetes && kms.TokenSecretName == ""
}

// IsAgentAuthEnabled returns whether Vault Agent auth is enabled
func (kms *KeyManagementServiceSpec) IsAgentAuthEnabled() bool {
	return getParam(kms.ConnectionDetails, vault.AuthMethod) == "agent" && kms.TokenSecretName == ""
}

// IsVaultKMS returns whether Vault KMS is configured
func (kms *KeyManagementServiceSpec) IsVaultKMS() bool {
	return getParam(kms.ConnectionDetails, "KMS_PROVIDER") == secrets.TypeVault
}

func (kms *KeyManagementServiceSpec) IsAzureMS() bool {
	return getParam(kms.ConnectionDetails, "KMS_PROVIDER") == secrets.TypeAzure
}

// IsIBMKeyProtectKMS returns whether IBM Key Protect KMS is configured
func (kms *KeyManagementServiceSpec) IsIBMKeyProtectKMS() bool {
	return getParam(kms.ConnectionDetails, "KMS_PROVIDER") == "ibmkeyprotect"
}

// IsKMIPKMS returns whether KMIP KMS is configured
func (kms *KeyManagementServiceSpec) IsKMIPKMS() bool {
	return getParam(kms.ConnectionDetails, "KMS_PROVIDER") == "kmip"
}

// IsTLSEnabled returns whether KMS TLS details are configured
func (kms *KeyManagementServiceSpec) IsTLSEnabled() bool {
	for _, tlsOption := range VaultTLSConnectionDetails {
		tlsSecretName := getParam(kms.ConnectionDetails, tlsOption)
		if tlsSecretName != "" {
			return true
		}
	}
	return false
}

// getParam returns the value of the KMS config option
func getParam(kmsConfig map[string]string, param string) string {
	if val, ok := kmsConfig[param]; ok && val != "" {
		return strings.TrimSpace(val)
	}
	return ""
}

// KnownCephxKeyTypes is the list of CephX key types known to Rook. This isn't used for input
// validation (that is covered by CRD enums), but instead for allowing Rook to tell Ceph to allow
// the full list of key types, when needed.
// Developers should ensure the last item in the list should be the preferred key type.
var KnownCephxKeyTypes = []CephxKeyType{
	CephxKeyTypeAes,
	CephxKeyTypeAes256k,
}

// PreferredCephxKeytype returns Rook's preferred key type.
func PreferredCephxKeyType() CephxKeyType {
	return KnownCephxKeyTypes[len(KnownCephxKeyTypes)-1]
}

// KeyTypesListToArgString turns a list of key types into a value compatible with auth_allowed_ciphers.
func KeyTypesListToArgString(types []CephxKeyType) string {
	if len(types) == 0 {
		return ""
	}
	var o strings.Builder
	o.WriteString(string(types[0]))
	for i := 1; i < len(types); i++ {
		o.WriteString("," + string(types[i])) // ceph docs show comma-space separation
	}
	return o.String()
}

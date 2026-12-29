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

package kms

import (
	"context"
	"encoding/base64"
	"maps"
	"os"
	"strings"

	"github.com/coreos/pkg/capnslog"
	"github.com/hashicorp/vault/api"
	"github.com/libopenstorage/secrets"
	"github.com/libopenstorage/secrets/vault"
	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	v1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// Provider is the config name for the KMS provider type
	Provider = "KMS_PROVIDER"
)

var (
	logger                        = capnslog.NewPackageLogger("github.com/rook/rook", "op-kms")
	kmsMandatoryConnectionDetails = []string{Provider}
)

// Config is the generic configuration for the KMS
type Config struct {
	Provider    string
	context     *clusterd.Context
	clusterSpec *cephv1.ClusterSpec
	ClusterInfo *cephclient.ClusterInfo
	// Credentials are merged into a copy of the connection details to build an IBM Key Protect or
	// KMIP client, so the connection details are left without them. When nil and the KMS uses
	// token auth, they are read from the token Secret each time a client is built.
	Credentials map[string]string
}

// NewConfig returns the selected KMS
func NewConfig(context *clusterd.Context, clusterSpec *cephv1.ClusterSpec, clusterInfo *cephclient.ClusterInfo) *Config {
	config := &Config{
		context:     context,
		ClusterInfo: clusterInfo,
		clusterSpec: clusterSpec,
	}

	Provider := clusterSpec.Security.KeyManagementService.ConnectionDetails[Provider]
	switch Provider {
	case "":
		config.Provider = secrets.TypeK8s
	case secrets.TypeVault:
		config.Provider = secrets.TypeVault
	case TypeIBM:
		config.Provider = TypeIBM
	case TypeKMIP:
		config.Provider = TypeKMIP
	case secrets.TypeAzure:
		config.Provider = secrets.TypeAzure
	default:
		logger.Errorf("unsupported kms type %q", Provider)
	}

	return config
}

// PutSecret writes an encrypted key in a KMS
func (c *Config) PutSecret(secretName, secretValue string) error {
	// If Kubernetes Secret KMS is selected (default)
	if c.IsK8s() {
		// Store the secret in Kubernetes Secrets
		err := c.storeSecretInKubernetes(secretName, secretValue)
		if err != nil {
			return errors.Wrap(err, "failed to store secret in kubernetes secret")
		}
	}
	if c.IsVault() {
		// Store the secret in Vault
		v, err := InitVault(c.ClusterInfo.Context, c.context, c.ClusterInfo.Namespace, c.clusterSpec.Security.KeyManagementService.ConnectionDetails)
		if err != nil {
			return errors.Wrap(err, "failed to init vault kms")
		}
		k := buildVaultKeyContext(c.clusterSpec.Security.KeyManagementService.ConnectionDetails)
		err = putSecret(v, GenerateOSDEncryptionSecretName(secretName), secretValue, k)
		if err != nil {
			return errors.Wrap(err, "failed to put secret in vault")
		}
	}
	if c.IsIBMKeyProtect() {
		kpClient, err := c.initKeyProtect()
		if err != nil {
			return errors.Wrap(err, "failed to init ibm key protect")
		}

		// Create the key if not present
		keyAlias := []string{secretName}
		alreadyExists, err := kpClient.createImportedKeyWithAliases(c.ClusterInfo.Context, secretName, secretValue, keyAlias)
		if err != nil {
			return errors.Wrap(err, "failed to put secret in ibm key protect")
		}
		if alreadyExists {
			logger.Debugf("key %q already exists", secretName)
			return nil
		}
	}
	if c.IsKMIP() {
		_, err := c.getKubernetesSecret(secretName)
		if err == nil {
			// if error is nil, secret exists, just return nil.
			return nil
		}
		// if error is not found, continue with creation.
		if !kerrors.IsNotFound(err) {
			return errors.Wrapf(err, "failed to check secret exists for %q", secretName)
		}

		kmip, err := c.initKMIP()
		if err != nil {
			return errors.Wrap(err, "failed to init kmip")
		}

		// register the key with kmip server.
		uniqueIdentifier, err := kmip.registerKey(secretName, secretValue)
		if err != nil {
			return errors.Wrap(err, "failed to register secret in kmip")
		}
		// store the uniqueIdentifier in Kubernetes Secret.
		err = c.storeSecretInKubernetes(secretName, uniqueIdentifier)
		if err != nil {
			return errors.Wrap(err, "failed to store unique identifier in kubernetes secret")
		}
	}

	if c.IsAzure() {
		v, err := InitAzure(c.ClusterInfo.Context, c.context, c.ClusterInfo.Namespace, c.clusterSpec.Security.KeyManagementService.ConnectionDetails)
		if err != nil {
			return errors.Wrap(err, "failed to init azure key vault")
		}
		err = putSecret(v, GenerateOSDEncryptionSecretName(secretName), secretValue, map[string]string{})
		if err != nil {
			return errors.Wrap(err, "failed to put secret in azure key vault")
		}
	}

	return nil
}

// GetSecret returns an encrypted key from a KMS
func (c *Config) GetSecret(secretName string) (string, error) {
	var value string

	switch {
	case c.IsK8s():
		value, err := c.getKubernetesSecret(secretName)
		if err != nil {
			return "", errors.Wrap(err, "failed to get secret from kubernetes secret")
		}
		return value, nil

	case c.IsVault():
		v, err := InitVault(c.ClusterInfo.Context, c.context, c.ClusterInfo.Namespace, c.clusterSpec.Security.KeyManagementService.ConnectionDetails)
		if err != nil {
			return "", errors.Wrap(err, "failed to init vault")
		}

		k := buildVaultKeyContext(c.clusterSpec.Security.KeyManagementService.ConnectionDetails)
		value, err = getSecret(v, GenerateOSDEncryptionSecretName(secretName), k)
		if err != nil {
			return "", errors.Wrap(err, "failed to get secret from vault")
		}
		return value, nil

	case c.IsIBMKeyProtect():
		kpClient, err := c.initKeyProtect()
		if err != nil {
			return "", errors.Wrap(err, "failed to init ibm key protect")
		}
		keyObject, err := kpClient.getKey(c.ClusterInfo.Context, secretName)
		if err != nil {
			return "", errors.Wrap(err, "failed to get secret from ibm key protect")
		}
		if keyObject.Payload == nil {
			return "", errors.Errorf("ibm key protect key %q has no payload", secretName)
		}
		// The v2 SDK auto-decodes the base64 payload into bytes; re-encode it to preserve the
		// base64-encoded value that was originally stored.
		value = base64.StdEncoding.EncodeToString(*keyObject.Payload)
		return value, nil

	case c.IsKMIP():
		uniqueIdentifier, err := c.getKubernetesSecret(secretName)
		if err != nil {
			return "", errors.Wrap(err, "failed to get unique id")
		}

		kmip, err := c.initKMIP()
		if err != nil {
			return "", errors.Wrap(err, "failed to init kmip")
		}

		value, err = kmip.getKey(uniqueIdentifier)
		if err != nil {
			return "", errors.Wrap(err, "failed to get key from kmip")
		}
		return value, nil

	case c.IsAzure():
		v, err := InitAzure(c.ClusterInfo.Context, c.context, c.ClusterInfo.Namespace, c.clusterSpec.Security.KeyManagementService.ConnectionDetails)
		if err != nil {
			return "", errors.Wrap(err, "failed to init azure key vault")
		}
		value, err = getSecret(v, GenerateOSDEncryptionSecretName(secretName), map[string]string{})
		if err != nil {
			return "", errors.Wrap(err, "failed to get secret from azure key vault")
		}
		return value, nil
	}

	return value, nil
}

// UpdateSecret updates the encrypted key in a KMS
func (c *Config) UpdateSecret(secretName, secretValue string) error {
	// If Kubernetes Secret KMS is selected (default)
	if c.IsK8s() {
		// Update the secret in Kubernetes Secrets
		err := c.updateSecretInKubernetes(secretName, secretValue)
		if err != nil {
			return errors.Wrap(err, "failed to update secret in kubernetes secret")
		}

		return nil
	}
	if c.IsVault() {
		// Store the secret in Vault
		v, err := InitVault(c.ClusterInfo.Context, c.context, c.ClusterInfo.Namespace, c.clusterSpec.Security.KeyManagementService.ConnectionDetails)
		if err != nil {
			return errors.Wrap(err, "failed to init vault kms")
		}
		k := buildVaultKeyContext(c.clusterSpec.Security.KeyManagementService.ConnectionDetails)
		// Build Secret
		secretName = GenerateOSDEncryptionSecretName(secretName)
		data := make(map[string]any)
		data[secretName] = secretValue

		_, err = v.PutSecret(secretName, data, k)
		if err != nil {
			return errors.Wrapf(err, "failed to put secret %q in vault kms", secretName)
		}

		return nil
	}

	return errors.Errorf("update secret is not supported for the %q KMS", c.Provider)
}

// DeleteSecret deletes an encrypted key from a KMS
func (c *Config) DeleteSecret(secretName string) error {
	if c.IsVault() {
		// Store the secret in Vault
		v, err := InitVault(c.ClusterInfo.Context, c.context, c.ClusterInfo.Namespace, c.clusterSpec.Security.KeyManagementService.ConnectionDetails)
		if err != nil {
			return errors.Wrap(err, "failed to delete secret in vault")
		}

		k := buildVaultKeyContext(c.clusterSpec.Security.KeyManagementService.ConnectionDetails)

		// Force removal of all the versions of the secret on K/V version 2
		k[secrets.DestroySecret] = "true"

		err = deleteSecret(v, GenerateOSDEncryptionSecretName(secretName), k)
		if err != nil {
			return errors.Wrap(err, "failed to delete secret in vault")
		}
	}
	if c.IsIBMKeyProtect() {
		kpClient, err := c.initKeyProtect()
		if err != nil {
			return errors.Wrap(err, "failed to init ibm key protect")
		}

		// We use context.TODO() since the clusterInfo context has been cancelled by the CephCluster's
		// deletion event
		ctx := context.TODO()

		// Fetch the key to get the ID
		key, err := kpClient.getKey(ctx, secretName)
		if err != nil {
			return errors.Wrap(err, "failed to get secret in ibm key protect")
		}
		if key.ID == nil {
			return errors.Errorf("ibm key protect key %q has no ID", secretName)
		}

		// DeleteKey does not support deleting a secret with the alias name so we must use the ID
		// After you delete a key, the key transitions to the Destroyed state. Any data encrypted by
		// keys in this state is no longer accessible. Metadata that is associated with the key,
		// such as the key's deletion date, is kept in the Key Protect database. Destroyed keys can
		// be recovered after up to 30 days or their expiration date, whichever is sooner. After 30
		// days, keys can no longer be recovered, and become eligible to be purged after 90 days, a
		// process that shreds the key material and makes its metadata inaccessible.
		err = kpClient.deleteKey(ctx, *key.ID)
		if err != nil {
			return errors.Wrap(err, "failed to delete secret in ibm key protect")
		}
	}
	if c.IsKMIP() {
		uniqueIdentifier, err := c.getKubernetesSecret(secretName)
		if err != nil {
			return errors.Wrap(err, "failed to get unique id")
		}
		kmip, err := c.initKMIP()
		if err != nil {
			return errors.Wrap(err, "failed to init kmip")
		}

		err = kmip.deleteKey(uniqueIdentifier)
		if err != nil {
			return errors.Wrap(err, "failed to delete key with kmip")
		}
	}

	if c.IsAzure() {
		v, err := InitAzure(c.ClusterInfo.Context, c.context, c.ClusterInfo.Namespace, c.clusterSpec.Security.KeyManagementService.ConnectionDetails)
		if err != nil {
			return errors.Wrap(err, "failed to init azure key vault")
		}
		err = deleteSecret(v, GenerateOSDEncryptionSecretName(secretName), map[string]string{})
		if err != nil {
			return errors.Wrap(err, "failed to delete secret from azure key vault")
		}

	}

	return nil
}

// GetParam returns the value of the KMS config option
func GetParam(kmsConfig map[string]string, param string) string {
	if val, ok := kmsConfig[param]; ok && val != "" {
		return strings.TrimSpace(val)
	}
	return ""
}

// ValidateConnectionDetails validates mandatory KMS connection details. Credentials read from the
// token Secret are validated but not added to kms.ConnectionDetails.
func ValidateConnectionDetails(ctx context.Context, clusterdContext *clusterd.Context, kms *cephv1.KeyManagementServiceSpec, ns string) error {
	// Lookup mandatory connection details
	for _, config := range kmsMandatoryConnectionDetails {
		if GetParam(kms.ConnectionDetails, config) == "" {
			return errors.Errorf("failed to validate kms config %q. cannot be empty", config)
		}
	}

	// A token must be specified if token-auth is used for KMS other than Azure
	if !kms.IsAzureMS() {
		if !kms.IsK8sAuthEnabled() && !kms.IsAgentAuthEnabled() && kms.TokenSecretName == "" {
			if !kms.IsTokenAuthEnabled() {
				return errors.New("failed to validate kms configuration (missing token in spec)")
			}
		}
	}

	// KMS provider must be specified
	provider := GetParam(kms.ConnectionDetails, Provider)

	// Credentials from the token Secret are validated with the connection details in a merged copy
	details := kms.ConnectionDetails

	// Validate potential token Secret presence
	if kms.IsTokenAuthEnabled() {
		kmsToken, err := clusterdContext.Clientset.CoreV1().Secrets(ns).Get(ctx, kms.TokenSecretName, metav1.GetOptions{})
		if err != nil {
			return errors.Wrapf(err, "failed to fetch kms token secret %q", kms.TokenSecretName)
		}

		switch provider {
		case secrets.TypeVault:
			// Check for empty token
			token, ok := kmsToken.Data[KMSTokenSecretNameKey]
			if !ok || len(token) == 0 {
				return errors.Errorf("failed to read k8s kms secret %q key %q (not found or empty)", KMSTokenSecretNameKey, kms.TokenSecretName)
			}

			// Set the env variable
			err = os.Setenv(api.EnvVaultToken, string(token))
			if err != nil {
				return errors.Wrap(err, "failed to set vault kms token to an env var")
			}

		case TypeIBM, TypeKMIP:
			credentials, err := credentialsFromTokenSecret(provider, kmsToken)
			if err != nil {
				return err
			}
			details = mergeConnectionDetails(kms.ConnectionDetails, credentials)
		}
	}

	// Validate KMS provider connection details for each provider
	switch provider {
	case secrets.TypeVault:
		err := validateVaultConnectionDetails(ctx, clusterdContext, ns, kms.ConnectionDetails)
		if err != nil {
			return errors.Wrap(err, "failed to validate vault connection details")
		}

		secretEngine := kms.ConnectionDetails[VaultSecretEngineKey]
		switch secretEngine {
		case VaultKVSecretEngineKey:
			// Append Backend Version if not already present
			if GetParam(kms.ConnectionDetails, vault.VaultBackendKey) == "" {
				backendVersion, err := BackendVersion(ctx, clusterdContext, ns, kms.ConnectionDetails)
				if err != nil {
					return errors.Wrap(err, "failed to get backend version")
				}
				kms.ConnectionDetails[vault.VaultBackendKey] = backendVersion
			}
		}

	case TypeIBM:
		for _, config := range kmsIBMKeyProtectMandatoryConnectionDetails {
			if GetParam(details, config) == "" {
				return errors.Errorf("failed to validate kms config %q. cannot be empty", config)
			}
		}

	case TypeKMIP:
		for _, config := range kmsKMIPMandatoryConnectionDetails {
			if GetParam(details, config) == "" {
				return errors.Errorf("failed to validate kms config %q. cannot be empty", config)
			}
		}

	case secrets.TypeAzure:
		for _, config := range kmsAzureManadatoryConnectionDetails {
			if GetParam(kms.ConnectionDetails, config) == "" {
				return errors.Errorf("failed to validate kms config %q. cannot be empty", config)
			}
		}

	default:
		return errors.Errorf("failed to validate kms provider connection details (provider %q not supported)", provider)
	}

	return nil
}

// credentialsFromTokenSecret returns the client credentials that the provider reads from the KMS
// token Secret, failing if any of them is missing or empty.
func credentialsFromTokenSecret(provider string, tokenSecret *v1.Secret) (map[string]string, error) {
	var keys []string
	switch provider {
	case TypeIBM:
		keys = kmsIBMKeyProtectMandatoryTokenDetails
	case TypeKMIP:
		keys = kmsKMIPMandatoryTokenDetails
	}

	credentials := make(map[string]string, len(keys))
	for _, key := range keys {
		v, ok := tokenSecret.Data[key]
		if !ok || len(v) == 0 {
			return nil, errors.Errorf("failed to read k8s kms secret %q key %q (not found or empty)", key, tokenSecret.Name)
		}
		credentials[key] = strings.TrimSuffix(strings.TrimSpace(string(v)), "\n")
	}

	return credentials, nil
}

// mergeConnectionDetails returns a new map of the connection details overlaid with the
// credentials, leaving both arguments unmodified.
func mergeConnectionDetails(connectionDetails, credentials map[string]string) map[string]string {
	merged := make(map[string]string, len(connectionDetails)+len(credentials))
	maps.Copy(merged, connectionDetails)
	maps.Copy(merged, credentials)
	return merged
}

// clientConnectionDetails returns the connection details merged with the credentials, for
// building an IBM Key Protect or KMIP client.
func (c *Config) clientConnectionDetails() (map[string]string, error) {
	kmsSpec := &c.clusterSpec.Security.KeyManagementService
	credentials := c.Credentials
	if credentials == nil && kmsSpec.IsTokenAuthEnabled() {
		tokenSecret, err := c.context.Clientset.CoreV1().Secrets(c.ClusterInfo.Namespace).Get(c.ClusterInfo.Context, kmsSpec.TokenSecretName, metav1.GetOptions{})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to fetch kms token secret %q", kmsSpec.TokenSecretName)
		}
		credentials, err = credentialsFromTokenSecret(c.Provider, tokenSecret)
		if err != nil {
			return nil, err
		}
	}

	return mergeConnectionDetails(kmsSpec.ConnectionDetails, credentials), nil
}

// SetTokenToEnvVar sets a KMS token as an env variable
func SetTokenToEnvVar(ctx context.Context, clusterdContext *clusterd.Context, tokenSecretName, provider, namespace string) error {
	// Get the secret containing the kms token
	kmsToken, err := clusterdContext.Clientset.CoreV1().Secrets(namespace).Get(ctx, tokenSecretName, metav1.GetOptions{})
	if err != nil {
		return errors.Wrapf(err, "failed to fetch kms token secret %q", tokenSecretName)
	}

	// We set the token as an env variable, the secrets lib will pick it up
	var key, value string
	switch provider {
	case secrets.TypeVault:
		key = api.EnvVaultToken
		value = string(kmsToken.Data[KMSTokenSecretNameKey])
	default:
		logger.Debugf("unknown provider %q return nil", provider)
		return nil
	}

	// Set the env variable
	err = os.Setenv(key, value)
	if err != nil {
		return errors.Wrap(err, "failed to set kms token to an env var")
	}

	return nil
}

func putSecret(v secrets.Secrets, secretName, secretValue string, keyContext map[string]string) error {
	// First we must see if the key entry already exists, if it does we do nothing
	key, err := getSecret(v, secretName, keyContext)
	if err != nil && err != secrets.ErrInvalidSecretId && err != secrets.ErrSecretNotFound {
		return errors.Wrapf(err, "failed to get secret %q in kms", secretName)
	}
	if key != "" {
		logger.Debugf("key %q already exists in kms!", secretName)
		if key != secretValue {
			logger.Errorf("value for secret %q is not expected to be changed", secretName)
		}
		return nil
	}

	// Build Secret
	data := make(map[string]any)
	data[secretName] = secretValue

	//nolint:gosec // Write the encryption key in Vault
	_, err = v.PutSecret(secretName, data, keyContext)
	if err != nil {
		return errors.Wrapf(err, "failed to put secret %q in kms", secretName)
	}

	return nil
}

func getSecret(v secrets.Secrets, secretName string, keyContext map[string]string) (string, error) {
	//nolint:gosec // Write the encryption key in Vault
	s, _, err := v.GetSecret(secretName, keyContext)
	if err != nil {
		return "", err
	}

	return s[secretName].(string), nil
}

func deleteSecret(v secrets.Secrets, secretName string, keyContext map[string]string) error {
	//nolint:gosec // Write the encryption key in Vault
	err := v.DeleteSecret(secretName, keyContext)
	if err != nil {
		return errors.Wrapf(err, "failed to delete secret %q in vault", secretName)
	}

	return nil
}

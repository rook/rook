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
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/vault/api"
	"github.com/libopenstorage/secrets/azure"
	"github.com/libopenstorage/secrets/vault"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

const (
	crdsPath   = "../../../../../deploy/examples/crds.yaml"
	kmsDocPath = "../../../../../Documentation/Storage-Configuration/Advanced/key-management-system.md"
)

// connectionDetailsSchemas are the places a KeyManagementServiceSpec appears in the generated CRDs.
var connectionDetailsSchemas = []struct {
	crd  string
	path []string
}{
	{"cephclusters.ceph.rook.io", []string{"spec", "security", "kms", "connectionDetails"}},
	{"cephobjectstores.ceph.rook.io", []string{"spec", "security", "kms", "connectionDetails"}},
	{"cephobjectstores.ceph.rook.io", []string{"spec", "security", "s3", "connectionDetails"}},
}

func loadCRDs(t *testing.T) map[string]apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	raw, err := os.ReadFile(crdsPath)
	require.NoError(t, err)

	crds := map[string]apiextensionsv1.CustomResourceDefinition{}
	for doc := range strings.SplitSeq(string(raw), "\n---\n") {
		var crd apiextensionsv1.CustomResourceDefinition
		require.NoError(t, yaml.Unmarshal([]byte(doc), &crd))
		if crd.Kind == "CustomResourceDefinition" {
			crds[crd.Name] = crd
		}
	}
	return crds
}

func connectionDetailsSchema(t *testing.T, crd apiextensionsv1.CustomResourceDefinition, path []string) apiextensionsv1.JSONSchemaProps {
	t.Helper()
	require.Len(t, crd.Spec.Versions, 1)
	props := *crd.Spec.Versions[0].Schema.OpenAPIV3Schema
	for _, p := range path {
		child, ok := props.Properties[p]
		require.True(t, ok, "%s: no property %q", crd.Name, p)
		props = child
	}
	return props
}

// docKeyLists returns the keys of each Markdown list in the documentation's "Supported connection
// details" section, in order. Only an item that is a single code span counts as a key, so group
// items such as "* Vault:" are skipped and the keys nested under them belong to the same list. A
// list ends at the first line that is neither an item, a blank line, nor an indented continuation.
func docKeyLists(t *testing.T) [][]string {
	t.Helper()
	raw, err := os.ReadFile(kmsDocPath)
	require.NoError(t, err)
	_, section, found := strings.Cut(string(raw), "\n## Supported connection details\n")
	require.True(t, found)
	section, _, _ = strings.Cut(section, "\n## ")

	itemRE := regexp.MustCompile(`^ *\* (.*)$`)
	keyRE := regexp.MustCompile("^`([A-Z][A-Z0-9_]*)`$")
	var lists [][]string
	inList := false
	for line := range strings.Lines(section) {
		line = strings.TrimSuffix(line, "\n")
		if m := itemRE.FindStringSubmatch(line); m != nil {
			if !inList {
				lists = append(lists, nil)
				inList = true
			}
			if k := keyRE.FindStringSubmatch(m[1]); k != nil {
				lists[len(lists)-1] = append(lists[len(lists)-1], k[1])
			}
			continue
		}
		if line != "" && !strings.HasPrefix(line, " ") {
			inList = false
		}
	}
	return lists
}

func TestConnectionDetailsCRDAllowlist(t *testing.T) {
	crds := loadCRDs(t)
	listRE := regexp.MustCompile(`\[('[A-Z0-9_]+'(?:, '[A-Z0-9_]+')*)\]`)

	for _, c := range connectionDetailsSchemas {
		props := connectionDetailsSchema(t, crds[c.crd], c.path)
		name := c.crd + " " + strings.Join(c.path, ".")

		t.Run(name+": the allowlist rule lists exactly cephv1.KMSConnectionDetailsKeys", func(t *testing.T) {
			require.NotEmpty(t, props.XValidations)
			rule := props.XValidations[0]
			for _, expr := range []string{rule.Rule, rule.MessageExpression} {
				m := listRE.FindStringSubmatch(expr)
				require.NotNil(t, m, "no key list in %q", expr)
				var keys []string
				for k := range strings.SplitSeq(m[1], ", ") {
					keys = append(keys, strings.Trim(k, "'"))
				}
				assert.Equal(t, cephv1.KMSConnectionDetailsKeys, keys)
			}
		})

		t.Run(name+": each URL key has a rule rejecting user information", func(t *testing.T) {
			require.Len(t, props.XValidations, 1+len(cephv1.KMSConnectionDetailsURLKeys))
			for i, k := range cephv1.KMSConnectionDetailsURLKeys {
				rule := props.XValidations[i+1]
				assert.Equal(t, k+" must not contain user information", rule.Message)
				assert.Contains(t, rule.Rule, "!('"+k+"' in self)")
				assert.Contains(t, rule.Rule, "self['"+k+"'].matches('^[^/?#]*(:/+[^/?#]*)?@')")
			}
		})

		// The unchanged-from-old clause lets a resource whose map already holds another key keep
		// being updated, status updates included. Without maxProperties the allowlist rule exceeds
		// the API server's CEL cost limit.
		t.Run(name+": every rule starts with the unchanged-map clause and sets optionalOldSelf, and maxProperties fits the allowlist", func(t *testing.T) {
			for _, rule := range props.XValidations {
				assert.True(t, strings.HasPrefix(rule.Rule, "(oldSelf.hasValue() && oldSelf.value() == self) || "), rule.Rule)
				require.NotNil(t, rule.OptionalOldSelf, rule.Rule)
				assert.True(t, *rule.OptionalOldSelf, rule.Rule)
			}
			require.NotNil(t, props.MaxProperties)
			assert.GreaterOrEqual(t, *props.MaxProperties, int64(len(cephv1.KMSConnectionDetailsKeys)))
		})
	}

	t.Run("the URL keys are allowed keys", func(t *testing.T) {
		for _, k := range cephv1.KMSConnectionDetailsURLKeys {
			assert.Contains(t, cephv1.KMSConnectionDetailsKeys, k)
		}
	})

	t.Run("the documentation lists exactly cephv1.KMSConnectionDetailsKeys, then exactly cephv1.KMSConnectionDetailsURLKeys", func(t *testing.T) {
		lists := docKeyLists(t)
		require.Len(t, lists, 2)
		assert.ElementsMatch(t, cephv1.KMSConnectionDetailsKeys, lists[0], "accepted keys")
		assert.ElementsMatch(t, cephv1.KMSConnectionDetailsURLKeys, lists[1], "address keys")
	})

	t.Run("the keys this package reads from connectionDetails are allowed", func(t *testing.T) {
		read := []string{
			Provider,
			api.EnvVaultAddress, api.EnvVaultNamespace, api.EnvVaultSkipVerify, api.EnvVaultTLSServerName,
			api.EnvVaultAgentAddr,
			vault.VaultBackendPathKey, vault.VaultBackendKey, VaultSecretEngineKey, VaultTransitBackendPathKey,
			vault.AuthMethod, vault.AuthKubernetesRole, vault.AuthMountPath, vault.AuthKubernetesTokenPath,
			azure.AzureVaultURL, azure.AzureClientID, azure.AzureTenantID, azure.AzureEnviornment, azureClientCertSecretName,
			IbmKeyProtectInstanceIdKey, IbmKeyProtectBaseUrlKey, IbmKeyProtectTokenUrlKey,
			kmipEndpoint, kmipTLSServerName, kmipReadTimeOut, kmipWriteTimeOut,
		}
		read = append(read, cephv1.VaultTLSConnectionDetails...)
		for _, k := range read {
			assert.Contains(t, cephv1.KMSConnectionDetailsKeys, k)
		}
	})

	t.Run("keys that Rook does not take from connectionDetails are not allowed", func(t *testing.T) {
		for _, k := range []string{
			api.EnvVaultCAPath, // rejected by validateVaultConnectionDetails
			api.EnvVaultToken,
			api.EnvVaultHeaders,
			api.EnvVaultMFA,
			vault.AuthAppRoleRoleID,
			vault.AuthAppRoleSecretID,
			azure.AzureClientSecret,
			azure.AzureClientCertPassword,
			azure.AzureClientCertPath,
			IbmKeyProtectServiceApiKey,
			KmipCACert,
			KmipClientCert,
			KmipClientKey,
		} {
			assert.NotContains(t, cephv1.KMSConnectionDetailsKeys, k)
		}
	})
}

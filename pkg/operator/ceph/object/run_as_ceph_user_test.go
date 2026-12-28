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

	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	clienttest "github.com/rook/rook/pkg/daemon/ceph/client/test"
	cephconfig "github.com/rook/rook/pkg/operator/ceph/config"
	"github.com/rook/rook/pkg/operator/ceph/controller"
	cephtest "github.com/rook/rook/pkg/operator/ceph/test"
	cephver "github.com/rook/rook/pkg/operator/ceph/version"
	"github.com/rook/rook/pkg/operator/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// newRunAsCephUserConfig returns an rgw config with every option that adds a container to the
// pod: TLS, a CA bundle on Squid, SSE-KMS and SSE-S3 with vault tokens, the ops log sidecar and
// the log collector.
func newRunAsCephUserConfig(t *testing.T) (*clusterConfig, *rgwConfig) {
	t.Helper()
	store := simpleStore()
	store.Spec.Gateway.Port = 80
	store.Spec.Gateway.SecurePort = 443
	store.Spec.Gateway.SSLCertificateRef = "tlscert"
	store.Spec.Gateway.CaBundleRef = "mycabundle"
	store.Spec.Gateway.OpsLogSidecar = &cephv1.OpsLogSidecar{}
	info := clienttest.CreateTestClusterInfo(1)
	info.CephVersion = cephver.Squid
	info.Namespace = store.Namespace
	c := &clusterConfig{
		clusterInfo: info,
		store:       store,
		context:     &clusterd.Context{Clientset: test.New(t, 1)},
		rookVersion: "rook/rook:myversion",
		clusterSpec: &cephv1.ClusterSpec{
			CephVersion:     cephv1.CephVersionSpec{Image: "quay.io/ceph/ceph:v19"},
			DataDirHostPath: "/var/lib/rook",
			LogCollector:    cephv1.LogCollectorSpec{Enabled: true, Periodicity: "daily"},
		},
		DataPathMap: cephconfig.NewStatelessDaemonDataPathMap(cephconfig.RgwType, "default", "rook-ceph", "/var/lib/rook/"),
	}
	for _, s := range []*v1.Secret{
		{ObjectMeta: metav1.ObjectMeta{Name: "tlscert"}, Type: v1.SecretTypeTLS, Data: map[string][]byte{"tls.crt": []byte("c"), "tls.key": []byte("k")}},
		{ObjectMeta: metav1.ObjectMeta{Name: "mycabundle"}, Type: v1.SecretTypeOpaque, Data: map[string][]byte{"cabundle": []byte("b")}},
	} {
		s.Namespace = store.Namespace
		_, err := c.context.Clientset.CoreV1().Secrets(store.Namespace).Create(t.Context(), s, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	configureSSE(t, c, true, true)
	c.store.Spec.Security.KeyManagementService.ConnectionDetails["VAULT_SECRET_ENGINE"] = "kv"
	c.store.Spec.Security.KeyManagementService.ConnectionDetails["VAULT_BACKEND"] = "v2"
	c.store.Spec.Security.ServerSideEncryptionS3.ConnectionDetails["VAULT_SECRET_ENGINE"] = "transit"
	return c, &rgwConfig{ResourceName: fmt.Sprintf("%s-%s", AppName, store.Name), DaemonID: "default"}
}

func containerByName(t *testing.T, spec v1.PodSpec, name string) v1.Container {
	t.Helper()
	for _, c := range append(spec.InitContainers, spec.Containers...) {
		if c.Name == name {
			return c
		}
	}
	require.Failf(t, "container not found", "the pod has no container %q", name)
	return v1.Container{}
}

func TestRGWRunsAsCephUser(t *testing.T) {
	allContainers := []string{
		"check-container-data-dir", "update-ca-bundle-initcontainer", "vault-initcontainer-token-file-setup",
		rgwContainerName, "ops-log", "log-collector",
	}

	t.Run("every container runs as the ceph user", func(t *testing.T) {
		t.Setenv("ROOK_CEPH_DAEMONS_RUN_AS_CEPH_USER", "true")
		c, rgwConfig := newRunAsCephUserConfig(t)
		s, err := c.makeRGWPodSpec(rgwConfig)
		require.NoError(t, err)
		for _, name := range allContainers {
			containerByName(t, s.Spec, name)
		}
		cephtest.AssertAllContainersRunAs(t, s.Spec, controller.CephUserID)

		caBundle := containerByName(t, s.Spec, "update-ca-bundle-initcontainer")
		assert.Equal(t, []string{"/usr/bin/update-ca-trust extract --output /tmp/new-ca-bundle/"}, caBundle.Args)
		vault := containerByName(t, s.Spec, "vault-initcontainer-token-file-setup")
		assert.NotContains(t, vault.Command[2], "chown")
		assert.NotContains(t, vault.Command[2], "chmod --verbose 700 $VAULT_TOKEN_NEW_PATH\n")

		// off the host network rgw binds 8080 for HTTP, so only the secure port needs the sysctl
		assert.Equal(t, []v1.Sysctl{{Name: "net.ipv4.ip_unprivileged_port_start", Value: "443"}}, s.Spec.SecurityContext.Sysctls)
	})

	t.Run("as root by default", func(t *testing.T) {
		c, rgwConfig := newRunAsCephUserConfig(t)
		s, err := c.makeRGWPodSpec(rgwConfig)
		require.NoError(t, err)
		cephtest.AssertNoContainerRunsAs(t, s.Spec, controller.CephUserID)
		assert.Nil(t, s.Spec.SecurityContext.Sysctls)

		caBundle := containerByName(t, s.Spec, "update-ca-bundle-initcontainer")
		assert.Equal(t, []string{fmt.Sprintf("/usr/bin/update-ca-trust extract; cp -rf %s/* /tmp/new-ca-bundle/", caBundleExtractedDir)}, caBundle.Args)
		assert.Equal(t, int64(0), *caBundle.SecurityContext.RunAsUser)
		vault := containerByName(t, s.Spec, "vault-initcontainer-token-file-setup")
		assert.True(t, strings.HasSuffix(vault.Command[2], "chmod --verbose 700 $VAULT_TOKEN_NEW_PATH\nchown --recursive --verbose ceph:ceph $VAULT_TOKEN_NEW_PATH\n"))
		assert.Equal(t, int64(0), *vault.SecurityContext.RunAsUser)
	})
}

func TestRGWRunsAsCephUserPorts(t *testing.T) {
	t.Setenv("ROOK_CEPH_DAEMONS_RUN_AS_CEPH_USER", "true")
	tests := []struct {
		name          string
		hostNetwork   bool
		port          int32
		securePort    int32
		runAsCephUser bool
		sysctl        string
	}{
		{"pod network, low HTTP port binds 8080", false, 80, 0, true, ""},
		{"pod network, low secure port", false, 80, 443, true, "443"},
		{"pod network, high ports", false, 8000, 8443, true, ""},
		{"host network, high ports", true, 8000, 8443, true, ""},
		{"host network, low HTTP port keeps root", true, 80, 8443, false, ""},
		{"host network, low secure port keeps root", true, 8000, 443, false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, rgwConfig := newRunAsCephUserConfig(t)
			c.store.Spec.Gateway.HostNetwork = &tt.hostNetwork
			c.store.Spec.Gateway.Port = tt.port
			c.store.Spec.Gateway.SecurePort = tt.securePort
			if tt.securePort == 0 {
				c.store.Spec.Gateway.SSLCertificateRef = ""
			}
			assert.Equal(t, tt.runAsCephUser, c.runAsCephUser())

			s, err := c.makeRGWPodSpec(rgwConfig)
			require.NoError(t, err)
			if tt.runAsCephUser {
				cephtest.AssertAllContainersRunAs(t, s.Spec, controller.CephUserID)
			} else {
				cephtest.AssertNoContainerRunsAs(t, s.Spec, controller.CephUserID)
				assert.Equal(t, "chown-container-data-dir", s.Spec.InitContainers[0].Name)
			}
			if tt.sysctl == "" {
				assert.Nil(t, s.Spec.SecurityContext.Sysctls)
			} else {
				assert.Equal(t, []v1.Sysctl{{Name: "net.ipv4.ip_unprivileged_port_start", Value: tt.sysctl}}, s.Spec.SecurityContext.Sysctls)
			}
		})
	}
}

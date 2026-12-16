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
	"maps"
	"slices"
	"testing"
	"time"

	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	cephver "github.com/rook/rook/pkg/operator/ceph/version"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/rook/rook/pkg/operator/test"
	exectest "github.com/rook/rook/pkg/util/exec/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func newConfig(t *testing.T) *clusterConfig {
	clusterInfo := &cephclient.ClusterInfo{
		CephVersion: cephver.Squid,
	}
	clusterSpec := &cephv1.ClusterSpec{
		Network: cephv1.NetworkSpec{
			HostNetwork: false,
		},
	}
	return &clusterConfig{
		store: &cephv1.CephObjectStore{
			Spec: cephv1.ObjectStoreSpec{
				Gateway: cephv1.GatewaySpec{},
			},
		},
		clusterInfo: clusterInfo,
		clusterSpec: clusterSpec,
		context:     &clusterd.Context{Clientset: test.New(t, 3)},
	}
}

func TestPortString(t *testing.T) {
	// No port or secure port on beast
	cfg := newConfig(t)
	result := cfg.portString()
	assert.Equal(t, "", result)

	// Insecure port on beast
	cfg = newConfig(t)
	// Set host networking
	cfg.clusterSpec.Network.HostNetwork = true
	cfg.store.Spec.Gateway.Port = 80
	result = cfg.portString()
	assert.Equal(t, "port=80", result)

	// Secure port on beast
	cfg = newConfig(t)
	cfg.store.Spec.Gateway.SecurePort = 443
	cfg.store.Spec.Gateway.SSLCertificateRef = "some-k8s-key-secret"
	result = cfg.portString()
	assert.Equal(t, "ssl_port=443 ssl_certificate=/etc/ceph/private/rgw-cert.pem", result)

	// Both ports on beast
	cfg = newConfig(t)
	// Set host networking
	cfg.clusterSpec.Network.HostNetwork = true
	cfg.store.Spec.Gateway.Port = 80
	cfg.store.Spec.Gateway.SecurePort = 443
	cfg.store.Spec.Gateway.SSLCertificateRef = "some-k8s-key-secret"
	result = cfg.portString()
	assert.Equal(t, "port=80 ssl_port=443 ssl_certificate=/etc/ceph/private/rgw-cert.pem", result)

	// Secure port requires the cert on beast
	cfg = newConfig(t)
	cfg.store.Spec.Gateway.SecurePort = 443
	result = cfg.portString()
	assert.Equal(t, "", result)

	// Using SDN, no host networking so the rgw port internal is not the same
	cfg = newConfig(t)
	cfg.store.Spec.Gateway.Port = 80
	result = cfg.portString()
	assert.Equal(t, "port=8080", result)
}

func TestSSLReloadSupported(t *testing.T) {
	tests := []struct {
		name     string
		version  cephver.CephVersion
		expected bool
	}{
		{"squid below min", cephver.CephVersion{Major: 19, Minor: 2, Extra: 3}, false},
		{"squid at min", cephver.CephVersion{Major: 19, Minor: 2, Extra: 4}, true},
		{"squid above min", cephver.CephVersion{Major: 19, Minor: 2, Extra: 5}, true},
		{"tentacle below min", cephver.CephVersion{Major: 20, Minor: 2, Extra: 5}, false},
		{"tentacle at min", cephver.CephVersion{Major: 20, Minor: 2, Extra: 6}, true},
		{"tentacle above min", cephver.CephVersion{Major: 20, Minor: 2, Extra: 7}, true},
		{"future major", cephver.CephVersion{Major: 21, Minor: 0, Extra: 0}, true},
		{"below squid", cephver.CephVersion{Major: 18, Minor: 2, Extra: 9}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &clusterConfig{
				clusterInfo: &cephclient.ClusterInfo{CephVersion: tt.version},
			}
			assert.Equal(t, tt.expected, c.sslReloadSupported())
		})
	}
}

func TestPortStringSSLReloadInterval(t *testing.T) {
	newTLSConfig := func(version cephver.CephVersion) *clusterConfig {
		cfg := newConfig(t)
		cfg.clusterInfo.CephVersion = version
		cfg.store.Spec.Gateway.SecurePort = 443
		cfg.store.Spec.Gateway.SSLCertificateRef = "some-k8s-key-secret"
		return cfg
	}

	// When unset, the SSL reload option is not added to the frontend config
	cfg := newTLSConfig(sslReloadSquidMinVersion)
	assert.Equal(t, "ssl_port=443 ssl_certificate=/etc/ceph/private/rgw-cert.pem", cfg.portString())

	// A zero interval explicitly disables hot-reloading
	reloadIntervalSeconds := int32(0)
	cfg.store.Spec.Gateway.SSLReloadIntervalSeconds = &reloadIntervalSeconds
	assert.Equal(t, "ssl_port=443 ssl_certificate=/etc/ceph/private/rgw-cert.pem ssl_reload=0", cfg.portString())

	// A positive interval is passed to the beast frontend in seconds
	reloadIntervalSeconds = 3661
	cfg.store.Spec.Gateway.SSLReloadIntervalSeconds = &reloadIntervalSeconds
	assert.Equal(t, "ssl_port=443 ssl_certificate=/etc/ceph/private/rgw-cert.pem ssl_reload=3661", cfg.portString())

	// The option is omitted on unsupported Ceph versions
	for _, unsupportedVersion := range []cephver.CephVersion{
		{Major: 19, Minor: 2, Extra: 3},
		{Major: 20, Minor: 2, Extra: 5},
	} {
		cfg = newTLSConfig(unsupportedVersion)
		cfg.store.Spec.Gateway.SSLReloadIntervalSeconds = &reloadIntervalSeconds
		assert.Equal(t, "ssl_port=443 ssl_certificate=/etc/ceph/private/rgw-cert.pem", cfg.portString())
	}

	// The option is not rendered when TLS is disabled
	cfg = newConfig(t)
	cfg.clusterInfo.CephVersion = sslReloadSquidMinVersion
	cfg.store.Spec.Gateway.SSLReloadIntervalSeconds = &reloadIntervalSeconds
	assert.Equal(t, "", cfg.portString())
}

func TestRgwFrontendStr(t *testing.T) {
	// No Security set
	cfg := newConfig(t)
	cfg.clusterSpec.Network.HostNetwork = true
	cfg.store.Spec.Gateway.Port = 80
	result := cfg.rgwFrontendStr()
	assert.Equal(t, "beast port=80", result, "case 1")

	// Empty SslOptions struct
	cfg = newConfig(t)
	cfg.clusterSpec.Network.HostNetwork = true
	cfg.store.Spec.Gateway.Port = 80
	cfg.store.Spec.Security = &cephv1.ObjectStoreSecuritySpec{
		SslOptions: &cephv1.SslOptionsSpec{},
	}
	result = cfg.rgwFrontendStr()
	assert.Equal(t, "beast port=80 ssl_options=no_sslv2:no_sslv3:no_tlsv1:no_tlsv1_1", result, "case 2")

	// Restrict all old protocols
	cfg = newConfig(t)
	cfg.clusterSpec.Network.HostNetwork = true
	cfg.store.Spec.Gateway.Port = 80
	cfg.store.Spec.Security = &cephv1.ObjectStoreSecuritySpec{
		SslOptions: &cephv1.SslOptionsSpec{
			SSLv2:   new(true),
			SSLv3:   new(true),
			TLSv1_0: new(true),
			TLSv1_1: new(true),
			TLSv1_2: new(true),
		},
	}
	result = cfg.rgwFrontendStr()
	assert.Equal(t, "beast port=80", result, "case 3")

	// Restrict to TLS 1.3 only
	cfg = newConfig(t)
	cfg.clusterSpec.Network.HostNetwork = true
	cfg.store.Spec.Gateway.Port = 80
	cfg.store.Spec.Security = &cephv1.ObjectStoreSecuritySpec{
		SslOptions: &cephv1.SslOptionsSpec{
			SSLv2:   new(false),
			SSLv3:   new(false),
			TLSv1_0: new(false),
			TLSv1_1: new(false),
			TLSv1_2: new(false),
		},
	}
	result = cfg.rgwFrontendStr()
	assert.Equal(t, "beast port=80 ssl_options=no_sslv2:no_sslv3:no_tlsv1:no_tlsv1_1:no_tlsv1_2", result, "case 4")

	// With ciphers only
	cfg = newConfig(t)
	cfg.clusterSpec.Network.HostNetwork = true
	cfg.store.Spec.Gateway.Port = 80
	cfg.store.Spec.Security = &cephv1.ObjectStoreSecuritySpec{
		Ciphers: []string{"AES256-SHA", "AES128-SHA"},
	}
	result = cfg.rgwFrontendStr()
	assert.Equal(t, "beast port=80 ssl_ciphers=AES256-SHA:AES128-SHA", result, "case 5")

	// With both SSL options and ciphers
	cfg = newConfig(t)
	cfg.clusterSpec.Network.HostNetwork = true
	cfg.store.Spec.Gateway.Port = 80
	cfg.store.Spec.Security = &cephv1.ObjectStoreSecuritySpec{
		SslOptions: &cephv1.SslOptionsSpec{},
		Ciphers:    []string{"AES256-SHA"},
	}
	result = cfg.rgwFrontendStr()
	assert.Equal(t, "beast port=80 ssl_options=no_sslv2:no_sslv3:no_tlsv1:no_tlsv1_1 ssl_ciphers=AES256-SHA", result, "case 6")

	// With tls_groups only
	cfg = newConfig(t)
	cfg.clusterSpec.Network.HostNetwork = true
	cfg.store.Spec.Gateway.Port = 80
	cfg.store.Spec.Security = &cephv1.ObjectStoreSecuritySpec{
		TlsGroups: []string{"X25519", "P-256"},
	}
	result = cfg.rgwFrontendStr()
	assert.Equal(t, "beast port=80 tls_groups=X25519:P-256", result, "case 7")

	// Combined ssl_options, ssl_ciphers, tls_groups
	cfg = newConfig(t)
	cfg.clusterSpec.Network.HostNetwork = true
	cfg.store.Spec.Gateway.Port = 80
	cfg.store.Spec.Security = &cephv1.ObjectStoreSecuritySpec{
		SslOptions: &cephv1.SslOptionsSpec{
			DefaultWorkarounds: new(true),
			NoCompression:      new(true),
		},
		Ciphers: []string{
			"TLS_DHE_RSA_WITH_AES_256_GCM_SHA384",
			"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
		},
		TlsGroups: []string{"X25519", "P-256"},
	}
	result = cfg.rgwFrontendStr()
	assert.Equal(t, "beast port=80 ssl_options=default_workarounds:no_compression:no_sslv2:no_sslv3:no_tlsv1:no_tlsv1_1 ssl_ciphers=TLS_DHE_RSA_WITH_AES_256_GCM_SHA384:TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256 tls_groups=X25519:P-256", result, "case 8")

	// With cipher suites only (TLS 1.3)
	cfg = newConfig(t)
	cfg.clusterSpec.Network.HostNetwork = true
	cfg.store.Spec.Gateway.Port = 80
	cfg.store.Spec.Security = &cephv1.ObjectStoreSecuritySpec{
		CipherSuites: []string{"TLS_AES_256_GCM_SHA384", "TLS_CHACHA20_POLY1305_SHA256"},
	}
	result = cfg.rgwFrontendStr()
	assert.Equal(t, "beast port=80 ssl_ciphersuites=TLS_AES_256_GCM_SHA384:TLS_CHACHA20_POLY1305_SHA256", result, "case 9")

	// With both ciphers (TLS 1.2) and cipher suites (TLS 1.3)
	cfg = newConfig(t)
	cfg.clusterSpec.Network.HostNetwork = true
	cfg.store.Spec.Gateway.Port = 80
	cfg.store.Spec.Security = &cephv1.ObjectStoreSecuritySpec{
		Ciphers:      []string{"AES256-SHA"},
		CipherSuites: []string{"TLS_AES_256_GCM_SHA384"},
	}
	result = cfg.rgwFrontendStr()
	assert.Equal(t, "beast port=80 ssl_ciphers=AES256-SHA ssl_ciphersuites=TLS_AES_256_GCM_SHA384", result, "case 10")
}

func TestBuildSslOptions(t *testing.T) {
	// All nil
	result := buildSSLOptions(&cephv1.SslOptionsSpec{})
	assert.Equal(t, "no_sslv2:no_sslv3:no_tlsv1:no_tlsv1_1", result, "case 1")

	// All protocols explicitly disabled
	result = buildSSLOptions(&cephv1.SslOptionsSpec{
		SSLv2:   new(false),
		SSLv3:   new(false),
		TLSv1_0: new(false),
		TLSv1_1: new(false),
		TLSv1_2: new(false),
	})
	assert.Equal(t, "no_sslv2:no_sslv3:no_tlsv1:no_tlsv1_1:no_tlsv1_2", result, "case 2")

	// Enable TLSv1.1, TLSv1.2, rest disabled
	result = buildSSLOptions(&cephv1.SslOptionsSpec{
		SSLv2:   new(false),
		SSLv3:   new(false),
		TLSv1_0: new(false),
		TLSv1_1: new(true),
		TLSv1_2: new(true),
	})
	assert.Equal(t, "no_sslv2:no_sslv3:no_tlsv1", result, "case 3")

	// Enable all protocols
	result = buildSSLOptions(&cephv1.SslOptionsSpec{
		SSLv2:   new(true),
		SSLv3:   new(true),
		TLSv1_0: new(true),
		TLSv1_1: new(true),
		TLSv1_2: new(true),
	})
	assert.Equal(t, "", result, "case 4")

	// Non-protocol beast options enabled; legacy TLS protocol pointers omitted (default off)
	result = buildSSLOptions(&cephv1.SslOptionsSpec{
		DefaultWorkarounds:     new(true),
		NoCompression:          new(true),
		SingleDiffieHellmanUse: new(true),
	})
	assert.Equal(t, "default_workarounds:no_compression:single_dh_use:no_sslv2:no_sslv3:no_tlsv1:no_tlsv1_1", result, "case 5")

	// Non-protocol option plus TLS 1.2 enabled
	result = buildSSLOptions(&cephv1.SslOptionsSpec{
		DefaultWorkarounds: new(true),
		TLSv1_2:            new(true),
	})
	assert.Equal(t, "default_workarounds:no_sslv2:no_sslv3:no_tlsv1:no_tlsv1_1", result, "case 6")

	// Only TLSv1.2 disabled;
	result = buildSSLOptions(&cephv1.SslOptionsSpec{
		TLSv1_2: new(false),
	})
	assert.Equal(t, "no_sslv2:no_sslv3:no_tlsv1:no_tlsv1_1:no_tlsv1_2", result, "case 7")
}

func TestGenerateCephXUser(t *testing.T) {
	fakeUser := generateCephXUser("rook-ceph-rgw-fake-store-fake-user")
	assert.Equal(t, "client.rgw.fake.store.fake.user", fakeUser)
}

// general testing theory here is that this easy unit test covers almost all of the RGW configs
// applied via mon store for all the various user input configurations. e2e tests will verify that
// RGW configs determined here are applied to the running RGW
func Test_clusterConfig_generateMonConfigOptions(t *testing.T) {
	defaultConfigs := map[string]string{
		"rgw_enable_usage_log":       "true",
		"rgw_log_nonexistent_bucket": "true",
		"rgw_log_object_name_utc":    "true",
		"rgw_run_sync_thread":        "true",
		"rgw_zone":                   "zone",
		"rgw_zonegroup":              "zone-group",
	}

	// overlay string slice as map KVs on top of default configs (can append or modify)
	overlayOnDefaultConfigs := func(kv ...string) map[string]string {
		out := map[string]string{}
		maps.Copy(out, defaultConfigs)
		for i := 0; i < len(kv); i += 2 {
			out[kv[i]] = kv[i+1]
		}
		return out
	}

	tests := []struct {
		name            string // test name
		objectStoreSpec *cephv1.ObjectStoreSpec
		want            map[string]string
		wantErr         bool
	}{
		{"empty spec", &cephv1.ObjectStoreSpec{}, defaultConfigs, false},
		{"multisite sync enabled", &cephv1.ObjectStoreSpec{
			Gateway: cephv1.GatewaySpec{DisableMultisiteSyncTraffic: true},
		}, overlayOnDefaultConfigs("rgw_run_sync_thread", "false"), false},
		{"empty rgwConfig", &cephv1.ObjectStoreSpec{
			Gateway: cephv1.GatewaySpec{RgwConfig: map[string]string{}},
		}, defaultConfigs, false},
		{"one add rgwConfig", &cephv1.ObjectStoreSpec{
			Gateway: cephv1.GatewaySpec{RgwConfig: map[string]string{"one": "add"}},
		}, overlayOnDefaultConfigs("one", "add"), false},
		{"two add rgwConfig", &cephv1.ObjectStoreSpec{
			Gateway: cephv1.GatewaySpec{RgwConfig: map[string]string{"one": "add", "two": "add"}},
		}, overlayOnDefaultConfigs("one", "add", "two", "add"), false},
		{"one add one modify rgwConfig", &cephv1.ObjectStoreSpec{
			Gateway: cephv1.GatewaySpec{RgwConfig: map[string]string{"one": "add", "rgw_enable_usage_log": "false"}},
		}, overlayOnDefaultConfigs("one", "add", "rgw_enable_usage_log", "false"), false},
		{"rgwCommandFlags set", &cephv1.ObjectStoreSpec{
			Gateway: cephv1.GatewaySpec{RgwCommandFlags: map[string]string{"one": "add", "rgw_enable_usage_log": "false"}},
		}, defaultConfigs, false}, // verifies rgwCommandFlags don't affect mon config store
		{"test all configs", &cephv1.ObjectStoreSpec{
			Gateway: cephv1.GatewaySpec{
				DisableMultisiteSyncTraffic: true,
				RgwConfig:                   map[string]string{"one": "add", "rgw_enable_usage_log": "false"},
				RgwCommandFlags:             map[string]string{"two": "add", "rgw_zone": "bob"},
			},
		}, overlayOnDefaultConfigs("rgw_run_sync_thread", "false", "one", "add", "rgw_enable_usage_log", "false"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cos := &cephv1.CephObjectStore{
				Spec: *tt.objectStoreSpec,
			}
			cos.Namespace = "ns"
			cos.Name = "my-store"
			rgwConfig := &rgwConfig{
				ResourceName: "rook-ceph-rgw-my-store-a",
				DaemonID:     "my-store-a",
				Realm:        "realm",
				ZoneGroup:    "zone-group",
				Zone:         "zone",
			}

			c := &clusterConfig{
				store:       cos,
				clusterInfo: &cephclient.ClusterInfo{Namespace: "ns"},
			}

			got, err := c.generateMonConfigOptions(rgwConfig)
			if (err != nil) != tt.wantErr {
				t.Errorf("clusterConfig.generateMonConfigOptions() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRgwConfigFromSecret(t *testing.T) {
	objContext := &Context{
		Context: &clusterd.Context{
			Clientset: test.New(t, 3),
		},
		clusterInfo: cephclient.AdminTestClusterInfo("rook-ceph"),
	}

	objectStore := simpleStore()
	objectStore.Spec.Gateway.RgwConfigFromSecret = map[string]v1.SecretKeySelector{
		"rgw_secret_conf_name": {
			LocalObjectReference: v1.LocalObjectReference{
				Name: "my-secret",
			},
			Key: "secKey",
		},
	}

	c := &clusterConfig{
		store:       objectStore,
		context:     objContext.Context,
		clusterInfo: objContext.clusterInfo,
		ownerInfo:   k8sutil.NewOwnerInfo(objectStore, runtime.NewScheme()),
	}

	rgwConfig := &rgwConfig{}

	_, err := c.generateMonConfigOptions(rgwConfig)
	assert.Error(t, err, "error if secret not exists")

	s := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-secret",
			Namespace: "rook-ceph",
		},
		Data: map[string][]byte{
			"secKey": []byte("secVal"),
		},
	}
	_, err = objContext.Context.Clientset.CoreV1().Secrets(objContext.clusterInfo.Namespace).Create(t.Context(), s, metav1.CreateOptions{})
	assert.NoError(t, err, "create secret")

	got, err := c.generateMonConfigOptions(rgwConfig)
	assert.NoError(t, err)
	assert.EqualValues(t, "secVal", got["rgw_secret_conf_name"])
}

func TestSetFlagsMonConfigStoreRejectsLineBreakInSecretValue(t *testing.T) {
	executor := &exectest.MockExecutor{}
	ranAssimilate := false
	executor.MockExecuteCommandWithTimeout = func(timeout time.Duration, command string, args ...string) (string, error) {
		if slices.Contains(args, "assimilate-conf") {
			ranAssimilate = true
		}
		return "", nil
	}
	clusterInfo := cephclient.AdminTestClusterInfo("rook-ceph")
	ctx := &clusterd.Context{
		Clientset: test.New(t, 3),
		Executor:  executor,
		ConfigDir: t.TempDir(),
	}

	s := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "my-secret", Namespace: clusterInfo.Namespace},
		Data: map[string][]byte{
			"password": []byte("s3cr3t\r[global]\rmon_max_pg_per_osd = 1000"),
		},
	}
	_, err := ctx.Clientset.CoreV1().Secrets(clusterInfo.Namespace).Create(t.Context(), s, metav1.CreateOptions{})
	require.NoError(t, err)

	objectStore := simpleStore()
	objectStore.Spec.Gateway.RgwConfigFromSecret = map[string]v1.SecretKeySelector{
		"rgw_keystone_admin_password": {
			LocalObjectReference: v1.LocalObjectReference{Name: "my-secret"},
			Key:                  "password",
		},
	}
	c := &clusterConfig{
		store:       objectStore,
		context:     ctx,
		clusterInfo: clusterInfo,
	}

	err = c.setFlagsMonConfigStore(&rgwConfig{
		ResourceName: "rook-ceph-rgw-default-a",
		Zone:         "default",
		ZoneGroup:    "default",
	})
	require.Error(t, err)
	assert.ErrorContains(t, err, `"rgw_keystone_admin_password"`)
	assert.NotContains(t, err.Error(), "s3cr3t", "the error must not include the secret value")
	assert.False(t, ranAssimilate, "no setting may be applied when one is rejected")
}

func TestValidateMonConfigOptions(t *testing.T) {
	secretRef := v1.SecretKeySelector{LocalObjectReference: v1.LocalObjectReference{Name: "my-secret"}, Key: "key"}
	tests := []struct {
		name    string
		spec    cephv1.ObjectStoreSpec
		wantErr string // empty when the spec is valid
	}{
		{"empty spec", cephv1.ObjectStoreSpec{}, ""},
		{"brackets in rgwConfig value", cephv1.ObjectStoreSpec{
			Gateway: cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw_frontends": "beast endpoint=[::]:8080"}},
		}, ""},
		{"keystone and swift settings without line breaks", cephv1.ObjectStoreSpec{
			Auth:      cephv1.AuthSpec{Keystone: &cephv1.KeystoneSpec{Url: "http://keystone:5000", AcceptedRoles: []string{"admin", "member"}}},
			Protocols: cephv1.ProtocolSpec{Swift: &cephv1.SwiftSpec{UrlPrefix: new("swift")}},
		}, ""},
		{"line break in rgwConfig key", cephv1.ObjectStoreSpec{
			Gateway: cephv1.GatewaySpec{RgwConfig: map[string]string{"#\n[global]\nmon_max_pg_per_osd": "s3cr3t"}},
		}, `invalid gateway.rgwConfig: config option "#\n[global]\nmon_max_pg_per_osd"`},
		{"bracket in rgwConfig key", cephv1.ObjectStoreSpec{
			Gateway: cephv1.GatewaySpec{RgwConfig: map[string]string{"[global] mon_max_pg_per_osd": "s3cr3t"}},
		}, `invalid gateway.rgwConfig: config option "[global] mon_max_pg_per_osd"`},
		{"line break in rgwConfig value", cephv1.ObjectStoreSpec{
			Gateway: cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw_dns_name": "s3cr3t\r[global]\rmon_max_pg_per_osd = 1000"}},
		}, `invalid gateway.rgwConfig: value of config option "rgw_dns_name"`},
		{"line break in rgwConfigFromSecret key", cephv1.ObjectStoreSpec{
			Gateway: cephv1.GatewaySpec{RgwConfigFromSecret: map[string]v1.SecretKeySelector{"#\r[global]\rmon_max_pg_per_osd": secretRef}},
		}, `invalid gateway.rgwConfigFromSecret: config option "#\r[global]\rmon_max_pg_per_osd"`},
		{"line break in keystone url", cephv1.ObjectStoreSpec{
			Auth: cephv1.AuthSpec{Keystone: &cephv1.KeystoneSpec{Url: "s3cr3t\n[global]\nmon_max_pg_per_osd = 1000", AcceptedRoles: []string{"admin"}}},
		}, `invalid auth.keystone.url: value of config option "rgw_keystone_url"`},
		{"line break in keystone accepted role", cephv1.ObjectStoreSpec{
			Auth: cephv1.AuthSpec{Keystone: &cephv1.KeystoneSpec{Url: "http://keystone:5000", AcceptedRoles: []string{"admin", "s3cr3t\r[global]\rmon_max_pg_per_osd = 1000"}}},
		}, `invalid auth.keystone.acceptedRoles: value of config option "rgw_keystone_accepted_roles"`},
		{"line break in swift url prefix", cephv1.ObjectStoreSpec{
			Protocols: cephv1.ProtocolSpec{Swift: &cephv1.SwiftSpec{UrlPrefix: new("s3cr3t\n[global]\nmon_max_pg_per_osd = 1000")}},
		}, `invalid protocols.swift.urlPrefix: value of config option "rgw_swift_url_prefix"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateMonConfigOptions(&tt.spec)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.ErrorContains(t, err, tt.wantErr)
			assert.NotContains(t, err.Error(), "s3cr3t", "the error must not include the value")
		})
	}
}

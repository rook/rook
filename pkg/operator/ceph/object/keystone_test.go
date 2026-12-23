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
	"strings"
	"testing"

	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/rook/rook/pkg/operator/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// keystoneSecretData returns the data of a keystone Secret that passes validation.
func keystoneSecretData(password string) map[string][]byte {
	return map[string][]byte{
		"OS_AUTH_TYPE":            []byte("password"),
		"OS_IDENTITY_API_VERSION": []byte("3"),
		"OS_PASSWORD":             []byte(password),
		"OS_PROJECT_DOMAIN_NAME":  []byte("Default"),
		"OS_PROJECT_NAME":         []byte("admin"),
		"OS_USER_DOMAIN_NAME":     []byte("Default"),
		"OS_USERNAME":             []byte("admin"),
	}
}

func testKeystoneSpec() *cephv1.KeystoneSpec {
	return &cephv1.KeystoneSpec{Url: "http://keystone:5000", ServiceUserSecretName: "keystone-admin", AcceptedRoles: []string{"admin"}}
}

func TestValidateKeystonePassword(t *testing.T) {
	secret := func(data map[string][]byte) *v1.Secret {
		return &v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "keystone-admin"}, Data: data}
	}
	tests := []struct {
		name    string
		secret  *v1.Secret
		wantErr string // empty when RGW can read the password from a file
	}{
		{"password", secret(keystoneSecretData("s3cr3t")), ""},
		{"password with a trailing newline", secret(keystoneSecretData("s3cr3t\n")), ""},
		{"no secret", nil, "cannot find keystone secret"},
		{"no password key", secret(map[string][]byte{"OS_USERNAME": []byte("admin")}), `missing or empty OS_PASSWORD in keystone secret "keystone-admin"`},
		{"empty password", secret(keystoneSecretData("")), `missing or empty OS_PASSWORD in keystone secret "keystone-admin"`},
		{"whitespace password", secret(keystoneSecretData(" \t\r\n")), `OS_PASSWORD in keystone secret "keystone-admin" is only whitespace`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateKeystonePassword(tt.secret)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.EqualError(t, err, tt.wantErr)
		})
	}
}

func TestGatewaySetsMonConfigOption(t *testing.T) {
	secretRef := v1.SecretKeySelector{LocalObjectReference: v1.LocalObjectReference{Name: "my-secret"}, Key: "key"}
	tests := []struct {
		name    string
		gateway cephv1.GatewaySpec
		want    bool
	}{
		{"not set", cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw_keystone_admin_user": "admin"}}, false},
		{"rgwConfig", cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw_keystone_admin_password": "pw"}}, true},
		{"rgwConfig with spaces", cephv1.GatewaySpec{RgwConfig: map[string]string{" rgw keystone  admin password ": "pw"}}, true},
		// Ceph does not read dashes as underscores in assimilate-conf, so such a key never reaches the store.
		{"rgwConfig with dashes", cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw-keystone-admin-password": "pw"}}, false},
		{"rgwConfigFromSecret", cephv1.GatewaySpec{RgwConfigFromSecret: map[string]v1.SecretKeySelector{"rgw_keystone_admin_password": secretRef}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &clusterConfig{store: &cephv1.CephObjectStore{Spec: cephv1.ObjectStoreSpec{Gateway: tt.gateway}}}
			assert.Equal(t, tt.want, c.gatewaySetsMonConfigOption("rgw_keystone_admin_password"))
		})
	}
}

func TestKeystonePasswordMonConfigOptions(t *testing.T) {
	const password = "s3cr3t-keystone-password"
	ref := func(key string) v1.SecretKeySelector {
		return v1.SecretKeySelector{LocalObjectReference: v1.LocalObjectReference{Name: "my-secret"}, Key: key}
	}
	// osPassword stands for OS_PASSWORD in want, so that a failure never prints it.
	const osPassword = "<OS_PASSWORD>"
	tests := []struct {
		name        string
		keystone    *cephv1.KeystoneSpec
		gateway     cephv1.GatewaySpec
		clusterSpec cephv1.ClusterSpec
		// want holds the generated options that set the keystone admin password or its path.
		want map[string]string
	}{
		{name: "no keystone", want: map[string]string{}},
		// The gateways get the path on their command line, and the password from the file.
		{name: "keystone", keystone: testKeystoneSpec(), want: map[string]string{}},
		// A password of the store's own is the one RGW reads, so Rook stores none of its own.
		{
			name: "password set through rgwConfig", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw_keystone_admin_password": "user-set"}},
			want:    map[string]string{"rgw_keystone_admin_password": "user-set"},
		},
		{
			name: "password set through rgwConfig with spaces", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw keystone admin password": "user-set"}},
			want:    map[string]string{"rgw keystone admin password": "user-set"},
		},
		{
			name: "password set through rgwConfigFromSecret", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{RgwConfigFromSecret: map[string]v1.SecretKeySelector{"rgw_keystone_admin_password": ref("password")}},
			want:    map[string]string{"rgw_keystone_admin_password": "from-secret"},
		},
		{
			name: "password set through rgwCommandFlags", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{RgwCommandFlags: map[string]string{"rgw_keystone_admin_password": "user-set"}},
			want:    map[string]string{},
		},
		{
			name: "password set through rgwCommandFlags with dashes", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{RgwCommandFlags: map[string]string{"rgw-keystone-admin-password": "user-set"}},
			want:    map[string]string{},
		},
		// A non-empty path of the store's own is the one RGW reads.
		{
			name: "path set through rgwConfig", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw_keystone_admin_password_path": "/etc/pw"}},
			want:    map[string]string{"rgw_keystone_admin_password_path": "/etc/pw"},
		},
		{
			name: "path set through rgwConfig with spaces", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw keystone admin password path": "/etc/pw"}},
			want:    map[string]string{"rgw keystone admin password path": "/etc/pw"},
		},
		{
			name: "path set through rgwConfigFromSecret", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{RgwConfigFromSecret: map[string]v1.SecretKeySelector{"rgw_keystone_admin_password_path": ref("path")}},
			// #nosec G101 -- a file path from a test fixture, not a credential value
			want: map[string]string{"rgw_keystone_admin_password_path": "/etc/pw-from-secret"},
		},
		{
			name: "path set through rgwCommandFlags", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{RgwCommandFlags: map[string]string{"rgw_keystone_admin_password_path": "/etc/pw"}},
			want:    map[string]string{},
		},
		{
			// The command line keeps the blank, which RGW then reads as a path.
			name: "blank path set through rgwCommandFlags", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{RgwCommandFlags: map[string]string{"rgw_keystone_admin_password_path": " "}},
			want:    map[string]string{},
		},
		{
			// RGW keeps the last of two flags of one name, in the order of their keys.
			name: "path in the last of two flags", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{RgwCommandFlags: map[string]string{"rgw-keystone-admin-password-path": "", "rgw_keystone_admin_password_path": "/etc/pw"}},
			want:    map[string]string{},
		},
		{
			name: "path flag over an empty path set through rgwConfig", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{
				RgwConfig:       map[string]string{"rgw_keystone_admin_password_path": ""},
				RgwCommandFlags: map[string]string{"rgw_keystone_admin_password_path": "/etc/pw"},
			},
			want: map[string]string{"rgw_keystone_admin_password_path": ""},
		},
		// RGW reads the password instead of an empty path, so Rook stores OS_PASSWORD as before.
		{
			name: "empty path set through rgwConfig", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw_keystone_admin_password_path": ""}},
			want:    map[string]string{"rgw_keystone_admin_password_path": "", "rgw_keystone_admin_password": osPassword},
		},
		{
			// assimilate-conf trims the value it stores.
			name: "blank path set through rgwConfig", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw_keystone_admin_password_path": " \t"}},
			want:    map[string]string{"rgw_keystone_admin_password_path": " \t", "rgw_keystone_admin_password": osPassword},
		},
		{
			name: "empty path set through rgwConfigFromSecret", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{RgwConfigFromSecret: map[string]v1.SecretKeySelector{"rgw_keystone_admin_password_path": ref("empty")}},
			want:    map[string]string{"rgw_keystone_admin_password_path": "", "rgw_keystone_admin_password": osPassword},
		},
		{
			name: "blank path set through rgwConfigFromSecret", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{RgwConfigFromSecret: map[string]v1.SecretKeySelector{"rgw_keystone_admin_password_path": ref("blank")}},
			want:    map[string]string{"rgw_keystone_admin_password_path": " ", "rgw_keystone_admin_password": osPassword},
		},
		{
			// The spellings reach the mon config store in no fixed order.
			name: "empty and set paths under two spellings", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw_keystone_admin_password_path": "", "rgw keystone admin password path": "/etc/pw"}},
			want: map[string]string{
				"rgw_keystone_admin_password_path": "", "rgw keystone admin password path": "/etc/pw", "rgw_keystone_admin_password": osPassword,
			},
		},
		{
			// The user's flag comes after Rook's.
			name: "empty path set through rgwCommandFlags", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{RgwCommandFlags: map[string]string{"rgw_keystone_admin_password_path": ""}},
			want:    map[string]string{"rgw_keystone_admin_password": osPassword},
		},
		{
			name: "empty path in the last of two flags", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{RgwCommandFlags: map[string]string{"rgw-keystone-admin-password-path": "/etc/pw", "rgw_keystone_admin_password_path": ""}},
			want:    map[string]string{"rgw_keystone_admin_password": osPassword},
		},
		{
			// A flag outranks the mon config store.
			name: "empty path flag over a path set through rgwConfig", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{
				RgwConfig:       map[string]string{"rgw_keystone_admin_password_path": "/etc/pw"},
				RgwCommandFlags: map[string]string{"rgw_keystone_admin_password_path": ""},
			},
			want: map[string]string{"rgw_keystone_admin_password_path": "/etc/pw", "rgw_keystone_admin_password": osPassword},
		},
		// Even with an empty path, a password of the store's own is the one RGW reads.
		{
			name: "empty path and a password set through rgwConfig", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw_keystone_admin_password_path": "", "rgw_keystone_admin_password": "user-set"}},
			want:    map[string]string{"rgw_keystone_admin_password_path": "", "rgw_keystone_admin_password": "user-set"},
		},
		{
			name: "empty path and a password set through rgwCommandFlags", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{RgwCommandFlags: map[string]string{"rgw_keystone_admin_password_path": "", "rgw_keystone_admin_password": "user-set"}},
			want:    map[string]string{},
		},
		// Only the store's own settings count; Rook's flag outranks a path set anywhere else and
		// hides a password set anywhere else.
		{
			name: "password set through cephConfig for the gateway", keystone: testKeystoneSpec(),
			clusterSpec: cephv1.ClusterSpec{CephConfig: map[string]map[string]string{"client.rgw.default.a": {"rgw_keystone_admin_password": "user-set"}}},
			want:        map[string]string{},
		},
		{
			name: "empty path set through cephConfig for the gateway", keystone: testKeystoneSpec(),
			clusterSpec: cephv1.ClusterSpec{CephConfig: map[string]map[string]string{"client.rgw.default.a": {"rgw_keystone_admin_password_path": ""}}},
			want:        map[string]string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clusterInfo := cephclient.AdminTestClusterInfo("rook-ceph")
			clientset := test.New(t, 1)
			userSecret := &v1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "my-secret", Namespace: clusterInfo.Namespace},
				Data: map[string][]byte{
					"password": []byte("from-secret"), "path": []byte("/etc/pw-from-secret"), "empty": []byte(""), "blank": []byte(" "),
				},
			}
			_, err := clientset.CoreV1().Secrets(clusterInfo.Namespace).Create(t.Context(), userSecret, metav1.CreateOptions{})
			require.NoError(t, err)
			store := simpleStore()
			store.Spec.Auth.Keystone = tt.keystone
			store.Spec.Gateway = tt.gateway
			c := &clusterConfig{
				context:     &clusterd.Context{Clientset: clientset},
				clusterInfo: clusterInfo,
				store:       store,
				clusterSpec: &tt.clusterSpec,
			}
			rgwConfig := &rgwConfig{
				ResourceName:   "rook-ceph-rgw-default-a",
				Auth:           store.Spec.Auth,
				KeystoneSecret: &v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "keystone-admin"}, Data: keystoneSecretData(password)},
			}

			options, err := c.generateMonConfigOptions(rgwConfig)
			require.NoError(t, err)
			got := map[string]string{}
			for key, value := range options {
				if key == keystonePasswordOption && value == password {
					value = osPassword
				}
				require.False(t, strings.Contains(value, password), "option %q must not hold the keystone admin password", key)
				if name := assimilatedKey(key); name == keystonePasswordOption || name == keystonePasswordPathOption {
					got[key] = value
				}
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestReconcileKeystonePasswordSecret(t *testing.T) {
	const password = "s3cr3t-keystone-password"
	newConfig := func(t *testing.T, keystone *cephv1.KeystoneSpec, gateway cephv1.GatewaySpec) *clusterConfig {
		store := simpleStore()
		store.Spec.Auth.Keystone = keystone
		store.Spec.Gateway = gateway
		scheme := runtime.NewScheme()
		require.NoError(t, cephv1.AddToScheme(scheme))
		return &clusterConfig{
			context:     &clusterd.Context{Clientset: test.New(t, 1)},
			clusterInfo: cephclient.AdminTestClusterInfo(store.Namespace),
			store:       store,
			ownerInfo:   k8sutil.NewOwnerInfo(store, scheme),
		}
	}
	userSecret := func(password string) *v1.Secret {
		return &v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "keystone-admin", Namespace: "mycluster"}, Data: keystoneSecretData(password)}
	}
	reconcileWith := func(c *clusterConfig, secret *v1.Secret) error {
		return c.reconcileKeystonePasswordSecret(&rgwConfig{ResourceName: "rook-ceph-rgw-default-a", Auth: c.store.Spec.Auth, KeystoneSecret: secret})
	}
	ownedSecret := func(t *testing.T, c *clusterConfig) (*v1.Secret, error) {
		return c.context.Clientset.CoreV1().Secrets(c.store.Namespace).Get(t.Context(), "rook-ceph-rgw-default-keystone-password", metav1.GetOptions{})
	}

	t.Run("the password is copied into a secret the store owns", func(t *testing.T) {
		tests := []struct {
			name    string
			gateway cephv1.GatewaySpec
		}{
			{"keystone", cephv1.GatewaySpec{}},
			// The gateways mount the secret whenever keystone is configured.
			{"password set through rgwConfig", cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw_keystone_admin_password": "user-set"}}},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				c := newConfig(t, testKeystoneSpec(), tt.gateway)
				require.NoError(t, reconcileWith(c, userSecret(password)))

				s, err := ownedSecret(t, c)
				require.NoError(t, err)
				assert.Equal(t, map[string][]byte{"password": []byte(password)}, s.Data)
				assert.Equal(t, v1.SecretType(k8sutil.RookType), s.Type)
				assert.Empty(t, s.Labels)
				assert.Empty(t, s.Annotations)
				owner := metav1.GetControllerOf(s)
				require.NotNil(t, owner)
				assert.Equal(t, "CephObjectStore", owner.Kind)
				assert.Equal(t, c.store.Name, owner.Name)
			})
		}
	})

	t.Run("a new password replaces the old one", func(t *testing.T) {
		c := newConfig(t, testKeystoneSpec(), cephv1.GatewaySpec{})
		require.NoError(t, reconcileWith(c, userSecret("old-password")))
		require.NoError(t, reconcileWith(c, userSecret(password)))

		s, err := ownedSecret(t, c)
		require.NoError(t, err)
		assert.Equal(t, []byte(password), s.Data["password"])
	})

	t.Run("an unusable password fails and keeps the last good one", func(t *testing.T) {
		tests := []struct {
			name    string
			secret  *v1.Secret
			wantErr string
		}{
			{"no secret", nil, "cannot find keystone secret"},
			{"empty password", userSecret(""), `missing or empty OS_PASSWORD in keystone secret "keystone-admin"`},
			{"whitespace password", userSecret(" \n"), `OS_PASSWORD in keystone secret "keystone-admin" is only whitespace`},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				c := newConfig(t, testKeystoneSpec(), cephv1.GatewaySpec{})
				require.NoError(t, reconcileWith(c, userSecret(password)))

				err := reconcileWith(c, tt.secret)
				assert.EqualError(t, err, tt.wantErr)

				s, err := ownedSecret(t, c)
				require.NoError(t, err)
				assert.Equal(t, []byte(password), s.Data["password"])
			})
		}
	})

	t.Run("no secret is written without keystone", func(t *testing.T) {
		c := newConfig(t, nil, cephv1.GatewaySpec{})
		// The password is not validated either.
		require.NoError(t, reconcileWith(c, userSecret("")))

		_, err := ownedSecret(t, c)
		assert.True(t, kerrors.IsNotFound(err), "got %v", err)
	})
}

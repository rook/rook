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
	"time"

	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/rook/rook/pkg/operator/test"
	exectest "github.com/rook/rook/pkg/util/exec/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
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

func TestRemoveKeystonePasswordFromMonStore(t *testing.T) {
	const password = "s3cr3t-keystone-password"
	const ownSection = "client.rgw.default.a"
	secretRef := v1.SecretKeySelector{LocalObjectReference: v1.LocalObjectReference{Name: "my-secret"}, Key: "key"}
	deployment := func(generation, observedGeneration int64, replicas, updatedReplicas int32) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph-rgw-default-a", Namespace: "mycluster", Generation: generation},
			Spec:       appsv1.DeploymentSpec{Replicas: new(int32(2))},
			Status: appsv1.DeploymentStatus{
				ObservedGeneration: observedGeneration,
				Replicas:           replicas,
				UpdatedReplicas:    updatedReplicas,
			},
		}
	}
	// storedPassword is an rgw_keystone_admin_password entry of the mon config store.
	type storedPassword struct{ section, mask, value string }
	// dumpOf returns the output of "ceph config dump" holding the given entries beside another
	// option of the gateway, as Ceph's "config dump" handler prints them.
	dumpOf := func(entries ...storedPassword) string {
		out := `[{"section":"client.rgw.default.a","name":"rgw_zone","value":"default","level":"advanced","can_update_at_runtime":true,"mask":""}`
		for _, e := range entries {
			var location string
			if host, ok := strings.CutPrefix(e.mask, "host:"); ok {
				location = fmt.Sprintf(`,"location_type":"host","location_value":%q`, host)
			}
			out += fmt.Sprintf(`,{"section":%q,"name":"rgw_keystone_admin_password","value":%q,"level":"advanced","can_update_at_runtime":true,"mask":%q%s}`,
				e.section, e.value, e.mask, location)
		}
		return out + "]"
	}
	rooksCopy := dumpOf(storedPassword{ownSection, "", password})
	// withPath adds an rgw_keystone_admin_password_path entry to a dump.
	withPath := func(dump, section, mask, value string) string {
		return strings.TrimSuffix(dump, "]") + fmt.Sprintf(`,{"section":%q,"name":"rgw_keystone_admin_password_path","value":%q,"level":"advanced","can_update_at_runtime":true,"mask":%q}]`,
			section, value, mask)
	}
	pathInRgwConfig := cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw_keystone_admin_password_path": "/etc/pw"}}

	tests := []struct {
		name        string
		keystone    *cephv1.KeystoneSpec
		gateway     cephv1.GatewaySpec
		clusterSpec cephv1.ClusterSpec
		monConfig   string
		getErr      error
		// deployment is the gateway's, rolled out when nil unless noDeployment is set.
		deployment   *appsv1.Deployment
		noDeployment bool
		rmErr        error
		wantDeferred bool
		wantRemoved  bool
		wantErr      string
	}{
		{name: "store without keystone", monConfig: rooksCopy},
		// The user's own password is stored under the same key.
		{
			name: "password set through rgwConfig", keystone: testKeystoneSpec(),
			gateway:   cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw_keystone_admin_password": "user-set"}},
			monConfig: dumpOf(storedPassword{ownSection, "", "user-set"}),
		},
		{
			name: "password set through rgwConfig with spaces", keystone: testKeystoneSpec(),
			gateway:   cephv1.GatewaySpec{RgwConfig: map[string]string{"rgw keystone admin password": "user-set"}},
			monConfig: dumpOf(storedPassword{ownSection, "", "user-set"}),
		},
		{
			name: "password set through rgwConfigFromSecret", keystone: testKeystoneSpec(),
			gateway:   cephv1.GatewaySpec{RgwConfigFromSecret: map[string]v1.SecretKeySelector{"rgw_keystone_admin_password": secretRef}},
			monConfig: dumpOf(storedPassword{ownSection, "", "user-set"}),
		},
		{
			name: "password set through cephConfig for this gateway", keystone: testKeystoneSpec(),
			clusterSpec: cephv1.ClusterSpec{CephConfig: map[string]map[string]string{"client.rgw.default.a": {"rgw_keystone_admin_password": "user-set"}}},
			monConfig:   dumpOf(storedPassword{ownSection, "", "user-set"}),
		},
		{
			name: "password set through cephConfigFromSecret for this gateway", keystone: testKeystoneSpec(),
			clusterSpec: cephv1.ClusterSpec{CephConfigFromSecret: map[string]map[string]v1.SecretKeySelector{"client.rgw.default.a": {"rgw keystone admin password": secretRef}}},
			monConfig:   dumpOf(storedPassword{ownSection, "", "user-set"}),
		},
		// A password the user sets anywhere else is kept under another key.
		{
			name: "password set through cephConfig global", keystone: testKeystoneSpec(),
			clusterSpec: cephv1.ClusterSpec{CephConfig: map[string]map[string]string{"global": {"rgw_keystone_admin_password": "user-set"}}},
			monConfig:   rooksCopy, wantRemoved: true,
		},
		{
			name: "password set through cephConfig for this store", keystone: testKeystoneSpec(),
			clusterSpec: cephv1.ClusterSpec{CephConfig: map[string]map[string]string{"client.rgw.default": {"rgw_keystone_admin_password": "user-set"}}},
			monConfig:   rooksCopy, wantRemoved: true,
		},
		{
			name: "password set through cephConfig for this gateway on one host", keystone: testKeystoneSpec(),
			clusterSpec: cephv1.ClusterSpec{CephConfig: map[string]map[string]string{"client.rgw.default.a/host:node-1": {"rgw_keystone_admin_password": "user-set"}}},
			monConfig:   rooksCopy, wantRemoved: true,
		},
		{
			name: "password set through rgwCommandFlags", keystone: testKeystoneSpec(),
			gateway:   cephv1.GatewaySpec{RgwCommandFlags: map[string]string{"rgw_keystone_admin_password": "user-set"}},
			monConfig: rooksCopy, wantRemoved: true,
		},
		// A path that the store's settings give the gateways through the mon config store replaces
		// the password only once it is stored there.
		{
			name: "password path set through rgwConfig", keystone: testKeystoneSpec(), gateway: pathInRgwConfig,
			monConfig: withPath(rooksCopy, ownSection, "", "/etc/pw"), wantRemoved: true,
		},
		{
			name: "password path set through rgwConfig but not stored", keystone: testKeystoneSpec(), gateway: pathInRgwConfig,
			monConfig: rooksCopy, wantDeferred: true,
		},
		{
			name: "password path set through rgwConfigFromSecret but not stored", keystone: testKeystoneSpec(),
			gateway:   cephv1.GatewaySpec{RgwConfigFromSecret: map[string]v1.SecretKeySelector{"rgw keystone admin password path": secretRef}},
			monConfig: rooksCopy, wantDeferred: true,
		},
		{
			name: "password path set through rgwConfig but stored only for one host", keystone: testKeystoneSpec(), gateway: pathInRgwConfig,
			monConfig: withPath(rooksCopy, ownSection, "host:node-1", "/etc/pw"), wantDeferred: true,
		},
		{
			name: "password path set through rgwConfig but stored for the whole store", keystone: testKeystoneSpec(), gateway: pathInRgwConfig,
			monConfig: withPath(rooksCopy, "client.rgw.default", "", "/etc/pw"), wantDeferred: true,
		},
		{
			name: "password path set through rgwConfig while pods with the previous template remain", keystone: testKeystoneSpec(), gateway: pathInRgwConfig,
			monConfig: withPath(rooksCopy, ownSection, "", "/etc/pw"), deployment: deployment(2, 2, 2, 1), wantDeferred: true,
		},
		// A flag reaches the gateways with the rollout.
		{
			name: "password path set through rgwConfig and rgwCommandFlags", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{
				RgwConfig:       map[string]string{"rgw_keystone_admin_password_path": "/etc/pw"},
				RgwCommandFlags: map[string]string{"rgw_keystone_admin_password_path": "/etc/pw"},
			},
			monConfig: rooksCopy, wantRemoved: true,
		},
		{
			name: "password path set through rgwConfig and a password through rgwCommandFlags", keystone: testKeystoneSpec(),
			gateway: cephv1.GatewaySpec{
				RgwConfig:       map[string]string{"rgw_keystone_admin_password_path": ""},
				RgwCommandFlags: map[string]string{"rgw_keystone_admin_password": "user-set"},
			},
			monConfig: withPath(rooksCopy, ownSection, "", ""), wantRemoved: true,
		},
		{name: "nothing to remove", keystone: testKeystoneSpec(), monConfig: dumpOf()},
		// Only the gateway's own section holds what Rook stored; a password the gateway receives
		// from elsewhere is left alone.
		{
			name: "the password comes from global", keystone: testKeystoneSpec(),
			monConfig: dumpOf(storedPassword{"global", "", "user-set"}),
		},
		{
			name: "the password comes from the store's section", keystone: testKeystoneSpec(),
			monConfig: dumpOf(storedPassword{"client.rgw.default", "", "user-set"}),
		},
		{
			name: "the password in the gateway's section is masked", keystone: testKeystoneSpec(),
			monConfig: dumpOf(storedPassword{ownSection, "host:node-1", "user-set"}),
		},
		{
			name: "the password in the gateway's section is empty", keystone: testKeystoneSpec(),
			monConfig: dumpOf(storedPassword{ownSection, "", " "}),
		},
		{
			name: "the password is in global and in the gateway's section", keystone: testKeystoneSpec(),
			monConfig: dumpOf(storedPassword{"global", "", "user-set"}, storedPassword{ownSection, "", password}), wantRemoved: true,
		},
		{
			name: "the password is in global and masked in the gateway's section", keystone: testKeystoneSpec(),
			monConfig: dumpOf(storedPassword{"global", "", "user-set"}, storedPassword{ownSection, "host:node-1", password}),
		},
		{
			name: "the password is in another gateway's section", keystone: testKeystoneSpec(),
			monConfig: dumpOf(storedPassword{"client.rgw.other.a", "", password}),
		},
		{name: "Rook's copy", keystone: testKeystoneSpec(), monConfig: rooksCopy, wantRemoved: true},
		// Pods with an earlier template may have been started with flags that make them read it.
		{name: "pods with the previous template remain", keystone: testKeystoneSpec(), monConfig: rooksCopy, deployment: deployment(2, 2, 2, 1), wantDeferred: true},
		{name: "the deployment controller has not seen the update", keystone: testKeystoneSpec(), monConfig: rooksCopy, deployment: deployment(3, 2, 2, 2), wantDeferred: true},
		{name: "a replaced pod is not yet created", keystone: testKeystoneSpec(), monConfig: rooksCopy, deployment: deployment(2, 2, 1, 1), wantDeferred: true},
		{name: "nothing to remove while pods with the previous template remain", keystone: testKeystoneSpec(), monConfig: dumpOf(), deployment: deployment(2, 2, 2, 1)},
		{
			name: "the deployment cannot be read", keystone: testKeystoneSpec(), monConfig: rooksCopy, noDeployment: true,
			wantErr: `failed to get rgw deployment "rook-ceph-rgw-default-a"`,
		},
		{
			name: "reading the mon store fails", keystone: testKeystoneSpec(), monConfig: rooksCopy, getErr: errors.New("mon unavailable"),
			wantErr: `failed to check for "rgw_keystone_admin_password" in the mon configuration database: failed to dump the mon configuration database`,
		},
		{
			name: "the dump cannot be parsed", keystone: testKeystoneSpec(), monConfig: `[{"section":"client.rgw.default.a","name":"rgw_keystone_admin_password","value":"` + password,
			wantErr: `failed to parse the dump of the mon configuration database`,
		},
		{
			name: "removing the password fails", keystone: testKeystoneSpec(), monConfig: rooksCopy, rmErr: errors.New("mon unavailable"),
			wantRemoved: true,
			wantErr:     `failed to remove "rgw_keystone_admin_password" for "client.rgw.default.a" from the mon configuration database`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := simpleStore()
			store.Spec.Auth.Keystone = tt.keystone
			store.Spec.Gateway = tt.gateway
			clientset := test.New(t, 1)
			if !tt.noDeployment {
				d := tt.deployment
				if d == nil {
					d = deployment(2, 2, 2, 2)
				}
				_, err := clientset.AppsV1().Deployments(store.Namespace).Create(t.Context(), d, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			var allArgs []string
			removed := false
			executor := &exectest.MockExecutor{
				MockExecuteCommandWithTimeout: func(_ time.Duration, _ string, args ...string) (string, error) {
					allArgs = append(allArgs, args...)
					switch {
					case args[0] == "config" && args[1] == "dump":
						return tt.monConfig, tt.getErr
					case args[0] == "config" && args[1] == "rm" && args[3] == "rgw_keystone_admin_password":
						assert.Equal(t, ownSection, args[2])
						removed = true
						return "", tt.rmErr
					}
					return "", errors.Errorf("unexpected command %q", args)
				},
			}
			c := &clusterConfig{
				context:     &clusterd.Context{Clientset: clientset, Executor: executor},
				clusterInfo: cephclient.AdminTestClusterInfo(store.Namespace),
				store:       store,
				clusterSpec: &tt.clusterSpec,
			}

			deferred, err := c.removeKeystonePasswordFromMonStore(&rgwConfig{ResourceName: "rook-ceph-rgw-default-a", Auth: store.Spec.Auth})
			if tt.wantErr != "" {
				require.Error(t, err)
				require.False(t, strings.Contains(err.Error(), password), "the password must not appear in an error")
				assert.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantDeferred, deferred)
			assert.Equal(t, tt.wantRemoved, removed)
			for _, arg := range allArgs {
				assert.False(t, strings.Contains(arg, password), "the password must not appear on a command line")
			}
		})
	}

	t.Run("no CephCluster spec", func(t *testing.T) {
		c := &clusterConfig{store: simpleStore()}
		assert.False(t, c.userOwnsStoredPassword(ownSection))
	})
}

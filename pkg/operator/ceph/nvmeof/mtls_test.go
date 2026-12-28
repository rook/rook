/*
Copyright 2025 The Rook Authors. All rights reserved.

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

package nvmeof

import (
	"context"
	"testing"

	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/client/clientset/versioned/scheme"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestMTLSEnabled(t *testing.T) {
	r, _ := newDeploymentSpecTest(t)
	r.opManagerContext = context.TODO()
	enabled := func(nvmeof *cephv1.CephNVMeOFGateway) bool {
		cfg, err := r.effectiveGatewayConfig(nvmeof)
		require.NoError(t, err)
		return mtlsEnabled(cfg)
	}

	nvmeof := testGateway()
	assert.False(t, enabled(nvmeof))
	for v, want := range map[string]bool{
		"True": true, "true": true, " yes ": true, "on": true, "1": true,
		"False": false, "no": false, "0": false, "": false, "enabled": false,
	} {
		nvmeof.Spec.NVMeOFConfig = map[string]map[string]string{"gateway": {"enable_auth": v}}
		assert.Equal(t, want, enabled(nvmeof), "enable_auth=%q", v)
	}

	// With configMapRef nvmeofConfig is ignored and the ConfigMap decides.
	nvmeof = testGateway()
	nvmeof.Spec.ConfigMapRef = "user-config"
	nvmeof.Spec.NVMeOFConfig = map[string]map[string]string{"gateway": {"enable_auth": "False"}}
	_, err := r.context.Clientset.CoreV1().ConfigMaps(nvmeof.Namespace).Create(context.TODO(), &v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "user-config", Namespace: nvmeof.Namespace},
		Data:       map[string]string{configKey: "[gateway]\ngroup = group-a\nEnable_Auth = True\n"},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	assert.True(t, enabled(nvmeof))
}

func TestGatewayConfigPointsAtMTLSDir(t *testing.T) {
	conf, err := getNVMeOFGatewayConfig(nvmeofPoolName, "gw", "10.0.0.1", "group-a", false, true, nil)
	require.NoError(t, err)
	for _, f := range mtlsFiles {
		assert.Contains(t, conf, mtlsDir+"/"+f)
	}
	assert.NotContains(t, conf, "./server.key")

	// The user still decides whether auth is on.
	conf, err = getNVMeOFGatewayConfig(nvmeofPoolName, "gw", "10.0.0.1", "group-a", false, true,
		map[string]map[string]string{"gateway": {"enable_auth": "True"}})
	require.NoError(t, err)
	assert.Contains(t, conf, "enable_auth                      = True")
}

func findMTLSVolume(spec v1.PodSpec) (*v1.Volume, *v1.VolumeMount) {
	var vol *v1.Volume
	var mount *v1.VolumeMount
	for i := range spec.Volumes {
		if spec.Volumes[i].Name == mtlsVolName {
			vol = &spec.Volumes[i]
		}
	}
	for i := range spec.InitContainers[0].VolumeMounts {
		if spec.InitContainers[0].VolumeMounts[i].Name == mtlsVolName {
			mount = &spec.InitContainers[0].VolumeMounts[i]
		}
	}
	return vol, mount
}

func TestDeploymentMountsMTLSOnlyWhenEnabled(t *testing.T) {
	r, configHash := newDeploymentSpecTest(t)
	r.opManagerContext = context.TODO()
	nvmeof := testGateway()

	d, err := r.makeDeployment(nvmeof, "0", "rook-ceph-nvmeof-my-nvmeof-config", configHash)
	require.NoError(t, err)
	vol, mount := findMTLSVolume(d.Spec.Template.Spec)
	assert.Nil(t, vol)
	assert.Nil(t, mount)
	assert.NotContains(t, d.Spec.Template.Annotations, mtlsHashAnnotation)

	nvmeof.Spec.NVMeOFConfig = map[string]map[string]string{"gateway": {"enable_auth": "True"}}
	_, err = r.makeDeployment(nvmeof, "0", "rook-ceph-nvmeof-my-nvmeof-config", configHash)
	assert.Error(t, err, "no deployment without the Secret")
	s := testMTLSSecret(nvmeof)
	_, err = r.context.Clientset.CoreV1().Secrets(nvmeof.Namespace).Create(context.TODO(), s, metav1.CreateOptions{})
	require.NoError(t, err)

	d, err = r.makeDeployment(nvmeof, "0", "rook-ceph-nvmeof-my-nvmeof-config", configHash)
	require.NoError(t, err)
	spec := d.Spec.Template.Spec
	vol, mount = findMTLSVolume(spec)
	require.NotNil(t, vol)
	require.NotNil(t, vol.Secret)
	assert.Equal(t, "rook-ceph-nvmeof-my-nvmeof-mtls", vol.Secret.SecretName)
	require.Len(t, vol.Secret.Items, len(mtlsFiles))
	for _, it := range vol.Secret.Items {
		assert.Equal(t, int32(0o400), *it.Mode)
	}
	require.NotNil(t, mount)
	assert.Equal(t, mtlsMountDir, mount.MountPath)
	assert.True(t, mount.ReadOnly)
	// The daemon reads the copies, not the Secret.
	for _, m := range spec.Containers[0].VolumeMounts {
		assert.NotEqual(t, mtlsVolName, m.Name)
	}
	// The other mounts are still there.
	names := map[string]bool{}
	for _, m := range spec.InitContainers[0].VolumeMounts {
		names[m.Name] = true
	}
	assert.True(t, names[encryptionKeyVolName])

	for _, f := range mtlsFiles {
		assert.Contains(t, connectionConfigScript, f)
	}
	assert.Contains(t, connectionConfigScript, "/tmp/nvmeof-mtls")
	assert.Contains(t, connectionConfigScript, mtlsDir)

	// New certificates change the pod template, so the gateways restart with them.
	firstHash := d.Spec.Template.Annotations[mtlsHashAnnotation]
	assert.NotEmpty(t, firstHash)
	s.Data["server.crt"] = []byte("renewed")
	_, err = r.context.Clientset.CoreV1().Secrets(nvmeof.Namespace).Update(context.TODO(), s, metav1.UpdateOptions{})
	require.NoError(t, err)
	d, err = r.makeDeployment(nvmeof, "0", "rook-ceph-nvmeof-my-nvmeof-config", configHash)
	require.NoError(t, err)
	assert.NotEmpty(t, d.Spec.Template.Annotations[mtlsHashAnnotation])
	assert.NotEqual(t, firstHash, d.Spec.Template.Annotations[mtlsHashAnnotation])
}

func testMTLSSecret(nvmeof *cephv1.CephNVMeOFGateway) *v1.Secret {
	return &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: mtlsSecretName(nvmeof), Namespace: nvmeof.Namespace},
		Data: map[string][]byte{
			"server.key": []byte("sk"), "server.crt": []byte("sc"), "client.key": []byte("ck"), "client.crt": []byte("cc"),
		},
	}
}

func TestMTLSSecretOwners(t *testing.T) {
	ctx := context.TODO()
	s := scheme.Scheme
	require.NoError(t, cephv1.AddToScheme(s))
	a := testGateway()
	b := testGateway()
	b.Name = "other"
	elsewhere := testGateway()
	elsewhere.Namespace = "other-ns"
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(a, b, elsewhere).Build()

	reqs := mtlsSecretOwners(ctx, c, testMTLSSecret(a))
	require.Len(t, reqs, 1)
	assert.Equal(t, types.NamespacedName{Namespace: a.Namespace, Name: a.Name}, reqs[0].NamespacedName)

	for _, name := range []string{"rook-ceph-nvmeof-nobody-mtls", "rook-ceph-admin-keyring", "my-nvmeof-mtls"} {
		other := &v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: a.Namespace}}
		assert.Empty(t, mtlsSecretOwners(ctx, c, other), name)
	}
}

func TestCheckMTLSSecret(t *testing.T) {
	r, _ := newDeploymentSpecTest(t)
	r.opManagerContext = context.TODO()
	nvmeof := testGateway()
	secrets := r.context.Clientset.CoreV1().Secrets(nvmeof.Namespace)

	// Off: nothing is required.
	hash, err := r.checkMTLSSecret(nvmeof, false)
	require.NoError(t, err)
	assert.Empty(t, hash)

	_, err = r.checkMTLSSecret(nvmeof, true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rook-ceph-nvmeof-my-nvmeof-mtls")

	s := testMTLSSecret(nvmeof)
	delete(s.Data, "client.crt")
	_, err = secrets.Create(context.TODO(), s, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = r.checkMTLSSecret(nvmeof, true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "client.crt")

	s.Data["client.crt"] = []byte("c")
	_, err = secrets.Update(context.TODO(), s, metav1.UpdateOptions{})
	require.NoError(t, err)
	hash, err = r.checkMTLSSecret(nvmeof, true)
	require.NoError(t, err)
	assert.NotEmpty(t, hash)
}

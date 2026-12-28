/*
Copyright 2024 The Rook Authors. All rights reserved.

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

package csi

import (
	"strings"
	"testing"

	csiopv1 "github.com/ceph/ceph-csi-operator/api/v1"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/client/clientset/versioned/scheme"
	clienttest "github.com/rook/rook/pkg/daemon/ceph/client/test"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestCreateUpdateClientProfile(t *testing.T) {
	c := clienttest.CreateTestClusterInfo(3)
	c.CSIDriverSpec = cephv1.CSIDriverSpec{
		CephFS: cephv1.CSICephFSSpec{
			KernelMountOptions: "ms_mode=crc",
		},
	}

	kernelMountKeyVal := strings.Split(c.CSIDriverSpec.CephFS.KernelMountOptions, "=")
	assert.Equal(t, len(kernelMountKeyVal), 2)
	assert.Equal(t, kernelMountKeyVal[0], "ms_mode")
	assert.Equal(t, kernelMountKeyVal[1], "crc")

	const (
		clusterNamespace  = "cluster-ns"
		operatorNamespace = "operator-ns"
	)
	c.Namespace = clusterNamespace
	c.SetName("testcluster")
	t.Setenv(k8sutil.PodNamespaceEnvVar, operatorNamespace)

	cephBlockPoolRadosNamespacedName := types.NamespacedName{Namespace: operatorNamespace, Name: "cephBlockPoolRadosNames"}
	cephSubVolGrpNamespacedName := types.NamespacedName{Namespace: operatorNamespace, Name: "cephSubVolumeGroupNames"}
	cephSubVolGrpRadosNamespaceNamespacedName := types.NamespacedName{Namespace: operatorNamespace, Name: "radosNamespaceName"}
	csiOpClientProfile := &csiopv1.ClientProfile{}
	secretsList := &v1.SecretList{}

	// Register operator types with the runtime scheme.
	s := scheme.Scheme
	s.AddKnownTypes(cephv1.SchemeGroupVersion, csiOpClientProfile, secretsList)
	object := []runtime.Object{
		csiOpClientProfile,
	}

	// Create a fake client to mock API calls.
	cl := fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(object...).Build()
	err := CreateUpdateClientProfileRadosNamespace(t.Context(), cl, c, cephBlockPoolRadosNamespacedName.Name, cephBlockPoolRadosNamespacedName.Name)
	assert.NoError(t, err)

	err = CreateUpdateClientProfileSubVolumeGroup(t.Context(), cl, c, cephSubVolGrpNamespacedName.Name, cephSubVolGrpNamespacedName.Name, cephSubVolGrpRadosNamespaceNamespacedName.Name)
	assert.NoError(t, err)

	err = cl.Get(t.Context(), cephBlockPoolRadosNamespacedName, csiOpClientProfile)
	assert.NoError(t, err)
	assert.Equal(t, csiOpClientProfile.Spec.Rbd.RadosNamespace, cephBlockPoolRadosNamespacedName.Name)
	assert.Equal(t, "rook-ceph-operator", csiOpClientProfile.Labels["app.kubernetes.io/managed-by"])
	assert.Equal(t, "rook-ceph-operator", csiOpClientProfile.Labels["app.kubernetes.io/created-by"])
	assert.Equal(t, clusterNamespace, csiOpClientProfile.Labels[k8sutil.ClusterAttr])

	err = cl.Get(t.Context(), cephSubVolGrpNamespacedName, csiOpClientProfile)
	assert.NoError(t, err)
	assert.Equal(t, csiOpClientProfile.Spec.CephFs.SubVolumeGroup, cephSubVolGrpNamespacedName.Name)
	assert.Equal(t, csiOpClientProfile.Spec.CephFs.KernelMountOptions["ms_mode"], kernelMountKeyVal[1])
	assert.Equal(t, *csiOpClientProfile.Spec.CephFs.RadosNamespace, cephSubVolGrpRadosNamespaceNamespacedName.Name)
	assert.Equal(t, "rook-ceph-operator", csiOpClientProfile.Labels["app.kubernetes.io/managed-by"])
	assert.Equal(t, clusterNamespace, csiOpClientProfile.Labels[k8sutil.ClusterAttr])
}

func TestCreateUpdateClientProfileWithoutClusterName(t *testing.T) {
	const (
		clusterNamespace  = "cluster-ns"
		operatorNamespace = "operator-ns"
	)
	c := clienttest.CreateTestClusterInfo(1)
	c.Namespace = clusterNamespace
	c.SetName("")
	t.Setenv(k8sutil.PodNamespaceEnvVar, operatorNamespace)

	s := scheme.Scheme
	s.AddKnownTypes(cephv1.SchemeGroupVersion, &csiopv1.ClientProfile{}, &v1.SecretList{})
	cl := fake.NewClientBuilder().WithScheme(s).Build()

	// LoadClusterInfo returns a clusterInfo whose name is not set. Setting the
	// ownership labels must not depend on NamespacedName(), which panics then.
	assert.NotPanics(t, func() {
		err := CreateUpdateClientProfileRadosNamespace(t.Context(), cl, c, "rados-namespace", "cluster-id")
		assert.NoError(t, err)
	})

	profile := &csiopv1.ClientProfile{}
	err := cl.Get(t.Context(), types.NamespacedName{Name: "cluster-id", Namespace: operatorNamespace}, profile)
	assert.NoError(t, err)
	assert.Equal(t, "rook-ceph-operator", profile.Labels["app.kubernetes.io/managed-by"])
	assert.Equal(t, "rook-ceph-operator", profile.Labels["app.kubernetes.io/created-by"])
	assert.Equal(t, clusterNamespace, profile.Labels[k8sutil.ClusterAttr])
}

func TestCreateDefaultClientProfile(t *testing.T) {
	const (
		clusterNamespace  = "test"
		operatorNamespace = "test-operator"
	)
	c := clienttest.CreateTestClusterInfo(1)
	c.Namespace = clusterNamespace
	t.Setenv(k8sutil.PodNamespaceEnvVar, operatorNamespace)

	s := runtime.NewScheme()
	assert.NoError(t, v1.AddToScheme(s))
	assert.NoError(t, csiopv1.AddToScheme(s))

	t.Run("uses default secret names when no secrets are annotated", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(s).Build()

		err := CreateDefaultClientProfile(cl, c)
		assert.NoError(t, err)

		profile := &csiopv1.ClientProfile{}
		err = cl.Get(t.Context(), types.NamespacedName{Name: clusterNamespace, Namespace: operatorNamespace}, profile)
		assert.NoError(t, err)
		assert.Equal(t, CsiCephFSProvisionerSecret, profile.Spec.CephFs.CephCsiSecrets.ControllerPublishSecret.Name)
		assert.Equal(t, CsiRBDProvisionerSecret, profile.Spec.Rbd.CephCsiSecrets.ControllerPublishSecret.Name)
		assert.Equal(t, CsiRBDNodeSecret, profile.Spec.Rbd.CephCsiSecrets.NodePublishSecret.Name)
		assert.Equal(t, "rook-ceph-operator", profile.Labels["app.kubernetes.io/managed-by"])
		assert.Equal(t, "rook-ceph-operator", profile.Labels["app.kubernetes.io/created-by"])
		assert.Equal(t, clusterNamespace, profile.Labels[k8sutil.ClusterAttr])
	})

	t.Run("uses annotated secret names from a restricted external import", func(t *testing.T) {
		annotated := func(name, annotationKey string) *v1.Secret {
			return &v1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:        name,
					Namespace:   clusterNamespace,
					Annotations: map[string]string{annotationKey: "true"},
				},
			}
		}
		existing := &csiopv1.ClientProfile{ObjectMeta: metav1.ObjectMeta{Name: clusterNamespace, Namespace: operatorNamespace}}
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(
			annotated("rook-csi-cephfs-provisioner-k8s-myfs", cephFSProvisionerSecretAnnotation),
			annotated("rook-csi-rbd-provisioner-k8s-pool", rbdProvisionerSecretAnnotation),
			annotated("rook-csi-rbd-node-k8s-pool", rbdNodeSecretAnnotation),
			existing,
		).Build()

		// an existing default profile with the default names must be updated too
		err := CreateDefaultClientProfile(cl, c)
		assert.NoError(t, err)

		profile := &csiopv1.ClientProfile{}
		err = cl.Get(t.Context(), types.NamespacedName{Name: clusterNamespace, Namespace: operatorNamespace}, profile)
		assert.NoError(t, err)
		assert.Equal(t, "rook-csi-cephfs-provisioner-k8s-myfs", profile.Spec.CephFs.CephCsiSecrets.ControllerPublishSecret.Name)
		assert.Equal(t, clusterNamespace, profile.Spec.CephFs.CephCsiSecrets.ControllerPublishSecret.Namespace)
		assert.Equal(t, "rook-csi-rbd-provisioner-k8s-pool", profile.Spec.Rbd.CephCsiSecrets.ControllerPublishSecret.Name)
		assert.Equal(t, "rook-csi-rbd-node-k8s-pool", profile.Spec.Rbd.CephCsiSecrets.NodePublishSecret.Name)
		assert.Equal(t, clusterNamespace, profile.Spec.Rbd.CephCsiSecrets.NodePublishSecret.Namespace)
		// labels are backfilled on the pre-existing profile
		assert.Equal(t, "rook-ceph-operator", profile.Labels["app.kubernetes.io/managed-by"])
		assert.Equal(t, "rook-ceph-operator", profile.Labels["app.kubernetes.io/created-by"])
		assert.Equal(t, clusterNamespace, profile.Labels[k8sutil.ClusterAttr])
	})
}

func TestGetSecretNameByAnnotation(t *testing.T) {
	ns := "test-ns"
	annotationKey := rbdProvisionerSecretAnnotation
	defaultName := "rook-csi-rbd-provisioner"

	t.Run("return matching secret name when annotation value is true", func(t *testing.T) {
		secret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "custom-rbd-secret",
				Namespace: ns,
				Annotations: map[string]string{
					annotationKey: "true",
				},
			},
		}
		cl := fake.NewClientBuilder().WithObjects(secret).Build()

		name, err := getSecretNameByAnnotation(cl, t.Context(), ns, annotationKey, defaultName)
		assert.NoError(t, err)
		assert.Equal(t, "custom-rbd-secret", name)
	})

	t.Run("return default name when no secret has the annotation", func(t *testing.T) {
		secret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "unrelated-secret",
				Namespace: ns,
			},
		}
		cl := fake.NewClientBuilder().WithObjects(secret).Build()

		name, err := getSecretNameByAnnotation(cl, t.Context(), ns, annotationKey, defaultName)
		assert.NoError(t, err)
		assert.Equal(t, defaultName, name)
	})

	t.Run("return default name when annotation value is not true", func(t *testing.T) {
		secret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "some-secret",
				Namespace: ns,
				Annotations: map[string]string{
					annotationKey: "false",
				},
			},
		}
		cl := fake.NewClientBuilder().WithObjects(secret).Build()

		name, err := getSecretNameByAnnotation(cl, t.Context(), ns, annotationKey, defaultName)
		assert.NoError(t, err)
		assert.Equal(t, defaultName, name)
	})

	t.Run("return default name when no secrets exist", func(t *testing.T) {
		cl := fake.NewClientBuilder().Build()

		name, err := getSecretNameByAnnotation(cl, t.Context(), ns, annotationKey, defaultName)
		assert.NoError(t, err)
		assert.Equal(t, defaultName, name)
	})

	t.Run("return first matching secret when multiple match", func(t *testing.T) {
		secret1 := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "first-secret",
				Namespace: ns,
				Annotations: map[string]string{
					annotationKey: "true",
				},
			},
		}
		secret2 := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "second-secret",
				Namespace: ns,
				Annotations: map[string]string{
					annotationKey: "true",
				},
			},
		}
		cl := fake.NewClientBuilder().WithObjects(secret1, secret2).Build()

		name, err := getSecretNameByAnnotation(cl, t.Context(), ns, annotationKey, defaultName)
		assert.NoError(t, err)
		assert.Contains(t, []string{"first-secret", "second-secret"}, name)
	})
}

func TestDeleteCSIOperatorResources(t *testing.T) {
	ns := "test"
	c := clienttest.CreateTestClusterInfo(1)
	c.Namespace = ns
	t.Setenv(k8sutil.PodNamespaceEnvVar, ns)

	s := scheme.Scheme
	s.AddKnownTypes(cephv1.SchemeGroupVersion, &csiopv1.CephConnection{}, &csiopv1.ClientProfile{})

	t.Run("deletes existing CRs", func(t *testing.T) {
		conn := &csiopv1.CephConnection{
			ObjectMeta: metav1.ObjectMeta{Name: ns, Namespace: ns},
		}
		profile := &csiopv1.ClientProfile{
			ObjectMeta: metav1.ObjectMeta{Name: ns, Namespace: ns},
		}
		cl := fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(conn, profile).Build()

		err := DeleteCSIOperatorResources(cl, c)
		assert.NoError(t, err)

		err = cl.Get(t.Context(), types.NamespacedName{Name: ns, Namespace: ns}, conn)
		assert.True(t, apierrors.IsNotFound(err), "CephConnection should be deleted")

		err = cl.Get(t.Context(), types.NamespacedName{Name: ns, Namespace: ns}, profile)
		assert.True(t, apierrors.IsNotFound(err), "ClientProfile should be deleted")
	})

	t.Run("no error when CRs do not exist", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(s).Build()
		err := DeleteCSIOperatorResources(cl, c)
		assert.NoError(t, err)
	})
}

func TestParseMountOptions(t *testing.T) {
	t.Run("single mount option", func(t *testing.T) {
		options := "ms_mode=crc"
		result := parseMountOptions(options)
		assert.Equal(t, 1, len(result))
		assert.Equal(t, "crc", result["ms_mode"])
	})

	t.Run("multiple mount options", func(t *testing.T) {
		options := "ms_mode=prefer-secure,recover_session=clean"
		result := parseMountOptions(options)
		assert.Equal(t, 2, len(result))
		assert.Equal(t, "prefer-secure", result["ms_mode"])
		assert.Equal(t, "clean", result["recover_session"])
	})

	t.Run("multiple mount options with spaces", func(t *testing.T) {
		options := "ms_mode=prefer-secure, recover_session=clean"
		result := parseMountOptions(options)
		assert.Equal(t, 2, len(result))
		assert.Equal(t, "prefer-secure", result["ms_mode"])
		assert.Equal(t, "clean", result["recover_session"])
	})

	t.Run("empty string", func(t *testing.T) {
		options := ""
		result := parseMountOptions(options)
		assert.Equal(t, 0, len(result))
	})
}

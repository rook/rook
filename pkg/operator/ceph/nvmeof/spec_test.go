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
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	rookclient "github.com/rook/rook/pkg/client/clientset/versioned/fake"
	"github.com/rook/rook/pkg/client/clientset/versioned/scheme"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	cephconfig "github.com/rook/rook/pkg/operator/ceph/config"
	cephTest "github.com/rook/rook/pkg/operator/ceph/test"
	cephver "github.com/rook/rook/pkg/operator/ceph/version"
	optest "github.com/rook/rook/pkg/operator/test"
	exectest "github.com/rook/rook/pkg/util/exec/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ini "gopkg.in/ini.v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newDeploymentSpecTest(t *testing.T) (*ReconcileCephNVMeOFGateway, string) {
	clientset := optest.New(t, 1)
	executor := &exectest.MockExecutor{
		MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, arg ...string) (string, error) {
			if command == "ceph" && arg[0] == "config" && arg[1] == "get" {
				return "quay.io/ceph/nvmeof:1.5", nil
			}
			return "", nil
		},
	}
	c := &clusterd.Context{
		Executor:      executor,
		RookClientset: rookclient.NewSimpleClientset(),
		Clientset:     clientset,
	}

	s := scheme.Scheme
	object := []runtime.Object{
		&cephv1.CephNVMeOFGateway{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
			TypeMeta: controllerTypeMeta,
			Spec: cephv1.NVMeOFGatewaySpec{
				Image:     "quay.io/ceph/nvmeof:1.5",
				Group:     "group-a",
				Instances: 1,
			},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(object...).Build()

	r := &ReconcileCephNVMeOFGateway{
		client:  cl,
		scheme:  scheme.Scheme,
		context: c,
		clusterInfo: &cephclient.ClusterInfo{
			FSID:        "myfsid",
			CephVersion: cephver.Squid,
			Context:     t.Context(),
		},
		cephClusterSpec: &cephv1.ClusterSpec{
			CephVersion: cephv1.CephVersionSpec{
				Image: "quay.io/ceph/ceph:v19",
			},
		},
	}

	configHash := "dcb0d2f5f5e86ec4929d8243cd640b8154165f8ff9b89809964fc7993e9b0101"

	return r, configHash
}

func TestDeploymentSpec(t *testing.T) {
	t.Run("basic", func(t *testing.T) {
		nvmeof := &cephv1.CephNVMeOFGateway{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-nvmeof",
				Namespace: "rook-ceph-test-ns",
			},
			Spec: cephv1.NVMeOFGatewaySpec{
				Image:     "quay.io/ceph/nvmeof:1.5",
				Group:     "group-a",
				Instances: 3,
				Resources: v1.ResourceRequirements{
					Limits: v1.ResourceList{
						v1.ResourceCPU:    *resource.NewQuantity(500.0, resource.BinarySI),
						v1.ResourceMemory: *resource.NewQuantity(1024.0, resource.BinarySI),
					},
					Requests: v1.ResourceList{
						v1.ResourceCPU:    *resource.NewQuantity(200.0, resource.BinarySI),
						v1.ResourceMemory: *resource.NewQuantity(512.0, resource.BinarySI),
					},
				},
				PriorityClassName: "my-priority-class",
			},
		}

		r, configHash := newDeploymentSpecTest(t)

		configMapName := fmt.Sprintf("rook-ceph-nvmeof-%s-config", nvmeof.Name)
		d, err := r.makeDeployment(nvmeof, "0", configMapName, configHash)
		assert.NoError(t, err)
		assert.NotEmpty(t, d.Spec.Template.Annotations)
		assert.Equal(t, configHash, d.Spec.Template.Annotations["config-hash"])

		// Verify deployment labels contain Ceph requirements
		daemonID := nvmeof.Name + "-0"
		cephTest.AssertLabelsContainCephRequirements(t, d.ObjectMeta.Labels,
			"nvmeof", daemonID, AppName, nvmeof.Namespace, nvmeof.Name,
			"cephnvmeofgateways.ceph.rook.io", "ceph-nvmeof")

		podTemplate := optest.NewPodTemplateSpecTester(t, &d.Spec.Template)
		podTemplate.RunFullSuite(
			AppName,
			optest.ResourceLimitExpectations{
				CPUResourceLimit:      "500",
				MemoryResourceLimit:   "1Ki",
				CPUResourceRequest:    "200",
				MemoryResourceRequest: "512",
			},
		)
		assert.Equal(t, "my-priority-class", d.Spec.Template.Spec.PriorityClassName)
		assert.Equal(t, serviceAccountName, d.Spec.Template.Spec.ServiceAccountName)
	})

	t.Run("basic with default liveness-probe", func(t *testing.T) {
		nvmeof := &cephv1.CephNVMeOFGateway{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-nvmeof",
				Namespace: "rook-ceph-test-ns",
			},
			Spec: cephv1.NVMeOFGatewaySpec{
				Group:     "group-a",
				Instances: 3,
				Resources: v1.ResourceRequirements{
					Limits: v1.ResourceList{
						v1.ResourceCPU:    *resource.NewQuantity(500.0, resource.BinarySI),
						v1.ResourceMemory: *resource.NewQuantity(1024.0, resource.BinarySI),
					},
					Requests: v1.ResourceList{
						v1.ResourceCPU:    *resource.NewQuantity(200.0, resource.BinarySI),
						v1.ResourceMemory: *resource.NewQuantity(512.0, resource.BinarySI),
					},
				},
				PriorityClassName: "my-priority-class",
				LivenessProbe: &cephv1.ProbeSpec{
					Disabled: false,
				},
			},
		}

		r, configHash := newDeploymentSpecTest(t)
		configMapName := fmt.Sprintf("rook-ceph-nvmeof-%s-config", nvmeof.Name)
		d, err := r.makeDeployment(nvmeof, "0", configMapName, configHash)
		assert.NoError(t, err)
		assert.NotEmpty(t, d.Spec.Template.Annotations)

		var nvmeofCont *v1.Container = nil
		for i := range d.Spec.Template.Spec.Containers {
			if d.Spec.Template.Spec.Containers[i].Name == "nvmeof-gateway" {
				nvmeofCont = &d.Spec.Template.Spec.Containers[i]
				break
			}
		}
		assert.NotNil(t, nvmeofCont)
		assert.NotNil(t, nvmeofCont.LivenessProbe)
		assert.Equal(t, nvmeofCont.LivenessProbe.InitialDelaySeconds, int32(10))
		assert.Equal(t, nvmeofCont.LivenessProbe.FailureThreshold, int32(10))
		assert.GreaterOrEqual(t, nvmeofCont.LivenessProbe.TimeoutSeconds, int32(5))
	})

	t.Run("CR liveness-probe handler is replaced by the default handler", func(t *testing.T) {
		nvmeof := &cephv1.CephNVMeOFGateway{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-nvmeof",
				Namespace: "rook-ceph-test-ns",
			},
			Spec: cephv1.NVMeOFGatewaySpec{
				Image:     "quay.io/ceph/nvmeof:1.5",
				Group:     "group-a",
				Instances: 1,
				LivenessProbe: &cephv1.ProbeSpec{
					Probe: &v1.Probe{
						ProbeHandler: v1.ProbeHandler{
							Exec: &v1.ExecAction{Command: []string{"sh", "-c", "touch /tmp/cr-handler-ran"}},
						},
						InitialDelaySeconds: 42,
						PeriodSeconds:       17,
					},
				},
			},
		}

		r, configHash := newDeploymentSpecTest(t)
		configMapName := fmt.Sprintf("rook-ceph-nvmeof-%s-config", nvmeof.Name)
		d, err := r.makeDeployment(nvmeof, "0", configMapName, configHash)
		require.NoError(t, err)

		var nvmeofCont *v1.Container
		for i := range d.Spec.Template.Spec.Containers {
			if d.Spec.Template.Spec.Containers[i].Name == "nvmeof-gateway" {
				nvmeofCont = &d.Spec.Template.Spec.Containers[i]
				break
			}
		}
		require.NotNil(t, nvmeofCont)
		require.NotNil(t, nvmeofCont.LivenessProbe)
		assert.Equal(t, r.defaultLivenessProbe(nvmeof).ProbeHandler, nvmeofCont.LivenessProbe.ProbeHandler)
		assert.Nil(t, nvmeofCont.LivenessProbe.Exec)
		assert.Equal(t, int32(42), nvmeofCont.LivenessProbe.InitialDelaySeconds)
		assert.Equal(t, int32(17), nvmeofCont.LivenessProbe.PeriodSeconds)
		assert.Equal(t, int32(10), nvmeofCont.LivenessProbe.FailureThreshold)
	})

	t.Run("applies default placement when not specified", func(t *testing.T) {
		nvmeof := &cephv1.CephNVMeOFGateway{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-nvmeof",
				Namespace: "rook-ceph-test-ns",
			},
			Spec: cephv1.NVMeOFGatewaySpec{
				Image:     "quay.io/ceph/nvmeof:1.5",
				Group:     "group-a",
				Instances: 3,
			},
		}

		r, configHash := newDeploymentSpecTest(t)
		configMapName := fmt.Sprintf("rook-ceph-nvmeof-%s-config", nvmeof.Name)
		d, err := r.makeDeployment(nvmeof, "0", configMapName, configHash)
		assert.NoError(t, err)

		if assert.NotNil(t, d.Spec.Template.Spec.Affinity) {
			assert.Nil(t, d.Spec.Template.Spec.Affinity.PodAntiAffinity)
		}

		assert.Len(t, d.Spec.Template.Spec.TopologySpreadConstraints, 1)
		assert.Equal(t, int32(1), d.Spec.Template.Spec.TopologySpreadConstraints[0].MaxSkew)
		assert.Equal(t, "kubernetes.io/hostname", d.Spec.Template.Spec.TopologySpreadConstraints[0].TopologyKey)
		assert.Equal(t, v1.ScheduleAnyway, d.Spec.Template.Spec.TopologySpreadConstraints[0].WhenUnsatisfiable)
		assert.Equal(t, map[string]string{"app": AppName}, d.Spec.Template.Spec.TopologySpreadConstraints[0].LabelSelector.MatchLabels)
	})

	t.Run("user placement overrides default placement", func(t *testing.T) {
		nvmeof := &cephv1.CephNVMeOFGateway{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-nvmeof",
				Namespace: "rook-ceph-test-ns",
			},
			Spec: cephv1.NVMeOFGatewaySpec{
				Image:     "quay.io/ceph/nvmeof:1.5",
				Group:     "group-a",
				Instances: 3,
				Placement: cephv1.Placement{
					PodAntiAffinity: &v1.PodAntiAffinity{
						RequiredDuringSchedulingIgnoredDuringExecution: []v1.PodAffinityTerm{
							{
								TopologyKey: "topology.kubernetes.io/zone",
								LabelSelector: &metav1.LabelSelector{
									MatchLabels: map[string]string{
										"app": "custom-app",
									},
								},
							},
						},
					},
					TopologySpreadConstraints: []v1.TopologySpreadConstraint{
						{
							MaxSkew:           2,
							TopologyKey:       "topology.kubernetes.io/zone",
							WhenUnsatisfiable: v1.DoNotSchedule,
							LabelSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									"app": "custom-app",
								},
							},
						},
					},
				},
			},
		}

		r, configHash := newDeploymentSpecTest(t)
		configMapName := fmt.Sprintf("rook-ceph-nvmeof-%s-config", nvmeof.Name)
		d, err := r.makeDeployment(nvmeof, "0", configMapName, configHash)
		assert.NoError(t, err)

		assert.NotNil(t, d.Spec.Template.Spec.Affinity)
		assert.NotNil(t, d.Spec.Template.Spec.Affinity.PodAntiAffinity)
		assert.Len(t, d.Spec.Template.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution, 1)
		assert.Empty(t, d.Spec.Template.Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution)
		assert.Equal(t, "topology.kubernetes.io/zone", d.Spec.Template.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution[0].TopologyKey)
		assert.Equal(t, map[string]string{"app": "custom-app"}, d.Spec.Template.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution[0].LabelSelector.MatchLabels)
		assert.Len(t, d.Spec.Template.Spec.TopologySpreadConstraints, 1)
		assert.Equal(t, int32(2), d.Spec.Template.Spec.TopologySpreadConstraints[0].MaxSkew)
		assert.Equal(t, "topology.kubernetes.io/zone", d.Spec.Template.Spec.TopologySpreadConstraints[0].TopologyKey)
		assert.Equal(t, v1.DoNotSchedule, d.Spec.Template.Spec.TopologySpreadConstraints[0].WhenUnsatisfiable)
		assert.Equal(t, map[string]string{"app": "custom-app"}, d.Spec.Template.Spec.TopologySpreadConstraints[0].LabelSelector.MatchLabels)
	})

	t.Run("with host network", func(t *testing.T) {
		nvmeof := &cephv1.CephNVMeOFGateway{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-nvmeof",
				Namespace: "rook-ceph-test-ns",
			},
			Spec: cephv1.NVMeOFGatewaySpec{
				Image:     "quay.io/ceph/nvmeof:1.5",
				Group:     "group-a",
				Instances: 1,
			},
		}

		r, configHash := newDeploymentSpecTest(t)
		r.cephClusterSpec.Network = cephv1.NetworkSpec{
			HostNetwork: true,
		}

		configMapName := fmt.Sprintf("rook-ceph-nvmeof-%s-config", nvmeof.Name)
		d, err := r.makeDeployment(nvmeof, "0", configMapName, configHash)
		assert.NoError(t, err)
		assert.True(t, d.Spec.Template.Spec.HostNetwork)
		assert.Equal(t, v1.DNSClusterFirstWithHostNet, d.Spec.Template.Spec.DNSPolicy)

		svc := r.generateCephNVMeOFService(nvmeof, "0")
		assert.Equal(t, v1.ClusterIPNone, svc.Spec.ClusterIP)
	})

	t.Run("with custom configmap ref", func(t *testing.T) {
		nvmeof := &cephv1.CephNVMeOFGateway{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-nvmeof",
				Namespace: "rook-ceph-test-ns",
			},
			Spec: cephv1.NVMeOFGatewaySpec{
				Image:        "quay.io/ceph/nvmeof:1.5",
				Group:        "group-a",
				Instances:    1,
				ConfigMapRef: "custom-configmap",
			},
		}

		r, configHash := newDeploymentSpecTest(t)

		configMapName := "custom-configmap"
		d, err := r.makeDeployment(nvmeof, "0", configMapName, configHash)
		assert.NoError(t, err)
		assert.NotEmpty(t, d.Spec.Template.Annotations)

		var gatewayConfigVol *v1.Volume = nil
		for i := range d.Spec.Template.Spec.Volumes {
			if d.Spec.Template.Spec.Volumes[i].Name == "gateway-config" {
				gatewayConfigVol = &d.Spec.Template.Spec.Volumes[i]
				break
			}
		}
		assert.NotNil(t, gatewayConfigVol)
		assert.NotNil(t, gatewayConfigVol.ConfigMap)
		assert.Equal(t, "custom-configmap", gatewayConfigVol.ConfigMap.Name)
	})

	t.Run("init container configuration", func(t *testing.T) {
		nvmeof := &cephv1.CephNVMeOFGateway{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-nvmeof",
				Namespace: "rook-ceph-test-ns",
			},
			Spec: cephv1.NVMeOFGatewaySpec{
				Image:     "quay.io/ceph/nvmeof:1.5",
				Group:     "group-a",
				Instances: 1,
			},
		}

		r, configHash := newDeploymentSpecTest(t)

		configMapName := fmt.Sprintf("rook-ceph-nvmeof-%s-config", nvmeof.Name)
		d, err := r.makeDeployment(nvmeof, "0", configMapName, configHash)
		assert.NoError(t, err)

		assert.Len(t, d.Spec.Template.Spec.InitContainers, 1)
		initCont := d.Spec.Template.Spec.InitContainers[0]
		assert.Equal(t, "generate-ceph-conf", initCont.Name)
		assert.Equal(t, r.cephClusterSpec.CephVersion.Image, initCont.Image)
		assert.Equal(t, []string{"/bin/bash", "-c", connectionConfigScript}, initCont.Command)
		assert.Contains(t, initCont.Args, "--keyring=/etc/ceph/keyring")

		assertEnvVar(t, initCont.Env, "GATEWAY_NAME", instanceName(nvmeof, "0"))
		assertEnvVar(t, initCont.Env, "POOL_NAME", nvmeofPoolName)
		assertEnvVar(t, initCont.Env, "ANA_GROUP", nvmeof.Spec.Group)
		assertEnvVarPresent(t, initCont.Env, "POD_IP")

		volumeMountNames := []string{}
		for _, vm := range initCont.VolumeMounts {
			volumeMountNames = append(volumeMountNames, vm.Name)
		}
		assert.Contains(t, volumeMountNames, "ceph-admin-keyring")
		assert.Contains(t, volumeMountNames, "gateway-config")
		assert.Contains(t, volumeMountNames, "ceph-conf-emptydir")
	})

	t.Run("daemon container configuration", func(t *testing.T) {
		nvmeof := &cephv1.CephNVMeOFGateway{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-nvmeof",
				Namespace: "rook-ceph-test-ns",
			},
			Spec: cephv1.NVMeOFGatewaySpec{
				Image:     "quay.io/ceph/nvmeof:1.5",
				Group:     "group-a",
				Instances: 1,
			},
		}

		r, configHash := newDeploymentSpecTest(t)

		configMapName := fmt.Sprintf("rook-ceph-nvmeof-%s-config", nvmeof.Name)
		d, err := r.makeDeployment(nvmeof, "0", configMapName, configHash)
		assert.NoError(t, err)

		assert.Len(t, d.Spec.Template.Spec.Containers, 1)
		daemonCont := d.Spec.Template.Spec.Containers[0]
		assert.Equal(t, "nvmeof-gateway", daemonCont.Name)
		assert.Equal(t, nvmeof.Spec.Image, daemonCont.Image)

		expectedCephArgs := strings.Join(cephconfig.DefaultFlags(r.clusterInfo.FSID, "/etc/ceph/keyring"), " ")
		assertEnvVar(t, daemonCont.Env, "CEPH_ARGS", expectedCephArgs)

		portNames := []string{}
		for _, p := range daemonCont.Ports {
			portNames = append(portNames, p.Name)
		}
		assert.Contains(t, portNames, "io")
		assert.Contains(t, portNames, "gateway")
		assert.Contains(t, portNames, "monitor")
		assert.Contains(t, portNames, "discovery")

		assert.NotNil(t, daemonCont.SecurityContext)
		// SecurityContext should be set with privileged=true for NVMeOF gateway
		assert.NotNil(t, daemonCont.SecurityContext.Privileged)
		assert.True(t, *daemonCont.SecurityContext.Privileged)
	})

	t.Run("daemon container uses image from ceph config when not in CR", func(t *testing.T) {
		nvmeof := &cephv1.CephNVMeOFGateway{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-nvmeof",
				Namespace: "rook-ceph-test-ns",
			},
			Spec: cephv1.NVMeOFGatewaySpec{
				Group:     "group-a",
				Instances: 1,
			},
		}

		r, configHash := newDeploymentSpecTest(t)

		configMapName := fmt.Sprintf("rook-ceph-nvmeof-%s-config", nvmeof.Name)
		d, err := r.makeDeployment(nvmeof, "0", configMapName, configHash)
		assert.NoError(t, err)

		assert.Len(t, d.Spec.Template.Spec.Containers, 1)
		daemonCont := d.Spec.Template.Spec.Containers[0]
		assert.Equal(t, "nvmeof-gateway", daemonCont.Name)
		assert.Equal(t, "quay.io/ceph/nvmeof:1.5", daemonCont.Image)
	})

	t.Run("daemon container fails when image not in CR and ceph config is empty", func(t *testing.T) {
		nvmeof := &cephv1.CephNVMeOFGateway{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-nvmeof",
				Namespace: "rook-ceph-test-ns",
			},
			Spec: cephv1.NVMeOFGatewaySpec{
				Group:     "group-a",
				Instances: 1,
			},
		}

		r, configHash := newDeploymentSpecTest(t)
		executor := &exectest.MockExecutor{
			MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, arg ...string) (string, error) {
				return "", nil
			},
		}
		r.context.Executor = executor

		configMapName := fmt.Sprintf("rook-ceph-nvmeof-%s-config", nvmeof.Name)
		_, err := r.makeDeployment(nvmeof, "0", configMapName, configHash)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "NVMe-oF gateway image not specified")
	})

	t.Run("hostname set when instance name is valid", func(t *testing.T) {
		nvmeof := &cephv1.CephNVMeOFGateway{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-nvmeof",
				Namespace: "rook-ceph-test-ns",
			},
			Spec: cephv1.NVMeOFGatewaySpec{
				Image:     "quay.io/ceph/nvmeof:1.5",
				Group:     "group-a",
				Instances: 1,
			},
		}

		r, configHash := newDeploymentSpecTest(t)
		configMapName := fmt.Sprintf("rook-ceph-nvmeof-%s-config", nvmeof.Name)
		d, err := r.makeDeployment(nvmeof, "0", configMapName, configHash)
		assert.NoError(t, err)
		assert.Equal(t, instanceName(nvmeof, "0"), d.Spec.Template.Spec.Hostname)
	})

	t.Run("hostname not set when instance name is invalid", func(t *testing.T) {
		nvmeof := &cephv1.CephNVMeOFGateway{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my_nvmeof",
				Namespace: "rook-ceph-test-ns",
			},
			Spec: cephv1.NVMeOFGatewaySpec{
				Image:     "quay.io/ceph/nvmeof:1.5",
				Group:     "group-a",
				Instances: 1,
			},
		}

		r, configHash := newDeploymentSpecTest(t)
		configMapName := fmt.Sprintf("rook-ceph-nvmeof-%s-config", nvmeof.Name)
		d, err := r.makeDeployment(nvmeof, "0", configMapName, configHash)
		assert.NoError(t, err)
		assert.Empty(t, d.Spec.Template.Spec.Hostname)
	})

	t.Run("service generation", func(t *testing.T) {
		nvmeof := &cephv1.CephNVMeOFGateway{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-nvmeof",
				Namespace: "rook-ceph-test-ns",
			},
			Spec: cephv1.NVMeOFGatewaySpec{
				Group:     "group-a",
				Instances: 1,
			},
		}

		r, _ := newDeploymentSpecTest(t)

		svc := r.generateCephNVMeOFService(nvmeof, "0")
		assert.Equal(t, "rook-ceph-nvmeof-my-nvmeof-0", svc.Name)
		assert.Equal(t, "rook-ceph-test-ns", svc.Namespace)

		// Verify service labels contain Ceph requirements
		daemonID := nvmeof.Name + "-0"
		cephTest.AssertLabelsContainCephRequirements(t, svc.Labels,
			"nvmeof", daemonID, AppName, nvmeof.Namespace, nvmeof.Name,
			"cephnvmeofgateways.ceph.rook.io", "ceph-nvmeof")

		portNames := []string{}
		for _, p := range svc.Spec.Ports {
			portNames = append(portNames, p.Name)
		}
		assert.Contains(t, portNames, "io")
		assert.Contains(t, portNames, "gateway")
		assert.Contains(t, portNames, "monitor")
		assert.Contains(t, portNames, "discovery")

		for _, p := range svc.Spec.Ports {
			switch p.Name {
			case "io":
				assert.Equal(t, int32(nvmeofIOPort), p.Port)
			case "gateway":
				assert.Equal(t, int32(nvmeofGatewayPort), p.Port)
			case "monitor":
				assert.Equal(t, int32(nvmeofMonitorPort), p.Port)
			case "discovery":
				assert.Equal(t, int32(nvmeofDiscoveryPort), p.Port)
			}
		}
	})

	t.Run("custom ports", func(t *testing.T) {
		nvmeof := &cephv1.CephNVMeOFGateway{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-nvmeof",
				Namespace: "rook-ceph-test-ns",
			},
			Spec: cephv1.NVMeOFGatewaySpec{
				Group:     "group-a",
				Instances: 1,
				Ports: &cephv1.NVMeOFGatewayPorts{
					IOPort:        14420,
					GatewayPort:   15500,
					MonitorPort:   15499,
					DiscoveryPort: 18009,
				},
			},
		}

		r, configHash := newDeploymentSpecTest(t)

		configMapName := fmt.Sprintf("rook-ceph-nvmeof-%s-config", nvmeof.Name)
		d, err := r.makeDeployment(nvmeof, "0", configMapName, configHash)
		assert.NoError(t, err)

		daemonCont := d.Spec.Template.Spec.Containers[0]
		assertContainerPort(t, daemonCont.Ports, "io", 14420)
		assertContainerPort(t, daemonCont.Ports, "gateway", 15500)
		assertContainerPort(t, daemonCont.Ports, "monitor", 15499)
		assertContainerPort(t, daemonCont.Ports, "discovery", 18009)

		svc := r.generateCephNVMeOFService(nvmeof, "0")
		assertServicePort(t, svc.Spec.Ports, "io", 14420)
		assertServicePort(t, svc.Spec.Ports, "gateway", 15500)
		assertServicePort(t, svc.Spec.Ports, "monitor", 15499)
		assertServicePort(t, svc.Spec.Ports, "discovery", 18009)
	})
}

func TestCephConfigInitContainerScript(t *testing.T) {
	const podIP = "10.0.0.1"

	for _, tt := range []struct {
		name  string
		group string
	}{
		{name: "sed command", group: "x/;e touch pwned;#"},
		{name: "spaces and quotes", group: `group with spaces "double" 'single'`},
		{name: "sed replacement and shell syntax", group: `a&b\c\&d\\e/f $(touch pwned) ` + "`touch pwned`"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, _ := newDeploymentSpecTest(t)
			nvmeof := &cephv1.CephNVMeOFGateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "my-nvmeof",
					Namespace: "rook-ceph-test-ns",
				},
				Spec: cephv1.NVMeOFGatewaySpec{
					Image:     "quay.io/ceph/nvmeof:1.5",
					Group:     tt.group,
					Instances: 1,
				},
			}
			gatewayName := instanceName(nvmeof, "0")

			configMap, err := r.generateConfigMap(nvmeof, "0")
			require.NoError(t, err)
			rendered := configMap.Data[configKey]
			cfg, err := ini.Load([]byte(rendered))
			require.NoError(t, err)
			assert.Equal(t, tt.group, cfg.Section("gateway").Key("group").String())

			d, err := r.makeDeployment(nvmeof, "0", configMap.Name, "")
			require.NoError(t, err)
			require.Len(t, d.Spec.Template.Spec.InitContainers, 1)
			initContainer := d.Spec.Template.Spec.InitContainers[0]

			for _, cc := range []struct {
				name   string
				config string
				want   string
			}{
				{
					name:   "generated config",
					config: rendered,
					want:   strings.ReplaceAll(rendered, "@@POD_IP@@", podIP),
				},
				{
					name:   "configMapRef with placeholders",
					config: "[gateway]\nname = @@POD_NAME@@\ngroup = @@ANA_GROUP@@\naddr = @@POD_IP@@\n",
					want:   "[gateway]\nname = " + gatewayName + "\ngroup = " + tt.group + "\naddr = " + podIP + "\n",
				},
			} {
				t.Run(cc.name, func(t *testing.T) {
					root := runCephConfigInitContainer(t, initContainer, cc.config, podIP)

					assert.NoFileExists(t, filepath.Join(root, "pwned"), "the group must not be evaluated as a command")
					conf, err := os.ReadFile(filepath.Join(root, "etc/ceph/nvmeof.conf"))
					require.NoError(t, err)
					assert.Equal(t, cc.want, string(conf))
					assert.Equal(t, [][]string{
						{"nvme-gw", "create", gatewayName, nvmeofPoolName, tt.group},
						{"nvme-gw", "show", nvmeofPoolName, tt.group},
					}, nvmeGwCalls(t, root))
				})
			}
		})
	}
}

// runCephConfigInitContainer runs the init container's command under bash with
// gatewayConfig as the mounted nvmeof.conf, and returns the directory the
// script's absolute paths were moved under. ceph is a stub that records its
// arguments for nvmeGwCalls.
func runCephConfigInitContainer(t *testing.T, c v1.Container, gatewayConfig, podIP string) string {
	t.Helper()
	require.Len(t, c.Command, 3)
	require.Equal(t, "-c", c.Command[1])

	// Before bash 4.3 the inner quotes of "${conf//pat/"${X}"}" stay literal.
	// The Ceph image's bash is newer; a stock macOS bash is not.
	var exitErr *exec.ExitError
	if err := exec.Command("bash", "-c", "(( BASH_VERSINFO[0]*100 + BASH_VERSINFO[1] >= 403 ))").Run(); errors.As(err, &exitErr) {
		t.Skip("requires bash 4.3+: older bash keeps the inner quotes of the group substitution literally")
	}

	root := t.TempDir()
	for _, dir := range []string{"bin", "config", "etc/ceph", "tmp/ceph"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0o700))
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, "config/nvmeof.conf"), []byte(gatewayConfig), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "tmp/ceph/keyring"), []byte("[client.admin]\n"), 0o600))
	// Each invocation is recorded as its argument count followed by its
	// arguments, all NUL-terminated.
	cephStub := "#!/usr/bin/env bash\nprintf '%s\\0' \"$#\" \"$@\" >> \"${CEPH_ARGV_LOG}\"\n"
	// #nosec G306 -- the stub must be executable to be found on PATH
	require.NoError(t, os.WriteFile(filepath.Join(root, "bin/ceph"), []byte(cephStub), 0o700))

	script := strings.NewReplacer(
		"/config/", root+"/config/",
		"/etc/ceph", root+"/etc/ceph",
		"/tmp/ceph", root+"/tmp/ceph",
	).Replace(c.Command[2])

	env := []string{
		"PATH=" + filepath.Join(root, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
		"CEPH_ARGV_LOG=" + filepath.Join(root, "ceph-argv"),
		// A pod gets these from the downward API and the mon secret.
		"POD_IP=" + podIP,
		"ROOK_CEPH_MON_HOST=[v2:10.0.0.2:3300]",
	}
	for _, e := range c.Env {
		if e.ValueFrom == nil {
			env = append(env, e.Name+"="+e.Value)
		}
	}

	args := append([]string{"-c", script}, c.Args...)
	cmd := exec.Command("bash", args...)
	cmd.Dir = root
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return root
}

// nvmeGwCalls returns the arguments of each stub ceph invocation from
// "nvme-gw" on, leaving out the global flags passed ahead of it.
func nvmeGwCalls(t *testing.T, root string) [][]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "ceph-argv"))
	require.NoError(t, err)

	var calls [][]string
	fields := strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
	for len(fields) > 0 {
		n, err := strconv.Atoi(fields[0])
		require.NoError(t, err)
		require.Less(t, n, len(fields))
		args := fields[1 : n+1]
		fields = fields[n+1:]

		i := slices.Index(args, "nvme-gw")
		require.GreaterOrEqual(t, i, 0, "ceph %q", args)
		calls = append(calls, args[i:])
	}
	return calls
}

func assertEnvVar(t *testing.T, envVars []v1.EnvVar, name, value string) {
	t.Helper()
	for _, env := range envVars {
		if env.Name == name {
			assert.Equal(t, value, env.Value)
			return
		}
	}
	assert.Failf(t, "missing env var", "expected %s", name)
}

func assertEnvVarPresent(t *testing.T, envVars []v1.EnvVar, name string) {
	t.Helper()
	for _, env := range envVars {
		if env.Name == name {
			assert.NotNil(t, env.ValueFrom)
			return
		}
	}
	assert.Failf(t, "missing env var", "expected %s", name)
}

func assertServicePort(t *testing.T, ports []v1.ServicePort, name string, value int32) {
	t.Helper()
	for _, port := range ports {
		if port.Name == name {
			assert.Equal(t, value, port.Port)
			return
		}
	}
	assert.Failf(t, "missing port", "expected %s", name)
}

func assertContainerPort(t *testing.T, ports []v1.ContainerPort, name string, value int32) {
	t.Helper()
	for _, port := range ports {
		if port.Name == name {
			assert.Equal(t, value, port.ContainerPort)
			return
		}
	}
	assert.Failf(t, "missing port", "expected %s", name)
}

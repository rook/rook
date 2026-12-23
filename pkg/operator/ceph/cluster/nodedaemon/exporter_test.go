/*
Copyright 2023 The Rook Authors. All rights reserved.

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

package nodedaemon

import (
	"fmt"
	"strconv"
	"testing"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	rookclient "github.com/rook/rook/pkg/client/clientset/versioned/fake"
	"github.com/rook/rook/pkg/client/clientset/versioned/scheme"
	"github.com/rook/rook/pkg/clusterd"
	cephver "github.com/rook/rook/pkg/operator/ceph/version"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/rook/rook/pkg/operator/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func assertCephExporterArgs(t *testing.T, args []string, ipv6 bool) {
	assertCephExporterArgsWithPort(t, args, ipv6, "9926")
}

func assertCephExporterArgsWithPort(t *testing.T, args []string, ipv6 bool, port string) {
	var expectedArgsLen int
	if ipv6 {
		expectedArgsLen = 10
	} else {
		expectedArgsLen = 8
	}

	argsLen := len(args)
	assert.Equal(t, expectedArgsLen, argsLen)
	assert.Equal(t, "--sock-dir", args[0])
	assert.Equal(t, "/run/ceph", args[1])
	assert.Equal(t, "--port", args[2])
	assert.Equal(t, port, args[3])
	assert.Equal(t, "--prio-limit", args[4])
	assert.Equal(t, "5", args[5])
	assert.Equal(t, "--stats-period", args[6])
	assert.Equal(t, "5", args[7])
	// Also check argsLen manually to prevent the test from panicking.
	if argsLen >= 10 && ipv6 {
		assert.Equal(t, "--addrs", args[8])
		assert.Equal(t, "::", args[9])
	}
}

func TestCreateOrUpdateCephExporter(t *testing.T) {
	cephCluster := cephv1.CephCluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph"},
	}
	cephCluster.Spec.Labels = cephv1.LabelsSpec{}
	cephCluster.Spec.PriorityClassNames = cephv1.PriorityClassNamesSpec{}
	cephVersion := &cephver.CephVersion{Major: 18, Minor: 0, Extra: 0}
	ctx := t.Context()
	context := &clusterd.Context{
		Clientset:     test.New(t, 1),
		RookClientset: rookclient.NewSimpleClientset(),
	}

	s := scheme.Scheme
	err := appsv1.AddToScheme(s)
	if err != nil {
		assert.Fail(t, "failed to build scheme")
	}
	r := &ReconcileNode{
		scheme:  s,
		client:  fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects().Build(),
		context: context,
	}

	node := corev1.Node{}
	nodeSelector := map[string]string{corev1.LabelHostname: "testnode"}
	node.SetLabels(nodeSelector)
	tolerations := []corev1.Toleration{{}}
	res, err := r.createOrUpdateCephExporter(node, tolerations, cephCluster, cephVersion)
	assert.NoError(t, err)
	assert.Equal(t, controllerutil.OperationResult("created"), res)
	name := k8sutil.TruncateNodeName(fmt.Sprintf("%s-%%s", cephExporterAppName), "testnode")
	deploy := appsv1.Deployment{}
	err = r.client.Get(ctx, types.NamespacedName{Namespace: "rook-ceph", Name: name}, &deploy)
	assert.NoError(t, err)
	podSpec := deploy.Spec.Template
	assert.Equal(t, nodeSelector, podSpec.Spec.NodeSelector)
	assert.Equal(t, "", podSpec.ObjectMeta.Labels["foo"])
	assert.Equal(t, tolerations, podSpec.Spec.Tolerations)
	assert.Equal(t, false, podSpec.Spec.HostNetwork)
	assert.Equal(t, corev1.DNSClusterFirst, podSpec.Spec.DNSPolicy)
	assert.Equal(t, "", podSpec.Spec.PriorityClassName)
	assert.Equal(t, k8sutil.DefaultServiceAccount, podSpec.Spec.ServiceAccountName)

	assertCephExporterArgs(t, podSpec.Spec.Containers[0].Args, cephCluster.Spec.Network.DualStack || cephCluster.Spec.Network.IPFamily == "IPv6")

	cephCluster.Spec.Labels[cephv1.KeyCephExporter] = map[string]string{"foo": "bar"}
	cephCluster.Spec.Network.HostNetwork = true
	cephCluster.Spec.PriorityClassNames[cephv1.KeyCephExporter] = "test-priority-class"
	tolerations = []corev1.Toleration{{Key: "key", Operator: "Equal", Value: "value", Effect: "NoSchedule"}}
	res, err = r.createOrUpdateCephExporter(node, tolerations, cephCluster, cephVersion)
	assert.NoError(t, err)
	assert.Equal(t, controllerutil.OperationResult("updated"), res)
	err = r.client.Get(ctx, types.NamespacedName{Namespace: "rook-ceph", Name: name}, &deploy)
	assert.NoError(t, err)
	podSpec = deploy.Spec.Template
	assert.Equal(t, "bar", podSpec.ObjectMeta.Labels["foo"])
	assert.Equal(t, tolerations, podSpec.Spec.Tolerations)
	assert.Equal(t, true, podSpec.Spec.HostNetwork)
	assert.Equal(t, corev1.DNSClusterFirstWithHostNet, podSpec.Spec.DNSPolicy)
	assert.Equal(t, "test-priority-class", podSpec.Spec.PriorityClassName)

	t.Run("exporter config", func(t *testing.T) {
		cephCluster.Spec.Monitoring.Exporter = &cephv1.CephExporterSpec{
			PerfCountersPrioLimit: 3,
			StatsPeriodSeconds:    7,
		}
		res, err := r.createOrUpdateCephExporter(node, tolerations, cephCluster, cephVersion)
		assert.NoError(t, err)
		assert.Equal(t, controllerutil.OperationResult("updated"), res)

		err = r.client.Get(ctx, types.NamespacedName{Namespace: "rook-ceph", Name: name}, &deploy)
		assert.NoError(t, err)

		podSpec := deploy.Spec.Template
		args := podSpec.Spec.Containers[0].Args
		assert.Equal(t, "--prio-limit", args[4])
		assert.Equal(t, "3", args[5])
		assert.Equal(t, "--stats-period", args[6])
		assert.Equal(t, "7", args[7])
	})

	t.Run("exporter custom port", func(t *testing.T) {
		cephCluster.Spec.Monitoring.Exporter = &cephv1.CephExporterSpec{
			PerfCountersPrioLimit: 5,
			StatsPeriodSeconds:    5,
			Port:                  9927,
		}
		res, err := r.createOrUpdateCephExporter(node, tolerations, cephCluster, cephVersion)
		assert.NoError(t, err)
		assert.Equal(t, controllerutil.OperationResult("updated"), res)

		err = r.client.Get(ctx, types.NamespacedName{Namespace: "rook-ceph", Name: name}, &deploy)
		assert.NoError(t, err)

		podSpec := deploy.Spec.Template
		args := podSpec.Spec.Containers[0].Args
		assertCephExporterArgsWithPort(t, args, false, "9927")
		assert.Equal(t, int32(9927), podSpec.Spec.Containers[0].Ports[0].ContainerPort)
	})
}

func TestCephExporterLogrotateContainer(t *testing.T) {
	cephCluster := &cephv1.CephCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "test-namespace",
		},
		Spec: cephv1.ClusterSpec{
			LogCollector: cephv1.LogCollectorSpec{
				Enabled: true,
			},
		},
	}

	node := corev1.Node{}
	nodeSelector := map[string]string{corev1.LabelHostname: "testnode"}
	node.SetLabels(nodeSelector)

	cephVersion := &cephver.CephVersion{Major: 18, Minor: 0, Extra: 0}

	s := scheme.Scheme
	err := appsv1.AddToScheme(s)
	assert.NoError(t, err)

	cl := fake.NewClientBuilder().WithScheme(s).Build()

	reconciler := &ReconcileNode{
		client:           cl,
		scheme:           s,
		context:          &clusterd.Context{},
		opManagerContext: t.Context(),
	}

	result, err := reconciler.createOrUpdateCephExporter(node, []corev1.Toleration{}, *cephCluster, cephVersion)
	assert.NoError(t, err)
	assert.Equal(t, controllerutil.OperationResultCreated, result)

	deployment := &appsv1.Deployment{}
	err = cl.Get(t.Context(), types.NamespacedName{
		Name:      "rook-ceph-exporter-testnode",
		Namespace: "test-namespace",
	}, deployment)
	assert.NoError(t, err)

	// Check logrotate container is added
	assert.Len(t, deployment.Spec.Template.Spec.Containers, 2)

	var logrotateContainer *corev1.Container
	for _, container := range deployment.Spec.Template.Spec.Containers {
		if container.Name == "log-collector" {
			logrotateContainer = &container
			break
		}
	}
	// Verify logrotate container configuration
	assert.NotNil(t, logrotateContainer)
	assert.Contains(t, logrotateContainer.Command[5], "ceph-client.ceph-exporter")
}

func TestCephExporterBindAddress(t *testing.T) {
	prioLimit, statsPeriod := defaultPrioLimit, defaultStatsPeriod
	prioLimitString, err := strconv.ParseInt(prioLimit, 10, 64)
	assert.NoError(t, err, "failed to parse prioLimit")
	statsPeriodString, err := strconv.ParseInt(statsPeriod, 10, 64)
	assert.NoError(t, err, "failed to parse statsPeriod")

	// Test cases for exporterHostNetwork is not set and cephCluster.Spec.Network.HostNetwork=true
	t.Run("IPv4 and exporterHostNetwork is not set and cephCluster.Spec.Network.HostNetwork=true", func(t *testing.T) {
		cephCluster := cephv1.CephCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph"}}
		cephCluster.Spec.Labels = cephv1.LabelsSpec{}
		cephCluster.Spec.PriorityClassNames = cephv1.PriorityClassNamesSpec{}
		cephVersion := cephver.CephVersion{Major: 18, Minor: 0, Extra: 0}

		cephCluster.Spec.Network.HostNetwork = true

		exporterContainer := getCephExporterDaemonContainer(cephCluster, cephVersion, false)
		assertCephExporterArgs(t, exporterContainer.Args, false)
	})

	t.Run("IPv6 via DualStack and exporterHostNetwork is not set and cephCluster.Spec.Network.HostNetwork=true", func(t *testing.T) {
		cephCluster := cephv1.CephCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph"}}
		cephCluster.Spec.Labels = cephv1.LabelsSpec{}
		cephCluster.Spec.PriorityClassNames = cephv1.PriorityClassNamesSpec{}
		cephCluster.Spec.Network.DualStack = true
		cephVersion := cephver.CephVersion{Major: 18, Minor: 0, Extra: 0}

		cephCluster.Spec.Network.HostNetwork = true

		exporterContainer := getCephExporterDaemonContainer(cephCluster, cephVersion, false)
		assertCephExporterArgs(t, exporterContainer.Args, true)
	})

	t.Run("IPv6 via IPFamily and exporterHostNetwork is not set and cephCluster.Spec.Network.HostNetwork=true", func(t *testing.T) {
		cephCluster := cephv1.CephCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph"}}
		cephCluster.Spec.Labels = cephv1.LabelsSpec{}
		cephCluster.Spec.PriorityClassNames = cephv1.PriorityClassNamesSpec{}
		cephCluster.Spec.Network.IPFamily = "IPv6"
		cephVersion := cephver.CephVersion{Major: 18, Minor: 0, Extra: 0}

		cephCluster.Spec.Network.HostNetwork = true

		exporterContainer := getCephExporterDaemonContainer(cephCluster, cephVersion, false)
		assertCephExporterArgs(t, exporterContainer.Args, true)
	})

	// Test cases for exporterHostNetwork is not set and cephCluster.Spec.Network.HostNetwork=false
	t.Run("IPv4 and exporterHostNetwork is not set and cephCluster.Spec.Network.HostNetwork=true", func(t *testing.T) {
		cephCluster := cephv1.CephCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph"}}
		cephCluster.Spec.Labels = cephv1.LabelsSpec{}
		cephCluster.Spec.PriorityClassNames = cephv1.PriorityClassNamesSpec{}
		cephVersion := cephver.CephVersion{Major: 18, Minor: 0, Extra: 0}

		cephCluster.Spec.Network.HostNetwork = false

		exporterContainer := getCephExporterDaemonContainer(cephCluster, cephVersion, false)
		assertCephExporterArgs(t, exporterContainer.Args, false)
	})

	t.Run("IPv6 via DualStack and exporterHostNetwork is not set and cephCluster.Spec.Network.HostNetwork=false", func(t *testing.T) {
		cephCluster := cephv1.CephCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph"}}
		cephCluster.Spec.Labels = cephv1.LabelsSpec{}
		cephCluster.Spec.PriorityClassNames = cephv1.PriorityClassNamesSpec{}
		cephCluster.Spec.Network.DualStack = true
		cephVersion := cephver.CephVersion{Major: 18, Minor: 0, Extra: 0}

		cephCluster.Spec.Network.HostNetwork = false

		exporterContainer := getCephExporterDaemonContainer(cephCluster, cephVersion, false)
		assertCephExporterArgs(t, exporterContainer.Args, true)
	})

	t.Run("IPv6 via IPFamily and exporterHostNetwork is not set and cephCluster.Spec.Network.HostNetwork=false", func(t *testing.T) {
		cephCluster := cephv1.CephCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph"}}
		cephCluster.Spec.Labels = cephv1.LabelsSpec{}
		cephCluster.Spec.PriorityClassNames = cephv1.PriorityClassNamesSpec{}
		cephCluster.Spec.Network.IPFamily = "IPv6"
		cephVersion := cephver.CephVersion{Major: 18, Minor: 0, Extra: 0}

		cephCluster.Spec.Network.HostNetwork = false

		exporterContainer := getCephExporterDaemonContainer(cephCluster, cephVersion, false)
		assertCephExporterArgs(t, exporterContainer.Args, true)
	})

	// Test cases for exporterHostNetwork=false and cephCluster.Spec.Network.HostNetwork=true
	t.Run("IPv4 and exporterHostNetwork=false and cephCluster.Spec.Network.HostNetwork=true", func(t *testing.T) {
		cephCluster := cephv1.CephCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph"}}
		cephCluster.Spec.Labels = cephv1.LabelsSpec{}
		cephCluster.Spec.PriorityClassNames = cephv1.PriorityClassNamesSpec{}
		cephVersion := cephver.CephVersion{Major: 18, Minor: 0, Extra: 0}

		cephCluster.Spec.Monitoring.Exporter = &cephv1.CephExporterSpec{}
		cephCluster.Spec.Monitoring.Exporter.HostNetwork = new(false)
		cephCluster.Spec.Monitoring.Exporter.PerfCountersPrioLimit = prioLimitString
		cephCluster.Spec.Monitoring.Exporter.StatsPeriodSeconds = statsPeriodString

		cephCluster.Spec.Network.HostNetwork = true

		exporterContainer := getCephExporterDaemonContainer(cephCluster, cephVersion, false)
		assertCephExporterArgs(t, exporterContainer.Args, false)
	})

	t.Run("IPv6 via DualStack and exporterHostNetwork=false and cephCluster.Spec.Network.HostNetwork=true", func(t *testing.T) {
		cephCluster := cephv1.CephCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph"}}
		cephCluster.Spec.Labels = cephv1.LabelsSpec{}
		cephCluster.Spec.PriorityClassNames = cephv1.PriorityClassNamesSpec{}
		cephCluster.Spec.Network.DualStack = true
		cephVersion := cephver.CephVersion{Major: 18, Minor: 0, Extra: 0}

		cephCluster.Spec.Monitoring.Exporter = &cephv1.CephExporterSpec{}
		cephCluster.Spec.Monitoring.Exporter.HostNetwork = new(false)
		cephCluster.Spec.Monitoring.Exporter.PerfCountersPrioLimit = prioLimitString
		cephCluster.Spec.Monitoring.Exporter.StatsPeriodSeconds = statsPeriodString

		cephCluster.Spec.Network.HostNetwork = true

		exporterContainer := getCephExporterDaemonContainer(cephCluster, cephVersion, false)
		assertCephExporterArgs(t, exporterContainer.Args, true)
	})
	t.Run("IPv6 via IPFamily and exporterHostNetwork=false and cephCluster.Spec.Network.HostNetwork=true", func(t *testing.T) {
		cephCluster := cephv1.CephCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph"}}
		cephCluster.Spec.Labels = cephv1.LabelsSpec{}
		cephCluster.Spec.PriorityClassNames = cephv1.PriorityClassNamesSpec{}
		cephCluster.Spec.Network.IPFamily = "IPv6"
		cephVersion := cephver.CephVersion{Major: 18, Minor: 0, Extra: 0}

		cephCluster.Spec.Monitoring.Exporter = &cephv1.CephExporterSpec{}
		cephCluster.Spec.Monitoring.Exporter.HostNetwork = new(false)
		cephCluster.Spec.Monitoring.Exporter.PerfCountersPrioLimit = prioLimitString
		cephCluster.Spec.Monitoring.Exporter.StatsPeriodSeconds = statsPeriodString

		cephCluster.Spec.Network.HostNetwork = true

		exporterContainer := getCephExporterDaemonContainer(cephCluster, cephVersion, false)
		assertCephExporterArgs(t, exporterContainer.Args, true)
	})

	// Test cases for exporterHostNetwork=false and cephCluster.Spec.Network.HostNetwork=false
	t.Run("IPv4 and exporterHostNetwork=false and cephCluster.Spec.Network.HostNetwork=false", func(t *testing.T) {
		cephCluster := cephv1.CephCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph"}}
		cephCluster.Spec.Labels = cephv1.LabelsSpec{}
		cephCluster.Spec.PriorityClassNames = cephv1.PriorityClassNamesSpec{}
		cephVersion := cephver.CephVersion{Major: 18, Minor: 0, Extra: 0}

		cephCluster.Spec.Monitoring.Exporter = &cephv1.CephExporterSpec{}
		cephCluster.Spec.Monitoring.Exporter.HostNetwork = new(false)
		cephCluster.Spec.Monitoring.Exporter.PerfCountersPrioLimit = prioLimitString
		cephCluster.Spec.Monitoring.Exporter.StatsPeriodSeconds = statsPeriodString

		cephCluster.Spec.Network.HostNetwork = false

		exporterContainer := getCephExporterDaemonContainer(cephCluster, cephVersion, false)
		assertCephExporterArgs(t, exporterContainer.Args, false)
	})

	t.Run("IPv6 via DualStack and exporterHostNetwork=false and cephCluster.Spec.Network.HostNetwork=false", func(t *testing.T) {
		cephCluster := cephv1.CephCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph"}}
		cephCluster.Spec.Labels = cephv1.LabelsSpec{}
		cephCluster.Spec.PriorityClassNames = cephv1.PriorityClassNamesSpec{}
		cephCluster.Spec.Network.DualStack = true
		cephVersion := cephver.CephVersion{Major: 18, Minor: 0, Extra: 0}

		cephCluster.Spec.Monitoring.Exporter = &cephv1.CephExporterSpec{}
		cephCluster.Spec.Monitoring.Exporter.HostNetwork = new(false)
		cephCluster.Spec.Monitoring.Exporter.PerfCountersPrioLimit = prioLimitString
		cephCluster.Spec.Monitoring.Exporter.StatsPeriodSeconds = statsPeriodString

		cephCluster.Spec.Network.HostNetwork = false

		exporterContainer := getCephExporterDaemonContainer(cephCluster, cephVersion, false)
		assertCephExporterArgs(t, exporterContainer.Args, true)
	})
	t.Run("IPv6 via IPFamily and HostNetwork=false and cephCluster.Spec.Network.HostNetwork=false", func(t *testing.T) {
		cephCluster := cephv1.CephCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph"}}
		cephCluster.Spec.Labels = cephv1.LabelsSpec{}
		cephCluster.Spec.PriorityClassNames = cephv1.PriorityClassNamesSpec{}
		cephCluster.Spec.Network.IPFamily = "IPv6"
		cephVersion := cephver.CephVersion{Major: 18, Minor: 0, Extra: 0}

		cephCluster.Spec.Monitoring.Exporter = &cephv1.CephExporterSpec{}
		cephCluster.Spec.Monitoring.Exporter.HostNetwork = new(false)
		cephCluster.Spec.Monitoring.Exporter.PerfCountersPrioLimit = prioLimitString
		cephCluster.Spec.Monitoring.Exporter.StatsPeriodSeconds = statsPeriodString

		cephCluster.Spec.Network.HostNetwork = false

		exporterContainer := getCephExporterDaemonContainer(cephCluster, cephVersion, false)
		assertCephExporterArgs(t, exporterContainer.Args, true)
	})
}

func TestServiceSpec(t *testing.T) {
	cephCluster := cephv1.CephCluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph"},
	}
	cephCluster.Spec.Labels = cephv1.LabelsSpec{}
	cephCluster.Spec.PriorityClassNames = cephv1.PriorityClassNamesSpec{}

	s, err := MakeCephExporterMetricsService(cephCluster, exporterServiceMetricName, scheme.Scheme)
	assert.NoError(t, err)
	assert.NotNil(t, s)
	assert.Equal(t, "rook-ceph-exporter", s.Name)
	assert.Equal(t, 1, len(s.Spec.Ports))
	assert.Equal(t, int32(DefaultMetricsPort), s.Spec.Ports[0].Port)
	assert.Equal(t, 2, len(s.Labels))
	assert.Equal(t, 2, len(s.Spec.Selector))

	t.Run("custom exporter port", func(t *testing.T) {
		cephCluster.Spec.Monitoring.Exporter = &cephv1.CephExporterSpec{Port: 9927}
		s, err := MakeCephExporterMetricsService(cephCluster, exporterServiceMetricName, scheme.Scheme)
		assert.NoError(t, err)
		assert.NotNil(t, s)
		assert.Equal(t, int32(9927), s.Spec.Ports[0].Port)
	})
}

func TestApplyCephExporterLabels(t *testing.T) {
	cephCluster := cephv1.CephCluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph"},
	}
	cephCluster.Spec.Labels = cephv1.LabelsSpec{}
	cephCluster.Spec.PriorityClassNames = cephv1.PriorityClassNamesSpec{}

	sm := &monitoringv1.ServiceMonitor{Spec: monitoringv1.ServiceMonitorSpec{
		Endpoints: []monitoringv1.Endpoint{{}},
	}}

	// Service Monitor RelabelConfigs updated when 'rook.io/managedBy' monitoring label is found
	monitoringLabels := cephv1.LabelsSpec{
		cephv1.KeyCephExporter: map[string]string{
			"rook.io/managedBy": "storagecluster",
		},
	}
	cephCluster.Spec.Labels = monitoringLabels
	applyCephExporterLabels(cephCluster, sm)
	fmt.Printf("Hello1")
	assert.Equal(t, "managedBy", sm.Spec.Endpoints[0].RelabelConfigs[0].TargetLabel)
	assert.Equal(t, "storagecluster", *sm.Spec.Endpoints[0].RelabelConfigs[0].Replacement)

	// Service Monitor RelabelConfigs not updated when the required monitoring label is not found
	monitoringLabels = cephv1.LabelsSpec{
		cephv1.KeyCephExporter: map[string]string{
			"wrongLabelKey": "storagecluster",
		},
	}
	cephCluster.Spec.Labels = monitoringLabels
	sm.Spec.Endpoints[0].RelabelConfigs = nil
	applyCephExporterLabels(cephCluster, sm)
	assert.Nil(t, sm.Spec.Endpoints[0].RelabelConfigs)

	// Service Monitor RelabelConfigs not updated when no monitoring labels are found
	cephCluster.Spec.Labels = cephv1.LabelsSpec{}
	sm.Spec.Endpoints[0].RelabelConfigs = nil
	applyCephExporterLabels(cephCluster, sm)
	assert.Nil(t, sm.Spec.Endpoints[0].RelabelConfigs)
}

func TestMakeCephExporterServiceMonitor(t *testing.T) {
	const namespace = "rook-ceph"
	targetLabels := func(rules []monitoringv1.RelabelConfig) []string {
		labels := make([]string, 0, len(rules))
		for _, rule := range rules {
			labels = append(labels, rule.TargetLabel)
		}
		return labels
	}
	siteRule := monitoringv1.RelabelConfig{TargetLabel: "cluster", Replacement: new("site-a")}
	dropRule := monitoringv1.RelabelConfig{SourceLabels: []monitoringv1.LabelName{"__name__"}, Regex: new("ceph_rbd_.*"), Action: "drop"}

	t.Run("user settings are applied after the cluster and managedBy relabelings", func(t *testing.T) {
		cephCluster := cephv1.CephCluster{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace},
			Spec: cephv1.ClusterSpec{
				Labels: cephv1.LabelsSpec{
					cephv1.KeyCephExporter: map[string]string{"rook.io/managedBy": "storagecluster"},
				},
				Monitoring: cephv1.MonitoringSpec{
					Relabelings:       []monitoringv1.RelabelConfig{siteRule},
					MetricRelabelings: []monitoringv1.RelabelConfig{dropRule},
					ScrapeClass:       "rook",
				},
			},
		}

		sm, err := makeCephExporterServiceMonitor(cephCluster, scheme.Scheme, exporterServiceMetricName)
		require.NoError(t, err)
		require.Len(t, sm.Spec.Endpoints, 1)
		rules := sm.Spec.Endpoints[0].RelabelConfigs
		require.Equal(t, []string{"cluster", "managedBy", "cluster"}, targetLabels(rules))
		require.NotNil(t, rules[len(rules)-1].Replacement)
		assert.Equal(t, "site-a", *rules[len(rules)-1].Replacement)
		assert.Equal(t, []monitoringv1.RelabelConfig{dropRule}, sm.Spec.Endpoints[0].MetricRelabelConfigs)
		require.NotNil(t, sm.Spec.ScrapeClassName)
		assert.Equal(t, "rook", *sm.Spec.ScrapeClassName)
	})

	t.Run("an empty monitoring spec adds only the cluster relabeling", func(t *testing.T) {
		cephCluster := cephv1.CephCluster{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace},
		}

		sm, err := makeCephExporterServiceMonitor(cephCluster, scheme.Scheme, exporterServiceMetricName)
		require.NoError(t, err)
		require.Len(t, sm.Spec.Endpoints, 1)
		rules := sm.Spec.Endpoints[0].RelabelConfigs
		require.Len(t, rules, 1)
		assert.Equal(t, "cluster", rules[0].TargetLabel)
		require.NotNil(t, rules[0].Replacement)
		assert.Equal(t, namespace, *rules[0].Replacement)
		assert.Empty(t, sm.Spec.Endpoints[0].MetricRelabelConfigs)
		assert.Nil(t, sm.Spec.ScrapeClassName)
	})
}

func TestDeleteOrphanedNodeDaemonDeployments(t *testing.T) {
	const namespace = "rook-ceph"
	ctx := t.Context()

	s := scheme.Scheme
	err := appsv1.AddToScheme(s)
	assert.NoError(t, err)
	err = corev1.AddToScheme(s)
	assert.NoError(t, err)

	// helper to build a node daemon Deployment with an optional node_name label
	makeNodeDaemonDeployment := func(appName, name, nodeName string) *appsv1.Deployment {
		labels := map[string]string{
			k8sutil.AppAttr: appName,
		}
		if nodeName != "" {
			labels[NodeNameLabel] = nodeName
		}
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
				Labels:    labels,
			},
		}
	}

	makeNode := func(name string) *corev1.Node {
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name},
		}
	}

	t.Run("no deployments - no error", func(t *testing.T) {
		r := &ReconcileNode{
			client:           fake.NewClientBuilder().WithScheme(s).Build(),
			opManagerContext: ctx,
		}
		assert.NoError(t, r.deleteOrphanedNodeDaemonDeployments(namespace))
	})

	t.Run("deployment whose node still exists is not deleted", func(t *testing.T) {
		deploy := makeNodeDaemonDeployment(cephExporterAppName, "exporter-existing", "node1")
		node := makeNode("node1")
		r := &ReconcileNode{
			client:           fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(deploy, node).Build(),
			opManagerContext: ctx,
		}
		assert.NoError(t, r.deleteOrphanedNodeDaemonDeployments(namespace))

		remaining := &appsv1.DeploymentList{}
		assert.NoError(t, r.client.List(ctx, remaining, client.InNamespace(namespace)))
		assert.Len(t, remaining.Items, 1)
	})

	t.Run("deployment whose node no longer exists is deleted", func(t *testing.T) {
		deploy := makeNodeDaemonDeployment(cephExporterAppName, "exporter-orphaned", "gone-node")
		r := &ReconcileNode{
			client:           fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(deploy).Build(),
			opManagerContext: ctx,
		}
		assert.NoError(t, r.deleteOrphanedNodeDaemonDeployments(namespace))

		remaining := &appsv1.DeploymentList{}
		assert.NoError(t, r.client.List(ctx, remaining, client.InNamespace(namespace)))
		assert.Empty(t, remaining.Items)
	})

	t.Run("deployment without node_name label is skipped", func(t *testing.T) {
		deploy := makeNodeDaemonDeployment(cephExporterAppName, "exporter-no-label", "")
		r := &ReconcileNode{
			client:           fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(deploy).Build(),
			opManagerContext: ctx,
		}
		assert.NoError(t, r.deleteOrphanedNodeDaemonDeployments(namespace))

		remaining := &appsv1.DeploymentList{}
		assert.NoError(t, r.client.List(ctx, remaining, client.InNamespace(namespace)))
		assert.Len(t, remaining.Items, 1)
	})

	t.Run("mixed: one orphaned one healthy deployment", func(t *testing.T) {
		deployOrphaned := makeNodeDaemonDeployment(cephExporterAppName, "exporter-orphaned", "gone-node")
		deployHealthy := makeNodeDaemonDeployment(cephExporterAppName, "exporter-healthy", "live-node")
		node := makeNode("live-node")
		r := &ReconcileNode{
			client:           fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(deployOrphaned, deployHealthy, node).Build(),
			opManagerContext: ctx,
		}
		assert.NoError(t, r.deleteOrphanedNodeDaemonDeployments(namespace))

		remaining := &appsv1.DeploymentList{}
		assert.NoError(t, r.client.List(ctx, remaining, client.InNamespace(namespace)))
		assert.Len(t, remaining.Items, 1)
		assert.Equal(t, "exporter-healthy", remaining.Items[0].Name)
	})

	t.Run("crash collector whose node no longer exists is deleted", func(t *testing.T) {
		deploy := makeNodeDaemonDeployment(CrashCollectorAppName, "crashcollector-orphaned", "gone-node")
		r := &ReconcileNode{
			client:           fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(deploy).Build(),
			opManagerContext: ctx,
		}
		assert.NoError(t, r.deleteOrphanedNodeDaemonDeployments(namespace))

		remaining := &appsv1.DeploymentList{}
		assert.NoError(t, r.client.List(ctx, remaining, client.InNamespace(namespace)))
		assert.Empty(t, remaining.Items)
	})

	t.Run("crash collector whose node still exists is not deleted", func(t *testing.T) {
		deploy := makeNodeDaemonDeployment(CrashCollectorAppName, "crashcollector-existing", "node1")
		node := makeNode("node1")
		r := &ReconcileNode{
			client:           fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(deploy, node).Build(),
			opManagerContext: ctx,
		}
		assert.NoError(t, r.deleteOrphanedNodeDaemonDeployments(namespace))

		remaining := &appsv1.DeploymentList{}
		assert.NoError(t, r.client.List(ctx, remaining, client.InNamespace(namespace)))
		assert.Len(t, remaining.Items, 1)
	})

	t.Run("mixed: crash collector and exporter for the same deleted node are both cleaned up", func(t *testing.T) {
		crashOrphaned := makeNodeDaemonDeployment(CrashCollectorAppName, "crashcollector-orphaned", "gone-node")
		exporterOrphaned := makeNodeDaemonDeployment(cephExporterAppName, "exporter-orphaned", "gone-node")
		crashHealthy := makeNodeDaemonDeployment(CrashCollectorAppName, "crashcollector-healthy", "live-node")
		exporterHealthy := makeNodeDaemonDeployment(cephExporterAppName, "exporter-healthy", "live-node")
		node := makeNode("live-node")
		r := &ReconcileNode{
			client:           fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(crashOrphaned, exporterOrphaned, crashHealthy, exporterHealthy, node).Build(),
			opManagerContext: ctx,
		}
		assert.NoError(t, r.deleteOrphanedNodeDaemonDeployments(namespace))

		remaining := &appsv1.DeploymentList{}
		assert.NoError(t, r.client.List(ctx, remaining, client.InNamespace(namespace)))
		assert.Len(t, remaining.Items, 2)
		remainingNames := []string{remaining.Items[0].Name, remaining.Items[1].Name}
		assert.ElementsMatch(t, []string{"crashcollector-healthy", "exporter-healthy"}, remainingNames)
	})
}

func TestCephExporterRDMAConfig(t *testing.T) {
	for _, tc := range []struct {
		name          string
		config        string
		wantSkip      bool
		wantConfigMap bool
	}{
		{name: "no override"},
		{name: "non-RDMA override", config: "[global]\nms_public_type = async+posix\n", wantConfigMap: true},
		{name: "RDMA override", config: "[global]\nms_public_type = async+rdma\n", wantSkip: true, wantConfigMap: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := cephv1.CephCluster{
				ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph"},
			}
			clientset := test.New(t, 1)
			if tc.wantConfigMap {
				_, err := clientset.CoreV1().ConfigMaps(cluster.Namespace).Create(t.Context(), &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: k8sutil.ConfigOverrideName, Namespace: cluster.Namespace},
					Data:       map[string]string{k8sutil.ConfigOverrideVal: tc.config},
				}, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			s := scheme.Scheme
			require.NoError(t, appsv1.AddToScheme(s))
			r := &ReconcileNode{
				scheme:           s,
				client:           fake.NewClientBuilder().WithScheme(s).Build(),
				opManagerContext: t.Context(),
				context: &clusterd.Context{
					Clientset:     clientset,
					RookClientset: rookclient.NewSimpleClientset(),
				},
			}
			node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{corev1.LabelHostname: "testnode"}}}
			version := &cephver.CephVersion{Major: 20, Minor: 2, Extra: 4}
			_, err := r.createOrUpdateCephExporter(node, nil, cluster, version)
			require.NoError(t, err)
			deployment := &appsv1.Deployment{}
			require.NoError(t, r.client.Get(t.Context(), types.NamespacedName{
				Namespace: cluster.Namespace, Name: "rook-ceph-exporter-testnode",
			}, deployment))
			args := deployment.Spec.Template.Spec.Containers[0].Args
			hasSkip := false
			for _, arg := range args {
				if arg == "--no-mon-config" {
					hasSkip = true
				}
			}
			assert.Equal(t, tc.wantSkip, hasSkip)
		})
	}
}

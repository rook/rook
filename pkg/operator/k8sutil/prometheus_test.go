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

// Package k8sutil for Kubernetes helpers.
package k8sutil

import (
	"testing"
	"time"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestGetServiceMonitor(t *testing.T) {
	name := "rook-ceph-mgr"
	namespace := "rook-ceph"
	port := "http-metrics"
	interval := monitoringv1.Duration("10s")
	servicemonitor := GetServiceMonitor(name, namespace, port)
	assert.Equal(t, name, servicemonitor.GetName())
	assert.Equal(t, namespace, servicemonitor.GetNamespace())
	assert.Equal(t, port, servicemonitor.Spec.Endpoints[0].Port)
	assert.Equal(t, interval, servicemonitor.Spec.Endpoints[0].Interval)
	assert.NotNil(t, servicemonitor.GetLabels())
	assert.NotNil(t, servicemonitor.Spec.NamespaceSelector.MatchNames)
	assert.NotNil(t, servicemonitor.Spec.Selector.MatchLabels)
	assert.NotNil(t, servicemonitor.Spec.Endpoints)
	assert.Equal(t, "cluster", servicemonitor.Spec.Endpoints[0].RelabelConfigs[0].TargetLabel)
	assert.Equal(t, namespace, *servicemonitor.Spec.Endpoints[0].RelabelConfigs[0].Replacement)
}

func TestBackfillServiceMonitorOwnerReferences(t *testing.T) {
	controller := true
	ownerRef := metav1.OwnerReference{
		APIVersion: "ceph.rook.io/v1",
		Kind:       "CephCluster",
		Name:       "my-cluster",
		UID:        "my-uid",
		Controller: &controller,
	}
	desired := &monitoringv1.ServiceMonitor{
		ObjectMeta: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{ownerRef}},
	}

	t.Run("adds the owner reference when there is none", func(t *testing.T) {
		existing := &monitoringv1.ServiceMonitor{}
		backfillServiceMonitorOwnerReferences(existing, desired)
		assert.Equal(t, []metav1.OwnerReference{ownerRef}, existing.OwnerReferences)
	})

	t.Run("does not replace an existing controller", func(t *testing.T) {
		otherController := true
		other := metav1.OwnerReference{
			APIVersion: "v1",
			Kind:       "ConfigMap",
			Name:       "other",
			UID:        "other-uid",
			Controller: &otherController,
		}
		existing := &monitoringv1.ServiceMonitor{
			ObjectMeta: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{other}},
		}
		backfillServiceMonitorOwnerReferences(existing, desired)
		assert.Equal(t, []metav1.OwnerReference{other}, existing.OwnerReferences)
	})
}

func TestApplyMonitoringTiming(t *testing.T) {
	newServiceMonitor := func() *monitoringv1.ServiceMonitor {
		return &monitoringv1.ServiceMonitor{Spec: monitoringv1.ServiceMonitorSpec{
			Endpoints: []monitoringv1.Endpoint{{}},
		}}
	}

	t.Run("both unset leaves Prometheus defaults in place", func(t *testing.T) {
		sm := newServiceMonitor()
		ApplyMonitoringTiming(cephv1.MonitoringSpec{}, sm)
		assert.Empty(t, sm.Spec.Endpoints[0].Interval)
		assert.Empty(t, sm.Spec.Endpoints[0].ScrapeTimeout)
	})

	t.Run("interval and scrape timeout are both applied", func(t *testing.T) {
		monitoring := cephv1.MonitoringSpec{
			Interval:             &metav1.Duration{Duration: 60 * time.Second},
			ScrapeTimeoutSeconds: 30,
		}

		sm := newServiceMonitor()
		ApplyMonitoringTiming(monitoring, sm)
		assert.Equal(t, monitoringv1.Duration("1m0s"), sm.Spec.Endpoints[0].Interval)
		assert.Equal(t, monitoringv1.Duration("30s"), sm.Spec.Endpoints[0].ScrapeTimeout)
	})

	t.Run("scrape timeout is independent of interval", func(t *testing.T) {
		monitoring := cephv1.MonitoringSpec{ScrapeTimeoutSeconds: 15}

		sm := newServiceMonitor()
		ApplyMonitoringTiming(monitoring, sm)
		assert.Empty(t, sm.Spec.Endpoints[0].Interval)
		assert.Equal(t, monitoringv1.Duration("15s"), sm.Spec.Endpoints[0].ScrapeTimeout)
	})

	t.Run("a ServiceMonitor with no endpoints is left alone", func(t *testing.T) {
		monitoring := cephv1.MonitoringSpec{ScrapeTimeoutSeconds: 15}

		sm := &monitoringv1.ServiceMonitor{}
		ApplyMonitoringTiming(monitoring, sm)
		assert.Empty(t, sm.Spec.Endpoints)
	})
}

func TestApplyMonitoringRelabeling(t *testing.T) {
	ruleA := monitoringv1.RelabelConfig{TargetLabel: "a", Replacement: new("1")}
	ruleB := monitoringv1.RelabelConfig{TargetLabel: "b", Replacement: new("2")}
	ruleC := monitoringv1.RelabelConfig{TargetLabel: "c", Replacement: new("3")}
	ruleD := monitoringv1.RelabelConfig{SourceLabels: []monitoringv1.LabelName{"instance"}, Regex: new("(.*):.*"), TargetLabel: "host", Action: "replace"}
	ruleE := monitoringv1.RelabelConfig{SourceLabels: []monitoringv1.LabelName{"__name__"}, Regex: new("ceph_rbd_.*"), Action: "drop"}
	ruleF := monitoringv1.RelabelConfig{Regex: new("pool_id"), Action: "labeldrop"}

	t.Run("unset leaves the ServiceMonitor unchanged", func(t *testing.T) {
		sm := GetServiceMonitor("rook-ceph-mgr", "rook-ceph", "http-metrics")
		ApplyMonitoringRelabeling(cephv1.MonitoringSpec{}, sm)
		assert.Equal(t, GetServiceMonitor("rook-ceph-mgr", "rook-ceph", "http-metrics"), sm)
	})

	t.Run("relabelings follow existing rules in order", func(t *testing.T) {
		sm := &monitoringv1.ServiceMonitor{Spec: monitoringv1.ServiceMonitorSpec{
			Endpoints: []monitoringv1.Endpoint{{RelabelConfigs: []monitoringv1.RelabelConfig{ruleA, ruleB}}},
		}}
		ApplyMonitoringRelabeling(cephv1.MonitoringSpec{Relabelings: []monitoringv1.RelabelConfig{ruleC, ruleD}}, sm)
		assert.Equal(t, []monitoringv1.RelabelConfig{ruleA, ruleB, ruleC, ruleD}, sm.Spec.Endpoints[0].RelabelConfigs)
	})

	t.Run("metricRelabelings are set", func(t *testing.T) {
		sm := &monitoringv1.ServiceMonitor{Spec: monitoringv1.ServiceMonitorSpec{
			Endpoints: []monitoringv1.Endpoint{{}},
		}}
		ApplyMonitoringRelabeling(cephv1.MonitoringSpec{MetricRelabelings: []monitoringv1.RelabelConfig{ruleE, ruleF}}, sm)
		assert.Equal(t, []monitoringv1.RelabelConfig{ruleE, ruleF}, sm.Spec.Endpoints[0].MetricRelabelConfigs)
	})

	t.Run("scrapeClass is set when non-empty", func(t *testing.T) {
		sm := &monitoringv1.ServiceMonitor{Spec: monitoringv1.ServiceMonitorSpec{
			Endpoints: []monitoringv1.Endpoint{{}},
		}}
		ApplyMonitoringRelabeling(cephv1.MonitoringSpec{ScrapeClass: "rook"}, sm)
		require.NotNil(t, sm.Spec.ScrapeClassName)
		assert.Equal(t, "rook", *sm.Spec.ScrapeClassName)
	})

	t.Run("no aliasing", func(t *testing.T) {
		monitoring := cephv1.MonitoringSpec{
			Relabelings:       []monitoringv1.RelabelConfig{ruleC},
			MetricRelabelings: []monitoringv1.RelabelConfig{ruleE},
			ScrapeClass:       "rook",
		}
		want := *monitoring.DeepCopy()

		sm := &monitoringv1.ServiceMonitor{Spec: monitoringv1.ServiceMonitorSpec{
			Endpoints: []monitoringv1.Endpoint{{}},
		}}
		ApplyMonitoringRelabeling(monitoring, sm)
		require.Len(t, sm.Spec.Endpoints[0].RelabelConfigs, 1)
		require.Len(t, sm.Spec.Endpoints[0].MetricRelabelConfigs, 1)
		require.NotNil(t, sm.Spec.ScrapeClassName)

		endpoint := &sm.Spec.Endpoints[0]
		endpoint.RelabelConfigs[0].TargetLabel = "mutated"
		*endpoint.RelabelConfigs[0].Replacement = "mutated"
		endpoint.MetricRelabelConfigs[0].Action = "keep"
		endpoint.MetricRelabelConfigs[0].SourceLabels[0] = "mutated"
		*sm.Spec.ScrapeClassName = "mutated"

		assert.Equal(t, want, monitoring)
	})

	t.Run("no endpoints leaves endpoints empty and still sets scrapeClass", func(t *testing.T) {
		monitoring := cephv1.MonitoringSpec{
			Relabelings:       []monitoringv1.RelabelConfig{ruleC},
			MetricRelabelings: []monitoringv1.RelabelConfig{ruleE},
			ScrapeClass:       "rook",
		}

		sm := &monitoringv1.ServiceMonitor{}
		ApplyMonitoringRelabeling(monitoring, sm)
		assert.Empty(t, sm.Spec.Endpoints)
		require.NotNil(t, sm.Spec.ScrapeClassName)
		assert.Equal(t, "rook", *sm.Spec.ScrapeClassName)
	})
}

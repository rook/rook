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
	"context"
	"fmt"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	monitoringclient "github.com/prometheus-operator/prometheus-operator/pkg/client/versioned"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func getMonitoringClient(context *clusterd.Context) (*monitoringclient.Clientset, error) {
	if context.KubeConfig == nil {
		return nil, fmt.Errorf("no kube config to create the monitoring client")
	}
	client, err := monitoringclient.NewForConfig(context.KubeConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to get monitoring client. %v", err)
	}
	return client, nil
}

// GetServiceMonitor creates a serviceMonitor object template
func GetServiceMonitor(name string, namespace string, portName string) *monitoringv1.ServiceMonitor {
	return &monitoringv1.ServiceMonitor{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				"team": "rook",
			},
		},
		Spec: monitoringv1.ServiceMonitorSpec{
			NamespaceSelector: monitoringv1.NamespaceSelector{
				MatchNames: []string{
					namespace,
				},
			},
			Selector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					"app":          name,
					"rook_cluster": namespace,
				},
			},
			Endpoints: []monitoringv1.Endpoint{
				{
					Port:        portName,
					Path:        "/metrics",
					Interval:    "10s",
					HonorLabels: true,
					RelabelConfigs: []monitoringv1.RelabelConfig{{
						TargetLabel: "cluster",
						Replacement: new(namespace),
					}},
				},
			},
		},
	}
}

// ApplyMonitoringTiming sets the scrape interval and timeout on the ServiceMonitor endpoint.
// An unset interval keeps the 10s from GetServiceMonitor; an unset timeout is left to Prometheus.
func ApplyMonitoringTiming(monitoring cephv1.MonitoringSpec, serviceMonitor *monitoringv1.ServiceMonitor) {
	if len(serviceMonitor.Spec.Endpoints) == 0 {
		return
	}
	if monitoring.Interval != nil {
		serviceMonitor.Spec.Endpoints[0].Interval = monitoringv1.Duration(monitoring.Interval.Duration.String())
	}
	if monitoring.ScrapeTimeoutSeconds > 0 {
		serviceMonitor.Spec.Endpoints[0].ScrapeTimeout = monitoringv1.Duration(fmt.Sprintf("%ds", monitoring.ScrapeTimeoutSeconds))
	}
}

// ApplyMonitoringRelabeling applies the user's relabeling rules and scrape class to the
// ServiceMonitor. The relabelings are appended after the endpoint's existing rules, so it must run
// after every Rook-added rule for user rules to override them. The rules are deep copied so the
// ServiceMonitor shares no memory with the CephCluster spec.
func ApplyMonitoringRelabeling(monitoring cephv1.MonitoringSpec, serviceMonitor *monitoringv1.ServiceMonitor) {
	if monitoring.ScrapeClass != "" {
		serviceMonitor.Spec.ScrapeClassName = new(monitoring.ScrapeClass)
	}
	if len(serviceMonitor.Spec.Endpoints) == 0 {
		return
	}
	endpoint := &serviceMonitor.Spec.Endpoints[0]
	for i := range monitoring.Relabelings {
		endpoint.RelabelConfigs = append(endpoint.RelabelConfigs, *monitoring.Relabelings[i].DeepCopy())
	}
	for i := range monitoring.MetricRelabelings {
		endpoint.MetricRelabelConfigs = append(endpoint.MetricRelabelConfigs, *monitoring.MetricRelabelings[i].DeepCopy())
	}
}

// CreateOrUpdateServiceMonitor creates or updates a serviceMonitor object and returns it or an error
func CreateOrUpdateServiceMonitor(context *clusterd.Context, ctx context.Context, serviceMonitorDefinition *monitoringv1.ServiceMonitor) (*monitoringv1.ServiceMonitor, error) {
	name := serviceMonitorDefinition.GetName()
	namespace := serviceMonitorDefinition.GetNamespace()
	logger.Debugf("creating servicemonitor %s", name)
	client, err := getMonitoringClient(context)
	if err != nil {
		return nil, fmt.Errorf("failed to get monitoring client. %v", err)
	}
	oldSm, err := client.MonitoringV1().ServiceMonitors(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if kerrors.IsNotFound(err) {
			sm, err := client.MonitoringV1().ServiceMonitors(namespace).Create(ctx, serviceMonitorDefinition, metav1.CreateOptions{})
			if err != nil {
				return nil, fmt.Errorf("failed to create servicemonitor. %v", err)
			}
			return sm, nil
		}
		return nil, fmt.Errorf("failed to retrieve servicemonitor. %v", err)
	}

	oldSm.Spec = serviceMonitorDefinition.Spec
	oldSm.ObjectMeta.Labels = serviceMonitorDefinition.ObjectMeta.Labels
	sm, err := client.MonitoringV1().ServiceMonitors(namespace).Update(ctx, oldSm, metav1.UpdateOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to update servicemonitor. %v", err)
	}
	return sm, nil
}

// DeleteServiceMonitor deletes a ServiceMonitor. It returns nil if the object is
// already gone.
func DeleteServiceMonitor(context *clusterd.Context, ctx context.Context, namespace, name string) error {
	client, err := getMonitoringClient(context)
	if err != nil {
		return fmt.Errorf("failed to get monitoring client. %v", err)
	}
	err = client.MonitoringV1().ServiceMonitors(namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !kerrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete servicemonitor %q in namespace %q. %v", name, namespace, err)
	}
	return nil
}

/*
Copyright 2019 The Rook Authors. All rights reserved.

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

// Package topology derives an OSD's CRUSH location from Kubernetes node topology labels.
package topology

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/coreos/pkg/capnslog"
	"github.com/rook/rook/pkg/daemon/ceph/client"
	"github.com/rook/rook/pkg/operator/k8sutil"
	corev1 "k8s.io/api/core/v1"
)

var (

	// The labels that can be specified with the K8s labels such as topology.kubernetes.io/zone
	// These are all at the top layers of the CRUSH map.
	KubernetesTopologyLabels = []string{"zone", "region"}

	// The node labels that are supported with the topology.rook.io prefix such as topology.rook.io/rack
	// The labels are in order from lowest to highest in the CRUSH hierarchy
	CRUSHTopologyLabels = []string{"chassis", "rack", "row", "pdu", "pod", "room", "datacenter"}

	// The list of supported failure domains in the CRUSH map, ordered from lowest to highest
	CRUSHMapLevelsOrdered = append([]string{"host"}, append(CRUSHTopologyLabels, KubernetesTopologyLabels...)...)

	logger = capnslog.NewPackageLogger("github.com/rook/rook", "osd-topology")
)

const (
	topologyLabelPrefix = "topology.rook.io/"
)

// ExtractOSDTopologyFromLabels extracts rook topology from labels and returns a map from topology type to value.
// failureDomainLabel, when non-empty, overrides the default topology.kubernetes.io/zone label
// for the zone CRUSH level. This is needed for stretch clusters that use a custom label
// (e.g., topology.rook.io/zone) to avoid conflicts with cloud-provider-managed labels.
func ExtractOSDTopologyFromLabels(labels map[string]string, failureDomainLabel string) (map[string]string, string) {
	topology, topologyAffinity := extractTopologyFromLabels(labels, failureDomainLabel)

	// Ensure the topology names are normalized for CRUSH
	for name, value := range topology {
		topology[name] = client.NormalizeCrushName(value)
	}
	return topology, topologyAffinity
}

func rookTopologyLabelsOrdered() []string {
	topologyLabelsOrdered := []string{}
	for _, label := range slices.Backward(CRUSHTopologyLabels) {
		topologyLabelsOrdered = append(topologyLabelsOrdered, topologyLabelPrefix+label)
	}
	return topologyLabelsOrdered
}

func allKubernetesTopologyLabelsOrdered() []string {
	return append(
		append([]string{
			corev1.LabelTopologyRegion,
			corev1.LabelTopologyZone,
		},
			rookTopologyLabelsOrdered()...),
		k8sutil.LabelHostname(), //  host is the lowest level in the crush map hierarchy
	)
}

func kubernetesTopologyLabelToCRUSHLabel(label string) string {
	if label == k8sutil.LabelHostname() {
		return "host"
	}
	crushLabel := strings.Split(label, "/")
	return crushLabel[len(crushLabel)-1]
}

// extractTopologyFromLabels extracts rook topology from labels and returns a map from topology type to value.
// When failureDomainLabel is set and differs from the default zone label, it replaces
// topology.kubernetes.io/zone in the label list so the CRUSH zone bucket uses the custom label's value.
func extractTopologyFromLabels(labels map[string]string, failureDomainLabel string) (map[string]string, string) {
	topology := make(map[string]string)

	// The topology affinity for the osd is the lowest topology label found in the hierarchy,
	// not including the host name
	var topologyAffinity string
	allKubernetesTopologyLabels := allKubernetesTopologyLabelsOrdered()

	// If a custom failureDomainLabel is configured (e.g., for stretch clusters),
	// replace the default zone label with the custom one so OSDs get CRUSH zone
	// names that match the mon crush_location.
	if failureDomainLabel != "" && failureDomainLabel != corev1.LabelTopologyZone {
		for i, label := range allKubernetesTopologyLabels {
			if label == corev1.LabelTopologyZone {
				allKubernetesTopologyLabels[i] = failureDomainLabel
				break
			}
		}
	}

	// get the labels for the CRUSH map hierarchy
	// iterate in a way so the last topology found will be the lowest level in the hierarchy
	// for the topology affinity
	for _, label := range allKubernetesTopologyLabels {
		topologyID := kubernetesTopologyLabelToCRUSHLabel(label)
		if value, ok := labels[label]; ok && value != "" {
			topology[topologyID] = value
			if topologyID != "host" {
				topologyAffinity = formatTopologyAffinity(label, value)
			}
		}
	}
	// iterate in lowest to highest order as the lowest level should be sustained and higher level duplicate
	// should be removed
	duplicateTopology := make(map[string][]string)
	for _, topologyLabel := range slices.Backward(allKubernetesTopologyLabels) {
		if value, ok := labels[topologyLabel]; ok {
			if _, ok := duplicateTopology[value]; ok {
				delete(topology, kubernetesTopologyLabelToCRUSHLabel(topologyLabel))
			}
			duplicateTopology[value] = append(duplicateTopology[value], topologyLabel)
		}
	}

	// remove non-duplicate entries, and report if any duplicate entries were found
	for value, duplicateKeys := range duplicateTopology {
		if len(duplicateKeys) <= 1 {
			delete(duplicateTopology, value)
		}
	}
	if len(duplicateTopology) != 0 {
		logger.Warningf("Found duplicate location values with labels: %v", duplicateTopology)
	}

	return topology, topologyAffinity
}

func formatTopologyAffinity(label, value string) string {
	return fmt.Sprintf("%s=%s", label, value)
}

// GetDefaultTopologyLabels returns the supported default topology labels.
func GetDefaultTopologyLabels() string {
	Labels := []string{k8sutil.LabelHostname(), corev1.LabelZoneRegionStable, corev1.LabelZoneFailureDomainStable}
	for _, label := range CRUSHTopologyLabels {
		Labels = append(Labels, topologyLabelPrefix+label)
	}

	return strings.Join(Labels, ",")
}

// CheckTopologyConflicts verifies, for all topology labels other than the hostname label:
// 1. No label carries an empty value on any node.
// 2. No topology value is purely numeric (Ceph interprets numeric names as OSD IDs).
// 3. No label value lives under more than one parent label value.
// 4. No topology value is used under more than one label key.
func CheckTopologyConflicts(nodes *[]corev1.Node) error {
	logger.Debugf("Starting CheckTopologyConflicts with %d nodes", len(*nodes))

	// 1. Build our ordered list of topology labels (region -> zone -> datacenter -> …), dropping hostname.
	allLabels := allKubernetesTopologyLabelsOrdered()
	var hierarchy []string
	for _, label := range allLabels {
		if label != k8sutil.LabelHostname() {
			hierarchy = append(hierarchy, label)
		}
	}
	logger.Debugf("Topology hierarchy: %v", hierarchy)

	// 2. Gather distinct values for each topology key.
	values := make(map[string]map[string]struct{}, len(hierarchy))
	for _, key := range hierarchy {
		values[key] = make(map[string]struct{})
	}
	for _, node := range *nodes {
		labels := node.GetLabels()
		logger.Debugf("Node %q labels: %v", node.Name, labels)
		for _, key := range hierarchy {
			// If the label exists but has an empty value, consider it invalid
			if val, ok := labels[key]; ok && val == "" {
				logger.Errorf("Node %q has empty value for label %q", node.Name, key)
				return fmt.Errorf(
					"invalid topology: label %q has an empty value on node %q",
					key, node.Name,
				)
			}
			// Collect non-empty normalized values
			if crushName := client.NormalizeCrushName(labels[key]); crushName != "" {
				values[key][crushName] = struct{}{}
				logger.Debugf("Node %q: label %q normalized to %q", node.Name, key, crushName)
			}
		}
	}
	for key, vals := range values {
		logger.Debugf("Distinct values for key %q: %v", key, vals)
	}

	// 3. Numeric-name check: purely numeric topology values (e.g. "01", "123") are
	// ambiguous in Ceph's "osd set-group" command, which parses them as OSD IDs
	// instead of CRUSH bucket names. This causes noout flags to land on the wrong
	// target during node drains and leaves stale flags that are never cleaned up.
	for _, node := range *nodes {
		labels := node.GetLabels()
		for _, key := range hierarchy {
			rawValue, ok := labels[key]
			if !ok || rawValue == "" {
				continue
			}
			crushName := client.NormalizeCrushName(rawValue)
			if _, err := strconv.Atoi(crushName); err == nil {
				return fmt.Errorf(
					"invalid topology: label %q on node %q has a purely numeric value %q which will be "+
						"misinterpreted as an OSD ID by Ceph",
					key, node.Name, crushName,
				)
			}
		}
	}

	// 4. Parent-consistency: each child-value only ever under one parent-value.
	for levelIndex, key := range hierarchy {
		if levelIndex == 0 {
			continue // no parent
		}
		for topologyValue := range values[key] {
			seenParents := map[string]struct{}{}
			for _, node := range *nodes {
				labels := node.GetLabels()
				if client.NormalizeCrushName(labels[key]) != topologyValue {
					continue
				}
				// find nearest non-empty parent label
				for parentIndex := levelIndex - 1; parentIndex >= 0; parentIndex-- {
					parKey := hierarchy[parentIndex]
					pv := client.NormalizeCrushName(labels[parKey])
					if pv != "" {
						seenParents[pv] = struct{}{}
						logger.Debugf("Node %q: child %q=%q has parent %q=%q", node.Name, key, topologyValue, parKey, pv)
						break
					}
				}
			}
			if len(seenParents) > 1 {
				ps := make([]string, 0, len(seenParents))
				for p := range seenParents {
					ps = append(ps, p)
				}
				sort.Strings(ps)
				logger.Errorf("Conflict: %q value %q appears under both %q and %q", key, topologyValue, ps[0], ps[1])
				return fmt.Errorf(
					"invalid topology: %q value %q appears under both %q and %q",
					key, topologyValue, ps[0], ps[1],
				)
			}
		}
	}

	// 5. Cross-key uniqueness (deterministic).
	seenKey := map[string]string{}
	for _, key := range hierarchy {
		vs := make([]string, 0, len(values[key]))
		for v := range values[key] {
			vs = append(vs, v)
		}
		sort.Strings(vs)
		for _, v := range vs {
			if fk, ok := seenKey[v]; ok {
				logger.Errorf("Conflict: value %q appears under both %q and %q", v, fk, key)
				return fmt.Errorf(
					"invalid topology: value %q appears under both %q and %q",
					v, fk, key,
				)
			}
			seenKey[v] = key
			logger.Debugf("Value %q assigned to key %q", v, key)
		}
	}

	logger.Debug("CheckTopologyConflicts completed successfully")
	return nil
}

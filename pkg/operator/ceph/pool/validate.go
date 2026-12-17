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

// Package pool to manage a rook pool.
package pool

import (
	"context"

	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	"github.com/rook/rook/pkg/util/log"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// poolUsesDeviceClass checks if a pool spec uses deviceClass (either directly or via hybrid storage)
func poolUsesDeviceClass(spec *cephv1.PoolSpec) bool {
	if spec.DeviceClass != "" {
		return true
	}
	if spec.Replicated.HybridStorage != nil && (spec.Replicated.HybridStorage.PrimaryDeviceClass != "" || spec.Replicated.HybridStorage.SecondaryDeviceClass != "") {
		return true
	}
	return false
}

// ScanClusterDeviceClasses scans all pool CRs to check if any use deviceClass.
// Returns true if any pool in any resource uses a deviceClass.
func ScanClusterDeviceClasses(blockPools []cephv1.CephBlockPool,
	fileSystems []cephv1.CephFilesystem, objectStores []cephv1.CephObjectStore, objectZones []cephv1.CephObjectZone,
) bool {
	// Check CephBlockPool CRs
	for _, pool := range blockPools {
		if poolUsesDeviceClass(&pool.Spec.PoolSpec) {
			return true
		}
	}

	// Check CephFilesystem metadata and data pools
	for _, fs := range fileSystems {
		if poolUsesDeviceClass(&fs.Spec.MetadataPool.PoolSpec) {
			return true
		}
		for _, dataPool := range fs.Spec.DataPools {
			if poolUsesDeviceClass(&dataPool.PoolSpec) {
				return true
			}
		}
	}

	// Check CephObjectStore metadata and data pools
	for _, store := range objectStores {
		if poolUsesDeviceClass(&store.Spec.MetadataPool) {
			return true
		}
		if poolUsesDeviceClass(&store.Spec.DataPool) {
			return true
		}
	}

	// Check CephObjectZone metadata and data pools
	for _, zone := range objectZones {
		if poolUsesDeviceClass(&zone.Spec.MetadataPool) {
			return true
		}
		if poolUsesDeviceClass(&zone.Spec.DataPool) {
			return true
		}
	}

	return false
}

// ClusterUsesDeviceClasses scans all pool CRs and returns whether the cluster uses device classes.
// It lists all pool types and checks if any specify a deviceClass.
func ClusterUsesDeviceClasses(ctx context.Context, c client.Client, clusterInfo *cephclient.ClusterInfo) (bool, error) {
	blockPoolList := &cephv1.CephBlockPoolList{}
	fileSystemList := &cephv1.CephFilesystemList{}
	objectStoreList := &cephv1.CephObjectStoreList{}
	objectZoneList := &cephv1.CephObjectZoneList{}

	namespaceOpt := client.InNamespace(clusterInfo.Namespace)
	if err := c.List(ctx, blockPoolList, namespaceOpt); err != nil {
		return false, errors.Wrap(err, "failed to list block pools")
	}
	if err := c.List(ctx, fileSystemList, namespaceOpt); err != nil {
		return false, errors.Wrap(err, "failed to list filesystems")
	}
	if err := c.List(ctx, objectStoreList, namespaceOpt); err != nil {
		return false, errors.Wrap(err, "failed to list object stores")
	}
	if err := c.List(ctx, objectZoneList, namespaceOpt); err != nil {
		return false, errors.Wrap(err, "failed to list object zones")
	}

	result := ScanClusterDeviceClasses(blockPoolList.Items, fileSystemList.Items, objectStoreList.Items, objectZoneList.Items)
	return result, nil
}

// validatePool validates the pool arguments
func validatePool(context *clusterd.Context, clusterInfo *cephclient.ClusterInfo, clusterSpec *cephv1.ClusterSpec, p *cephv1.CephBlockPool, usesDeviceClass bool) error {
	if p.Name == "" {
		return errors.New("missing name")
	}
	if p.Namespace == "" {
		return errors.New("missing namespace")
	}

	if err := cephv1.ValidateCephBlockPool(p); err != nil {
		return err
	}

	if err := ValidatePoolSpec(context, clusterInfo, clusterSpec, &p.Spec.PoolSpec, usesDeviceClass); err != nil {
		return err
	}
	return nil
}

// ValidatePoolSpec validates the Ceph block pool spec CR
func ValidatePoolSpec(context *clusterd.Context, clusterInfo *cephclient.ClusterInfo, clusterSpec *cephv1.ClusterSpec, p *cephv1.PoolSpec, usesDeviceClass bool) error {
	if p.IsHybridStoragePool() {
		err := validateDeviceClasses(context, clusterInfo, p)
		if err != nil {
			return errors.Wrap(err, "failed to validate device classes for hybrid storage pool spec")
		}
	}

	if p.IsReplicated() && p.IsErasureCoded() {
		return errors.New("both replication and erasure code settings cannot be specified")
	}

	if p.FailureDomain != "" && p.Replicated.SubFailureDomain != "" {
		if p.FailureDomain == p.Replicated.SubFailureDomain {
			return errors.New("failure and subfailure domain cannot be identical")
		}
	}

	// validate pools for stretch clusters
	if clusterSpec.IsStretchCluster() {
		if p.IsZoneLocal() {
			// Zone-local pools are exempt from stretch cluster size/EC restrictions.
			// Validate that the zone is a valid non-arbiter data zone.
			if !clusterSpec.IsValidDataZone(p.Zone) {
				return errors.Errorf("zone %q is not a valid non-arbiter data zone in the stretch cluster", p.Zone)
			}
		} else {
			if p.IsReplicated() {
				if p.Replicated.Size != 4 {
					return errors.New("pools in a stretch cluster must have replication size 4")
				}
			}
			if p.IsErasureCoded() {
				return errors.New("erasure coded pools are not supported in stretch clusters unless they are zone-local")
			}
		}
	}

	var crush cephclient.CrushMap
	var err error
	if p.FailureDomain != "" || p.CrushRoot != "" {
		crush, err = cephclient.GetCrushMap(context, clusterInfo)
		if err != nil {
			return errors.Wrap(err, "failed to get crush map")
		}
	}

	// validate the failure domain if specified
	if p.FailureDomain != "" {
		found := false
		for _, t := range crush.Types {
			if t.Name == p.FailureDomain {
				found = true
				break
			}
		}
		if !found {
			return errors.Errorf("unrecognized failure domain %s", p.FailureDomain)
		}
	}

	// validate the crush root if specified
	if p.CrushRoot != "" {
		found := false
		for _, t := range crush.Buckets {
			if t.Name == p.CrushRoot {
				found = true
				break
			}
		}
		if !found {
			return errors.Errorf("unrecognized crush root %s", p.CrushRoot)
		}
	}

	// validate the crush subdomain if specified
	if p.Replicated.SubFailureDomain != "" {
		found := false
		for _, t := range crush.Types {
			if t.Name == p.Replicated.SubFailureDomain {
				found = true
				break
			}
		}
		if !found {
			return errors.Errorf("unrecognized crush sub domain %s", p.Replicated.SubFailureDomain)
		}
	}

	// validate pool replica size
	if p.IsReplicated() {
		if p.Replicated.Size == 1 && p.Replicated.RequireSafeReplicaSize {
			return errors.Errorf("error pool size is %d and requireSafeReplicaSize is %t, must be false", p.Replicated.Size, p.Replicated.RequireSafeReplicaSize)
		}

		if p.Replicated.Size <= p.Replicated.ReplicasPerFailureDomain {
			return errors.Errorf("error pool size is %d and replicasPerFailureDomain is %d, size must be greater", p.Replicated.Size, p.Replicated.ReplicasPerFailureDomain)
		}

		if p.Replicated.ReplicasPerFailureDomain != 0 && p.Replicated.Size%p.Replicated.ReplicasPerFailureDomain != 0 {
			return errors.Errorf("error replicasPerFailureDomain is %d must be a factor of the replica count %d", p.Replicated.ReplicasPerFailureDomain, p.Replicated.Size)
		}
	}

	// validate pool compression mode if specified
	if p.CompressionMode != "" {
		log.NamespacedWarning(clusterInfo.Namespace, logger, "compressionMode is DEPRECATED, use Parameters instead")
	}

	// Test the same for Parameters
	if p.Parameters != nil {
		compression, ok := p.Parameters[cephclient.CompressionModeProperty]
		if ok && compression != "" {
			switch compression {
			case "none", "passive", "aggressive", "force":
				break
			default:
				return errors.Errorf("failed to validate pool spec unknown compression mode %q", compression)
			}
		}
	}

	// Validate mirroring settings
	if p.Mirroring.Enabled {
		switch p.Mirroring.Mode {
		case "image", "pool", "init-only":
			break
		default:
			return errors.Errorf("unrecognized mirroring mode %q. only 'image and 'pool' are supported", p.Mirroring.Mode)
		}

		if p.Mirroring.SnapshotSchedulesEnabled() {
			for _, snapSchedule := range p.Mirroring.SnapshotSchedules {
				if snapSchedule.Interval == "" && snapSchedule.StartTime != "" {
					return errors.New("schedule interval cannot be empty if start time is specified")
				}
			}
		}
	}

	if !p.Mirroring.Enabled && p.Mirroring.SnapshotSchedulesEnabled() {
		log.NamespacedWarning(clusterInfo.Namespace, logger, "mirroring must be enabled to configure snapshot scheduling")
	}

	// Require deviceClass on all pools if the cluster uses device classes
	// Hybrid storage pools are exempt since they define device classes in hybridStorage
	if p.DeviceClass == "" && !p.IsHybridStoragePool() {
		if usesDeviceClass {
			return errors.New("pool must specify a deviceClass since the cluster is using device classes; omitting deviceClass causes overlapping CRUSH roots")
		}
	}

	return nil
}

// validateDeviceClasses validates the primary and secondary device classes in the HybridStorageSpec
func validateDeviceClasses(context *clusterd.Context, clusterInfo *cephclient.ClusterInfo, p *cephv1.PoolSpec) error {
	primaryDeviceClass := p.Replicated.HybridStorage.PrimaryDeviceClass
	secondaryDeviceClass := p.Replicated.HybridStorage.SecondaryDeviceClass

	err := validateDeviceClassOSDs(context, clusterInfo, primaryDeviceClass)
	if err != nil {
		return errors.Wrapf(err, "failed to validate primary device class %q", primaryDeviceClass)
	}

	err = validateDeviceClassOSDs(context, clusterInfo, secondaryDeviceClass)
	if err != nil {
		return errors.Wrapf(err, "failed to validate secondary device class %q", secondaryDeviceClass)
	}

	return nil
}

// validateDeviceClassOSDs validates that the device class should have at least one OSD
func validateDeviceClassOSDs(context *clusterd.Context, clusterInfo *cephclient.ClusterInfo, deviceClassName string) error {
	deviceClassOSDs, err := cephclient.GetDeviceClassOSDs(context, clusterInfo, deviceClassName)
	if err != nil {
		return errors.Wrapf(err, "failed to get osds for the device class %q", deviceClassName)
	}
	if len(deviceClassOSDs) == 0 {
		return errors.Errorf("no osds available for the device class %q", deviceClassName)
	}

	return nil
}

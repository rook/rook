/*
Copyright 2016 The Rook Authors. All rights reserved.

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

package client

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	"github.com/rook/rook/pkg/util/log"
	"k8s.io/apimachinery/pkg/api/resource"
)

const (
	confirmFlag             = "--yes-i-really-mean-it"
	reallyConfirmFlag       = "--yes-i-really-really-mean-it"
	targetSizeRatioProperty = "target_size_ratio"
	CompressionModeProperty = "compression_mode"
)

// crushRuleMutex coordinates crush rule cleanup with pool reconciles. Pool
// reconciles take a read lock while they create or update a crush rule and
// attach it to a pool. Cleanup takes the write lock so it cannot delete a rule
// until all in-flight pool reconciles have finished referencing it.
var crushRuleMutex sync.RWMutex

type CephStoragePoolSummary struct {
	Name   string `json:"poolname"`
	Number int    `json:"poolnum"`
}

type CephStoragePoolDetails struct {
	Name                   string  `json:"pool"`
	Number                 int     `json:"pool_id"`
	Size                   uint    `json:"size"`
	ErasureCodeProfile     string  `json:"erasure_code_profile"`
	CrushRoot              string  `json:"crushRoot"`
	DeviceClass            string  `json:"deviceClass"`
	CompressionMode        string  `json:"compression_mode"`
	TargetSizeRatio        float64 `json:"target_size_ratio,omitempty"`
	RequireSafeReplicaSize bool    `json:"requireSafeReplicaSize,omitempty"`
	CrushRule              string  `json:"crush_rule"`
}

type CephStoragePoolStats struct {
	Pools []struct {
		Name  string `json:"name"`
		ID    int    `json:"id"`
		Stats struct {
			BytesUsed    float64 `json:"bytes_used"`
			RawBytesUsed float64 `json:"raw_bytes_used"`
			MaxAvail     float64 `json:"max_avail"`
			Objects      float64 `json:"objects"`
			DirtyObjects float64 `json:"dirty"`
			ReadIO       float64 `json:"rd"`
			ReadBytes    float64 `json:"rd_bytes"`
			WriteIO      float64 `json:"wr"`
			WriteBytes   float64 `json:"wr_bytes"`
		} `json:"stats"`
	} `json:"pools"`
}

type PoolStatistics struct {
	Images struct {
		Count            int `json:"count"`
		ProvisionedBytes int `json:"provisioned_bytes"`
		SnapCount        int `json:"snap_count"`
	} `json:"images"`
	Trash struct {
		Count            int `json:"count"`
		ProvisionedBytes int `json:"provisioned_bytes"`
		SnapCount        int `json:"snap_count"`
	} `json:"trash"`
}

func ListPoolSummaries(context *clusterd.Context, clusterInfo *ClusterInfo) ([]CephStoragePoolSummary, error) {
	args := []string{"osd", "lspools"}
	output, err := NewCephCommand(context, clusterInfo, args).Run()
	if err != nil {
		return nil, errors.Wrap(err, "failed to list pools")
	}

	var pools []CephStoragePoolSummary
	err = json.Unmarshal(output, &pools)
	if err != nil {
		return nil, errors.Wrapf(err, "unmarshal failed raw buffer response %s", string(output))
	}

	return pools, nil
}

func GetPoolNamesByID(context *clusterd.Context, clusterInfo *ClusterInfo) (map[int]string, error) {
	pools, err := ListPoolSummaries(context, clusterInfo)
	if err != nil {
		return nil, errors.Wrap(err, "failed to list pools")
	}
	names := map[int]string{}
	for _, p := range pools {
		names[p.Number] = p.Name
	}
	return names, nil
}

func GetPoolApplication(context *clusterd.Context, clusterInfo *ClusterInfo, poolName string) (string, error) {
	args := []string{"osd", "pool", "application", "get", poolName}
	appDetails, err := NewCephCommand(context, clusterInfo, args).Run()
	if err != nil {
		return "", errors.Wrapf(err, "failed to get current application for pool %s", poolName)
	}

	if len(appDetails) == 0 {
		// no application name
		return "", nil
	}
	var application map[string]any
	err = json.Unmarshal([]byte(appDetails), &application)
	if err != nil {
		return "", errors.Wrapf(err, "unmarshal failed raw buffer response %s", string(appDetails))
	}
	for name := range application {
		// Return the first application name in the list since only one is expected
		return name, nil
	}
	// No application name assigned
	return "", nil
}

// GetPoolDetails gets all the details of a given pool
func GetPoolDetails(context *clusterd.Context, clusterInfo *ClusterInfo, name string) (CephStoragePoolDetails, error) {
	args := []string{"osd", "pool", "get", name, "all"}
	output, err := NewCephCommand(context, clusterInfo, args).Run()
	if err != nil {
		return CephStoragePoolDetails{}, errors.Wrapf(err, "failed to get pool %s details. %s", name, string(output))
	}

	return ParsePoolDetails(output)
}

func ParsePoolDetails(in []byte) (CephStoragePoolDetails, error) {
	// The response for osd pool get when passing var=all is actually malformed JSON similar to:
	// {"pool":"rbd","size":1}{"pool":"rbd","min_size":2}...
	// Note the multiple top level entities, one for each property returned.  To work around this,
	// we split the JSON response string into its top level entities, then iterate through them, cleaning
	// up the JSON.  A single pool details object is repeatedly used to unmarshal each JSON snippet into.
	// Since previously set fields remain intact if they are not overwritten, the result is the JSON
	// unmarshalling of all properties in the response.
	var poolDetails CephStoragePoolDetails
	poolDetailsUnits := strings.Split(string(in), "}{")
	for i := range poolDetailsUnits {
		pdu := poolDetailsUnits[i]
		if !strings.HasPrefix(pdu, "{") {
			pdu = "{" + pdu
		}
		if !strings.HasSuffix(pdu, "}") {
			pdu += "}"
		}
		err := json.Unmarshal([]byte(pdu), &poolDetails)
		if err != nil {
			return CephStoragePoolDetails{}, errors.Wrapf(err, "unmarshal failed raw buffer response %s", string(in))
		}
	}

	return poolDetails, nil
}

func CreatePoolWithPGs(context *clusterd.Context, clusterInfo *ClusterInfo, clusterSpec *cephv1.ClusterSpec, pool *cephv1.NamedPoolSpec, pgCount string) error {
	if pool.Name == "" {
		return errors.New("pool name must be specified")
	}
	// Override the application name for built-in pools
	switch pool.Name {
	case ".mgr":
		pool.Application = "mgr"
	case ".nfs":
		pool.Application = "nfs"
	case ".rgw.root":
		pool.Application = "rgw"
	case ".nvmeof":
		pool.Application = "nvmeof-meta"
	}

	if pool.IsReplicated() {
		return createReplicatedPoolForApp(context, clusterInfo, clusterSpec, *pool, pgCount)
	}

	if !pool.IsErasureCoded() {
		// neither a replicated nor an EC pool
		return errors.Errorf("pool %q type is not defined as replicated or erasure coded", pool.Name)
	}

	// For zone-local EC pools in a stretch cluster, set the crush root to the zone
	ecPoolSpec := pool.PoolSpec
	if clusterSpec.IsStretchCluster() && pool.IsZoneLocal() {
		ecPoolSpec.CrushRoot = pool.Zone
		if ecPoolSpec.FailureDomain == "" {
			ecPoolSpec.FailureDomain = clusterSpec.Mon.StretchCluster.SubFailureDomain
			if ecPoolSpec.FailureDomain == "" {
				ecPoolSpec.FailureDomain = cephv1.DefaultFailureDomain
			}
		}
	}

	// create a new erasure code profile for the new pool
	ecProfileName := GetErasureCodeProfileForPool(pool.Name)
	if err := CreateErasureCodeProfile(context, clusterInfo, ecProfileName, ecPoolSpec); err != nil {
		return errors.Wrapf(err, "failed to create erasure code profile for pool %q", pool.Name)
	}

	// If the pool is not a replicated pool, then the only other option is an erasure coded pool.
	return createECPoolForApp(
		context,
		clusterInfo,
		clusterSpec,
		ecProfileName,
		*pool,
		pgCount,
		true /* enableECOverwrite */)
}

func IsPoolEmpty(context *clusterd.Context, clusterInfo *ClusterInfo, name string, radosNamespaces []string) (bool, string, error) {
	logger.Debugf("checking if pool %q in namespace %q is empty", name, clusterInfo.Namespace)

	isEmpty, err := checkIsPoolEmpty(context, clusterInfo, name)
	if err != nil {
		return false, fmt.Sprintf("failed to check if pool %q is empty", name), err
	}
	if !isEmpty {
		return false, fmt.Sprintf("pool %q contains images or snapshots and cannot be deleted", name), nil
	}
	// Check the rados namespaces for images/snapshots
	for _, radosNamespace := range radosNamespaces {
		containsImages, err := checkForImagesInRadosNamespace(context, clusterInfo, name, radosNamespace)
		if err != nil || containsImages {
			return false, fmt.Sprintf("rados namespace %q contains images or snapshots preventing pool %q deletion", radosNamespace, name), nil
		}
	}
	// No images/snapshots found in the pool or rados namespaces
	return true, fmt.Sprintf("pool %q is empty and can be deleted", name), nil
}

func IsPoolPresent(context *clusterd.Context, clusterInfo *ClusterInfo, poolName string) (bool, error) {
	pools, err := ListPoolSummaries(context, clusterInfo)
	if err != nil {
		return false, errors.Wrap(err, "failed to list pools")
	}

	for _, pool := range pools {
		if pool.Name == poolName {
			return true, nil
		}
	}
	return false, nil
}

func checkForImagesInPool(context *clusterd.Context, clusterInfo *ClusterInfo, name string) error {
	isEmpty, err := checkIsPoolEmpty(context, clusterInfo, name)
	if err != nil {
		return err
	}
	if isEmpty {
		return nil
	}
	return errors.Errorf("pool %q contains images/snapshots", name)
}

func checkIsPoolEmpty(context *clusterd.Context, clusterInfo *ClusterInfo, name string) (bool, error) {
	var err error
	logger.Debugf("checking any images/snapshots present in pool %q", name)
	stats, err := GetPoolStatistics(context, clusterInfo, name)
	if err != nil {
		if strings.Contains(err.Error(), "No such file or directory") {
			return false, nil
		}
		return false, errors.Wrapf(err, "failed to list images/snapshots in pool %s", name)
	}
	if stats.Images.Count == 0 && stats.Images.SnapCount == 0 {
		logger.Infof("no images/snapshots present in pool %q", name)
		return true, nil
	}

	return false, nil
}

// DeletePool purges a pool from Ceph
func DeletePool(context *clusterd.Context, clusterInfo *ClusterInfo, name string) error {
	// check if the pool exists
	pool, err := GetPoolDetails(context, clusterInfo, name)
	if err != nil {
		return errors.Wrapf(err, "failed to get pool %q details", name)
	}

	err = checkForImagesInPool(context, clusterInfo, name)
	if err != nil {
		return errors.Wrapf(err, "failed to check if pool %q has rbd images", name)
	}

	logger.Infof("purging pool %q (id=%d)", name, pool.Number)
	args := []string{"osd", "pool", "delete", name, name, reallyConfirmFlag}
	output, err := NewCephCommand(context, clusterInfo, args).Run()
	if err != nil {
		return errors.Wrapf(err, "failed to delete pool %q. %s", name, string(output))
	}

	if pool.CrushRule != "" {
		if err := deleteCrushRule(context, clusterInfo, pool.CrushRule); err != nil {
			logger.Warningf("failed to delete crush rule %q after deleting pool %q. %v", pool.CrushRule, name, err)
		}
	}

	logger.Infof("purge completed for pool %q", name)
	return nil
}

func givePoolAppTag(context *clusterd.Context, clusterInfo *ClusterInfo, poolName, appName string) error {
	currentAppName, err := GetPoolApplication(context, clusterInfo, poolName)
	if err != nil {
		return errors.Wrapf(err, "failed to get application for pool %q", poolName)
	}
	if currentAppName == appName {
		logger.Infof("application %q is already set on pool %q", appName, poolName)
		return nil
	}

	args := []string{"osd", "pool", "application", "enable", poolName, appName, confirmFlag}
	output, err := NewCephCommand(context, clusterInfo, args).Run()
	if err != nil {
		return errors.Wrapf(err, "failed to enable application %q on pool %q. %s", appName, poolName, string(output))
	}

	return nil
}

func setCommonPoolProperties(context *clusterd.Context, clusterInfo *ClusterInfo, pool cephv1.NamedPoolSpec) error {
	if len(pool.Parameters) == 0 {
		pool.Parameters = make(map[string]string)
	}

	if _, ok := pool.Parameters[targetSizeRatioProperty]; !ok && pool.Replicated.TargetSizeRatio != 0 {
		pool.Parameters[targetSizeRatioProperty] = strconv.FormatFloat(pool.Replicated.TargetSizeRatio, 'f', -1, 32)
	}

	if _, ok := pool.Parameters[CompressionModeProperty]; !ok && pool.CompressionMode != "" {
		pool.Parameters[CompressionModeProperty] = pool.CompressionMode
	}

	// Apply properties
	for propName, propValue := range pool.Parameters {
		err := SetPoolProperty(context, clusterInfo, pool.Name, propName, propValue)
		if err != nil {
			logger.Errorf("failed to set property %q to pool %q to %q. %v", propName, pool.Name, propValue, err)
		}
	}

	// ensure that the newly created pool gets an application tag
	if pool.Application != "" {
		err := givePoolAppTag(context, clusterInfo, pool.Name, pool.Application)
		if err != nil {
			return errors.Wrapf(err, "failed to tag pool %q for application %q", pool.Name, pool.Application)
		}
	}

	// If the pool is mirrored, let's enable mirroring
	// we don't need to check if the pool is erasure coded or not, mirroring will still work, it will simply be slow
	if pool.Mirroring.Enabled {
		err := enablePoolMirroring(context, clusterInfo, pool)
		if err != nil {
			return errors.Wrapf(err, "failed to enable mirroring for pool %q", pool.Name)
		}

		// Schedule snapshots
		if pool.Mirroring.SnapshotSchedulesEnabled() {
			err = EnableSnapshotSchedules(context, clusterInfo, pool.Name, pool.Mirroring.SnapshotSchedules)
			if err != nil {
				return errors.Wrapf(err, "failed to enable snapshot scheduling for pool %q", pool.Name)
			}
		}
	}
	// set maxSize quota
	if pool.Quotas.MaxSize != nil {
		// check for format errors
		maxBytesQuota, err := resource.ParseQuantity(*pool.Quotas.MaxSize)
		if err != nil {
			if err == resource.ErrFormatWrong {
				return errors.Wrapf(err, "maxSize quota incorrectly formatted for pool %q, valid units include k, M, G, T, P, E, Ki, Mi, Gi, Ti, Pi, Ei", pool.Name)
			}
			return errors.Wrapf(err, "failed setting quota for pool %q, maxSize quota parse error", pool.Name)
		}
		// set max_bytes quota, 0 value disables quota
		err = setPoolQuota(context, clusterInfo, pool.Name, "max_bytes", strconv.FormatInt(maxBytesQuota.Value(), 10))
		if err != nil {
			return errors.Wrapf(err, "failed to set max_bytes quota for pool %q", pool.Name)
		}
	} else if pool.Quotas.MaxBytes != nil {
		// set max_bytes quota, 0 value disables quota
		err := setPoolQuota(context, clusterInfo, pool.Name, "max_bytes", strconv.FormatUint(*pool.Quotas.MaxBytes, 10))
		if err != nil {
			return errors.Wrapf(err, "failed to set max_bytes quota for pool %q", pool.Name)
		}
	}
	// set max_objects quota
	if pool.Quotas.MaxObjects != nil {
		// set max_objects quota, 0 value disables quota
		err := setPoolQuota(context, clusterInfo, pool.Name, "max_objects", strconv.FormatUint(*pool.Quotas.MaxObjects, 10))
		if err != nil {
			return errors.Wrapf(err, "failed to set max_objects quota for pool %q", pool.Name)
		}
	}

	return nil
}

func GetErasureCodeProfileForPool(baseName string) string {
	return fmt.Sprintf("%s_ecprofile", baseName)
}

func createECPoolForApp(context *clusterd.Context, clusterInfo *ClusterInfo, clusterSpec *cephv1.ClusterSpec, ecProfileName string, pool cephv1.NamedPoolSpec, pgCount string, enableECOverwrite bool) error {
	args := []string{"osd", "pool", "create", pool.Name, pgCount, "erasure", ecProfileName}
	if clusterSpec.IsStretchCluster() && pool.IsZoneLocal() {
		args = append(args, "--num_zones", "1")
	}
	output, err := NewCephCommand(context, clusterInfo, args).Run()
	if err != nil {
		return errors.Wrapf(err, "failed to create EC pool %s. %s", pool.Name, string(output))
	}

	if enableECOverwrite {
		if err = SetPoolProperty(context, clusterInfo, pool.Name, "allow_ec_overwrites", "true"); err != nil {
			return errors.Wrapf(err, "failed to allow EC overwrite for pool %s", pool.Name)
		}
	}

	if err = setCommonPoolProperties(context, clusterInfo, pool); err != nil {
		return err
	}

	logger.Infof("creating EC pool %s succeeded", pool.Name)
	return nil
}

func createReplicatedPoolForApp(context *clusterd.Context, clusterInfo *ClusterInfo, clusterSpec *cephv1.ClusterSpec, pool cephv1.NamedPoolSpec, pgCount string) error {
	// If it's a replicated pool, ensure the failure domain is desired
	checkFailureDomain := false

	// Hold a read lock until the pool references any crush rule changes made
	// during this reconcile so cleanup cannot remove the rule prematurely.
	crushRuleMutex.RLock()
	defer crushRuleMutex.RUnlock()

	// The crush rule name is the same as the pool unless we have a stretch cluster.
	crushRuleName := pool.Name

	// Check if the pool already exists before creating crush rules
	poolExists := false
	poolDetails, err := GetPoolDetails(context, clusterInfo, pool.Name)
	if err == nil {
		poolExists = true
	}

	if clusterSpec.IsStretchCluster() && pool.IsZoneLocal() {
		// Zone-local pool in a stretch cluster: create a CRUSH rule rooted at the zone bucket.
		// This restricts data placement to OSDs within the specified zone,
		// allowing replica sizes other than 4 and EC pools.
		zoneLocalPool := pool
		zoneLocalPool.CrushRoot = pool.Zone
		if zoneLocalPool.FailureDomain == "" {
			zoneLocalPool.FailureDomain = clusterSpec.Mon.StretchCluster.SubFailureDomain
			if zoneLocalPool.FailureDomain == "" {
				zoneLocalPool.FailureDomain = cephv1.DefaultFailureDomain
			}
		}
		checkFailureDomain = true
		if !poolExists {
			if err := createReplicationCrushRule(context, clusterInfo, clusterSpec, crushRuleName, zoneLocalPool); err != nil {
				return errors.Wrapf(err, "failed to create zone-local crush rule %q", crushRuleName)
			}
		}
	} else if clusterSpec.IsStretchCluster() {
		// A stretch cluster enforces using the same crush rule for all pools.
		// The stretch cluster rule is created initially by the operator when the stretch cluster is configured
		// so there is no need to create a new crush rule for the pools here.
		crushRuleName = defaultStretchCrushRuleName
	} else if pool.IsHybridStoragePool() {
		// Create hybrid crush rule
		err := createHybridCrushRule(context, clusterInfo, clusterSpec, crushRuleName, pool.PoolSpec)
		if err != nil {
			return errors.Wrapf(err, "failed to create hybrid crush rule %q", crushRuleName)
		}
	} else {
		if pool.Replicated.ReplicasPerFailureDomain > 1 {
			// Create a two-step CRUSH rule for pools other than stretch clusters
			err := createStretchCrushRule(context, clusterInfo, clusterSpec, crushRuleName, pool.PoolSpec)
			if err != nil {
				return errors.Wrapf(err, "failed to create two-step crush rule %q", crushRuleName)
			}
		} else {
			// create a crush rule for a replicated pool, if a failure domain is specified
			checkFailureDomain = true
			// Only create the initial crush rule if the pool doesn't exist yet.
			// Any updates to the crush rule will be applied later in the reconcile.
			if !poolExists {
				if err := createReplicationCrushRule(context, clusterInfo, clusterSpec, crushRuleName, pool); err != nil {
					return errors.Wrapf(err, "failed to create replicated crush rule %q", crushRuleName)
				}
			}
		}
	}

	if !poolExists {
		// Create the pool since it doesn't exist yet
		// If there was some error other than ENOENT (not exists), go ahead and ensure the pool is created anyway
		args := []string{"osd", "pool", "create", pool.Name, pgCount, "replicated", crushRuleName, "--size", strconv.FormatUint(uint64(pool.Replicated.Size), 10)}
		if clusterSpec.IsStretchCluster() && pool.IsZoneLocal() {
			args = append(args, "--num_zones", "1")
		}
		if strings.HasPrefix(pool.Name, ".") {
			args = append(args, "--yes-i-really-mean-it")
		}
		output, err := NewCephCommand(context, clusterInfo, args).Run()
		if err != nil {
			return errors.Wrapf(err, "failed to create replicated pool %s. %s", pool.Name, string(output))
		}
	} else {
		// If the pool is type replicated, set the size for the pool if it changed
		// Zone-local pools in stretch clusters are allowed to change size
		if (!clusterSpec.IsStretchCluster() || pool.IsZoneLocal()) && pool.IsReplicated() && poolDetails.Size != pool.Replicated.Size {
			logger.Infof("pool size is changed from %d to %d", poolDetails.Size, pool.Replicated.Size)
			if clusterSpec.IsStretchCluster() && pool.IsZoneLocal() {
				// Ceph vampire (v22+) requires 'replica' instead of 'size' for stretch pools
				if err := SetPoolProperty(context, clusterInfo, pool.Name, "replica", strconv.FormatUint(uint64(pool.Replicated.Size), 10)); err != nil {
					return errors.Wrapf(err, "failed to set replica property to zone-local pool %q to %d", pool.Name, pool.Replicated.Size)
				}
			} else if err := SetPoolReplicatedSizeProperty(context, clusterInfo, pool.Name, strconv.FormatUint(uint64(pool.Replicated.Size), 10)); err != nil {
				return errors.Wrapf(err, "failed to set size property to replicated pool %q to %d", pool.Name, pool.Replicated.Size)
			}
		}
	}

	// update the common pool properties
	if err := setCommonPoolProperties(context, clusterInfo, pool); err != nil {
		return err
	}

	logger.Infof("reconciling replicated pool %s succeeded", pool.Name)

	if checkFailureDomain || pool.PoolSpec.DeviceClass != "" {
		if err = updatePoolCrushRuleLocked(context, clusterInfo, clusterSpec, pool); err != nil {
			return errors.Wrapf(err, "failed to update crush rule for pool %q", pool.Name)
		}
	}
	return nil
}

func updatePoolCrushRule(context *clusterd.Context, clusterInfo *ClusterInfo, clusterSpec *cephv1.ClusterSpec, pool cephv1.NamedPoolSpec) error {
	crushRuleMutex.RLock()
	defer crushRuleMutex.RUnlock()

	return updatePoolCrushRuleLocked(context, clusterInfo, clusterSpec, pool)
}

func updatePoolCrushRuleLocked(context *clusterd.Context, clusterInfo *ClusterInfo, clusterSpec *cephv1.ClusterSpec, pool cephv1.NamedPoolSpec) error {
	if pool.EnableCrushUpdates == nil || !*pool.EnableCrushUpdates {
		logger.Debugf("Skipping crush rule update for pool %q: EnableCrushUpdates is disabled", pool.Name)
		return nil
	}
	if clusterSpec.IsStretchCluster() && !pool.IsZoneLocal() {
		logger.Debugf("skipping crush rule update for pool %q in a stretch cluster", pool.Name)
		return nil
	}

	if pool.FailureDomain == "" && pool.DeviceClass == "" {
		logger.Debugf("skipping check for failure domain and deviceClass on pool %q as it is not specified", pool.Name)
		return nil
	}

	logger.Debugf("checking that pool %q has the failure domain %q and deviceClass %q", pool.Name, pool.FailureDomain, pool.DeviceClass)
	details, err := GetPoolDetails(context, clusterInfo, pool.Name)
	if err != nil {
		return errors.Wrapf(err, "failed to get pool %q details", pool.Name)
	}

	// Find the failure domain for the current crush rule
	rule, err := getCrushRule(context, clusterInfo, details.CrushRule)
	if err != nil {
		return errors.Wrapf(err, "failed to get crush rule %q", details.CrushRule)
	}
	currentFailureDomain, currentDeviceClass := extractPoolDetails(rule)
	if currentFailureDomain == pool.FailureDomain && currentDeviceClass == pool.DeviceClass {
		logger.Infof("pool %q has the expected failure domain %q and deviceClass %q", pool.Name, pool.FailureDomain, pool.DeviceClass)
		return nil
	}

	// Use a crush rule name that is unique to the desired failure domain
	crushRuleName := fmt.Sprintf("%s_%s", pool.Name, pool.FailureDomain)
	if pool.DeviceClass != "" {
		crushRuleName = fmt.Sprintf("%s_%s_%s", pool.Name, pool.FailureDomain, pool.DeviceClass)
	}
	if crushRuleName == details.CrushRule {
		logger.Debugf("crush rule already set to %q for pool %q (failureDomain=%s, deviceClass=%s)", crushRuleName, pool.Name, currentFailureDomain, currentDeviceClass)
		return nil
	}

	if currentFailureDomain != pool.FailureDomain {
		logger.Infof("creating a new crush rule for changed failure domain (%q-->%q) on crush rule %q", currentFailureDomain, pool.FailureDomain, details.CrushRule)
	}
	if currentDeviceClass != pool.DeviceClass {
		logger.Infof("creating a new crush rule for changed deviceClass (%q-->%q) on crush rule %q", currentDeviceClass, pool.DeviceClass, details.CrushRule)
	}

	logger.Infof("updating pool %q failure domain from %q to %q with new crush rule %q", pool.Name, currentFailureDomain, pool.FailureDomain, crushRuleName)
	logger.Infof("crush rule %q will no longer be used by pool %q", details.CrushRule, pool.Name)

	// The caller holds the read lock until the pool references the newly
	// created crush rule so cleanup cannot remove it in between the create and
	// set operations.
	if err := createReplicationCrushRule(context, clusterInfo, clusterSpec, crushRuleName, pool); err != nil {
		return errors.Wrapf(err, "failed to create replicated crush rule %q", crushRuleName)
	}

	// Update the crush rule on the pool
	if err := setCrushRule(context, clusterInfo, pool.Name, crushRuleName); err != nil {
		return errors.Wrapf(err, "failed to set crush rule on pool %q", pool.Name)
	}

	logger.Infof("Successfully updated pool %q failure domain to %q", pool.Name, pool.FailureDomain)
	return nil
}

func CleanupUnusedCrushRules(context *clusterd.Context, clusterInfo *ClusterInfo) error {
	log.NamespacedInfo(clusterInfo.Namespace, logger, "attempting to acquire crush cleanup lock")
	crushRuleMutex.Lock()
	defer crushRuleMutex.Unlock()
	log.NamespacedInfo(clusterInfo.Namespace, logger, "acquired crush cleanup lock")

	usedRules, err := getUsedCrushRules(context, clusterInfo)
	if err != nil {
		return err
	}

	// Skip cleanup when no pools exist yet. During initial cluster setup, this function
	// runs after MGR startup but before pools are created. Deleting the default
	// "replicated_rule" in this window leaves the cluster with zero CRUSH rules, causing
	// Ceph internal modules (e.g. devicehealth) to crash when they try to create pools.
	if len(usedRules) == 0 {
		logger.Infof("no crush rules are in use yet, skipping cleanup")
		return nil
	}

	crushMap, err := GetCrushMap(context, clusterInfo)
	if err != nil {
		return err
	}

	var lastErr error
	for _, rule := range crushMap.Rules {
		if _, inUse := usedRules[rule.Name]; inUse {
			logger.Debugf("crush rule %q is still in use", rule.Name)
			continue
		}
		if rule.Name == "replicated_rule" {
			logger.Debugf("skipping deletion of default crush rule %q", rule.Name)
			continue
		}
		logger.Infof("crush rule %q is unused and will be deleted", rule.Name)
		if err := deleteCrushRule(context, clusterInfo, rule.Name); err != nil {
			logger.Warningf("failed to delete unused crush rule %q, continuing with remaining rules. %v", rule.Name, err)
			lastErr = err
		}
	}

	return lastErr
}

func getUsedCrushRules(context *clusterd.Context, clusterInfo *ClusterInfo) (map[string]struct{}, error) {
	usedRules := map[string]struct{}{}

	pools, err := ListPoolSummaries(context, clusterInfo)
	if err != nil {
		return nil, err
	}

	for _, pool := range pools {
		details, err := GetPoolDetails(context, clusterInfo, pool.Name)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to get pool %q details while checking crush rule usage", pool.Name)
		}
		if details.CrushRule != "" {
			usedRules[details.CrushRule] = struct{}{}
		}
	}

	return usedRules, nil
}

func deleteCrushRule(context *clusterd.Context, clusterInfo *ClusterInfo, crushRuleName string) error {
	args := []string{"osd", "crush", "rule", "rm", crushRuleName}
	output, err := NewCephCommand(context, clusterInfo, args).Run()
	if err != nil {
		return errors.Wrapf(err, "failed to delete crush rule %q. %s", crushRuleName, string(output))
	}

	logger.Infof("deleted unused crush rule %q", crushRuleName)
	return nil
}

func extractPoolDetails(rule ruleSpec) (string, string) {
	// find the failure domain in the crush rule, which is the first step where the
	// "type" property is set

	var failureDomain, deviceClass string
	for i, step := range rule.Steps {
		if step.Type != "" {
			failureDomain = step.Type
		}
		if step.ItemName != "" {
			// we are not using crushRoot currently, remove it
			// from crush rule
			if strings.Contains(step.ItemName, "~") {
				crushRootAndDeviceClass := step.ItemName
				parts := strings.SplitN(crushRootAndDeviceClass, "~", 2)
				deviceClass = parts[1]
			} else {
				deviceClass = step.ItemName
			}
		}
		// We expect the rule to be found by the second step, or else it is a more
		// complex rule that would not be supported for updating the failure domain
		if i == 1 {
			break
		}
	}
	return failureDomain, deviceClass
}

func setCrushRule(context *clusterd.Context, clusterInfo *ClusterInfo, poolName, crushRule string) error {
	args := []string{"osd", "pool", "set", poolName, "crush_rule", crushRule}

	output, err := NewCephCommand(context, clusterInfo, args).Run()
	if err != nil {
		return errors.Wrapf(err, "failed to set crush rule %q. %s", crushRule, string(output))
	}
	return nil
}

func createStretchCrushRule(context *clusterd.Context, clusterInfo *ClusterInfo, clusterSpec *cephv1.ClusterSpec, ruleName string, pool cephv1.PoolSpec) error {
	// set the crush root to the default if not already specified
	if pool.CrushRoot == "" {
		pool.CrushRoot = GetCrushRootFromSpec(clusterSpec)
	}

	// set the crush failure domain to the "host" if not already specified
	if pool.FailureDomain == "" {
		pool.FailureDomain = cephv1.DefaultFailureDomain
	}

	// set the crush failure sub domain to the "host" if not already specified
	if pool.Replicated.SubFailureDomain == "" {
		pool.Replicated.SubFailureDomain = cephv1.DefaultFailureDomain
	}

	if pool.FailureDomain == pool.Replicated.SubFailureDomain {
		return errors.Errorf("failure and subfailure domains cannot be identical, current is %q", pool.FailureDomain)
	}

	crushMap, err := getCurrentCrushMap(context, clusterInfo)
	if err != nil {
		return errors.Wrap(err, "failed to get current crush map")
	}

	if crushRuleExists(crushMap, ruleName) {
		logger.Debugf("CRUSH rule %q already exists", ruleName)
		return nil
	}

	// Build plain text rule
	ruleset := buildTwoStepPlainCrushRule(crushMap, ruleName, pool)

	return updateCrushMap(context, clusterInfo, ruleset)
}

func createHybridCrushRule(context *clusterd.Context, clusterInfo *ClusterInfo, clusterSpec *cephv1.ClusterSpec, ruleName string, pool cephv1.PoolSpec) error {
	// set the crush root to the default if not already specified
	if pool.CrushRoot == "" {
		pool.CrushRoot = GetCrushRootFromSpec(clusterSpec)
	}

	// set the crush failure domain to the "host" if not already specified
	if pool.FailureDomain == "" {
		pool.FailureDomain = cephv1.DefaultFailureDomain
	}

	crushMap, err := getCurrentCrushMap(context, clusterInfo)
	if err != nil {
		return errors.Wrap(err, "failed to get current crush map")
	}

	if crushRuleExists(crushMap, ruleName) {
		logger.Debugf("CRUSH rule %q already exists", ruleName)
		return nil
	}

	ruleset := buildTwoStepHybridCrushRule(crushMap, ruleName, pool)

	return updateCrushMap(context, clusterInfo, ruleset)
}

func updateCrushMap(context *clusterd.Context, clusterInfo *ClusterInfo, ruleset string) error {
	// Fetch the compiled crush map
	compiledCRUSHMapFilePath, err := GetCompiledCrushMap(context, clusterInfo)
	if err != nil {
		return errors.Wrap(err, "failed to get crush map")
	}
	defer func() {
		err := os.Remove(compiledCRUSHMapFilePath)
		if err != nil {
			logger.Errorf("failed to remove file %q. %v", compiledCRUSHMapFilePath, err)
		}
	}()

	// Decompile the plain text to CRUSH binary format
	err = decompileCRUSHMap(context, compiledCRUSHMapFilePath)
	if err != nil {
		return errors.Wrap(err, "failed to compile crush map")
	}
	decompiledCRUSHMapFilePath := buildDecompileCRUSHFileName(compiledCRUSHMapFilePath)
	defer func() {
		err := os.Remove(decompiledCRUSHMapFilePath)
		if err != nil {
			logger.Errorf("failed to remove file %q. %v", decompiledCRUSHMapFilePath, err)
		}
	}()

	// Append plain rule to the decompiled crush map
	f, err := os.OpenFile(filepath.Clean(decompiledCRUSHMapFilePath), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o400)
	if err != nil {
		return errors.Wrapf(err, "failed to open decompiled crush map %q", decompiledCRUSHMapFilePath)
	}
	defer func() {
		err := f.Close()
		if err != nil {
			logger.Errorf("failed to close file %q. %v", f.Name(), err)
		}
	}()

	// Append the new crush rule into the crush map
	if _, err := f.WriteString(ruleset); err != nil {
		return errors.Wrapf(err, "failed to append replicated plain crush rule to decompiled crush map %q", decompiledCRUSHMapFilePath)
	}

	// Compile the plain text to CRUSH binary format
	err = compileCRUSHMap(context, decompiledCRUSHMapFilePath)
	if err != nil {
		return errors.Wrap(err, "failed to compile crush map")
	}
	defer func() {
		err := os.Remove(buildCompileCRUSHFileName(decompiledCRUSHMapFilePath))
		if err != nil {
			logger.Errorf("failed to remove file %q. %v", buildCompileCRUSHFileName(decompiledCRUSHMapFilePath), err)
		}
	}()

	// Inject the new CRUSH Map
	err = injectCRUSHMap(context, clusterInfo, buildCompileCRUSHFileName(decompiledCRUSHMapFilePath))
	if err != nil {
		return errors.Wrap(err, "failed to inject crush map")
	}

	return nil
}

func createReplicationCrushRule(context *clusterd.Context, clusterInfo *ClusterInfo, clusterSpec *cephv1.ClusterSpec, ruleName string, pool cephv1.NamedPoolSpec) error {
	failureDomain := pool.FailureDomain
	if failureDomain == "" {
		failureDomain = cephv1.DefaultFailureDomain
	}
	// set the crush root to the default if not already specified
	crushRoot := pool.CrushRoot
	if pool.CrushRoot == "" {
		crushRoot = GetCrushRootFromSpec(clusterSpec)
	}

	args := []string{"osd", "crush", "rule", "create-replicated", ruleName, crushRoot, failureDomain}

	var deviceClass string
	if pool.DeviceClass != "" {
		deviceClass = pool.DeviceClass
		args = append(args, deviceClass)
	}

	output, err := NewCephCommand(context, clusterInfo, args).Run()
	if err != nil {
		return errors.Wrapf(err, "failed to create crush rule %s. %s", ruleName, string(output))
	}

	return nil
}

// SetPoolProperty sets a property to a given pool
func SetPoolProperty(context *clusterd.Context, clusterInfo *ClusterInfo, name, propName, propVal string) error {
	args := []string{"osd", "pool", "set", name, propName, propVal}
	logger.Infof("setting pool property %q to %q on pool %q", propName, propVal, name)
	output, err := NewCephCommand(context, clusterInfo, args).Run()
	if err != nil {
		return errors.Wrapf(err, "failed to set pool property %q on pool %q. %s", propName, name, string(output))
	}
	return nil
}

// setPoolQuota sets quotas on a given pool
func setPoolQuota(context *clusterd.Context, clusterInfo *ClusterInfo, poolName, quotaType, quotaVal string) error {
	args := []string{"osd", "pool", "set-quota", poolName, quotaType, quotaVal}
	logger.Infof("setting quota %q=%q on pool %q", quotaType, quotaVal, poolName)
	output, err := NewCephCommand(context, clusterInfo, args).Run()
	if err != nil {
		return errors.Wrapf(err, "failed to set %q quota on pool %q. %s", quotaType, poolName, string(output))
	}
	return nil
}

// SetPoolReplicatedSizeProperty sets the replica size of a pool
func SetPoolReplicatedSizeProperty(context *clusterd.Context, clusterInfo *ClusterInfo, poolName, size string) error {
	propName := "size"
	args := []string{"osd", "pool", "set", poolName, propName, size}
	if size == "1" {
		args = append(args, "--yes-i-really-mean-it")
	}

	output, err := NewCephCommand(context, clusterInfo, args).Run()
	if err != nil {
		return errors.Wrapf(err, "failed to set pool property %q on pool %q. %s", propName, poolName, string(output))
	}

	return nil
}

func GetPoolStats(context *clusterd.Context, clusterInfo *ClusterInfo) (*CephStoragePoolStats, error) {
	args := []string{"df", "detail"}
	output, err := NewCephCommand(context, clusterInfo, args).Run()
	if err != nil {
		return nil, errors.Wrap(err, "failed to get pool stats")
	}

	var poolStats CephStoragePoolStats
	if err := json.Unmarshal(output, &poolStats); err != nil {
		return nil, errors.Wrap(err, "failed to unmarshal pool stats response")
	}

	return &poolStats, nil
}

func GetPoolStatistics(context *clusterd.Context, clusterInfo *ClusterInfo, name string) (*PoolStatistics, error) {
	args := []string{"pool", "stats", name}
	cmd := NewRBDCommand(context, clusterInfo, args)
	cmd.JsonOutput = true
	output, err := cmd.Run()
	if err != nil {
		return nil, errors.Wrap(err, "failed to get pool stats")
	}

	var poolStats PoolStatistics
	if err := json.Unmarshal(output, &poolStats); err != nil {
		return nil, errors.Wrap(err, "failed to unmarshal pool stats response")
	}

	return &poolStats, nil
}

func crushRuleExists(crushMap CrushMap, ruleName string) bool {
	// Check if the crush rule already exists
	for _, rule := range crushMap.Rules {
		if rule.Name == ruleName {
			return true
		}
	}

	return false
}

func getCurrentCrushMap(context *clusterd.Context, clusterInfo *ClusterInfo) (CrushMap, error) {
	crushMap, err := GetCrushMap(context, clusterInfo)
	if err != nil {
		return CrushMap{}, errors.Wrap(err, "failed to get crush map")
	}

	return crushMap, nil
}

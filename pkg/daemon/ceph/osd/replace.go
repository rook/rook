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

package osd

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/pkg/errors"
	"github.com/rook/rook/pkg/clusterd"
	"github.com/rook/rook/pkg/daemon/ceph/client"
	oposd "github.com/rook/rook/pkg/operator/ceph/cluster/osd"
	"github.com/rook/rook/pkg/util/exec"
	"github.com/rook/rook/pkg/util/sys"
)

// cvLVMListEntry is one entry in the output of `ceph-volume lvm list <id>`.
type cvLVMListEntry struct {
	Type   string  `json:"type"`    // "block", "db" or "wal"
	VGName string  `json:"vg_name"` // volume group of the LV
	LVName string  `json:"lv_name"` // logical volume name
	LVUUID string  `json:"lv_uuid"` // LVM uuid of the LV; in lvm mode this is also the dm-crypt mapping name
	Path   string  `json:"path"`    // /dev/<vg>/<lv>
	Tags   osdTags `json:"tags"`    // ceph.* tags, including ceph.encrypted
}

// cephVolumeLVMList runs `ceph-volume lvm list <id>` and returns the entries reported for that osd id
// (empty when the id has no lvm volumes).
func cephVolumeLVMList(context *clusterd.Context, osdID int) ([]cvLVMListEntry, error) {
	result, err := callCephVolume(context, "lvm", "list", strconv.Itoa(osdID), "--format", "json")
	if err != nil {
		return nil, errors.Wrapf(err, "failed to list lvm volumes for osd.%d", osdID)
	}
	var listResult map[string][]cvLVMListEntry
	if err := json.Unmarshal([]byte(result), &listResult); err != nil {
		return nil, errors.Wrapf(err, "failed to unmarshal ceph-volume lvm list result for osd.%d (%d bytes)", osdID, len(result))
	}
	return listResult[strconv.Itoa(osdID)], nil
}

// CloseEncryptedDevicesForOSD closes the host dm-crypt mappings backing the encrypted OSD with the
// given id in the cluster with the given fsid. Mappings already closed are treated as success.
func CloseEncryptedDevicesForOSD(context *clusterd.Context, osdID int, clusterFSID, osdFSID string) error {
	dmNames, err := encryptedDMNamesForOSD(context, osdID, clusterFSID, osdFSID)
	if err != nil {
		return errors.Wrapf(err, "failed to resolve dm-crypt mappings for osd.%d", osdID)
	}

	if len(dmNames) == 0 {
		logger.Infof("no dm-crypt mappings found for osd.%d, nothing to close", osdID)
		return nil
	}

	for _, dmName := range dmNames {
		logger.Infof("closing dm-crypt mapping %q for osd.%d", dmName, osdID)
		if err := CloseEncryptedDevice(context, dmName); err != nil {
			if isCryptsetupNotActive(err) {
				logger.Infof("dm-crypt mapping %q for osd.%d is already closed", dmName, osdID)
				continue
			}
			return errors.Wrapf(err, "failed to close dm-crypt mapping %q for osd.%d", dmName, osdID)
		}
	}

	return nil
}

// encryptedDMNamesForOSD returns the host dm-crypt mapping names for the OSD with the given id,
// resolved from `ceph-volume lvm list <id>`, where the mapping name is the LV's lv_uuid, and from
// the raw mode mappers that `ceph-volume raw list` reports for the id.
func encryptedDMNamesForOSD(context *clusterd.Context, osdID int, clusterFSID, osdFSID string) ([]string, error) {
	entries, err := cephVolumeLVMList(context, osdID)
	if err != nil {
		return nil, err
	}

	dmNames, err := rawEncryptedDMNamesForOSD(context, osdID, clusterFSID, osdFSID)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if entry.Tags.Encrypted != "1" {
			continue
		}
		if entry.LVUUID == "" {
			logger.Warningf("ceph-volume lvm list returned an encrypted %q entry for osd.%d with no lv_uuid; skipping", entry.Type, osdID)
			continue
		}
		dmNames = append(dmNames, entry.LVUUID)
	}

	return dmNames, nil
}

var devMapperDir = "/dev/mapper"

// rawEncryptedDMNamesForOSD returns the open raw mode mappers of the OSD with the given id, which
// "ceph-volume raw prepare" names "ceph-<osd fsid>-<kernel name>-block-dmcrypt"; another cluster on
// the node may reuse the id, so the cluster fsid must match too
func rawEncryptedDMNamesForOSD(context *clusterd.Context, osdID int, clusterFSID, osdFSID string) ([]string, error) {
	mappers, err := filepath.Glob(filepath.Join(devMapperDir, "ceph-*-"+oposd.DmcryptBlockType))
	if err != nil {
		return nil, errors.Wrap(err, "failed to list dm-crypt mappers")
	}
	dmNames := []string{}
	for _, mapper := range mappers {
		// the OSD's own mapper is named by its fsid, so it is found even if its disk cannot be read
		if osdFSID != "" && strings.HasPrefix(filepath.Base(mapper), "ceph-"+osdFSID+"-") {
			dmNames = append(dmNames, filepath.Base(mapper))
			continue
		}
		// one unreadable mapper, e.g. another OSD's dead disk, must not block closing this OSD
		result, err := callCephVolume(context, "raw", "list", mapper, "--format", "json")
		if err != nil {
			logger.Warningf("skipping mapper %q: failed to list raw osd. %v", mapper, err)
			continue
		}
		var listResult map[string]osdInfoBlock
		if err := json.Unmarshal([]byte(result), &listResult); err != nil {
			logger.Warningf("skipping mapper %q: failed to unmarshal ceph-volume raw list result (%d bytes). %v", mapper, len(result), err)
			continue
		}
		for _, osd := range listResult {
			if osd.OsdID == osdID && osd.CephFsid == clusterFSID {
				dmNames = append(dmNames, filepath.Base(mapper))
			}
		}
	}
	return dmNames, nil
}

// cryptsetupExitCodeNotActive is the exit code cryptsetup returns when the target mapping is already
// closed ("Device is not active"); it is treated as success so closing is idempotent.
const cryptsetupExitCodeNotActive = 4

// isCryptsetupNotActive reports whether err is cryptsetup's "already closed" failure (exit code 4),
// which is treated as success so closing is idempotent. The "is not active" message is a
// locale-dependent fallback used only when the exit code cannot be recovered from err.
func isCryptsetupNotActive(err error) bool {
	if err == nil {
		return false
	}
	// errors.Cause unwraps the pkg/errors wrapping added by CloseEncryptedDevice so ExtractExitCode
	// can inspect the underlying typed exec error.
	if code, extractErr := exec.ExtractExitCode(errors.Cause(err)); extractErr == nil {
		return code == cryptsetupExitCodeNotActive
	}
	return strings.Contains(err.Error(), "is not active")
}

// preProvisionReplacedOSDs pairs each destroyed slot belonging to this node with a freshly-swapped
// blank device and re-provisions it into the same slot via `ceph-volume ... prepare --osd-id <id>`,
// reusing the surviving DB LV in place when present. Devices consumed here are removed from
// available so the normal provisioning path does not also claim them (which would create a brand-new
// OSD id instead of reusing the destroyed slot).
func (a *OsdAgent) preProvisionReplacedOSDs(context *clusterd.Context, available *DeviceOsdMapping, crushLocation string) error {
	if a.pvcBacked {
		return nil
	}
	// a.migrateOSD is set by the OSD-migration flow, which reprovisions an OSD in place on config
	// changes (e.g. enabling encryption). Skip replacement provisioning when migration owns this prepare job.
	if a.migrateOSD != nil {
		return nil
	}

	// Fetch the osd tree once and derive both the destroyed set and the per-node filter from it.
	tree, err := client.HostTree(context, a.clusterInfo)
	if err != nil {
		return errors.Wrap(err, "failed to get osd tree")
	}

	destroyedOSDIds := tree.GetDestroyedIDs()
	destroyedOSDIds, err = filterDestroyedOSDIdsForNode(tree, destroyedOSDIds, crushLocation)
	if err != nil {
		return errors.Wrap(err, "failed to filter destroyed osd ids for this node")
	}
	if len(destroyedOSDIds) == 0 {
		logger.Debug("no destroyed osd slots belong to this node, skipping replacement provisioning")
		return nil
	}
	destroyedDeviceClasses, err := getDestroyedOSDDeviceClasses(context, a.clusterInfo, destroyedOSDIds)
	if err != nil {
		return errors.Wrap(err, "failed to get device classes for destroyed osds")
	}
	// Sort so the slot<->device pairing is reproducible across reconciles and operator restarts.
	sort.Ints(destroyedOSDIds)
	logger.Infof("destroyed osd slots on this node eligible for replacement: %v", destroyedOSDIds)

	// ceph-volume prepare needs the OSD bootstrap keyring to claim the slot via `ceph osd new`.
	// configureCVDevices also creates it but runs later, so ensure it exists here (idempotent).
	if err := createOSDBootstrapKeyring(context, a.clusterInfo, cephConfigDir); err != nil {
		return errors.Wrap(err, "failed to generate osd bootstrap keyring")
	}

	// A device is only offered once it is empty, so an available blank device is the signal that the
	// disk has been swapped.
	blankDevices := availableDataDevices(available)
	blankDeviceClasses := getBlankDeviceClasses(available, blankDevices)

	// sorts destroyedOSDIds and blankDevices to match by their device classes
	matchBlankAndDestroyedByDeviceClasses(destroyedOSDIds, destroyedDeviceClasses, blankDevices, blankDeviceClasses)

	for i, destroyedID := range destroyedOSDIds {
		if len(blankDevices) == 0 {
			// blankDevices only shrinks, so once it is empty the remaining destroyed slots stay unpaired.
			logger.Infof("no blank device available yet, waiting for the disk(s) to be swapped to replace destroyed osd(s) %v", destroyedOSDIds[i:])
			break
		}
		// select the first blank device from the list:
		blankDevice := blankDevices[0]
		blankDevices = blankDevices[1:]

		destroyedDC, blankDC := destroyedDeviceClasses[destroyedID], blankDeviceClasses[blankDevice]
		// device class matching is best-effort. Otherwise log and force destroyed OSD device class
		if destroyedDC != "" && blankDC != "" && !isDeviceClassMatch(destroyedDC, blankDC) {
			logger.Warningf("replace osd: changing blank device %q device class %q to destroyed OSD device class %q for osd.%d", blankDevice, blankDC, destroyedDC, destroyedID)
		}

		// Consume the device up front so the normal provisioning path never claims it as a brand-new
		// OSD, whether or not this slot succeeds.
		entry := available.Entries[blankDevice]
		delete(available.Entries, blankDevice)

		// provision selected blank device into destroyed osdID slot:
		if err := a.provisionReplacedOSD(context, destroyedID, entry); err != nil {
			// Prepare can fail here because the swapped-in device is itself faulty. ceph-volume claims the
			// OSD id before it writes anything to the disk, so its own rollback purges the reserved slot
			// and zaps the reused DB LV. Skipping is safe: the DB LV's extents return to the metadata VG
			// and are reused by the next OSD placed there, the data device is left blank and picked up as
			// a new OSD, no data is lost since the purged slot rebalances like any removed OSD, and the
			// leftover downscaled Deployment is cleaned up by the operator. Not returning the error keeps
			// one bad slot from blocking the other slots or the normal provisioning that runs after this
			// function.
			logger.Errorf("failed to provision replacement for destroyed osd.%d on device %q, skipping. the destroyed slot may not have survived the failure. %v", destroyedID, blankDevice, err)
			continue
		}
		logger.Infof("provisioned replacement osd.%d on device %q", destroyedID, blankDevice)
	}

	return nil
}

// getDestroyedOSDDeviceClasses returns each destroyed slot's preserved CRUSH device class keyed by osd
// id, fetched in a single `ceph osd crush get-device-class` call.
func getDestroyedOSDDeviceClasses(context *clusterd.Context, clusterInfo *client.ClusterInfo, osdIDs []int) (map[int]string, error) {
	if len(osdIDs) == 0 {
		return map[int]string{}, nil
	}
	ids := make([]string, len(osdIDs))
	for i, id := range osdIDs {
		ids[i] = strconv.Itoa(id)
	}
	deviceClasses, err := client.OSDDeviceClasses(context, clusterInfo, ids)
	if err != nil {
		return nil, err
	}
	byID := make(map[int]string, len(deviceClasses))
	for _, dc := range deviceClasses {
		byID[dc.ID] = dc.DeviceClass
	}
	return byID, nil
}

// getBlankDeviceClasses maps each blank device name to the CRUSH device class implied by its disk type
// (hdd/ssd/nvme), used to pair a replacement device with a destroyed slot's preserved class.
func getBlankDeviceClasses(available *DeviceOsdMapping, blankDevices []string) map[string]string {
	classes := make(map[string]string, len(blankDevices))
	for _, name := range blankDevices {
		classes[name] = sys.GetDiskDeviceType(available.Entries[name].DeviceInfo)
	}
	return classes
}

func matchBlankAndDestroyedByDeviceClasses(destroyedOSDIds []int, destroyedDeviceClasses map[int]string, blankDevices []string, blankDeviceClasses map[string]string) {
	matchIdx := 0 // represents current slot for matching device. After sort done, equal to total num of matched devices
	minLen := min(len(destroyedOSDIds), len(blankDevices))

	// this loop sorts destroyed and blank slices in place to have the same matching device classes on the first n slots if any exist
	for matchIdx < minLen {
		match := false
		for i := matchIdx; i < len(destroyedOSDIds); i++ {
			destroyedID := destroyedOSDIds[i]
			destroyedDC := destroyedDeviceClasses[destroyedID]

			for j := matchIdx; j < len(blankDevices); j++ {
				blankDevice := blankDevices[j]
				blankDC := blankDeviceClasses[blankDevice]

				match = isDeviceClassMatch(destroyedDC, blankDC)
				if !match {
					continue
				}
				// found matching DC. Swap in both slices to the next available index and increment:
				blankDevices[matchIdx], blankDevices[j] = blankDevices[j], blankDevices[matchIdx]
				destroyedOSDIds[matchIdx], destroyedOSDIds[i] = destroyedOSDIds[i], destroyedOSDIds[matchIdx]
				matchIdx++
				break
			}
			if match {
				break
			}
		}
		if !match {
			// no more matching devices, stop
			break
		}
	}
}

func isDeviceClassMatch(a, b string) bool {
	return a != "" && b != "" && a == b
}

// availableDataDevices returns the names of blank, unassigned data devices, sorted so the
// slot<->device pairing is deterministic across reconciles and operator restarts.
func availableDataDevices(available *DeviceOsdMapping) []string {
	devices := make([]string, 0, len(available.Entries))
	for name, entry := range available.Entries {
		// A non-nil Metadata slice (even if empty) marks a device reserved as a metadata/wal device by
		// getAvailableDevices; Data != unassignedOSDID means a data device already has an OSD on it.
		if entry.Metadata == nil && entry.Data == unassignedOSDID {
			devices = append(devices, name)
		}
	}
	sort.Strings(devices)
	return devices
}

// filterDestroyedOSDIdsForNode narrows the cluster-wide destroyed slots to the ones whose CRUSH host
// bucket matches this node, derived from the prepare job's crush location (`host=<name>`).
func filterDestroyedOSDIdsForNode(tree client.OsdTree, destroyedOSDIds []int, crushLocation string) ([]int, error) {
	if len(destroyedOSDIds) == 0 {
		return destroyedOSDIds, nil
	}
	hostName := crushHostFromLocation(crushLocation)
	if hostName == "" {
		return nil, errors.Errorf("failed to determine crush host from location %q", crushLocation)
	}

	// OSDs are direct children of their host bucket, so the host's children are its osd ids.
	hostOSDs := map[int]struct{}{}
	for _, node := range tree.Nodes {
		if node.Type == "host" && node.Name == hostName {
			for _, id := range node.Children {
				hostOSDs[id] = struct{}{}
			}
			break
		}
	}

	destroyedOsdsOnHost := []int{}
	for _, id := range destroyedOSDIds {
		if _, ok := hostOSDs[id]; ok {
			destroyedOsdsOnHost = append(destroyedOsdsOnHost, id)
		}
	}

	return destroyedOsdsOnHost, nil
}

// crushHostFromLocation extracts the host bucket name from a CRUSH location string of the form
// "root=default host=node-1 ...".
func crushHostFromLocation(crushLocation string) string {
	for token := range strings.FieldsSeq(crushLocation) {
		if after, ok := strings.CutPrefix(token, "host="); ok {
			return after
		}
	}
	return ""
}

// provisionReplacedOSD runs `ceph-volume ... prepare --osd-id <id>` to bring the destroyed slot back
// on the supplied blank data device.
func (a *OsdAgent) provisionReplacedOSD(context *clusterd.Context, osdID int, entry *DeviceOsdIDEntry) error {
	dataDevice := path.Join("/dev", entry.DeviceInfo.Name)

	// Recover the surviving DB LV from the destroyed OSD itself, never from the spec; empty means the
	// OSD had no separate metadata device.
	dbLV, err := a.recoverDBLVForOSDFromHost(context, osdID)
	if err != nil {
		return errors.Wrapf(err, "failed to recover db lv for osd.%d", osdID)
	}

	// Raw mode is forced off by encryption without a KMS, osdsPerDevice > 1, or a separate metadata device.
	allowRaw, err := a.allowRawMode(context)
	if err != nil {
		return errors.Wrap(err, "failed to determine ceph-volume mode")
	}
	useRaw := allowRaw && isSafeToUseRawMode(entry) && dbLV == ""

	baseCommand := "stdbuf"

	if !useRaw {
		if err := lvmPreReq(context); err != nil {
			return errors.Wrap(err, "failed to run lvm prerequisites")
		}
	}

	if useRaw && (a.storeConfig.EncryptedDevice || entry.Config.EncryptedDevice) {
		if err := setNewHostOSDKey(); err != nil {
			return err
		}
		defer func() { _ = os.Unsetenv(oposd.CephVolumeEncryptedKeyEnvVarName) }()
	}

	args, err := stdbufCephVolumeArgs(a.buildReplacementPrepareArgs(osdID, dataDevice, dbLV, entry, useRaw)...)
	if err != nil {
		return err
	}

	logger.Infof("provisioning replacement osd.%d: %s %v", osdID, baseCommand, args)
	op, err := context.Executor.ExecuteCommandWithCombinedOutput(baseCommand, args...)
	cvLog := readCVLogContent(sys.CephVolumeLogFile())
	if err != nil {
		if cvLog != "" {
			logger.Errorf("%s", cvLog)
		}
		return errors.Wrapf(err, "failed to run ceph-volume prepare for replacement osd.%d. %s", osdID, redactCephVolumeOutput(op))
	}
	if cvLog != "" {
		logger.Infof("%s", cvLog)
	}
	logger.Infof("%v", redactCephVolumeOutput(op))

	return nil
}

// buildReplacementPrepareArgs assembles the ceph-volume prepare subcommand and its arguments for
// re-provisioning a destroyed slot into the given data device. The layout is selected by useRaw and
// the presence of a recovered DB LV:
//   - raw single-disk:               raw prepare --osd-id <id> --data <disk> [--dmcrypt] [--crush-device-class]
//   - lvm single-disk:               lvm prepare --osd-id <id> --data <disk> [--crush-device-class]
//   - lvm shared-metadata (plain):   lvm prepare --osd-id <id> --data <disk> --block.db <vg/lv> [--crush-device-class]
//   - lvm shared-metadata (crypt):   lvm prepare --osd-id <id> --data <disk> --block.db <vg/lv> --dmcrypt [--crush-device-class]
//
// `lvm prepare` (not `lvm batch`) is required: batch reallocates the DB and refuses a surviving
// sibling LV, whereas prepare reuses the recovered DB LV in place.
func (a *OsdAgent) buildReplacementPrepareArgs(osdID int, dataDevice, dbLV string, entry *DeviceOsdIDEntry, useRaw bool) []string {
	storeFlag := a.storeConfig.GetStoreFlag()
	cvMode := "lvm"
	if useRaw {
		cvMode = "raw"
	}

	args := []string{cvMode, "prepare", storeFlag, "--osd-id", strconv.Itoa(osdID), dataFlag, dataDevice}

	// Raw mode never has a separate DB device (that forces lvm mode), and is encrypted only with a KMS
	if !useRaw && dbLV != "" {
		args = append(args, blockDBFlag, dbLV)
	}
	if a.storeConfig.EncryptedDevice || entry.Config.EncryptedDevice {
		args = append(args, encryptedFlag)
	}

	return a.appendDeviceClassArg(entry, args)
}

// recoverDBLVForOSDFromHost reads the destroyed OSD's surviving DB logical volume via `ceph-volume
// lvm list <id>` and returns it as a "vg/lv" reference suitable for `--block.db`. It returns an empty
// string when the OSD has no separate metadata device.
func (a *OsdAgent) recoverDBLVForOSDFromHost(context *clusterd.Context, osdID int) (string, error) {
	entries, err := cephVolumeLVMList(context, osdID)
	if err != nil {
		return "", err
	}

	for _, entry := range entries {
		if entry.Type != "db" {
			continue
		}
		if entry.VGName != "" && entry.LVName != "" {
			return fmt.Sprintf("%s/%s", entry.VGName, entry.LVName), nil
		}
		if entry.Path != "" {
			return entry.Path, nil
		}
	}

	return "", nil
}

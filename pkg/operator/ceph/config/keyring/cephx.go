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

package keyring

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/pkg/errors"
	v1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	"github.com/rook/rook/pkg/operator/ceph/version"
	"github.com/rook/rook/pkg/util/log"
)

// CephAuthRotateSupportedVersion identifies the first ceph release in which the `ceph auth rotate`
// command is present, thus allowing CephX key rotation.
var CephAuthRotateSupportedVersion = version.CephVersion{Major: 19, Minor: 2, Extra: 3}

// CephxKeyIdentifierAnnotation is the annotation that should be applied to pod specs to
// ensure that pods restart after keys are rotated (and not restarted when keys are not rotated).
// The keyring secret resourceVersion is suggested but not always available.
//
//nolint:gosec // G101: this is not hardcoded credentials
const CephxKeyIdentifierAnnotation = "cephx-key-identifier"

var (
	// Ensure multiple CephCluster reconciles don't run into threading issues with the map.
	cephxKeyRotationAllowedMutex      = sync.Mutex{}
	cephxKeyRotationAllowedForCluster = map[string]bool{}
)

// SetAllowCephxKeyRotationForCluster sets a global config indicating whether CephX key rotation is
// allowed or disallowed for a particular CephCluster. This is needed to work around a Ceph bug
// where OSDs cannot communicate between pre-AES256K-support OSDs and post-AES256K-support OSDs when
// the Ceph version is being upgraded at the same time as CephX key rotation. This global config
// allows the CephCluster reconcile to prevent all key rotations across all Rook components when
// this common corner case is identified.
//
// Note: CurrentAndDesiredCephVersion() output passed as runningCephVersion/desiredCephVersion in
// ShouldRotateCephxKeys() is not sufficient because it compares the image version to the
// lowest-versioned Ceph mon. To work around this Ceph bug, the lowest-versioned Ceph OSD must be
// used as the comparison, not mons.
func SetAllowCephxKeyRotationForCluster(namespace string, allow bool) {
	cephxKeyRotationAllowedMutex.Lock()
	defer cephxKeyRotationAllowedMutex.Unlock()
	cephxKeyRotationAllowedForCluster[namespace] = allow
}

func unsetAllowCephxKeyRotationForCluster(namespace string) {
	cephxKeyRotationAllowedMutex.Lock()
	defer cephxKeyRotationAllowedMutex.Unlock()
	delete(cephxKeyRotationAllowedForCluster, namespace)
}

// GetAllowCephxKeyRotationForCluster returns the value set by SetAllowCephxKeyRotationForCluster
// as `rotationAllowed`. Also returns whether rotation-allowance is defined via `isDefined`,
// equivalent to the `ok` term for Go maps.
func GetAllowCephxKeyRotationForCluster(namespace string) (rotationAllowed bool, isDefined bool) {
	cephxKeyRotationAllowedMutex.Lock()
	defer cephxKeyRotationAllowedMutex.Unlock()
	allowed, ok := cephxKeyRotationAllowedForCluster[namespace]
	if !ok {
		return false, false
	}
	return allowed, true
}

// ShouldRotateCephxKeys determines whether CephX keys should be rotated based on the CephX key
// rotation config, the version of Ceph present in the image being deployed (desiredCephVersion),
// and the last-reconciled CephX key status.
// runningCephVersion is used to determine if the cluster is capable of rotating CephX keys.
// Intended to use running/desired ceph version from CurrentAndDesiredCephVersion().
// ignoreKeyType can be used by callers to ignore the key type in rotation calculation - intended
// for daemon keys that (except for admin and mon) don't allow type overrides.
func ShouldRotateCephxKeys(cfg v1.CephxConfig, runningCephVersion, desiredCephVersion version.CephVersion, status v1.CephxStatus, ignoreKeyType bool, clusterNamespace string) (bool, error) {
	// note: the default return at the end of the function is false. only return false during
	// ShouldRotate checking if further true returns should be invalidated

	allowRotation, ok := GetAllowCephxKeyRotationForCluster(clusterNamespace)
	if ok && !allowRotation {
		logger.Debugf("cephx key rotation is temporarily disabled for cluster in namespace %q", clusterNamespace)
		return false, nil
	}
	// When allowRotationUndefined==true, return the below error any time this func would return true.
	// Ensures that any reconciles relying on this will error and keep retrying until the
	// CephCluster reconcile establishes a definitive allow/disallow decision. Otherwise, child
	// reconciles (e.g. CephFilesystem) might not rotate cephx keys when they should in corner cases
	// and could accidentally wait 10 hours until next controller-runtime resync event. It also
	// ensures we don't return an error here unnecessarily, blocking callers without reason.
	allowRotationUndefined := !ok
	rotationUndefinedErr := fmt.Errorf("cephx key rotation is indicated but must wait for CephCluster in namespace %q to process", clusterNamespace)

	if !(runningCephVersion.IsAtLeast(CephAuthRotateSupportedVersion) || cephclient.Aes256kKeysSupported(runningCephVersion)) {
		logger.Debugf("should not rotate cephx keys using unsupported ceph version %#v", runningCephVersion)
		return false, nil
	}

	// is the user requesting a keyType from before ceph supported key-type flags?
	typeUnsetOrLegacy := cfg.KeyType == "" || cephclient.IsLegacyKeyType(string(cfg.KeyType))
	if !typeUnsetOrLegacy && !cephclient.Aes256kKeysSupported(runningCephVersion) {
		// if keyType requested but ceph doesn't support key-type, return a useful error
		return false, fmt.Errorf(
			"ceph version %#v does not support key type %q; change the requested keyType or upgrade Ceph",
			&runningCephVersion, cfg.KeyType,
		)
	}

	if status.KeyCephVersion == v1.UninitializedCephxKeyCephVersion {
		return false, nil // no need to rotate key when key isn't yet initialized
	}

	// does rotation policy indicate rotation?
	switch cfg.KeyRotationPolicy {
	case v1.CephxKeyRotationPolicy(""), v1.DisabledCephxKeyRotationPolicy:
		return false, nil // if policy is disabled (default), do not rotate no matter what
	case v1.KeyGenerationCephxKeyRotationPolicy:
		if cfg.KeyGeneration > status.KeyGeneration {
			if allowRotationUndefined {
				return false, rotationUndefinedErr
			}
			return true, nil
		}
	case "WithCephVersionUpdate": // TODO: use types.go value when allowed by user input
		// basic functionality for this policy is implemented here, but this is disabled as a user
		// selectable option. code and tests are retained for when we can validate this more deeply
		shouldRotate, err := shouldRotateWithCephVersionUpdate(cfg, runningCephVersion, desiredCephVersion, status)
		if err != nil {
			return false, err
		}
		if shouldRotate {
			if allowRotationUndefined {
				return false, rotationUndefinedErr
			}
			return true, nil
		}
	default:
		return false, errors.Errorf("unknown cephx key rotation policy %q", cfg.KeyRotationPolicy)
	}

	// does key type (if set) indicate rotation?
	if !ignoreKeyType && cfg.KeyType != "" && cfg.KeyType != status.KeyType {
		if allowRotationUndefined {
			return false, rotationUndefinedErr
		}
		return true, nil
	}

	return false, nil
}

func shouldRotateWithCephVersionUpdate(cfg v1.CephxConfig, runningCephVersion, desiredCephVersion version.CephVersion, status v1.CephxStatus) (bool, error) {
	if version.IsIdentical(desiredCephVersion, version.CephVersion{}) {
		// likely cause of this is developer error. if that makes it to release, it's probably
		// best to not cause unrecoverable error for users
		logger.Info("ShouldRotateCephxKeys(): desiredCephVersion is unspecified")
		return false, nil
	}

	if status.KeyCephVersion == "" {
		return true, nil // when previous version is unknown, assume rotation
	}

	statusVer, err := parseCephVersionFromStatusVersion(status.KeyCephVersion)
	if err != nil {
		return false, errors.Wrapf(err, "failed to determine if cephx keys need to be rotated under %q rotation policy; failed to parse key ceph version from status %q", cfg.KeyRotationPolicy, status.KeyCephVersion)
	}
	// by API spec, commit ID is not part of CephCluster.status.version.version or
	// keyCephVersion, so strip it from version found in ceph image
	desiredCephVersion.CommitID = ""
	if version.IsSuperior(desiredCephVersion, statusVer) {
		return true, nil
	}

	return false, nil
}

// CephVersionToCephxStatusVersion renders a CephVersion struct into status.KeyCephVersion format.
// This is expected to be the same format used by CephCluster.status.version.version.
func CephVersionToCephxStatusVersion(v version.CephVersion) string {
	return fmt.Sprintf("%d.%d.%d-%d", // DO NOT CHANGE FORMAT FROM "Maj.Min.Ext-Bld"
		v.Major, v.Minor, v.Extra, v.Build)
}

func parseCephVersionFromStatusVersion(inVer string) (version.CephVersion, error) {
	cephVer := version.CephVersion{}
	var err error

	semvBuild := strings.Split(inVer, "-")
	if len(semvBuild) != 2 {
		return version.CephVersion{}, errors.Errorf("failed to parse %q (expected format \"X.Y.Z-B\") into a ceph version at build split", inVer)
	}
	semv := semvBuild[0]
	build := semvBuild[1]

	cephVer.Build, err = strconv.Atoi(build)
	if err != nil {
		return version.CephVersion{}, errors.Wrapf(err, "failed to parse build version from %q", inVer)
	}

	mme := strings.Split(semv, ".")
	if len(mme) != 3 {
		return version.CephVersion{}, errors.Errorf("failed to parse %q (expected format \"X.Y.Z-B\") into a ceph version at Major-Minor-Extra split", inVer)
	}

	cephVer.Major, err = strconv.Atoi(mme[0])
	if err != nil {
		return version.CephVersion{}, errors.Wrapf(err, "failed to parse major version from %q", inVer)
	}

	cephVer.Minor, err = strconv.Atoi(mme[1])
	if err != nil {
		return version.CephVersion{}, errors.Wrapf(err, "failed to parse minor version from %q", inVer)
	}

	cephVer.Extra, err = strconv.Atoi(mme[2])
	if err != nil {
		return version.CephVersion{}, errors.Wrapf(err, "failed to parse extra version from %q", inVer)
	}

	return cephVer, nil
}

// UninitializedCephxStatus provides the initial status that indicates CephX keys haven't been
// initialized. This should be applied when a resource status is first set to a non-nil status.
// Together with UpdatedCephxStatus() below, this helps ensure that Rook only applies key generation
// and ceph version info to the status when a resource is first being provisioned.
// Resources that were provisioned before CephX key rotation and version tracking were implemented
// will be identified by KeyCephVersion="", the empty string.
func UninitializedCephxStatus() v1.CephxStatus {
	return v1.CephxStatus{
		KeyGeneration:  0,
		KeyCephVersion: v1.UninitializedCephxKeyCephVersion,
	}
}

// UpdatedCephxStatus returns the updated CephxStatus based on rotation config and status from
// before rotation occurred.
func UpdatedCephxStatus(didRotate bool, cfg v1.CephxConfig, runningCephVersion version.CephVersion, status v1.CephxStatus, keyType v1.CephxKeyType) v1.CephxStatus {
	newStatus := status.DeepCopy()

	// TODO(key): follow up later to use `ceph auth dump-keys` to get authoritative key types for
	// status, and send that from calling functions.
	newStatus.KeyType = keyType

	// uninitialized key ceph version indicates that the key was newly created
	// this is true regardless of whether the key was rotated or not
	if status.KeyCephVersion == v1.UninitializedCephxKeyCephVersion {
		newStatus.KeyCephVersion = CephVersionToCephxStatusVersion(runningCephVersion)
		newStatus.KeyGeneration = 1

		// corner case: user sets KeyGeneration policy with KeyGeneration > 1 to the spec of a CR
		// that is being newly provisioned. in this case, rotation isn't relevant, but Rook should
		// make sure status doesn't report that rotation is in progress when it isn't
		if cfg.KeyRotationPolicy == v1.KeyGenerationCephxKeyRotationPolicy && cfg.KeyGeneration > 1 {
			newStatus.KeyGeneration = cfg.KeyGeneration
		}

		return *newStatus
	}

	if !didRotate {
		// preserve previous status when keys not rotated. importantly, retains KeyCephVersion
		// status as an empty string in brownfield resources where the version is unknown
		return status
	}

	newStatus.KeyCephVersion = CephVersionToCephxStatusVersion(runningCephVersion)
	newStatus.KeyGeneration++

	if cfg.KeyRotationPolicy == v1.KeyGenerationCephxKeyRotationPolicy {
		if cfg.KeyGeneration > newStatus.KeyGeneration {
			// do not allow the status key gen to be reduced, no matter what input config says
			newStatus.KeyGeneration = cfg.KeyGeneration
		}
	}

	return *newStatus
}

// DetermineCephxKeyTypesForEntityType returns a list of CephX key types associated with the given
// entity type. This is most useful for determining the key type(s) associated with mgr, osd,
// and mds daemons. The mon key is only reported by `ceph auth` on Ceph versions that support
// AES256K keys, and only after the mon key has been rotated through Ceph's auth database.
// If a daemon has no entries, an empty list is returned.
// Optional: an entity ID prefix can be provided to filter results to only entities with the prefix.
// For example, for mds, use the filesystem name plus a hyphen (e.g., "myfs-") to narrow results to
// the current CephFilesystem.
func DetermineCephxKeyTypesForEntityType(
	context *clusterd.Context, clusterInfo *cephclient.ClusterInfo,
	entityType cephclient.AuthDumpKeysEntityType,
	entityIdPrefix string, // optional
) ([]string, error) {
	dump, err := cephclient.AuthDumpKeys(context, clusterInfo)
	if err != nil {
		return []string{}, errors.Wrap(err, "failed to dump ceph auth keys")
	}

	seenKeyTypes := make(map[string]int)
	for _, secret := range dump.Data.Secrets {
		entity := secret.Entity.TypeStr
		if entity != string(entityType) {
			continue
		}

		id := secret.Entity.Id
		if entityIdPrefix != "" && !strings.HasPrefix(id, entityIdPrefix) {
			continue
		}

		keyType := secret.Auth.Key.TypeStr
		if _, ok := seenKeyTypes[keyType]; !ok {
			seenKeyTypes[keyType] = 1
		} else {
			seenKeyTypes[keyType]++
		}
	}

	outp := make([]string, 0, len(seenKeyTypes))
	for keyType := range seenKeyTypes {
		outp = append(outp, keyType)
	}

	return outp, nil
}

// ErrNoCephxKeysFound is a sentinel error returned by DetermineSingleCephxKeyType() when no keys
// match the requested entity type and IDs in the `ceph auth dump-keys` output.
var ErrNoCephxKeysFound = errors.New("no matching cephx keys found")

// DetermineSingleCephxKeyType returns the CephX key type associated with the given
// entities. Takes a list of entities to query of a given type.
// Returns "Multiple" with no error when multiple types are found.
// Returns "" (Undefined) with no error when the Ceph version does not support AES256K keys.
// Returns an error wrapping ErrNoCephxKeysFound when no keys are found matching the given entities.
func DetermineSingleCephxKeyType(
	context *clusterd.Context, clusterInfo *cephclient.ClusterInfo,
	entityType cephclient.AuthDumpKeysEntityType,
	entityIds ...string,
) (v1.CephxKeyType, error) {
	if !cephclient.Aes256kKeysSupported(clusterInfo.CephVersion) {
		// cannot determine key types for older versions, return undefined to make output usable
		return v1.CephxKeyTypeUndefined, nil
	}

	if len(entityIds) == 0 {
		return "", fmt.Errorf("at least one entityIds must be given")
	}

	dump, err := cephclient.AuthDumpKeys(context, clusterInfo)
	if err != nil {
		return "", errors.Wrap(err, "failed to dump ceph auth keys")
	}

	seenKeyTypes := make(map[string]int)
	for _, secret := range dump.Data.Secrets {
		entity := secret.Entity.TypeStr
		if entity != string(entityType) {
			continue
		}

		if !slices.Contains(entityIds, secret.Entity.Id) {
			continue
		}

		keyType := secret.Auth.Key.TypeStr
		seenKeyTypes[keyType]++
	}

	if len(seenKeyTypes) == 0 {
		return "", errors.Wrapf(ErrNoCephxKeysFound, "entity type %q, ids %v", entityType, entityIds)
	}

	if len(seenKeyTypes) > 1 {
		log.NamespacedInfo(clusterInfo.Namespace, logger,
			"found multiple key types for entity type %q ids %v: %v", entityType, entityIds, seenKeyTypes)
		// Returning an error could cause Rook to get stuck. Return "Multiple" to inform users when
		// multiple values are found, a condition they should treat as an error. This might come up,
		// for example, due to do-not-reconcile label on a pod.
		return v1.CephxKeyTypeMultiple, nil
	}

	outp := v1.CephxKeyType("")
	for t := range seenKeyTypes {
		outp = v1.CephxKeyType(t) // fine b/c len==1
	}
	return outp, nil
}

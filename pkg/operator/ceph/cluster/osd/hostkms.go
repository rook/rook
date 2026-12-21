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
	"context"
	_ "embed"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	"github.com/rook/rook/pkg/daemon/ceph/osd/kms"
	"github.com/rook/rook/pkg/operator/ceph/cluster/osd/config"
	opconfig "github.com/rook/rook/pkg/operator/ceph/config"
	"github.com/rook/rook/pkg/operator/ceph/controller"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/rook/rook/pkg/util/log"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	hostEncryptionOpenInitContainer = "encryption-open-host"
	hostEncryptionKeyVolumeName     = "osd-encryption-key"
	hostEncryptionKeyDir            = "/var/lib/rook-encryption-key"
)

//go:embed open-host-encrypted-block.sh
var openHostEncryptedBlockCode string

// hostOSDUsesKMS reports whether the OSD is an encrypted host-based raw mode OSD, whose key is in
// the KMS whatever the current KMS settings are
func hostOSDUsesKMS(osd OSDInfo, onPVC bool) bool {
	return !onPVC && osd.Encrypted && osd.CVMode == "raw"
}

// getHostEncryptionOpenInitContainer returns the init container that fetches the OSD key from the
// KMS and opens its device, and its volumes
func (c *Cluster) getHostEncryptionOpenInitContainer(osd OSDInfo, osdProps osdProperties) ([]v1.Volume, v1.Container) {
	keyVolume := v1.Volume{
		Name:         hostEncryptionKeyVolumeName,
		VolumeSource: v1.VolumeSource{EmptyDir: &v1.EmptyDirVolumeSource{Medium: v1.StorageMediumMemory}},
	}
	volumes := append([]v1.Volume{keyVolume}, c.kmsVolumes()...)

	envVars := c.getConfigEnvVars(osdProps, "", false)
	envVars = append(envVars, kms.ConfigToEnvVar(c.spec)...)
	envVars = append(envVars,
		blockPathEnvVariable(osd.BlockPath),
		v1.EnvVar{Name: "ROOK_OSD_UUID", Value: osd.UUID},
		v1.EnvVar{Name: "ROOK_ENCRYPTION_KEY_DIR", Value: hostEncryptionKeyDir},
	)

	mounts := []v1.VolumeMount{
		{Name: hostEncryptionKeyVolumeName, MountPath: hostEncryptionKeyDir},
		{Name: "devices", MountPath: "/dev"},
	}
	mounts = append(mounts, c.kmsVolumeMounts()...)

	return volumes, v1.Container{
		Name:            hostEncryptionOpenInitContainer,
		Image:           c.rookVersion,
		ImagePullPolicy: controller.GetContainerImagePullPolicy(c.spec.CephVersion.ImagePullPolicy),
		Command:         []string{"/bin/bash", "-c", openHostEncryptedBlockCode},
		Env:             envVars,
		VolumeMounts:    mounts,
		SecurityContext: controller.PrivilegedContext(true),
		Resources:       osdProps.resources,
	}
}

// hostDevicesEncrypted reports whether any host-based OSD is configured with encryptedDevice
func hostDevicesEncrypted(storage *cephv1.StorageScopeSpec) bool {
	encrypted := func(c map[string]string) bool { return c[config.EncryptedDeviceKey] == "true" }
	if encrypted(storage.Config) {
		return true
	}
	for _, device := range storage.Devices {
		if encrypted(device.Config) {
			return true
		}
	}
	for _, node := range storage.Nodes {
		if encrypted(node.Config) {
			return true
		}
		for _, device := range node.Devices {
			if encrypted(device.Config) {
				return true
			}
		}
	}
	return false
}

// validateHostOSDKMS validates security.kms for clusters with encrypted host-based OSDs. Unlike
// for PVC-based OSDs, a failure does not stop the reconcile: only encrypted host OSDs wait for it.
func (c *Cluster) validateHostOSDKMS() error {
	kmsSpec := &c.spec.Security.KeyManagementService
	if !kmsSpec.IsEnabled() || !hostDevicesEncrypted(&c.spec.Storage) {
		return nil
	}
	if err := kms.ValidateConnectionDetails(c.clusterInfo.Context, c.context, kmsSpec, c.clusterInfo.Namespace); err != nil {
		err = errors.Wrap(err, "invalid security.kms, not creating or updating encrypted host-based OSDs")
		log.NamespacedError(c.clusterInfo.Namespace, logger, "%v", err)
		return err
	}
	return nil
}

// hostKMSNotUsableReason explains why hostKMSUsable is false
func (c *Cluster) hostKMSNotUsableReason() string {
	if c.hostKMSErr != nil {
		return c.hostKMSErr.Error()
	}
	return "security.kms is not configured or not valid"
}

// hostKMSUsable reports whether security.kms is configured and valid for encrypted host-based OSDs
func (c *Cluster) hostKMSUsable() bool {
	return c.spec.Security.KeyManagementService.IsEnabled() && c.hostKMSErr == nil
}

// loadHostKMSState records whether encrypted host-based OSDs can use the KMS, and which of them have a
// deployment. Any failure holds back only those OSDs, not the rest of the OSD reconcile.
func (c *Cluster) loadHostKMSState(validationErr error) {
	c.hostKMSErr = validationErr
	if !c.hostKMSUsable() {
		return
	}
	ids, err := HostOSDKeyNames(c.clusterInfo.Context, c.context, c.clusterInfo.Namespace)
	if err != nil {
		c.hostKMSErr = errors.Wrap(err, "failed to list the encrypted host-based OSDs")
		log.NamespacedWarning(c.clusterInfo.Namespace, logger, "not creating or updating encrypted host-based OSDs. %v", c.hostKMSErr)
		return
	}
	c.hostKMSOSDsWithDeployment = ids
}

var errHostKMSNotUsable = errors.New("its key is kept in a KMS, but security.kms is not configured or not valid")

// storeHostOSDKeyInKMS copies the key of a new encrypted host OSD from the mons into the KMS. It is
// read back, since IBM Key Protect's PutSecret returns no error on an existing alias.
func (c *Cluster) storeHostOSDKeyInKMS(osd OSDInfo) error {
	if err := validateOSDUUID(osd.UUID); err != nil {
		return err
	}
	// kms.NewConfig would fall back to Kubernetes Secrets
	if !c.hostKMSUsable() {
		return errHostKMSNotUsable
	}
	kmsConfig, err := kms.NewOperatorConfig(c.clusterInfo.Context, c.context, &c.spec, c.clusterInfo)
	if err != nil {
		return errors.Wrapf(err, "failed to configure the KMS for the encryption key of OSD %d", osd.ID)
	}
	if key, err := kmsConfig.GetSecret(osd.UUID); err == nil && key != "" {
		return nil
	}

	key, err := MonKeyOfOSD(c.context, c.clusterInfo, osd.UUID)
	if err != nil {
		return err
	}
	if err := kmsConfig.PutSecret(osd.UUID, key); err != nil {
		return errors.Wrapf(err, "failed to store the encryption key of OSD %d in the %q KMS", osd.ID, kmsConfig.Provider)
	}
	stored, err := kmsConfig.GetSecret(osd.UUID)
	if err != nil {
		return errors.Wrapf(err, "failed to verify the encryption key of OSD %d in the %q KMS", osd.ID, kmsConfig.Provider)
	}
	if stored != key {
		return errors.Errorf("the encryption key of OSD %d in the %q KMS does not match the mon copy", osd.ID, kmsConfig.Provider)
	}
	log.NamespacedInfo(c.clusterInfo.Namespace, logger, "stored the encryption key of OSD %d in the %q KMS", osd.ID, kmsConfig.Provider)
	return nil
}

func listEncryptedOSDDeployments(ctx context.Context, clusterdContext *clusterd.Context, namespace string) (*appsv1.DeploymentList, error) {
	selector := fmt.Sprintf("%s=%s,%s=true", k8sutil.AppAttr, AppName, encrypted)
	deployments, err := clusterdContext.Clientset.AppsV1().Deployments(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	return deployments, errors.Wrap(err, "failed to list encrypted osd deployments")
}

// MonKeyOfOSD returns the encryption key that "ceph osd new" stored in the mons for the OSD
func MonKeyOfOSD(clusterdContext *clusterd.Context, clusterInfo *cephclient.ClusterInfo, osdUUID string) (string, error) {
	key, err := opconfig.GetMonStore(clusterdContext, clusterInfo).GetKeyValue(fmt.Sprintf("dm-crypt/osd/%s/luks", osdUUID))
	if err != nil {
		return "", errors.Wrapf(err, "failed to read the encryption key of OSD %q from the mons", osdUUID)
	}
	return key, nil
}

// HostOSDKeyNames returns the KMS key names of the encrypted host OSDs that have a deployment.
// shortcut: keys of OSDs whose deployment is gone are not listed; list them from the KMS if needed.
func HostOSDKeyNames(ctx context.Context, clusterdContext *clusterd.Context, namespace string) ([]string, error) {
	deployments, err := listEncryptedOSDDeployments(ctx, clusterdContext, namespace)
	if err != nil {
		return nil, err
	}
	names := []string{}
	for i := range deployments.Items {
		d := &deployments.Items[i]
		container, err := findOSDContainer(d.Spec.Template.Spec.Containers)
		if err != nil {
			log.NamespacedWarning(namespace, logger, "not deleting the encryption key of OSD deployment %q. %v", d.Name, err)
			continue
		}
		// the env parsing of getOSDInfo() fails on more than this needs, and queries the nodes
		osd := OSDInfo{Encrypted: true}
		for _, env := range container.Env {
			switch env.Name {
			case "ROOK_OSD_UUID":
				osd.UUID = env.Value
			case cvModeVarName:
				osd.CVMode = env.Value
			}
		}
		_, onPVC := d.Labels[OSDOverPVCLabelKey]
		if hostOSDUsesKMS(osd, onPVC) && osd.UUID != "" {
			names = append(names, osd.UUID)
		}
	}
	return names, nil
}

// batchVG returns the node and VG of an OSD on a VG that ceph-volume lvm batch created, or "" for
// other LVs, so that LVs a user made in one VG are not taken for osdsPerDevice
func batchVG(osd OSDInfo) string {
	vg := filepath.Dir(osd.BlockPath)
	if !strings.HasPrefix(filepath.Base(vg), "ceph-") {
		return ""
	}
	return osd.NodeName + ":" + vg
}

// osdsWithoutKMSStatus lists the encrypted host OSDs whose keys are only in the mons although
// security.kms is set. OSDs that share a ceph-volume VG come from osdsPerDevice greater than 1.
func (c *Cluster) osdsWithoutKMSStatus() []cephv1.OSDsWithoutKMS {
	if !c.spec.Security.KeyManagementService.IsEnabled() {
		return nil
	}
	deployments, err := listEncryptedOSDDeployments(c.clusterInfo.Context, c.context, c.clusterInfo.Namespace)
	if err != nil {
		log.NamespacedWarning(c.clusterInfo.Namespace, logger, "not listing OSDs without KMS in the status. %v", err)
		return nil
	}
	osds := []OSDInfo{}
	osdsPerVG := map[string]int{}
	for i := range deployments.Items {
		d := &deployments.Items[i]
		if _, onPVC := d.Labels[OSDOverPVCLabelKey]; onPVC {
			continue
		}
		osd, err := c.getOSDInfo(d)
		if err != nil {
			log.NamespacedWarning(c.clusterInfo.Namespace, logger, "skipping deployment %q in the status. %v", d.Name, err)
			continue
		}
		osd.Encrypted = true
		if hostOSDUsesKMS(osd, false) {
			continue
		}
		osds = append(osds, osd)
		osdsPerVG[batchVG(osd)]++
	}
	// lvm mode OSDs record no metadata device in their deployment; ceph knows which have one
	dedicatedDB := map[int]bool{}
	if len(osds) > 0 {
		metadata, err := cephclient.GetOSDMetadata(c.context, c.clusterInfo)
		if err != nil {
			log.NamespacedWarning(c.clusterInfo.Namespace, logger, "not reporting metadata devices in the status. %v", err)
		} else {
			for _, m := range *metadata {
				dedicatedDB[m.Id] = m.DedicatedDB == "1"
			}
		}
	}
	ids := map[cephv1.OSDWithoutKMSReason][]int32{}
	for _, osd := range osds {
		reason := cephv1.OSDWithoutKMSLVMMode
		if osd.MetadataPath != "" || dedicatedDB[osd.ID] {
			reason = cephv1.OSDWithoutKMSMetadataDevice
		} else if vg := batchVG(osd); vg != "" && osdsPerVG[vg] > 1 {
			reason = cephv1.OSDWithoutKMSOSDsPerDevice
		}
		if osd.ID < 0 || osd.ID > math.MaxInt32 {
			continue
		}
		ids[reason] = append(ids[reason], int32(osd.ID))
	}
	var status []cephv1.OSDsWithoutKMS
	for _, reason := range []cephv1.OSDWithoutKMSReason{cephv1.OSDWithoutKMSMetadataDevice, cephv1.OSDWithoutKMSOSDsPerDevice, cephv1.OSDWithoutKMSLVMMode} {
		if len(ids[reason]) > 0 {
			slices.Sort(ids[reason])
			// the CRD allows 1000 IDs per reason
			status = append(status, cephv1.OSDsWithoutKMS{Reason: reason, OSDIDs: ids[reason][:min(len(ids[reason]), 1000)]})
		}
	}
	return status
}

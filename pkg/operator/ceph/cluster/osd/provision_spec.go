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

package osd

import (
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"

	"k8s.io/utils/set"

	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	kms "github.com/rook/rook/pkg/daemon/ceph/osd/kms"
	"github.com/rook/rook/pkg/operator/ceph/cluster/mon"
	"github.com/rook/rook/pkg/operator/ceph/cluster/osd/config"
	opcontroller "github.com/rook/rook/pkg/operator/ceph/controller"
	cephver "github.com/rook/rook/pkg/operator/ceph/version"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/rook/rook/pkg/util/log"
	batch "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func (c *Cluster) makeJob(osdProps osdProperties, provisionConfig *provisionConfig) (*batch.Job, error) {
	podSpec, err := c.provisionPodTemplateSpec(osdProps, v1.RestartPolicyOnFailure, provisionConfig)
	if err != nil {
		return nil, err
	}

	if osdProps.onPVC() {
		// This is not needed in raw mode and 14.2.8 brings it
		// but we still want to do this not to lose backward compatibility with lvm based OSDs...
		podSpec.Spec.InitContainers = append(podSpec.Spec.InitContainers, c.getPVCInitContainer(osdProps))
		if osdProps.onPVCWithMetadata() {
			podSpec.Spec.InitContainers = append(podSpec.Spec.InitContainers, c.getPVCMetadataInitContainer("/srv", osdProps))
		}
		if osdProps.onPVCWithWal() {
			podSpec.Spec.InitContainers = append(podSpec.Spec.InitContainers, c.getPVCWalInitContainer("/wal", osdProps))
		}
	} else {
		podSpec.Spec.NodeSelector = map[string]string{k8sutil.LabelHostname(): osdProps.crushHostname}
	}

	job := &batch.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      provisionJobName(osdProps.crushHostname),
			Namespace: c.clusterInfo.Namespace,
			Labels:    provisionJobLabels(c.clusterInfo.Namespace),
		},
		Spec: batch.JobSpec{
			Template: *podSpec,
		},
	}

	if osdProps.onPVC() {
		k8sutil.AddLabelToJob(OSDOverPVCLabelKey, osdProps.pvc.ClaimName, job)
		k8sutil.AddLabelToJob(CephDeviceSetLabelKey, osdProps.deviceSetName, job)
		k8sutil.AddLabelToPod(OSDOverPVCLabelKey, osdProps.pvc.ClaimName, &job.Spec.Template)
		k8sutil.AddLabelToPod(CephDeviceSetLabelKey, osdProps.deviceSetName, &job.Spec.Template)
	}

	k8sutil.AddRookVersionLabelToJob(job)
	opcontroller.AddCephVersionLabelToJob(c.clusterInfo.CephVersion, job)
	err = c.clusterInfo.OwnerInfo.SetControllerReference(job)
	if err != nil {
		return nil, err
	}

	// override the resources of all the init containers and main container with the expected osd prepare resources
	c.applyResourcesToAllContainers(&podSpec.Spec, cephv1.GetPrepareOSDResources(c.spec.Resources))
	return job, nil
}

// applyResourcesToAllContainers applies consistent resource requests for all containers and all init containers in the pod
func (c *Cluster) applyResourcesToAllContainers(spec *v1.PodSpec, resources v1.ResourceRequirements) {
	for i := range spec.InitContainers {
		spec.InitContainers[i].Resources = resources
	}
	for i := range spec.Containers {
		spec.Containers[i].Resources = resources
	}
}

func (c *Cluster) provisionPodTemplateSpec(osdProps osdProperties, restart v1.RestartPolicy, provisionConfig *provisionConfig) (*v1.PodTemplateSpec, error) {
	copyBinariesVolume, copyBinariesContainer := c.getCopyBinariesContainer()

	// ceph-volume is currently set up to use /etc/ceph/ceph.conf; this means no user config
	// overrides will apply to ceph-volume, but this is unnecessary anyway
	volumes := append(opcontroller.PodVolumes(provisionConfig.DataPathMap, c.spec.DataDirHostPath, c.spec.DataDirHostPath, true), copyBinariesVolume)
	volumes = c.updateCephConfigVolume(volumes, osdProps.crushHostname)

	// create a volume on /dev so the pod can access devices on the host
	devVolume := v1.Volume{Name: "devices", VolumeSource: v1.VolumeSource{HostPath: &v1.HostPathVolumeSource{Path: "/dev"}}}
	udevVolume := v1.Volume{Name: "udev", VolumeSource: v1.VolumeSource{HostPath: &v1.HostPathVolumeSource{Path: "/run/udev"}}}
	volumes = append(volumes, []v1.Volume{
		udevVolume,
		devVolume,
		mon.CephSecretVolume(),
	}...)

	if osdProps.onPVC() {
		// Create volume config for PVCs
		volumes = append(volumes, getPVCOSDVolumes(&osdProps, c.spec.DataDirHostPath, c.clusterInfo.Namespace, true)...)
		if osdProps.encrypted {
			// If a KMS is configured we populate
			if c.spec.Security.KeyManagementService.IsEnabled() {
				volumes = append(volumes, c.kmsVolumes()...)
			}
		}
	} else {
		// If not running on PVC we mount the rootfs of the host to validate the presence of the LVM package
		rootFSVolume := v1.Volume{Name: "rootfs", VolumeSource: v1.VolumeSource{HostPath: &v1.HostPathVolumeSource{Path: "/"}}}
		volumes = append(volumes, rootFSVolume)
	}

	if len(volumes) == 0 {
		return nil, errors.New("empty volumes")
	}

	provisionContainer, err := c.provisionOSDContainer(osdProps, copyBinariesContainer.VolumeMounts[0], provisionConfig)
	if err != nil {
		return nil, errors.Wrap(err, "failed to generate OSD provisioning container")
	}

	podSpec := v1.PodSpec{
		ServiceAccountName: serviceAccountName,
		InitContainers: []v1.Container{
			*copyBinariesContainer,
			opcontroller.RemoveCephVolumeLogsInitContainer(
				*provisionConfig.DataPathMap,
				c.spec.CephVersion.Image,
				opcontroller.GetContainerImagePullPolicy(c.spec.CephVersion.ImagePullPolicy),
				cephv1.GetPrepareOSDResources(c.spec.Resources),
			),
		},
		Containers: []v1.Container{
			provisionContainer,
		},
		RestartPolicy:     restart,
		Volumes:           volumes,
		HostNetwork:       c.spec.Network.IsHost(),
		PriorityClassName: cephv1.GetOSDPriorityClassName(c.spec.PriorityClassNames),
		SchedulerName:     osdProps.schedulerName,
		SecurityContext:   &v1.PodSecurityContext{},
	}
	if c.spec.Network.IsHost() {
		podSpec.DNSPolicy = v1.DNSClusterFirstWithHostNet
	}
	if osdProps.onPVC() {
		c.applyAllPlacementIfNeeded(&podSpec)
		// apply storageClassDeviceSets.preparePlacement
		osdProps.getPreparePlacement().ApplyToPodSpec(&podSpec)
	} else {
		c.applyAllPlacementIfNeeded(&podSpec)
		// apply spec.placement.prepareosd
		c.spec.Placement[cephv1.KeyOSDPrepare].ApplyToPodSpec(&podSpec)
	}

	k8sutil.RemoveDuplicateEnvVars(&podSpec)

	podMeta := metav1.ObjectMeta{
		Name: AppName,
		Labels: map[string]string{
			k8sutil.AppAttr:     prepareAppName,
			k8sutil.ClusterAttr: c.clusterInfo.Namespace,
			OSDOverPVCLabelKey:  osdProps.pvc.ClaimName,
			deviceClass:         osdProps.storeConfig.DeviceClass,
		},
		Annotations: map[string]string{},
	}

	cephv1.GetOSDPrepareAnnotations(c.spec.Annotations).ApplyToObjectMeta(&podMeta)
	cephv1.GetOSDPrepareLabels(c.spec.Labels).ApplyToObjectMeta(&podMeta)

	// ceph-volume --dmcrypt uses cryptsetup that synchronizes with udev on
	// host through semaphore
	podSpec.HostIPC = osdProps.encrypted || osdProps.hostDevicesEncrypted()

	return &v1.PodTemplateSpec{
		ObjectMeta: podMeta,
		Spec:       podSpec,
	}, nil
}

func (c *Cluster) provisionOSDContainer(osdProps osdProperties, copyBinariesMount v1.VolumeMount, provisionConfig *provisionConfig) (v1.Container, error) {
	envVars := c.getConfigEnvVars(osdProps, k8sutil.DataDir, true)

	// enable debug logging in the prepare job
	envVars = append(envVars, setDebugLogLevelEnvVar(true))

	if c.spec.CleanupPolicy.WipeDevicesFromOtherClusters {
		envVars = append(envVars, wipeDevicesFromOtherClustersEnvVar())
	}

	// only 1 of device list, device filter, device path filter and use all devices can be specified.  We prioritize in that order.
	if len(osdProps.devices) > 0 {
		configuredDevices := []config.ConfiguredDevice{}
		for _, device := range osdProps.devices {
			id := device.Name
			if device.FullPath != "" {
				id = device.FullPath
			}
			cd := config.ConfiguredDevice{
				ID:          id,
				StoreConfig: config.ToStoreConfig(device.Config),
			}
			configuredDevices = append(configuredDevices, cd)
		}
		marshalledDevices, err := json.Marshal(configuredDevices)
		if err != nil {
			return v1.Container{}, errors.Wrapf(err, "failed to JSON marshal configured devices for node %q", osdProps.crushHostname)
		}
		envVars = append(envVars, dataDevicesEnvVar(string(marshalledDevices)))
	} else if osdProps.selection.DeviceFilter != "" {
		envVars = append(envVars, deviceFilterEnvVar(osdProps.selection.DeviceFilter))
	} else if osdProps.selection.DevicePathFilter != "" {
		envVars = append(envVars, devicePathFilterEnvVar(osdProps.selection.DevicePathFilter))
	} else if osdProps.selection.GetUseAllDevices() {
		envVars = append(envVars, deviceFilterEnvVar("all"))
	}
	envVars = append(envVars, v1.EnvVar{Name: "ROOK_CEPH_VERSION", Value: c.clusterInfo.CephVersion.CephVersionFormatted()})
	envVars = append(envVars, crushDeviceClassEnvVar(osdProps.storeConfig.DeviceClass))
	envVars = append(envVars, crushInitialWeightEnvVar(osdProps.storeConfig.InitialWeight))

	if osdProps.metadataDevice != "" {
		envVars = append(envVars, metadataDeviceEnvVar(osdProps.metadataDevice))
	}

	volumeMounts := append(opcontroller.CephVolumeMounts(provisionConfig.DataPathMap, true), []v1.VolumeMount{
		{Name: "devices", MountPath: "/dev"},
		{Name: "udev", MountPath: "/run/udev"},
		copyBinariesMount,
		mon.CephSecretVolumeMount(),
	}...)

	if opcontroller.LoopDevicesAllowed() {
		envVars = append(envVars, v1.EnvVar{Name: "CEPH_VOLUME_ALLOW_LOOP_DEVICES", Value: "true"})
	}

	// If the OSD runs on PVC
	if osdProps.onPVC() {
		volumeMounts = append(volumeMounts, getPvcOSDBridgeMount(osdProps.pvc.ClaimName))
		// The device list is read by the Rook CLI via environment variables so let's add them
		configuredDevices := []config.ConfiguredDevice{
			{
				ID:          fmt.Sprintf("/mnt/%s", osdProps.pvc.ClaimName),
				StoreConfig: config.NewStoreConfig(),
			},
		}
		if osdProps.onPVCWithMetadata() {
			volumeMounts = append(volumeMounts, getPvcMetadataOSDBridgeMount(osdProps.metadataPVC.ClaimName))
			configuredDevices = append(configuredDevices,
				config.ConfiguredDevice{
					ID:          fmt.Sprintf("/srv/%s", osdProps.metadataPVC.ClaimName),
					StoreConfig: config.NewStoreConfig(),
				})
		}
		if osdProps.onPVCWithWal() {
			volumeMounts = append(volumeMounts, getPvcWalOSDBridgeMount(osdProps.walPVC.ClaimName))
			configuredDevices = append(configuredDevices,
				config.ConfiguredDevice{
					ID:          fmt.Sprintf("/wal/%s", osdProps.walPVC.ClaimName),
					StoreConfig: config.NewStoreConfig(),
				})
		}
		marshalledDevices, err := json.Marshal(configuredDevices)
		if err != nil {
			return v1.Container{}, errors.Wrapf(err, "failed to JSON marshal configured devices for PVC %q", osdProps.crushHostname)
		}
		envVars = append(envVars, dataDevicesEnvVar(string(marshalledDevices)))
		envVars = append(envVars, pvcBackedOSDEnvVar("true"))
		envVars = append(envVars, encryptedDeviceEnvVar(osdProps.encrypted))
		envVars = append(envVars, pvcNameEnvVar(osdProps.pvc.ClaimName))

		if osdProps.encrypted {
			// If a KMS is configured we populate volume mounts and env variables
			if c.spec.Security.KeyManagementService.IsEnabled() {
				volumeMounts = append(volumeMounts, c.kmsVolumeMounts()...)
				envVars = append(envVars, kms.ConfigToEnvVar(c.spec)...)
			}
		}
	} else {
		// If not running on PVC we mount the rootfs of the host to validate the presence of the LVM package
		volumeMounts = append(volumeMounts, v1.VolumeMount{Name: "rootfs", MountPath: "/rootfs", ReadOnly: true})
		// the operator copies the keys of encrypted host-based OSDs into the KMS, the prepare pod only
		// needs to know to use raw mode for them
		if hostKMS := c.hostOSDKMSEnv(osdProps); hostKMS != "" {
			envVars = append(envVars, v1.EnvVar{Name: HostOSDKMSEnvVarName, Value: hostKMS})
			// shortcut: the fsids of all nodes, not only this one; filter by node if the list grows too large
			envVars = append(envVars, v1.EnvVar{Name: HostOSDsWithDeploymentEnvVarName, Value: strings.Join(c.hostKMSOSDsWithDeployment, ",")})
		}
	}

	// Add OSD ID as environment variables.
	// When this env is set, prepare pod job will destroy this OSD.
	if c.migrateOSD != nil {
		// Compare pvc claim name in case of OSDs on PVC
		if osdProps.onPVC() {
			if strings.Contains(c.migrateOSD.PVCName, osdProps.pvc.ClaimName) {
				envVars = append(envVars, migrateOSDIDEnvVar(fmt.Sprint(c.migrateOSD.ID)))
			}
		} else {
			// Compare the node name in case of OSDs on disk
			if c.migrateOSD.NodeName == osdProps.crushHostname {
				envVars = append(envVars, migrateOSDIDEnvVar(fmt.Sprint(c.migrateOSD.ID)))
			}
		}
	}

	// run privileged always since we always mount /dev
	privileged := true
	runAsUser := int64(0)
	runAsNonRoot := false
	readOnlyRootFilesystem := false

	osdProvisionContainer := v1.Container{
		Command:         []string{path.Join(rookBinariesMountPath, "rook")},
		Args:            []string{"ceph", "osd", "provision"},
		Name:            "provision",
		Image:           c.spec.CephVersion.Image,
		ImagePullPolicy: opcontroller.GetContainerImagePullPolicy(c.spec.CephVersion.ImagePullPolicy),
		VolumeMounts:    volumeMounts,
		Env:             envVars,
		EnvFrom:         getEnvFromSources(),
		SecurityContext: &v1.SecurityContext{
			Privileged:             &privileged,
			RunAsUser:              &runAsUser,
			RunAsNonRoot:           &runAsNonRoot,
			ReadOnlyRootFilesystem: &readOnlyRootFilesystem,
			Capabilities: &v1.Capabilities{
				Add: []v1.Capability{},
				Drop: []v1.Capability{
					"NET_RAW",
				},
			},
		},
		Resources: cephv1.GetPrepareOSDResources(c.spec.Resources),
	}

	return osdProvisionContainer, nil
}

// deleteAllOrphanedPrepareJobs deletes all osd prepare jobs which are bound to kubernetes nodes which no longer exist.
func (c *Cluster) deleteAllOrphanedPrepareJobs() {
	listOpts := metav1.ListOptions{
		LabelSelector: fmt.Sprintf("%s=%s",
			k8sutil.AppAttr, prepareAppName,
		),
	}
	jobs, err := c.context.Clientset.BatchV1().Jobs(c.clusterInfo.Namespace).List(c.clusterInfo.Context, listOpts)
	if err != nil {
		log.NamespacedWarning(c.clusterInfo.Namespace, logger, "failed to clean up any orphaned OSD prepare jobs. failed to list OSD prepare jobs. %v", err)
		return
	}

	nodes, err := c.context.Clientset.CoreV1().Nodes().List(c.clusterInfo.Context, metav1.ListOptions{})
	if err != nil {
		log.NamespacedWarning(c.clusterInfo.Namespace, logger, "failed to clean up any orphaned OSD prepare jobs. failed to list nodes. %v", err)
		return
	}

	hostNames := set.New[string]()
	for _, node := range nodes.Items {
		hostName, hasHostName := node.Labels[k8sutil.LabelHostname()]
		if hasHostName {
			hostNames.Insert(hostName)
		}
	}

	for _, job := range jobs.Items {
		nodeSelector := job.Spec.Template.Spec.NodeSelector
		if jobHostName, ok := nodeSelector[k8sutil.LabelHostname()]; ok {
			if !hostNames.Has(jobHostName) {
				log.NamespacedInfo(c.clusterInfo.Namespace, logger, "cleaning up orphaned OSD prepare job %q.", job.Name)
				if err := c.context.Clientset.BatchV1().Jobs(c.clusterInfo.Namespace).Delete(c.clusterInfo.Context, job.Name, metav1.DeleteOptions{}); err != nil {
					log.NamespacedWarning(c.clusterInfo.Namespace, logger, "failed to clean up OSD prepare job %q. %v", job.Name, err)
				}
			}
		}
	}
}

func provisionJobName(nodeOrPVCName string) string {
	return k8sutil.TruncateNodeName(prepareAppNameFmt, nodeOrPVCName)
}

func provisionJobLabels(namespace string) map[string]string {
	return map[string]string{
		k8sutil.AppAttr:     prepareAppName,
		k8sutil.ClusterAttr: namespace,
	}
}

// hostDevicesEncrypted reports whether the node or any of its devices requests encryption
func (osdProps osdProperties) hostDevicesEncrypted() bool {
	return osdProps.storeConfig.EncryptedDevice || slices.ContainsFunc(osdProps.devices, func(d cephv1.Device) bool {
		return d.Config[config.EncryptedDeviceKey] == "true"
	})
}

// hostOSDKMSEnv returns the value of HostOSDKMSEnvVarName for the prepare job: "true" when encrypted
// host-based OSDs keep their keys in the KMS, HostOSDKMSInvalid while security.kms is not valid, or
// "" when they use lvm mode with their keys in the mons. Ceph before v20 does not write the OSD fsid
// to the LUKS2 header, which is how a closed OSD is found.
func (c *Cluster) hostOSDKMSEnv(osdProps osdProperties) string {
	if osdProps.onPVC() || !c.spec.Security.KeyManagementService.IsEnabled() ||
		!c.clusterInfo.CephVersion.IsAtLeast(cephver.CephVersion{Major: 20}) {
		return ""
	}
	if !osdProps.hostDevicesEncrypted() {
		return ""
	}
	if c.hostKMSErr != nil {
		return HostOSDKMSInvalid
	}
	return "true"
}

// kmsVolumes returns the volumes for the TLS files of Vault and KMIP. A Vault volume without TLS
// files would have no sources, which the API server may reject.
func (c *Cluster) kmsVolumes() []v1.Volume {
	kmsSpec := c.spec.Security.KeyManagementService
	volumes := []v1.Volume{}
	if kmsSpec.IsVaultKMS() && kmsSpec.IsTLSEnabled() {
		volume, _ := kms.VaultVolumeAndMount(kmsSpec.ConnectionDetails, "")
		volumes = append(volumes, volume)
	}
	if kmsSpec.IsKMIPKMS() {
		volume, _ := kms.KMIPVolumeAndMount(kmsSpec.TokenSecretName)
		volumes = append(volumes, volume)
	}
	return volumes
}

// kmsVolumeMounts returns the mounts for the volumes of kmsVolumes()
func (c *Cluster) kmsVolumeMounts() []v1.VolumeMount {
	kmsSpec := c.spec.Security.KeyManagementService
	mounts := []v1.VolumeMount{}
	if kmsSpec.IsVaultKMS() && kmsSpec.IsTLSEnabled() {
		_, mount := kms.VaultVolumeAndMount(kmsSpec.ConnectionDetails, "")
		mounts = append(mounts, mount)
	}
	if kmsSpec.IsKMIPKMS() {
		_, mount := kms.KMIPVolumeAndMount(kmsSpec.TokenSecretName)
		mounts = append(mounts, mount)
	}
	return mounts
}

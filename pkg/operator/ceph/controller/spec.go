/*
Copyright 2018 The Rook Authors. All rights reserved.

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

// Package controller provides Kubernetes controller/pod/container spec items used for many Ceph daemons
package controller

import (
	"context"
	_ "embed"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"path"
	"reflect"
	"strconv"
	"strings"

	"github.com/coreos/pkg/capnslog"
	"github.com/google/go-cmp/cmp"
	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	"github.com/rook/rook/pkg/daemon/ceph/client"
	cephutil "github.com/rook/rook/pkg/daemon/ceph/util"
	opconfig "github.com/rook/rook/pkg/operator/ceph/config"
	"github.com/rook/rook/pkg/operator/ceph/config/keyring"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/rook/rook/pkg/util/display"
	v1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
)

const (
	// ConfigInitContainerName is the name which is given to the config initialization container
	// in all Ceph pods.
	ConfigInitContainerName = "config-init"
	logVolumeName           = "rook-ceph-log"
	volumeMountSubPath      = "data"
	crashVolumeName         = "rook-ceph-crash"
	// DaemonSocketDir is the directory where Ceph daemons create their admin sockets.
	DaemonSocketDir                         = "/run/ceph"
	daemonSocketsSubPath                    = "/exporter"
	logCollector                            = "log-collector"
	DaemonIDLabel                           = "ceph_daemon_id"
	daemonTypeLabel                         = "ceph_daemon_type"
	ExternalMgrAppName                      = "rook-ceph-mgr-external"
	ServiceExternalMetricName               = "http-external-metrics"
	CephUserID                              = int64(167)
	livenessProbeTimeoutSeconds       int32 = 5
	livenessProbeInitialDelaySeconds  int32 = 10
	startupProbeFailuresDaemonDefault int32 = 6 // multiply by 10 = effective startup timeout
	// The OSD requires a long timeout in case the OSD is taking extra time to
	// scrub data during startup. We don't want the probe to disrupt the OSD update
	// and restart the OSD prematurely. So we set a really long timeout to avoid
	// disabling the startup and liveness probes completely.
	// The default is two hours after multiplying by the 10s retry interval.
	startupProbeFailuresDaemonOSD int32 = 12 * 60
)

type daemonConfig struct {
	daemonType string
	daemonID   string
}

var logger = capnslog.NewPackageLogger("github.com/rook/rook", "ceph-spec")

var (
	osdLivenessProbeScript = `outp="$(ceph --admin-daemon %s %s 2>&1)"
rc=$?
if [ $rc -ne 0 ] && [ ! -f /tmp/osd-sleep ]; then
	echo "ceph daemon health check failed with the following output:"
	echo "$outp" | sed -e 's/^/> /g'
	exit $rc
fi`

	livenessProbeScript = `outp="$(ceph --admin-daemon %s %s 2>&1)"
rc=$?
if [ $rc -ne 0 ]; then
	echo "ceph daemon health check failed with the following output:"
	echo "$outp" | sed -e 's/^/> /g'
	exit $rc
fi`

	cronLogRotate = cronLogRotateVars + cronLogRotateBody

	cronLogRotateVars = `
CEPH_CLIENT_ID=%s
PERIODICITY=%s
LOG_ROTATE_CEPH_FILE=/etc/logrotate.d/ceph
LOG_MAX_SIZE=%s
ROTATE=%s
ADDITIONAL_LOG_FILES=%s
`

	// cronLogRotateAsCephUser lets the log collector run as the 'ceph' user, which can write
	// neither the logrotate config nor the logrotate state in the image. It rotates a copy of the
	// config with a state file in /tmp, and as the 'ceph' user that owns the log directory.
	cronLogRotateAsCephUser = cronLogRotateVars + `
cp /etc/logrotate.d/ceph /tmp/logrotate-ceph
LOG_ROTATE_CEPH_FILE=/tmp/logrotate-ceph
sed --in-place "s/^\( *su \).*/\1ceph ceph/" "$LOG_ROTATE_CEPH_FILE"
logrotate() { command logrotate --state /tmp/logrotate.status "$@"; }
` + cronLogRotateBody

	cronLogRotateBody = `
# edit the logrotate file to only rotate a specific daemon log
# otherwise we will logrotate log files without reloading certain daemons
# this might happen when multiple daemons run on the same machine
sed -i "s|*.log|$CEPH_CLIENT_ID.log $ADDITIONAL_LOG_FILES|" "$LOG_ROTATE_CEPH_FILE"

# replace default daily with given user input
sed --in-place "s/daily/$PERIODICITY/g" "$LOG_ROTATE_CEPH_FILE"

# replace rotate count, default 7 for all ceph daemons other than rbd-mirror
sed --in-place "s/rotate 7/rotate $ROTATE/g" "$LOG_ROTATE_CEPH_FILE"

if [ "$LOG_MAX_SIZE" != "0" ]; then
	# adding maxsize $LOG_MAX_SIZE at the 4th line of the logrotate config file with 4 spaces to maintain indentation
	sed --in-place "4i \ \ \ \ maxsize $LOG_MAX_SIZE" "$LOG_ROTATE_CEPH_FILE"
fi

while true; do
	# we don't force the logrorate but we let the logrotate binary handle the rotation based on user's input for periodicity and size
	logrotate --verbose "$LOG_ROTATE_CEPH_FILE"
	sleep 15m
done
`
)

// ConfigOverrideConfigMapVolumeAndMount returns the volume and matching mount for the optional
// override ConfigMap as "/etc/ceph/ceph.conf".
func ConfigOverrideConfigMapVolumeAndMount() (v1.Volume, v1.VolumeMount) {
	secretAndConfigMapVolumeProjections := []v1.VolumeProjection{}
	name := k8sutil.ConfigOverrideName // configmap name and name of volume
	dir := opconfig.EtcCephDir
	file := "ceph.conf"
	// TL;DR: mount the configmap's "config" to a file called "ceph.conf" with 0444 permissions
	// security: allow it to be read by everyone since now ceph processes run as 'ceph' and not 'root' user
	// Further investigation needs to be done to copy the ceph.conf and change its ownership
	// since configuring an owner of a ConfigMap secret is currently impossible
	// This also works around the following issue: https://tracker.ceph.com/issues/38606
	//
	// This design choice avoids the crash/restart situation in Rook
	// If we don't set 0444 to the ceph.conf configuration file during its respawn (with exec) the ceph-mgr
	// won't be able to read the ceph.conf and the container will die, the "restart" count will increase in k8s
	// This will mislead users into thinking something went wrong, but it's a false positive
	mode := int32(0o444)
	projectionConfigMap := &v1.ConfigMapProjection{
		Items:    []v1.KeyToPath{{Key: k8sutil.ConfigOverrideVal, Path: file, Mode: &mode}},
		Optional: ptr.To(true),
	}
	projectionConfigMap.Name = name
	configMapProjection := v1.VolumeProjection{
		ConfigMap: projectionConfigMap,
	}
	secretAndConfigMapVolumeProjections = append(secretAndConfigMapVolumeProjections, configMapProjection)

	v := v1.Volume{
		Name: name,
		VolumeSource: v1.VolumeSource{
			Projected: &v1.ProjectedVolumeSource{
				Sources: secretAndConfigMapVolumeProjections,
			},
		},
	}

	// configmap's "config" to "/etc/ceph/ceph.conf"
	m := v1.VolumeMount{
		Name:      name,
		ReadOnly:  true, // should be no reason to write to the config in pods, so enforce this
		MountPath: dir,
	}

	return v, m
}

// ConfGeneratedInPodVolumeAndMount generates an empty dir of /etc/ceph
func ConfGeneratedInPodVolumeAndMount() (v1.Volume, v1.VolumeMount) {
	name := "ceph-conf-emptydir"
	dir := opconfig.EtcCephDir
	v := v1.Volume{Name: name, VolumeSource: v1.VolumeSource{
		EmptyDir: &v1.EmptyDirVolumeSource{},
	}}
	// configmap's "config" to "/etc/ceph/ceph.conf"
	m := v1.VolumeMount{
		Name:      name,
		MountPath: dir,
	}
	return v, m
}

// PodVolumes fills in the volumes parameter with the common list of Kubernetes volumes for use in Ceph pods.
// This function is only used for OSDs.
func PodVolumes(dataPaths *opconfig.DataPathMap, dataDirHostPath string, exporterHostPath string, confGeneratedInPod bool) []v1.Volume {
	dataDirSource := v1.VolumeSource{EmptyDir: &v1.EmptyDirVolumeSource{}}
	if dataDirHostPath != "" {
		dataDirSource = v1.VolumeSource{HostPath: &v1.HostPathVolumeSource{Path: dataDirHostPath}}
	}
	hostPathType := v1.HostPathDirectoryOrCreate
	sockDirSource := v1.VolumeSource{HostPath: &v1.HostPathVolumeSource{Path: path.Join(exporterHostPath, daemonSocketsSubPath), Type: &hostPathType}}
	configVolume, _ := ConfigOverrideConfigMapVolumeAndMount()
	if confGeneratedInPod {
		configVolume, _ = ConfGeneratedInPodVolumeAndMount()
	}

	v := []v1.Volume{
		{Name: k8sutil.DataDirVolume, VolumeSource: dataDirSource},
		configVolume,
	}
	v = append(v, v1.Volume{Name: "ceph-daemons-sock-dir", VolumeSource: sockDirSource})
	v = append(v, StoredLogAndCrashVolume(dataPaths.HostLogDir(), dataPaths.HostCrashDir())...)

	return v
}

// CephVolumeMounts returns the common list of Kubernetes volume mounts for Ceph containers.
// This function is only used for OSDs.
func CephVolumeMounts(dataPaths *opconfig.DataPathMap, confGeneratedInPod bool) []v1.VolumeMount {
	_, configMount := ConfigOverrideConfigMapVolumeAndMount()
	if confGeneratedInPod {
		_, configMount = ConfGeneratedInPodVolumeAndMount()
	}

	v := []v1.VolumeMount{
		{Name: k8sutil.DataDirVolume, MountPath: k8sutil.DataDir},
		configMount,
		// Rook doesn't run in ceph containers, so it doesn't need the config override mounted
	}
	v = append(v, v1.VolumeMount{Name: "ceph-daemons-sock-dir", MountPath: DaemonSocketDir})
	v = append(v, StoredLogAndCrashVolumeMount(dataPaths.ContainerLogDir(), dataPaths.ContainerCrashDir())...)

	return v
}

// RookVolumeMounts returns the common list of Kubernetes volume mounts for Rook containers.
// This function is only used by OSDs.
func RookVolumeMounts(dataPaths *opconfig.DataPathMap, confGeneratedInPod bool) []v1.VolumeMount {
	return CephVolumeMounts(dataPaths, confGeneratedInPod)
}

// DaemonVolumesBase returns the common / static set of volumes.
func DaemonVolumesBase(dataPaths *opconfig.DataPathMap, keyringResourceName string, dataDirHostPath string) []v1.Volume {
	configOverrideVolume, _ := ConfigOverrideConfigMapVolumeAndMount()
	vols := []v1.Volume{
		configOverrideVolume,
	}
	if keyringResourceName != "" {
		vols = append(vols, keyring.Volume().Resource(keyringResourceName))
	}
	// data is persisted to host
	if dataDirHostPath != "" {
		hostPathType := v1.HostPathDirectoryOrCreate
		src := v1.VolumeSource{HostPath: &v1.HostPathVolumeSource{Path: path.Join(dataDirHostPath, daemonSocketsSubPath), Type: &hostPathType}}
		vols = append(vols, v1.Volume{Name: "ceph-daemons-sock-dir", VolumeSource: src})
	}
	if dataPaths.HostLogAndCrashDir != "" {
		// logs are not persisted to host
		vols = append(vols, StoredLogAndCrashVolume(dataPaths.HostLogDir(), dataPaths.HostCrashDir())...)
	}
	return vols
}

// DaemonVolumesDataPVC returns a PVC volume source for daemon container data.
func DaemonVolumesDataPVC(pvcName string) v1.Volume {
	return v1.Volume{
		Name: "ceph-daemon-data",
		VolumeSource: v1.VolumeSource{
			PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
				ClaimName: pvcName,
			},
		},
	}
}

// DaemonVolumesDataHostPath returns HostPath volume source for daemon container
// data.
func DaemonVolumesDataHostPath(dataPaths *opconfig.DataPathMap) []v1.Volume {
	vols := []v1.Volume{}
	if dataPaths.ContainerDataDir == "" {
		// no data is stored in container, and therefore no data can be persisted to host
		return vols
	}
	// when data is not persisted to host, the data may still be shared between init/run containers
	src := v1.VolumeSource{EmptyDir: &v1.EmptyDirVolumeSource{}}
	if dataPaths.HostDataDir != "" {
		// data is persisted to host
		src = v1.VolumeSource{HostPath: &v1.HostPathVolumeSource{Path: dataPaths.HostDataDir}}
	}
	return append(vols, v1.Volume{Name: "ceph-daemon-data", VolumeSource: src})
}

// DaemonVolumesContainsPVC returns true if a volume exists with a volume source
// configured with a persistent volume claim.
func DaemonVolumesContainsPVC(volumes []v1.Volume) bool {
	for _, volume := range volumes {
		if volume.VolumeSource.PersistentVolumeClaim != nil {
			return true
		}
	}
	return false
}

// DaemonVolumes returns the pod volumes used by all Ceph daemons. If keyring resource name is
// empty, there will be no keyring volume created from a secret.
func DaemonVolumes(dataPaths *opconfig.DataPathMap, keyringResourceName string, dataDirHostPath string) []v1.Volume {
	vols := DaemonVolumesBase(dataPaths, keyringResourceName, dataDirHostPath)
	vols = append(vols, DaemonVolumesDataHostPath(dataPaths)...)
	return vols
}

// DaemonVolumeMounts returns volume mounts which correspond to the DaemonVolumes. These
// volume mounts are shared by most all Ceph daemon containers, both init and standard. If keyring
// resource name is empty, there will be no keyring mounted in the container.
func DaemonVolumeMounts(dataPaths *opconfig.DataPathMap, keyringResourceName string, dataDirHostPath string) []v1.VolumeMount {
	_, configOverrideMount := ConfigOverrideConfigMapVolumeAndMount()
	mounts := []v1.VolumeMount{
		configOverrideMount,
	}
	if dataDirHostPath != "" {
		mounts = append(mounts, v1.VolumeMount{Name: "ceph-daemons-sock-dir", MountPath: DaemonSocketDir})
	}
	if keyringResourceName != "" {
		mounts = append(mounts, keyring.VolumeMount().Resource(keyringResourceName))
	}
	if dataPaths.HostLogAndCrashDir != "" {
		// logs are not persisted to host, so no mount is needed
		mounts = append(mounts, StoredLogAndCrashVolumeMount(dataPaths.ContainerLogDir(), dataPaths.ContainerCrashDir())...)
	}
	if dataPaths.ContainerDataDir == "" {
		// no data is stored in container, so there are no more mounts
		return mounts
	}
	return append(
		mounts,
		v1.VolumeMount{Name: "ceph-daemon-data", MountPath: dataPaths.ContainerDataDir},
	)
}

// see AddVolumeMountSubPath
func addVolumeMountSubPathContainer(c *v1.Container, volumeMountName string) {
	for i := range c.VolumeMounts {
		v := &c.VolumeMounts[i]
		if v.Name == volumeMountName {
			v.SubPath = volumeMountSubPath
		}
	}
}

// AddVolumeMountSubPath updates each init and regular container of the podspec
// such that each volume mount attached to a container is mounted under a
// subpath in the source volume. This is important because some daemons may not
// start if the volume mount directory is non-empty. When the volume is the root
// of an ext4 file system, one may find a "lost+found" directory.
func AddVolumeMountSubPath(podSpec *v1.PodSpec, volumeMountName string) {
	for i := range podSpec.InitContainers {
		c := &podSpec.InitContainers[i]
		addVolumeMountSubPathContainer(c, volumeMountName)
	}
	for i := range podSpec.Containers {
		c := &podSpec.Containers[i]
		addVolumeMountSubPathContainer(c, volumeMountName)
	}
}

// DaemonFlags returns the command line flags used by all Ceph daemons.
func DaemonFlags(cluster *client.ClusterInfo, spec *cephv1.ClusterSpec, daemonID string) []string {
	flags := append(
		opconfig.DefaultFlags(cluster.FSID, keyring.VolumeMount().KeyringFilePath()),
		opconfig.NewFlag("id", daemonID),
		// Ceph daemons in Rook will run as 'ceph' instead of 'root'
		// If we run on a version of Ceph that does not support these flags it will simply ignore them
		// run ceph daemon process under the 'ceph' user
		opconfig.NewFlag("setuser", "ceph"),
		// run ceph daemon process under the 'ceph' group
		opconfig.NewFlag("setgroup", "ceph"),
	)
	flags = append(flags, NetworkBindingFlags(cluster, spec)...)

	return flags
}

// AdminFlags returns the command line flags used for Ceph commands requiring admin authentication.
func AdminFlags(cluster *client.ClusterInfo) []string {
	return append(
		opconfig.DefaultFlags(cluster.FSID, keyring.VolumeMount().AdminKeyringFilePath()),
		opconfig.NewFlag("setuser", "ceph"),
		opconfig.NewFlag("setgroup", "ceph"),
	)
}

func NetworkBindingFlags(cluster *client.ClusterInfo, spec *cephv1.ClusterSpec) []string {
	var args []string

	// Ceph supports dual-stack, so setting IPv6 family without disabling IPv4 binding actually enables dual-stack
	// This is likely not user's intent, so let's make sure to disable IPv4 when IPv6 is selected
	if !spec.Network.DualStack {
		switch spec.Network.IPFamily {
		case cephv1.IPv4:
			args = append(args, opconfig.NewFlag("ms-bind-ipv4", "true"))
			args = append(args, opconfig.NewFlag("ms-bind-ipv6", "false"))

		case cephv1.IPv6:
			args = append(args, opconfig.NewFlag("ms-bind-ipv4", "false"))
			args = append(args, opconfig.NewFlag("ms-bind-ipv6", "true"))
		}
	} else {
		args = append(args, opconfig.NewFlag("ms-bind-ipv4", "true"))
		args = append(args, opconfig.NewFlag("ms-bind-ipv6", "true"))
	}

	return args
}

// Msgr1BindingFlags returns the flag that stops a daemon from binding the msgr1 port when msgr2 is
// required and every mon advertises only the msgr2 endpoint. Mons created before msgr2 was required
// keep advertising their msgr1 endpoint until they are failed over, so clients may still use msgr1
// until then and daemons must keep accepting it.
func Msgr1BindingFlags(cluster *client.ClusterInfo, spec *cephv1.ClusterSpec) []string {
	if !spec.RequireMsgr2() || !allMonsAdvertiseOnlyMsgr2(cluster, spec) {
		return []string{}
	}
	return []string{opconfig.NewFlag("ms-bind-msgr1", "false")}
}

func allMonsAdvertiseOnlyMsgr2(cluster *client.ClusterInfo, spec *cephv1.ClusterSpec) bool {
	// Mons that Rook does not deploy (external cluster, or spec.mon.externalMonIDs) are recorded with
	// the msgr2 port whenever msgr2 is required, even if they still advertise msgr1, so their
	// endpoints can't show whether msgr1 is still in use.
	if spec.External.Enable || len(cluster.ExternalMons) > 0 || len(cluster.InternalMonitors) == 0 {
		return false
	}
	for _, mon := range cluster.InternalMonitors {
		// a mon on the msgr2 port binds and advertises only v2, see client.PopulateMonHostMembers()
		if cephutil.GetPortFromEndpoint(mon.Endpoint) != client.Msgr2port {
			return false
		}
	}
	return true
}

// ContainerEnvVarReference returns a reference to a Kubernetes container env var of the given name
// which can be used in command or argument fields.
func ContainerEnvVarReference(envVarName string) string {
	return fmt.Sprintf("$(%s)", envVarName)
}

// DaemonEnvVars returns the container environment variables used by all Ceph daemons.
func DaemonEnvVars(cephClusterSpec *cephv1.ClusterSpec) []v1.EnvVar {
	networkEnv := ApplyNetworkEnv(cephClusterSpec)
	cephDaemonsEnvVars := append(k8sutil.ClusterDaemonEnvVars(cephClusterSpec.CephVersion.Image), networkEnv...)

	return append(
		cephDaemonsEnvVars,
		opconfig.StoredMonHostEnvVars()...,
	)
}

func ApplyNetworkEnv(cephClusterSpec *cephv1.ClusterSpec) []v1.EnvVar {
	if cephClusterSpec.Network.Connections != nil {
		msgr2Required := false
		encryptionEnabled := false
		compressionEnabled := false
		if cephClusterSpec.Network.Connections.RequireMsgr2 {
			msgr2Required = true
		}
		if cephClusterSpec.Network.Connections.Encryption != nil && cephClusterSpec.Network.Connections.Encryption.Enabled {
			encryptionEnabled = true
		}
		if cephClusterSpec.Network.Connections.Compression != nil && cephClusterSpec.Network.Connections.Compression.Enabled {
			compressionEnabled = true
		}
		envVarValue := fmt.Sprintf("msgr2_%t_encryption_%t_compression_%t", msgr2Required, encryptionEnabled, compressionEnabled)

		rookMsgr2Env := []v1.EnvVar{{
			Name:  "ROOK_MSGR2",
			Value: envVarValue,
		}}
		return rookMsgr2Env
	}
	return []v1.EnvVar{}
}

// AppLabels returns labels common for all Rook-Ceph applications which may be useful for admins.
// App name is the name of the application: e.g., 'rook-ceph-mon', 'rook-ceph-mgr', etc.
func AppLabels(appName, namespace string) map[string]string {
	return map[string]string{
		k8sutil.AppAttr:     appName,
		k8sutil.ClusterAttr: namespace,
	}
}

// CephDaemonAppLabels returns pod labels common to all Rook-Ceph pods which may be useful for admins.
// App name is the name of the application: e.g., 'rook-ceph-mon', 'rook-ceph-mgr', etc
// Daemon type is the Ceph daemon type: "mon", "mgr", "osd", "mds", "rgw"
// Daemon ID is the ID portion of the Ceph daemon name: "a" for "mon.a"; "c" for "mds.c"
// ParentName is the resource metadata.name: "rook-ceph", "my-cluster", etc
// ResourceKind is the CR type: "CephCluster", "CephFilesystem", etc
func CephDaemonAppLabels(appName, namespace, daemonType, daemonID, parentName, resourceKind string, includeNewLabels bool) map[string]string {
	labels := AppLabels(appName, namespace)

	// New labels cannot be applied to match selectors during upgrade
	if includeNewLabels {
		labels[daemonTypeLabel] = daemonType
		k8sutil.AddRecommendedLabels(labels, "ceph-"+daemonType, parentName, resourceKind, daemonID)
	}
	labels[DaemonIDLabel] = daemonID
	// Also report the daemon id keyed by its daemon type: "mon: a", "mds: c", etc.
	labels[daemonType] = daemonID
	return labels
}

// CheckPodMemory verifies pod's memory limit is valid
func CheckPodMemory(name string, resources v1.ResourceRequirements, cephPodMinimumMemory uint64) error {
	// Ceph related PR: https://github.com/ceph/ceph/pull/26856
	podMemoryLimit := resources.Limits.Memory()
	podMemoryRequest := resources.Requests.Memory()

	// If nothing was provided let's just return
	// This means no restrictions on pod's resources
	if podMemoryLimit.IsZero() && podMemoryRequest.IsZero() {
		return nil
	}

	if !podMemoryLimit.IsZero() {
		// This means LIMIT and REQUEST are either identical or different but still we use LIMIT as a reference
		// nolint:gosec // G115 int64 to uint64 conversion is reasonabe here
		upodMemoryLimit := uint64(podMemoryLimit.Value())
		if upodMemoryLimit < display.MbTob(cephPodMinimumMemory) {
			// allow the configuration if less than the min, but print a warning
			logger.Warningf("running the %q daemon(s) with %dMB of ram, but at least %dMB is recommended", name, display.BToMb(upodMemoryLimit), cephPodMinimumMemory)
		}

		// This means LIMIT < REQUEST
		// Kubernetes will refuse to schedule that pod however it's still valuable to indicate that user's input was incorrect
		// nolint:gosec // G115 int64 to uint64 conversion is reasonabe here
		upodMemoryRequest := uint64(podMemoryRequest.Value())
		if upodMemoryLimit < upodMemoryRequest {
			extraErrorLine := `\n
			User has specified a pod memory limit %dmb below the pod memory request %dmb in the cluster CR.\n
			Rook will create pods that are expected to fail to serve as a more apparent error indicator to the user.`

			return errors.Errorf(extraErrorLine, display.BToMb(upodMemoryLimit), display.BToMb(upodMemoryRequest))
		}
	}

	return nil
}

// ChownCephDataDirsInitContainer returns an init container which `chown`s the given data
// directories as the `ceph:ceph` user in the container. It also `chown`s the Ceph log dir in the
// container automatically.
// Doing a chown in a post start lifecycle hook does not reliably complete before the OSD
// process starts, which can cause the pod to fail without the lifecycle hook's chown command
// completing. It can take an arbitrarily long time for a pod restart to successfully chown the
// directory. This is a race condition for all daemons; therefore, do this in an init container.
// See more discussion here: https://github.com/rook/rook/pull/3594#discussion_r312279176
func ChownCephDataDirsInitContainer(
	dpm opconfig.DataPathMap,
	containerImage string,
	containerImagePullPolicy v1.PullPolicy,
	volumeMounts []v1.VolumeMount,
	resources v1.ResourceRequirements,
	securityContext *v1.SecurityContext,
	configDir string,
) v1.Container {
	args := append([]string{"--verbose", "--recursive", "ceph:ceph"}, cephDataDirs(dpm, configDir)...)
	return v1.Container{
		Name:            "chown-container-data-dir",
		Command:         []string{"chown"},
		Args:            args,
		Image:           containerImage,
		ImagePullPolicy: containerImagePullPolicy,
		VolumeMounts:    volumeMounts,
		Resources:       resources,
		SecurityContext: securityContext,
	}
}

// RemoveCephVolumeLogsInitContainerName is the name of the container that
// RemoveCephVolumeLogsInitContainer returns.
const RemoveCephVolumeLogsInitContainerName = "remove-ceph-volume-logs"

//go:embed remove-ceph-volume-logs.sh
var removeCephVolumeLogsScript string

// RemoveCephVolumeLogsInitContainer returns an init container that removes the ceph-volume logs that
// earlier versions left in the Ceph log directory on the host. The OSD prepare pod runs it, and so
// do the per-node daemons, since the operator runs no prepare job for an OSD on a PVC that is
// already prepared, and a portable PVC may have been prepared on a node its OSD has since left. The
// pod must carry the log volume that StoredLogAndCrashVolume returns for dpm; the container mounts
// only that.
func RemoveCephVolumeLogsInitContainer(
	dpm opconfig.DataPathMap,
	containerImage string,
	containerImagePullPolicy v1.PullPolicy,
	resources v1.ResourceRequirements,
) v1.Container {
	return v1.Container{
		Name:            RemoveCephVolumeLogsInitContainerName,
		Command:         []string{"/bin/bash", "-c", removeCephVolumeLogsScript, RemoveCephVolumeLogsInitContainerName, dpm.ContainerLogDir()},
		Image:           containerImage,
		ImagePullPolicy: containerImagePullPolicy,
		VolumeMounts:    []v1.VolumeMount{{Name: logVolumeName, MountPath: dpm.ContainerLogDir()}},
		Resources:       resources,
		SecurityContext: RootContainerSecurityContext(),
	}
}

// DaemonRemoveCephVolumeLogsInitContainer returns the RemoveCephVolumeLogsInitContainer of a
// per-node daemon pod. With runAsCephUser it runs as the 'ceph' user instead of root. It then
// removes only the logs in directories the 'ceph' user may write to and leaves the others, which
// the script tolerates.
func DaemonRemoveCephVolumeLogsInitContainer(
	dpm opconfig.DataPathMap,
	containerImage string,
	containerImagePullPolicy v1.PullPolicy,
	resources v1.ResourceRequirements,
	runAsCephUser bool,
) v1.Container {
	container := RemoveCephVolumeLogsInitContainer(dpm, containerImage, containerImagePullPolicy, resources)
	if runAsCephUser {
		container.SecurityContext = CephSecurityContext()
	}
	return container
}

// DaemonDataDirsInitContainer returns the init container that prepares the data directories of
// a Ceph daemon other than an OSD. By default it is the root `chown` init container. With
// runAsCephUser it instead runs as the 'ceph' user and only checks that the directories are
// writable, so the pod has no root chown init container. The directories must then already be
// owned by, or writable for, the 'ceph' user, for example from an earlier chown or set up on the
// host before the daemon starts.
func DaemonDataDirsInitContainer(
	dpm opconfig.DataPathMap,
	containerImage string,
	containerImagePullPolicy v1.PullPolicy,
	volumeMounts []v1.VolumeMount,
	resources v1.ResourceRequirements,
	configDir string,
	runAsCephUser bool,
) v1.Container {
	if !runAsCephUser {
		return ChownCephDataDirsInitContainer(dpm, containerImage, containerImagePullPolicy, volumeMounts, resources, RootContainerSecurityContext(), configDir)
	}
	return v1.Container{
		Name:            checkDataDirsContainerName,
		Command:         []string{"/bin/bash", "-c", checkDataDirsScript, checkDataDirsContainerName},
		Args:            cephDataDirs(dpm, configDir),
		Image:           containerImage,
		ImagePullPolicy: containerImagePullPolicy,
		VolumeMounts:    volumeMounts,
		Resources:       resources,
		SecurityContext: CephSecurityContext(),
	}
}

const (
	checkDataDirsContainerName = "check-container-data-dir"
	checkDataDirsScript        = `for d in "$@"; do
  if [ ! -w "$d" ]; then
    echo "$d is not writable by uid $(id -u); with ROOK_CEPH_DAEMONS_RUN_AS_CEPH_USER it must be owned by user ceph" >&2
    exit 1
  fi
done`
)

func cephDataDirs(dpm opconfig.DataPathMap, configDir string) []string {
	dirs := []string{opconfig.VarLogCephDir, opconfig.VarLibCephCrashDir, DaemonSocketDir}
	if configDir != "" {
		dirs = append(dirs, configDir)
	}
	if dpm.ContainerDataDir != "" {
		dirs = append(dirs, dpm.ContainerDataDir)
	}
	return dirs
}

// GenerateMinimalCephConfInitContainer returns an init container that will generate the most basic
// Ceph config for connecting non-Ceph daemons to a Ceph cluster (e.g., nfs-ganesha). It includes
// cluster config overrides and generates '/etc/ceph/ceph.conf' with 'mon_host' populated and a
// keyring path associated with the user given. 'mon_host' is determined by the 'ROOK_CEPH_MON_HOST'
// env var present in other Ceph daemon pods, and the keyring is expected to be mounted into the
// container with a Kubernetes pod volume+mount.
func GenerateMinimalCephConfInitContainer(
	username, keyringPath string,
	containerImage string,
	containerImagePullPolicy v1.PullPolicy,
	volumeMounts []v1.VolumeMount,
	resources v1.ResourceRequirements,
	securityContext *v1.SecurityContext,
) v1.Container {
	cfgPath := client.DefaultConfigFilePath()
	_, overrideMount := ConfigOverrideConfigMapVolumeAndMount()
	// Keep the read-only overrides separate from the writable /etc/ceph emptyDir, where the
	// init container combines them with the generated monitor endpoints and client keyring path.
	overrideMount.MountPath = "/etc/rook-config-override"
	// Note that parameters like $(PARAM) will be replaced by Kubernetes with env var content before
	// container creation.
	confScript := `
set -xEeuo pipefail

if [ -s ` + overrideMount.MountPath + `/ceph.conf ]; then
  cat ` + overrideMount.MountPath + `/ceph.conf > ` + cfgPath + `
else
  : > ` + cfgPath + `
fi
cat << EOF >> ` + cfgPath + `

[global]
mon_host = $(ROOK_CEPH_MON_HOST)

[` + username + `]
keyring = ` + keyringPath + `
EOF

chmod 444 ` + cfgPath + `
`
	return v1.Container{
		Name:            "generate-minimal-ceph-conf",
		Command:         []string{"/bin/bash", "-c", confScript},
		Args:            []string{},
		Image:           containerImage,
		ImagePullPolicy: containerImagePullPolicy,
		VolumeMounts:    append(append([]v1.VolumeMount{}, volumeMounts...), overrideMount),
		Env:             opconfig.StoredMonHostEnvVars(),
		Resources:       resources,
		SecurityContext: securityContext,
	}
}

// StoredLogAndCrashVolume returns a pod volume sourced from the stored log and crashes files.
func StoredLogAndCrashVolume(hostLogDir, hostCrashDir string) []v1.Volume {
	return []v1.Volume{
		{
			Name: logVolumeName,
			VolumeSource: v1.VolumeSource{
				HostPath: &v1.HostPathVolumeSource{Path: hostLogDir},
			},
		},
		{
			Name: crashVolumeName,
			VolumeSource: v1.VolumeSource{
				HostPath: &v1.HostPathVolumeSource{Path: hostCrashDir},
			},
		},
	}
}

// StoredLogAndCrashVolumeMount returns a pod volume sourced from the stored log and crashes files.
func StoredLogAndCrashVolumeMount(varLogCephDir, varLibCephCrashDir string) []v1.VolumeMount {
	return []v1.VolumeMount{
		{
			Name:      logVolumeName,
			ReadOnly:  false,
			MountPath: varLogCephDir,
		},
		{
			Name:      crashVolumeName,
			ReadOnly:  false,
			MountPath: varLibCephCrashDir,
		},
	}
}

// GenerateLivenessProbeExecDaemon generates a liveness probe that makes sure a daemon has a socket,
// that it can be called, and that it returns 0
func GenerateLivenessProbeExecDaemon(daemonType, daemonID string) *v1.Probe {
	confDaemon := getDaemonConfig(daemonType, daemonID)
	probeScript := livenessProbeScript
	if daemonType == opconfig.OsdType {
		probeScript = osdLivenessProbeScript
	}

	return &v1.Probe{
		ProbeHandler: v1.ProbeHandler{
			Exec: &v1.ExecAction{
				// Run with env -i to clean env variables in the exec context
				// This avoids conflict with the CEPH_ARGS env
				//
				// Example:
				// env -i sh -c "ceph --admin-daemon /run/ceph/ceph-osd.0.asok status"
				//
				// Ceph gives a pretty un-diagnostic error message when `ceph status` or `ceph mon_status` command fails.
				// Add a clear message after Ceph's to help.
				// ref: https://github.com/rook/rook/issues/9846
				Command: []string{
					"env",
					"-i",
					"sh",
					"-c",
					fmt.Sprintf(probeScript, confDaemon.buildSocketPath(), confDaemon.buildAdminSocketCommand()),
				},
			},
		},
		InitialDelaySeconds: livenessProbeInitialDelaySeconds,
		TimeoutSeconds:      livenessProbeTimeoutSeconds,
	}
}

// GenerateStartupProbeExecDaemon generates a startup probe that makes sure a daemon has a socket,
// that it can be called, and that it returns 0
func GenerateStartupProbeExecDaemon(daemonType, daemonID string) *v1.Probe {
	// startup probe is the same as the liveness probe, but with modified thresholds
	probe := GenerateLivenessProbeExecDaemon(daemonType, daemonID)

	// these are hardcoded to 10 so that the failure threshold can be easily multiplied by 10 to
	// give the effective startup timeout
	probe.InitialDelaySeconds = 10
	probe.PeriodSeconds = 10

	if daemonType == opconfig.OsdType {
		probe.FailureThreshold = startupProbeFailuresDaemonOSD
	} else {
		probe.FailureThreshold = startupProbeFailuresDaemonDefault
	}

	return probe
}

func getDaemonConfig(daemonType, daemonID string) *daemonConfig {
	return &daemonConfig{
		daemonType: string(daemonType),
		daemonID:   daemonID,
	}
}

func (c *daemonConfig) buildSocketName() string {
	return fmt.Sprintf("ceph-%s.%s.asok", c.daemonType, c.daemonID)
}

func (c *daemonConfig) buildSocketPath() string {
	return path.Join(DaemonSocketDir, c.buildSocketName())
}

func (c *daemonConfig) buildAdminSocketCommand() string {
	command := "status"
	if c.daemonType == opconfig.MonType {
		command = "mon_status"
	}

	return command
}

func HostPathRequiresPrivileged() bool {
	return os.Getenv("ROOK_HOSTPATH_REQUIRES_PRIVILEGED") == "true"
}

func CephMonRunAsRoot() bool {
	return os.Getenv("ROOK_CEPH_MON_RUN_AS_ROOT") == "true"
}

// CephDaemonsRunAsCephUser reports whether ROOK_CEPH_DAEMONS_RUN_AS_CEPH_USER is "true": the
// containers of the mon, mgr, rgw, exporter and crash collector pods then run as the 'ceph' user
// from the start instead of starting as root and dropping to 'ceph' with --setuser.
func CephDaemonsRunAsCephUser() bool {
	return os.Getenv("ROOK_CEPH_DAEMONS_RUN_AS_CEPH_USER") == "true"
}

// DaemonContainerSecurityContext returns the security context for a container of a Ceph daemon
// pod other than an OSD: the 'ceph' user with runAsCephUser, otherwise the default.
func DaemonContainerSecurityContext(runAsCephUser bool) *v1.SecurityContext {
	if runAsCephUser {
		return CephSecurityContext()
	}
	return DefaultContainerSecurityContext()
}

// UnprivilegedPortSysctls returns the pod sysctl that lets a daemon running as the 'ceph' user
// bind the lowest of the given ports if it is below 1024, otherwise nil. Capabilities added to a
// container are not effective for a non-root user, so this namespaced sysctl is the way to bind
// such a port. It applies to the pod's own network namespace and cannot be set for a pod on the
// host network.
func UnprivilegedPortSysctls(ports ...int32) []v1.Sysctl {
	lowest := int32(1024)
	for _, p := range ports {
		if p > 0 && p < lowest {
			lowest = p
		}
	}
	if lowest == 1024 {
		return nil
	}
	return []v1.Sysctl{{Name: "net.ipv4.ip_unprivileged_port_start", Value: strconv.Itoa(int(lowest))}}
}

// DefaultContainerSecurityContext detects if the container needs privileges to run
func DefaultContainerSecurityContext() *v1.SecurityContext {
	privileged := HostPathRequiresPrivileged()

	return &v1.SecurityContext{
		Privileged: &privileged,
		Capabilities: &v1.Capabilities{
			Add: []v1.Capability{},
			Drop: []v1.Capability{
				"NET_RAW",
			},
		},
	}
}

// RootContainerSecurityContext explicitly sets the user as root for init containers operation
func RootContainerSecurityContext() *v1.SecurityContext {
	context := DefaultContainerSecurityContext()
	rootUser := int64(0)
	context.RunAsUser = &rootUser
	context.RunAsGroup = &rootUser
	return context
}

// CephSecurityContext returns the default container security context, adjusted to run as the 'ceph' user
func CephSecurityContext() *v1.SecurityContext {
	context := DefaultContainerSecurityContext()
	cephUserID := CephUserID
	context.RunAsUser = &cephUserID
	context.RunAsGroup = &cephUserID
	return context
}

// PrivilegedContext returns a privileged Pod security context
func PrivilegedContext(runAsRoot bool) *v1.SecurityContext {
	privileged := true
	rootUser := int64(0)

	sec := &v1.SecurityContext{
		Privileged: &privileged,
	}

	if runAsRoot {
		sec.RunAsUser = &rootUser
		sec.RunAsGroup = &rootUser
	}

	sec.Capabilities = &v1.Capabilities{
		Add: []v1.Capability{},
		Drop: []v1.Capability{
			"NET_RAW",
		},
	}
	return sec
}

func GetLogRotateConfig(c cephv1.ClusterSpec) (resource.Quantity, string) {
	var maxLogSize resource.Quantity
	if c.LogCollector.MaxLogSize != nil {
		size := c.LogCollector.MaxLogSize.Value() / 1000 / 1000
		if size == 0 {
			size = 1
			logger.Info("maxLogSize is 0M setting to minimum of 1M")
		}

		maxLogSize = resource.MustParse(fmt.Sprintf("%dM", size))
	}

	var periodicity string
	switch c.LogCollector.Periodicity {
	case "1h", "hourly":
		periodicity = "hourly"
	case "weekly", "monthly":
		periodicity = c.LogCollector.Periodicity
	default:
		periodicity = "daily"
	}

	return maxLogSize, periodicity
}

// LogCollectorContainer rotates logs
func LogCollectorContainer(daemonID, ns string, c cephv1.ClusterSpec, env []v1.EnvVar, additionalLogFiles ...string) *v1.Container {
	return DaemonLogCollectorContainer(false, daemonID, ns, c, env, additionalLogFiles...)
}

// DaemonLogCollectorContainer is the LogCollectorContainer of a Ceph daemon pod other than an
// OSD. With runAsCephUser it runs as the 'ceph' user instead of root.
func DaemonLogCollectorContainer(runAsCephUser bool, daemonID, ns string, c cephv1.ClusterSpec, env []v1.EnvVar, additionalLogFiles ...string) *v1.Container {
	maxLogSize, periodicity := GetLogRotateConfig(c)
	rotation := "7"

	if strings.Contains(daemonID, "-client.rbd-mirror") {
		rotation = "28"
	}

	// Convert the variadic string slice into a space-separated string
	additionalLogs := strings.Join(additionalLogFiles, " ")
	logger.Debugf("additional log file %q will be used for logCollector", additionalLogs)
	logger.Debugf("setting periodicity to %q. Supported periodicity are hourly, daily, weekly and monthly", periodicity)

	script := cronLogRotate
	if runAsCephUser {
		script = cronLogRotateAsCephUser
	}
	return &v1.Container{
		Name: logCollector,
		Command: []string{
			"/bin/bash",
			"-x", // Print commands and their arguments as they are executed
			"-e", // Exit immediately if a command exits with a non-zero status.
			"-m", // Terminal job control, allows job to be terminated by SIGTERM
			"-c", // Command to run
			fmt.Sprintf(script, daemonID, periodicity, maxLogSize.String(), rotation, additionalLogs),
		},
		Image:           c.CephVersion.Image,
		ImagePullPolicy: GetContainerImagePullPolicy(c.CephVersion.ImagePullPolicy),
		VolumeMounts:    DaemonVolumeMounts(opconfig.NewDatalessDaemonDataPathMap(ns, c.DataDirHostPath), "", c.DataDirHostPath),
		SecurityContext: DaemonContainerSecurityContext(runAsCephUser),
		Resources:       cephv1.GetLogCollectorResources(c.Resources),
		// We need a TTY for the bash job control (enabled by -m)
		TTY: true,
		Env: env,
	}
}

// opsLogRedactSedExpr replaces the values of the query-string authentication
// parameters that RGW records verbatim in each ops log entry's request URI. An
// S3 presigned URL or Swift temporary URL carries its signature, and any STS
// session or web identity token, in the query string, so printing them on
// stdout would let anyone who can read the pod's logs replay the request until
// it expires. A value stops at a backslash so that the JSON escape before a
// quote in the logged URI survives and the line stays valid JSON.
const opsLogRedactSedExpr = `s/([?&](X-Amz-Signature|X-Amz-Security-Token|Signature|temp_url_sig|WebIdentityToken)=)[^&"\\ ]*/\1REDACTED/gI`

// rgw operations will be logged in sidecar ops-log, which runs as the 'ceph' user with runAsCephUser
func RgwOpsLogSidecarContainer(opsLogFile, ns string, c cephv1.ClusterSpec, env []v1.EnvVar, Resources v1.ResourceRequirements, runAsCephUser bool) *v1.Container {
	return &v1.Container{
		Name: "ops-log",
		Command: []string{
			"bash",
			"-x", // Enable debugging mode
			"-c", // Run the following command
			fmt.Sprintf("tail -n+1 -F %s | sed -u -E '%s'", path.Join(opconfig.VarLogCephDir, opsLogFile), opsLogRedactSedExpr),
		},
		Image:           c.CephVersion.Image,
		ImagePullPolicy: GetContainerImagePullPolicy(c.CephVersion.ImagePullPolicy),
		VolumeMounts:    DaemonVolumeMounts(opconfig.NewDatalessDaemonDataPathMap(ns, c.DataDirHostPath), "", c.DataDirHostPath),
		SecurityContext: DaemonContainerSecurityContext(runAsCephUser),
		Resources:       Resources,
		// We need a TTY for the bash job control (enabled by -m)
		TTY: true,
		Env: env,
	}
}

// createExternalMetricsEndpoints creates external metric endpoint
func createExternalMetricsEndpoints(namespace string, monitoringSpec cephv1.MonitoringSpec, ownerInfo *k8sutil.OwnerInfo) (*discoveryv1.EndpointSlice, error) {
	labels := AppLabels("rook-ceph-mgr", namespace)
	labels[discoveryv1.LabelServiceName] = ExternalMgrAppName

	// Convert v1.EndpointAddress to string addresses
	addresses := make([]string, len(monitoringSpec.ExternalMgrEndpoints))
	for i, endpoint := range monitoringSpec.ExternalMgrEndpoints {
		addresses[i] = endpoint.IP
	}

	addressType, err := k8sutil.GetIpAddressType(addresses)
	if err != nil {
		return nil, errors.Wrap(err, "failed to get the addressType")
	}

	endpoints := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ExternalMgrAppName,
			Namespace: namespace,
			Labels:    labels,
		},
		AddressType: addressType,
		Endpoints: []discoveryv1.Endpoint{
			{
				Addresses: addresses,
				Conditions: discoveryv1.EndpointConditions{
					Ready: new(true),
				},
			},
		},
		Ports: []discoveryv1.EndpointPort{
			{
				Name:     new(ServiceExternalMetricName),
				Port:     new(int32(monitoringSpec.ExternalMgrPrometheusPort)),
				Protocol: ptr.To(v1.ProtocolTCP),
			},
		},
	}

	err = ownerInfo.SetControllerReference(endpoints)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to set owner reference to metric endpoints %q", endpoints.Name)
	}

	return endpoints, nil
}

func ConfigureExternalMetricsEndpoint(ctx *clusterd.Context, monitoringSpec cephv1.MonitoringSpec, clusterInfo *client.ClusterInfo, ownerInfo *k8sutil.OwnerInfo) error {
	if len(monitoringSpec.ExternalMgrEndpoints) == 0 {
		logger.Debug("no metric endpoint configured, doing nothing")
		return nil
	}

	// We use mgr dump and not stat because we want the IP address
	var activeMgrAddr string
	mgrMap, err := client.CephMgrMap(ctx, clusterInfo)
	if err != nil {
		logger.Errorf("failed to get mgr map. %v", err)
	} else {
		activeMgrAddr = extractMgrIP(mgrMap.ActiveAddr)
	}
	logger.Debugf("active mgr addr %q", activeMgrAddr)

	activeMgrIndex := -1
	if activeMgrAddr != "" {
		for i, ep := range monitoringSpec.ExternalMgrEndpoints {
			if ep.IP == activeMgrAddr {
				activeMgrIndex = i
				break
			}
		}
	}

	// Build a deduplicated endpoint list with the active MGR at position [0].
	// Allocate a new slice to avoid mutating the caller's backing array.
	deduped := make([]v1.EndpointAddress, 0, len(monitoringSpec.ExternalMgrEndpoints))
	seen := sets.New[string]()

	// activeMgrIsNew means the active MGR IP is known but not in the current list
	activeMgrIsNew := activeMgrAddr != "" && activeMgrIndex < 0

	if activeMgrIndex >= 0 {
		deduped = append(deduped, monitoringSpec.ExternalMgrEndpoints[activeMgrIndex])
		seen.Insert(activeMgrAddr)
	} else if activeMgrIsNew {
		deduped = append(deduped, v1.EndpointAddress{IP: activeMgrAddr})
		seen.Insert(activeMgrAddr)
	}

	// Append remaining unique endpoints, skipping the active mgr and old [0] if it was replaced.
	for i, ep := range monitoringSpec.ExternalMgrEndpoints {
		if i == activeMgrIndex {
			continue
		}
		if activeMgrIsNew && i == 0 {
			continue
		}
		if !seen.Has(ep.IP) {
			seen.Insert(ep.IP)
			deduped = append(deduped, ep)
		}
	}
	monitoringSpec.ExternalMgrEndpoints = deduped

	// Create external monitoring Endpoints
	endpoint, err := createExternalMetricsEndpoints(clusterInfo.Namespace, monitoringSpec, ownerInfo)
	if err != nil {
		return err
	}

	// Get the endpoint to see if anything needs to be updated
	currentEndpoints, err := ctx.Clientset.DiscoveryV1().EndpointSlices(clusterInfo.Namespace).Get(clusterInfo.Context, endpoint.Name, metav1.GetOptions{})
	if err != nil && !kerrors.IsNotFound(err) {
		return errors.Wrap(err, "failed to fetch endpoints")
	}

	// If endpoints are identical there is nothing to do
	// First check for nil pointers otherwise dereferencing a nil pointer will cause a panic
	if endpoint != nil && currentEndpoints != nil {
		if reflect.DeepEqual(*currentEndpoints, *endpoint) {
			return nil
		}
	}
	logger.Debugf("diff between current endpoint and newly generated one: %v \n", cmp.Diff(currentEndpoints, endpoint, cmp.Comparer(func(x, y resource.Quantity) bool { return x.Cmp(y) == 0 })))

	_, err = k8sutil.CreateOrUpdateEndpointSlice(clusterInfo.Context, ctx.Clientset, clusterInfo.Namespace, endpoint)
	if err != nil {
		return errors.Wrap(err, "failed to create or update mgr endpoint")
	}

	return nil
}

func extractMgrIP(rawActiveAddr string) string {
	host, _, err := net.SplitHostPort(rawActiveAddr)
	if err != nil {
		// If there's no port, return as is
		return rawActiveAddr
	}
	return host
}

func GetContainerImagePullPolicy(containerImagePullPolicy v1.PullPolicy) v1.PullPolicy {
	if containerImagePullPolicy == "" {
		return v1.PullIfNotPresent
	}

	return containerImagePullPolicy
}

// GenerateLivenessProbeTcpPort generates a liveness probe that makes sure a daemon has
// a TCP socket bound to a specific port, and may create a new connection.
func GenerateLivenessProbeTcpPort(port, failureThreshold int32) *v1.Probe {
	return &v1.Probe{
		ProbeHandler: v1.ProbeHandler{
			TCPSocket: &v1.TCPSocketAction{
				Port: intstr.IntOrString{IntVal: port},
			},
		},
		InitialDelaySeconds: livenessProbeInitialDelaySeconds,
		TimeoutSeconds:      livenessProbeTimeoutSeconds,
		FailureThreshold:    failureThreshold,
	}
}

// GenerateLivenessProbeViaRpcinfo creates a liveness probe using 'rpcinfo' shell
// command which checks that the local NFS daemon has a TCP socket bound to
// a specific port, and it has a valid reply to a NULL RPC request.
func GenerateLivenessProbeViaRpcinfo(port uint16, failureThreshold int32) *v1.Probe {
	bb := make([]byte, 2)
	binary.BigEndian.PutUint16(bb, port) // port-num in network-order
	servAddr := fmt.Sprintf("127.0.0.1.%d.%d", bb[0], bb[1])
	return &v1.Probe{
		ProbeHandler: v1.ProbeHandler{
			Exec: &v1.ExecAction{
				Command: []string{"rpcinfo", "-a", servAddr, "-T", "tcp", "nfs", "4"},
			},
		},
		InitialDelaySeconds: livenessProbeInitialDelaySeconds,
		TimeoutSeconds:      livenessProbeTimeoutSeconds,
		FailureThreshold:    failureThreshold,
	}
}

func GetDaemonsToSkipReconcile(ctx context.Context, clusterd *clusterd.Context, namespace, daemonName, label string) (sets.Set[string], error) {
	listOpts := metav1.ListOptions{LabelSelector: fmt.Sprintf("%s=%s,%s", k8sutil.AppAttr, label, cephv1.SkipReconcileLabelKey)}

	deployments, err := clusterd.Clientset.AppsV1().Deployments(namespace).List(ctx, listOpts)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to query %q to skip reconcile", daemonName)
	}

	result := sets.New[string]()
	for _, deployment := range deployments.Items {
		if daemonID, ok := deployment.Labels[daemonName]; ok {
			logger.Infof("found %q %q pod to skip reconcile", daemonID, daemonName)
			result.Insert(daemonID)
		}
	}

	return result, nil
}

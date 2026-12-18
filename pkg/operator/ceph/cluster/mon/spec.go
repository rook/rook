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

package mon

import (
	"bytes"
	_ "embed"
	"fmt"
	"maps"
	"os"
	"path"
	"strings"
	"text/template"

	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	"github.com/rook/rook/pkg/daemon/ceph/client"
	"github.com/rook/rook/pkg/operator/ceph/config"
	"github.com/rook/rook/pkg/operator/ceph/controller"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/rook/rook/pkg/util/log"
	rookversion "github.com/rook/rook/pkg/version"
	apps "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

//go:embed template/floating-mon-drbd-deployment.yaml
var floatingMonDeploymentDrbdTemplatePath string

//go:embed keyring-update.sh
var keyUpdateScript string

const (
	// Full path of the command used to invoke the Ceph mon daemon
	cephMonCommand = "ceph-mon"
	// Name of the main mon container in the mon deployment pod spec
	monContainerName = "mon"
)

func (c *Cluster) getLabels(monConfig *monConfig, canary, includeNewLabels bool) map[string]string {
	// Mons have a service for each mon, so the additional pod data is relevant for its services
	// Use pod labels to keep "mon: id" for legacy
	labels := controller.CephDaemonAppLabels(AppName, c.Namespace, config.MonType, monConfig.DaemonName, c.ClusterInfo.NamespacedName().Name, "cephclusters.ceph.rook.io", includeNewLabels)
	if isFloatingMon(c, monConfig.DaemonName) {
		labels = controller.CephDaemonAppLabels(FloatingMonAppName, c.Namespace, config.MonType, monConfig.DaemonName, c.ClusterInfo.NamespacedName().Name, "cephclusters.ceph.rook.io", includeNewLabels)
	}
	// Add "mon_cluster: <namespace>" for legacy
	labels[monClusterAttr] = c.Namespace
	if canary {
		labels["mon_canary"] = "true"
	}
	if includeNewLabels {
		monVolumeClaimTemplate := c.monVolumeClaimTemplate(monConfig)
		if monVolumeClaimTemplate != nil {
			size := monVolumeClaimTemplate.Spec.Resources.Requests[corev1.ResourceStorage]
			labels["pvc_name"] = monConfig.ResourceName
			labels["pvc_size"] = size.String()
		}
		if monConfig.Zone != "" {
			labels["zone"] = monConfig.Zone
		}
		if !canary {
			labels["mon_daemon"] = "true"
		}
	}

	return labels
}

func (c *Cluster) getFailureDomainName() string {
	label := GetFailureDomainLabel(c.spec)
	_, after, ok := strings.Cut(label, "/")
	if !ok {
		return label
	}
	return after
}

func GetFailureDomainLabel(spec cephv1.ClusterSpec) string {
	if spec.IsStretchCluster() && spec.Mon.StretchCluster.FailureDomainLabel != "" {
		return spec.Mon.StretchCluster.FailureDomainLabel
	}

	if spec.ZonesRequired() && spec.Mon.FailureDomainLabel != "" {
		return spec.Mon.FailureDomainLabel
	}
	// The default topology label is for a zone
	return corev1.LabelZoneFailureDomainStable
}

func (c *Cluster) makeDeployment(monConfig *monConfig, canary bool) (*apps.Deployment, error) {
	d := &apps.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      monConfig.ResourceName,
			Namespace: c.Namespace,
			Labels:    c.getLabels(monConfig, canary, true),
		},
	}
	k8sutil.AddRookVersionLabelToDeployment(d)
	cephv1.GetMonAnnotations(c.spec.Annotations).ApplyToObjectMeta(&d.ObjectMeta)
	cephv1.GetMonLabels(c.spec.Labels).ApplyToObjectMeta(&d.ObjectMeta)
	controller.AddCephVersionLabelToDeployment(c.ClusterInfo.CephVersion, d)
	err := c.ownerInfo.SetControllerReference(d)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to set owner reference to mon deployment %q", d.Name)
	}

	pod, err := c.makeMonPod(monConfig, canary)
	if err != nil {
		return nil, err
	}
	replicaCount := int32(1)
	d.Spec = apps.DeploymentSpec{
		RevisionHistoryLimit: controller.RevisionHistoryLimit(),
		Selector: &metav1.LabelSelector{
			MatchLabels: c.getLabels(monConfig, canary, false),
		},
		Template: corev1.PodTemplateSpec{
			ObjectMeta: pod.ObjectMeta,
			Spec:       pod.Spec,
		},
		Replicas: &replicaCount,
		Strategy: apps.DeploymentStrategy{
			Type: apps.RecreateDeploymentStrategyType,
		},
	}

	return d, nil
}

func (c *Cluster) makeDeploymentPVC(m *monConfig, canary bool) (*corev1.PersistentVolumeClaim, error) {
	template := c.monVolumeClaimTemplate(m)
	volumeMode := corev1.PersistentVolumeFilesystem
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      m.ResourceName,
			Namespace: c.Namespace,
			Labels:    c.getLabels(m, canary, true),
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{
				corev1.ReadWriteOnce,
			},
			Resources:        template.Spec.Resources,
			StorageClassName: template.Spec.StorageClassName,
			VolumeMode:       &volumeMode,
		},
	}
	k8sutil.AddRookVersionLabelToObjectMeta(&pvc.ObjectMeta)
	cephv1.GetMonAnnotations(c.spec.Annotations).ApplyToObjectMeta(&pvc.ObjectMeta)
	controller.AddCephVersionLabelToObjectMeta(c.ClusterInfo.CephVersion, &pvc.ObjectMeta)
	err := c.ownerInfo.SetControllerReference(pvc)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to set owner reference to mon pvc %q", pvc.Name)
	}

	// k8s uses limit as the resource request fallback
	if _, ok := pvc.Spec.Resources.Limits[corev1.ResourceStorage]; ok {
		return pvc, nil
	}

	// specific request in the crd
	if _, ok := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; ok {
		return pvc, nil
	}

	req, err := resource.ParseQuantity(cephMonDefaultStorageRequest)
	if err != nil {
		return nil, err
	}

	if pvc.Spec.Resources.Requests == nil {
		pvc.Spec.Resources.Requests = corev1.ResourceList{}
	}
	pvc.Spec.Resources.Requests[corev1.ResourceStorage] = req

	return pvc, nil
}

func makeMonSecurityContext() *corev1.PodSecurityContext {
	if controller.CephMonRunAsRoot() {
		return &corev1.PodSecurityContext{
			RunAsUser: new(int64(0)),
		}
	}
	return &corev1.PodSecurityContext{}
}

func (c *Cluster) makeMonPod(monConfig *monConfig, canary bool) (*corev1.Pod, error) {
	log.NamespacedDebug(c.Namespace, logger, "monConfig: %+v", monConfig)
	podSpec := corev1.PodSpec{
		InitContainers: []corev1.Container{
			c.makeChownInitContainer(monConfig),
			c.makeMonFSInitContainer(monConfig),
			c.makeMonKeyringInitcontainer(monConfig), // FS init must have empty dir, so this after
		},
		Containers: []corev1.Container{
			c.makeMonDaemonContainer(monConfig),
		},
		RestartPolicy: corev1.RestartPolicyAlways,
		// we decide later whether to use a PVC volume or host volumes for mons, so only populate
		// the base volumes at this point.
		Volumes:            controller.DaemonVolumesBase(monConfig.DataPathMap, keyringStoreName, c.spec.DataDirHostPath),
		HostNetwork:        monConfig.UseHostNetwork,
		PriorityClassName:  cephv1.GetMonPriorityClassName(c.spec.PriorityClassNames),
		SecurityContext:    makeMonSecurityContext(),
		ServiceAccountName: k8sutil.DefaultServiceAccount,
	}

	// If the log collector is enabled we add the side-car container
	if c.spec.LogCollector.Enabled {
		shareProcessNamespace := true
		podSpec.ShareProcessNamespace = &shareProcessNamespace
		podSpec.Containers = append(podSpec.Containers, *controller.LogCollectorContainer(fmt.Sprintf("%s.%s", cephMonCommand, monConfig.DaemonName), c.ClusterInfo.Namespace, c.spec, nil))
	}

	// Replace default unreachable node toleration
	if c.monVolumeClaimTemplate(monConfig) != nil {
		k8sutil.AddUnreachableNodeToleration(&podSpec)
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      monConfig.ResourceName,
			Namespace: c.Namespace,
			Labels:    c.getLabels(monConfig, canary, true),
		},
		Spec: podSpec,
	}
	cephv1.GetMonAnnotations(c.spec.Annotations).ApplyToObjectMeta(&pod.ObjectMeta)
	cephv1.GetMonLabels(c.spec.Labels).ApplyToObjectMeta(&pod.ObjectMeta)

	if monConfig.UseHostNetwork {
		pod.Spec.DNSPolicy = corev1.DNSClusterFirstWithHostNet
	} else if c.spec.Network.IsMultus() {
		cluster := cephv1.CephCluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: c.Namespace,
			},
			Spec: c.spec,
		}
		if err := k8sutil.ApplyMultus(cluster.GetNamespace(), &cluster.Spec.Network, &pod.ObjectMeta); err != nil {
			return nil, err
		}
	}

	if c.spec.ZonesRequired() {
		nodeAffinity, err := k8sutil.GenerateNodeAffinity(fmt.Sprintf("%s=%s", GetFailureDomainLabel(c.spec), monConfig.Zone))
		if err != nil {
			return nil, errors.Wrapf(err, "failed to generate mon %q node affinity", monConfig.DaemonName)
		}
		pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: nodeAffinity}
	}

	return pod, nil
}

/*
 * Container specs
 */

// Init and daemon containers require the same context, so we call it 'pod' context

func (c *Cluster) makeChownInitContainer(monConfig *monConfig) corev1.Container {
	return controller.ChownCephDataDirsInitContainer(
		*monConfig.DataPathMap,
		c.spec.CephVersion.Image,
		controller.GetContainerImagePullPolicy(c.spec.CephVersion.ImagePullPolicy),
		controller.DaemonVolumeMounts(monConfig.DataPathMap, keyringStoreName, c.spec.DataDirHostPath),
		cephv1.GetMonResources(c.spec.Resources),
		controller.RootContainerSecurityContext(),
		"",
	)
}

func (c *Cluster) makeMonKeyringInitcontainer(monConfig *monConfig) corev1.Container {
	return corev1.Container{
		Name: "cephx-keyring-update",
		Command: []string{
			"/bin/bash",
			"-c",
			keyUpdateScript,
		},
		Args: []string{
			"$(MON_ID)",
		},
		Image:           c.spec.CephVersion.Image,
		ImagePullPolicy: controller.GetContainerImagePullPolicy(c.spec.CephVersion.ImagePullPolicy),
		VolumeMounts:    controller.DaemonVolumeMounts(monConfig.DataPathMap, keyringStoreName, c.spec.DataDirHostPath),
		SecurityContext: controller.DefaultContainerSecurityContext(),
		Env: append(
			controller.DaemonEnvVars(&c.spec),
			corev1.EnvVar{
				Name: "CEPH_ARGS",
				Value: "--mon-host=$(ROOK_CEPH_MON_HOST) " +
					"--mon-initial-members=$(ROOK_CEPH_MON_INITIAL_MEMBERS) " +
					"--keyring=/etc/ceph/keyring-store/keyring",
			},
			corev1.EnvVar{Name: "MON_ID", Value: monConfig.DaemonName},
		),
		Resources: cephv1.GetMonResources(c.spec.Resources),
	}
}

func (c *Cluster) makeMonFSInitContainer(monConfig *monConfig) corev1.Container {
	return corev1.Container{
		Name: "init-mon-fs",
		Command: []string{
			cephMonCommand,
		},
		Args: append(
			controller.DaemonFlags(c.ClusterInfo, &c.spec, monConfig.DaemonName),
			// needed so we can generate an initial monmap
			// otherwise the mkfs will say: "0  no local addrs match monmap"
			config.NewFlag("public-addr", monConfig.PublicIP),
			"--mkfs",
		),
		Image:           c.spec.CephVersion.Image,
		ImagePullPolicy: controller.GetContainerImagePullPolicy(c.spec.CephVersion.ImagePullPolicy),
		VolumeMounts:    controller.DaemonVolumeMounts(monConfig.DataPathMap, keyringStoreName, c.spec.DataDirHostPath),
		SecurityContext: controller.DefaultContainerSecurityContext(),
		// filesystem creation does not require ports to be exposed
		Env:       controller.DaemonEnvVars(&c.spec),
		Resources: cephv1.GetMonResources(c.spec.Resources),
	}
}

func (c *Cluster) makeMonDaemonContainer(monConfig *monConfig) corev1.Container {
	podIPEnvVar := "ROOK_POD_IP"

	container := corev1.Container{
		Name: monContainerName,
		Command: []string{
			cephMonCommand,
		},
		Args: append(
			controller.DaemonFlags(c.ClusterInfo, &c.spec, monConfig.DaemonName),
			"--foreground",
			// If the mon is already in the monmap, when the port is left off of --public-addr,
			// it will still advertise on the previous port b/c monmap is saved to mon database.
			config.NewFlag("public-addr", monConfig.PublicIP),
			// Set '--setuser-match-path' so that an existing directory owned by root won't affect the daemon startup.
			// For existing data store owned by root, the daemon will continue to run as root
			//
			// We use 'store.db' here because during an upgrade the init container will set 'ceph:ceph' to monConfig.DataPathMap.ContainerDataDir
			// but inside the permissions will be 'root:root' AND we don't want to chown recursively on the mon data directory
			// We want to avoid potential startup time issue if the store is big
			config.NewFlag("setuser-match-path", path.Join(monConfig.DataPathMap.ContainerDataDir, "store.db")),
		),
		Image:           c.spec.CephVersion.Image,
		ImagePullPolicy: controller.GetContainerImagePullPolicy(c.spec.CephVersion.ImagePullPolicy),
		VolumeMounts:    controller.DaemonVolumeMounts(monConfig.DataPathMap, keyringStoreName, c.spec.DataDirHostPath),
		SecurityContext: controller.DefaultContainerSecurityContext(),
		Ports: []corev1.ContainerPort{
			{
				Name:          DefaultMsgr2PortName,
				ContainerPort: DefaultMsgr2Port,
				Protocol:      corev1.ProtocolTCP,
			},
		},
		Env: append(
			controller.DaemonEnvVars(&c.spec),
			k8sutil.PodIPEnvVar(podIPEnvVar),
		),
		Resources:     cephv1.GetMonResources(c.spec.Resources),
		StartupProbe:  controller.GenerateStartupProbeExecDaemon(config.MonType, monConfig.DaemonName),
		LivenessProbe: controller.GenerateLivenessProbeExecDaemon(config.MonType, monConfig.DaemonName),
		WorkingDir:    config.VarLogCephDir,
	}

	bindaddr := controller.ContainerEnvVarReference(podIPEnvVar)
	if monConfig.Port == DefaultMsgr2Port {
		container.Args = append(container.Args, config.NewFlag("ms_bind_msgr1", "false"))

		// mons don't use --ms-bind-msgr1 to control whether they bind to v1 port or not.
		// in order to force use of only v2 port, Rook must include the port in the bind addr
		if c.spec.Network.DualStack {
			// in a dual stack environment, Rook can't know whether the pod IP is IPv4 or IPv6.
			// Ceph accepts square brackets around an IPv4 addr as well as an IPv6 one, so the
			// bracketed form carries the port for either family.
			bindaddr = fmt.Sprintf("[%s]:%d", bindaddr, DefaultMsgr2Port)
		} else if c.spec.Network.IPFamily == cephv1.IPv6 {
			// IPv6 addrs have to be surrounded in square brackets when a port is given
			bindaddr = fmt.Sprintf("[%s]:%d", bindaddr, DefaultMsgr2Port)
		} else if c.spec.Network.IPFamily == cephv1.IPv4 || c.spec.Network.IPFamily == "" {
			// IPv4 addrs must have the port added without any special syntax
			// if the IP family is unset, IPv4 is a safe assumption
			bindaddr = fmt.Sprintf("%s:%d", bindaddr, DefaultMsgr2Port)
		}
	} else {
		// Add messenger 1 port
		container.Ports = append(container.Ports, corev1.ContainerPort{
			Name:          DefaultMsgr1PortName,
			ContainerPort: monConfig.Port,
			Protocol:      corev1.ProtocolTCP,
		})
	}

	if monConfig.Zone != "" {
		desiredLocation := fmt.Sprintf("%s=%s", c.getFailureDomainName(), monConfig.Zone)
		container.Args = append(container.Args, []string{"--set-crush-location", desiredLocation}...)
		if monConfig.Zone == c.getArbiterZone() {
			// remember the arbiter mon to be set later in the reconcile after the OSDs are configured
			c.arbiterMon = monConfig.DaemonName
		}
	}

	container = config.ConfigureStartupProbe(container, c.spec.HealthCheck.StartupProbe[cephv1.KeyMon])
	container = config.ConfigureLivenessProbe(container, c.spec.HealthCheck.LivenessProbe[cephv1.KeyMon])

	// If host networking is enabled, we don't need a bind addr that is different from the public addr
	if !monConfig.UseHostNetwork {
		// Opposite of the above, --public-bind-addr will *not* still advertise on the previous
		// port, which makes sense because this is the pod IP, which changes with every new pod.
		container.Args = append(container.Args, config.NewFlag("public-bind-addr", bindaddr))
	}

	if c.spec.Security.CephX.Daemon.KeyType != "" && client.Aes256kKeysSupported(c.ClusterInfo.CephVersion) {
		// if daemon keyType is set, it may be for a bootstrapping workaround which would require
		// Rook to tell mons at runtime to accept an old cipher type. Otherwise, Rook prefers to set
		// auth_allowed_ciphers via CLI commands after mons are running.
		allowedList := cephv1.KeyTypesListToArgString(cephv1.KnownCephxKeyTypes)
		logger.Infof("setting mon-auth-emergency-allowed-ciphers=%q on mons for cluster in namespace %q", allowedList, c.Namespace)
		container.Args = append(container.Args, config.NewFlag("mon-auth-emergency-allowed-ciphers", allowedList))
	}

	return container
}

// makeFloatingMonDeployment creates a Deployment for the floating mon defined in
// spec.Mon.FloatingMon.
func (c *Cluster) makeFloatingMonDeployment(monConfig *monConfig) (*apps.Deployment, error) {
	floating := c.spec.Mon.FloatingMon
	if floating.Name == "" {
		return nil, errors.New("floating mon name is not defined")
	}

	dataDirHostPath := c.spec.DataDirHostPath
	dataPathMap := config.NewStatefulDaemonDataPathMap(
		dataDirHostPath,
		dataDirRelativeHostPath(monConfig.DaemonName),
		config.MonType,
		monConfig.DaemonName,
		c.Namespace,
	)

	drbdParams, err := c.buildFloatingMonTemplateParams(floating, monConfig, dataPathMap, dataDirHostPath)
	if err != nil {
		return nil, errors.Wrap(err, "failed to build floating mon template params")
	}

	d, err := floatingMonTemplateToDeployment(monConfig.DaemonName, floatingMonDeploymentDrbdTemplatePath, drbdParams)
	if err != nil {
		return nil, errors.Wrap(err, "failed to load floating mon deployment template")
	}

	k8sutil.AddRookVersionLabelToDeployment(d)
	cephv1.GetMonAnnotations(c.spec.Annotations).ApplyToObjectMeta(&d.ObjectMeta)
	cephv1.GetMonLabels(c.spec.Labels).ApplyToObjectMeta(&d.ObjectMeta)
	if err := c.ownerInfo.SetControllerReference(d); err != nil {
		return nil, errors.Wrapf(err, "failed to set owner reference to floating mon deployment %q", d.Name)
	}

	monResources := cephv1.GetMonResources(c.spec.Resources)
	for i := range d.Spec.Template.Spec.Containers {
		switch d.Spec.Template.Spec.Containers[i].Name {
		case cephv1.ResourcesKeyMon:
			d.Spec.Template.Spec.Containers[i].Resources = monResources
		case "log-collector":
			d.Spec.Template.Spec.Containers[i].Resources = cephv1.GetLogCollectorResources(c.spec.Resources)
		case cephv1.ResourcesKeyFloatingMonShutDownApp:
			d.Spec.Template.Spec.Containers[i].Resources = cephv1.GetFloatingMonShutDownAppResources(c.spec.Resources)
		}
	}

	return d, nil
}

// buildFloatingMonTemplateParams builds the template parameters for the floating mon spec.
func (c *Cluster) buildFloatingMonTemplateParams(
	floating cephv1.FloatingMonSpec,
	monConfig *monConfig,
	dataPathMap *config.DataPathMap,
	dataDirHostPath string,
) (map[string]string, error) {
	p := make(map[string]string)

	if floating.ConfigMapName != "" {
		cm, err := c.context.Clientset.CoreV1().ConfigMaps(c.Namespace).Get(
			c.ClusterInfo.Context, floating.ConfigMapName, metav1.GetOptions{})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to get floating mon configmap %q", floating.ConfigMapName)
		}
		maps.Copy(p, cm.Data)
	}

	p["NAME"] = monConfig.DaemonName
	p["NAMESPACE"] = c.Namespace
	p["CLUSTER_NAME"] = c.ClusterInfo.NamespacedName().Name
	p["OPERATOR_NAMESPACE"] = os.Getenv(k8sutil.PodNamespaceEnvVar)
	p["ROOK_VERSION"] = rookversion.Version
	p["CEPH_VERSION"] = controller.GetCephVersionLabel(c.ClusterInfo.CephVersion)
	p["FSID"] = c.ClusterInfo.FSID
	p["CEPH_IMAGE"] = c.spec.CephVersion.Image
	p["IMAGE_PULL_POLICY"] = string(controller.GetContainerImagePullPolicy(c.spec.CephVersion.ImagePullPolicy))
	p["PUBLIC_IP"] = monConfig.PublicIP
	p["PRIORITY_CLASS_NAME"] = cephv1.GetMonPriorityClassName(c.spec.PriorityClassNames)
	p["HOST_DATA_DIR"] = dataPathMap.HostDataDir
	p["HOST_SOCKET_DIR"] = path.Join(dataDirHostPath, "exporter")
	p["HOST_LOG_DIR"] = dataPathMap.HostLogDir()
	p["HOST_CRASH_DIR"] = dataPathMap.HostCrashDir()
	p["CONTAINER_DATA_DIR"] = dataPathMap.ContainerDataDir
	p["ROOK_MSGR2"] = floatingMonMsgr2Value(&c.spec)
	p["PUBLIC_BIND_ADDR"] = floatingMonPublicBindAddr(monConfig.Port)

	return p, nil
}

// floatingMonPublicBindAddr returns the floating mon's --public-bind-addr value. As for the other
// mons, a bind addr without a port has ceph-mon listen on both the msgr1 and msgr2 ports, so a mon
// on the msgr2 port, which is how requireMsgr2 creates it, needs the port in its bind addr. The
// template sets no IP family, and Ceph accepts square brackets around an IPv4 addr as well as an
// IPv6 one.
func floatingMonPublicBindAddr(port int32) string {
	podIP := controller.ContainerEnvVarReference("ROOK_POD_IP")
	if port != DefaultMsgr2Port {
		return podIP
	}
	return fmt.Sprintf("[%s]:%d", podIP, DefaultMsgr2Port)
}

// floatingMonMsgr2Value returns the ROOK_MSGR2 env var value derived from the cluster network spec,
func floatingMonMsgr2Value(spec *cephv1.ClusterSpec) string {
	if spec.Network.Connections == nil {
		return ""
	}
	msgr2Required := spec.Network.Connections.RequireMsgr2
	encryptionEnabled := spec.Network.Connections.Encryption != nil && spec.Network.Connections.Encryption.Enabled
	compressionEnabled := spec.Network.Connections.Compression != nil && spec.Network.Connections.Compression.Enabled
	return fmt.Sprintf("msgr2_%t_encryption_%t_compression_%t", msgr2Required, encryptionEnabled, compressionEnabled)
}

// floatingMonTemplateToDeployment renders the floating mon YAML template and unmarshals it
func floatingMonTemplateToDeployment(name, templateData string, drbdParams map[string]string) (*apps.Deployment, error) {
	rendered, err := renderFloatingMonTemplate(name, templateData, drbdParams)
	if err != nil {
		return nil, err
	}
	var d apps.Deployment
	if err := yaml.Unmarshal(rendered, &d); err != nil {
		return nil, errors.Wrap(err, "failed to unmarshal floating mon deployment template")
	}
	return &d, nil
}

// renderFloatingMonTemplate executes the template with the given params map.
func renderFloatingMonTemplate(name, templateData string, drbdParams map[string]string) ([]byte, error) {
	var buf bytes.Buffer
	t, err := template.New(name).Parse(templateData)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to parse floating mon template %q", name)
	}
	if err := t.Execute(&buf, drbdParams); err != nil {
		return nil, errors.Wrapf(err, "failed to execute floating mon template %q", name)
	}
	return buf.Bytes(), nil
}

// ErrMonQuorumWait is the sentinel error wrapped by the error returned when a mon deployment
// update is deferred because not all the other mons are in quorum.
var ErrMonQuorumWait = errors.New("waiting for all the ceph monitors to be in quorum")

// UpdateCephDeploymentAndWait verifies a deployment can be stopped or continued. If a mon
// deployment update is deferred while waiting for the other mons to be in quorum, the returned
// error wraps monQuorumWaitErr.
func UpdateCephDeploymentAndWait(context *clusterd.Context, clusterInfo *client.ClusterInfo, deployment *apps.Deployment, daemonType, daemonName string, skipUpgradeChecks, continueUpgradeAfterChecksEvenIfNotHealthy bool) error {
	callback := func(action string) error {
		// At this point, we are in an upgrade
		if skipUpgradeChecks {
			log.NamespacedWarning(clusterInfo.Namespace, logger, "this is a Ceph upgrade, not performing upgrade checks because skipUpgradeChecks is %t", skipUpgradeChecks)
			return nil
		}

		log.NamespacedInfo(clusterInfo.Namespace, logger, "checking if we can %s the deployment %s", action, deployment.Name)
		if action == "stop" {
			// Updating a mon deployment restarts the mon pod. Wait to update it until all the
			// other mons are in quorum, since restarting a mon while another mon is out of
			// quorum could cause the quorum to be lost. The mon being updated is excluded from
			// the check because restarting a mon that is already out of quorum cannot further
			// reduce the quorum, and the update may be what allows the mon to rejoin.
			if daemonType == config.MonType {
				if err := allMonsInQuorum(context, clusterInfo, daemonName); err != nil {
					return errors.Wrapf(err, "not updating the mon deployment %q", deployment.Name)
				}
			}
			err := client.OkToStop(context, clusterInfo, deployment.Name, daemonType, daemonName)
			if err != nil {
				if continueUpgradeAfterChecksEvenIfNotHealthy {
					log.NamespacedInfo(clusterInfo.Namespace, logger, "The %s daemon %s is not ok-to-stop but 'continueUpgradeAfterChecksEvenIfNotHealthy' is true, so proceeding to stop...", daemonType, daemonName)
					return nil
				}
				return errors.Wrapf(err, "failed to check if we can %s the deployment %s", action, deployment.Name)
			}
		}

		if action == "continue" {
			err := client.OkToContinue(context, clusterInfo, deployment.Name, daemonType, daemonName)
			if err != nil {
				if continueUpgradeAfterChecksEvenIfNotHealthy {
					log.NamespacedInfo(clusterInfo.Namespace, logger, "The %s daemon %s is not ok-to-continue but 'continueUpgradeAfterChecksEvenIfNotHealthy' is true, so continuing...", daemonType, daemonName)
					return nil
				}
				return errors.Wrapf(err, "failed to check if we can %s the deployment %s", action, deployment.Name)
			}
		}

		return nil
	}

	return k8sutil.UpdateDeploymentAndWait(clusterInfo.Context, context, deployment, clusterInfo.Namespace, callback)
}

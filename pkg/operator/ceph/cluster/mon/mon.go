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

// Package mon provides methods for creating clusters of Ceph mons in Kubernetes, for monitoring the
// cluster's status, for taking corrective actions if the status is non-ideal, and for reporting
// mon cluster failures.
package mon

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/banzaicloud/k8s-objectmatcher/patch"
	"github.com/coreos/pkg/capnslog"
	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	cephutil "github.com/rook/rook/pkg/daemon/ceph/util"
	"github.com/rook/rook/pkg/operator/ceph/config"
	"github.com/rook/rook/pkg/operator/ceph/config/keyring"
	"github.com/rook/rook/pkg/operator/ceph/controller"
	"github.com/rook/rook/pkg/operator/ceph/csi"
	"github.com/rook/rook/pkg/operator/ceph/reporting"
	cephver "github.com/rook/rook/pkg/operator/ceph/version"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/rook/rook/pkg/util/log"
	apps "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
)

const (
	// endpointSliceNameIPv4 is the name of the endpointslice with IPv4 mon addresses
	endpointSliceNameIPv4 = "rook-ceph-active-mons-ipv4"
	// endpointSliceNameIPv6 is the name of the endpointslice with IPv6 mon addresses
	endpointSliceNameIPv6 = "rook-ceph-active-mons-ipv6"
	// EndpointConfigMapName is the name of the configmap with mon endpoints
	EndpointConfigMapName = "rook-ceph-mon-endpoints"
	// EndpointDataKey is the name of the key inside the mon configmap to get the endpoints
	EndpointDataKey = "data"
	// EndpointExternalMonsKey key in EndpointConfigMapName configmap containing IDs of external mons
	EndpointExternalMonsKey = "externalMons"
	// AppName is the name of the secret storing cluster mon.admin key, fsid and name
	AppName = "rook-ceph-mon"
	// FloatingMonAppName is the app label used for floating mon deployments
	FloatingMonAppName = "rook-ceph-floating-mon"
	//nolint:gosec // OperatorCreds is the name of the secret
	OperatorCreds  = "rook-ceph-operator-creds"
	monClusterAttr = "mon_cluster"

	// DefaultMonCount Default mon count for a cluster
	DefaultMonCount = 3

	// DefaultMsgr1Port is the default port Ceph mons use to communicate amongst themselves prior
	// to Ceph Nautilus.
	DefaultMsgr1Port int32 = 6789
	// DefaultMsgr2Port is the listening port of the messenger v2 protocol introduced in Ceph
	// Nautilus. In Nautilus and a few Ceph releases after, Ceph can use both v1 and v2 protocols.
	DefaultMsgr2Port int32 = 3300

	// DefaultMsgr1PortName is the name used for the Ceph msgr1 TCP port
	DefaultMsgr1PortName string = "tcp-msgr1"
	// DefaultMsgr2PortName is the name used for the Ceph msgr2 TCP port
	DefaultMsgr2PortName string = "tcp-msgr2"

	// minimum amount of memory in MB to run the pod
	cephMonPodMinimumMemory uint64 = 1024

	// default storage request size for ceph monitor pvc
	// https://docs.ceph.com/docs/master/start/hardware-recommendations/#monitors-and-managers-ceph-mon-and-ceph-mgr
	cephMonDefaultStorageRequest = "10Gi"

	// canary pod scheduling uses retry loops when cleaning up previous canary
	// pods and waiting for kubernetes scheduling to complete.
	canaryRetries           = 30
	canaryRetryDelaySeconds = 5

	DisasterProtectionFinalizerName = cephv1.CustomResourceGroup + "/disaster-protection"

	monCanaryLabelSelector = "app=rook-ceph-mon,mon_canary=true"
)

var (
	logger = capnslog.NewPackageLogger("github.com/rook/rook", "op-mon")

	// hook for tests to override
	waitForMonitorScheduling = realWaitForMonitorScheduling

	// relaxedStretchCrushWeightCheckVersion is the first Ceph release that allows
	// stretch mode to be configured with up to 10% CRUSH weight difference between
	// the two zones (ceph/ceph#66580, backported via ceph/ceph#67790 to tentacle v20.2.2).
	relaxedStretchCrushWeightCheckVersion = cephver.CephVersion{Major: 20, Minor: 2, Extra: 2}
)

// Cluster represents the Rook and environment configuration settings needed to set up Ceph mons.
type Cluster struct {
	ClusterInfo        *cephclient.ClusterInfo
	context            *clusterd.Context
	spec               cephv1.ClusterSpec
	Namespace          string
	Keyring            string
	rookImage          string
	orchestrationMutex sync.Mutex
	Port               int32
	maxMonID           int
	waitForStart       bool
	monTimeoutList     map[string]time.Time
	mapping            *controller.Mapping
	ownerInfo          *k8sutil.OwnerInfo
	isUpgrade          bool
	arbiterMon         string
	// list of mons to be failed over
	monsToFailover map[string]*monConfig
	// reference to the secret that stores mon key
	monKeySecretResourceVersion string
}

// monConfig for a single monitor
type monConfig struct {
	// ResourceName is the name given to the mon's Kubernetes resources in metadata
	ResourceName string
	// DaemonName is the name given to the mon daemon ("a", "b", "c", etc.)
	DaemonName string
	// PublicIP is the IP of the mon's service that the mon will receive connections on
	PublicIP string
	// Port is the port on which the mon will listen for connections
	Port int32
	// The zone used for a stretch cluster
	Zone string
	// The node where the mon is assigned
	NodeName string
	// DataPathMap is the mapping relationship between mon data stored on the host and mon data
	// stored in containers.
	DataPathMap *config.DataPathMap
	// Whether the mon is running with host networking. Must be detected separately
	// from the cephcluster host network setting. If the cluster setting changes,
	// each individual mon must keep running with the same network settings.
	UseHostNetwork bool
}

type SchedulingResult struct {
	Node             *corev1.Node
	CanaryDeployment *apps.Deployment
	CanaryPVC        string
}

// New creates an instance of a mon cluster
func New(ctx context.Context, clusterdContext *clusterd.Context, namespace string, spec cephv1.ClusterSpec, ownerInfo *k8sutil.OwnerInfo) *Cluster {
	return &Cluster{
		context:        clusterdContext,
		spec:           spec,
		Namespace:      namespace,
		maxMonID:       -1,
		waitForStart:   true,
		monTimeoutList: map[string]time.Time{},
		mapping: &controller.Mapping{
			Schedule: map[string]*controller.MonScheduleInfo{},
		},
		ownerInfo: ownerInfo,
		ClusterInfo: &cephclient.ClusterInfo{
			Context: ctx,
		},
		monsToFailover: map[string]*monConfig{},
	}
}

func (c *Cluster) MaxMonID() int {
	return c.maxMonID
}

// Start begins the process of running a cluster of Ceph mons.
func (c *Cluster) Start(clusterInfo *cephclient.ClusterInfo, rookImage string, cephVersion cephver.CephVersion, spec cephv1.ClusterSpec) (*cephclient.ClusterInfo, error) {
	// Only one goroutine can orchestrate the mons at a time
	c.acquireOrchestrationLock()
	defer c.releaseOrchestrationLock()

	clusterInfo.OwnerInfo = c.ownerInfo
	c.ClusterInfo = clusterInfo
	if c.ClusterInfo.Context == nil {
		panic("nil context")
	}
	c.rookImage = rookImage
	c.spec = spec

	// fail if we were instructed to deploy more than one mon on the same machine with host networking
	if c.spec.Network.IsHost() && c.spec.Mon.AllowMultiplePerNode && c.spec.Mon.Count > 1 {
		return nil, errors.Errorf("refusing to deploy %d monitors on the same host with host networking and allowMultiplePerNode is %t. only one monitor per node is allowed", c.spec.Mon.Count, c.spec.Mon.AllowMultiplePerNode)
	}

	// Validate pod's memory if specified
	err := controller.CheckPodMemory(cephv1.ResourcesKeyMon, cephv1.GetMonResources(c.spec.Resources), cephMonPodMinimumMemory)
	if err != nil {
		return nil, errors.Wrap(err, "failed to check pod memory")
	}

	log.NamespacedInfo(c.Namespace, logger, "start running mons")

	log.NamespacedDebug(c.Namespace, logger, "establishing ceph cluster info")
	if err := c.initClusterInfo(cephVersion, c.ClusterInfo.NamespacedName().Name); err != nil {
		return nil, errors.Wrap(err, "failed to initialize ceph cluster info")
	}

	log.NamespacedInfo(c.Namespace, logger, "targeting the mon count %d", c.spec.Mon.Count)

	// create the mons for a new cluster or ensure mons are running in an existing cluster
	return c.ClusterInfo, c.startMons(c.spec.Mon.Count)
}

func (c *Cluster) startMons(targetCount int) error {
	// init the mon config
	existingCount, mons, err := c.initMonConfig(targetCount)
	if err != nil {
		return errors.Wrap(err, "failed to init mon config")
	}

	monsToSkipReconcile, err := controller.GetDaemonsToSkipReconcile(c.ClusterInfo.Context, c.context, c.Namespace, config.MonType, AppName)
	if err != nil {
		return errors.Wrap(err, "failed to check for mons to skip reconcile")
	}

	// Assign the mons to nodes
	if err := c.assignMons(mons, monsToSkipReconcile); err != nil {
		return errors.Wrap(err, "failed to assign pods to mons")
	}

	// The centralized mon config database can only be used if there is at least one mon
	// operational. If we are starting mons, and one is already up, then there is a cluster already
	// created, and we can immediately set values in the config database. The goal is to set configs
	// only once and do it as early as possible in the mon orchestration.
	setConfigsNeedsRetry := false
	if existingCount > 0 {
		err := config.SetOrRemoveDefaultConfigs(c.context, c.ClusterInfo, c.spec)
		if err != nil {
			// If we fail here, it could be because the mons are not healthy, and this might be
			// fixed by updating the mon deployments. Instead of returning error here, log a
			// warning, and retry setting this later.
			setConfigsNeedsRetry = true
			log.NamespacedWarning(c.Namespace, logger, "failed to set Rook and/or user-defined Ceph config options before starting mons; will retry after starting mons. %v", err)
		}
	}

	if existingCount < len(mons) {
		// Start the new mons one at a time
		for i := existingCount; i < targetCount; i++ {
			if c.ClusterInfo.Context.Err() != nil {
				return c.ClusterInfo.Context.Err()
			}
			if err := c.ensureMonsRunning(mons, i, targetCount, true, monsToSkipReconcile); err != nil {
				return err
			}

			// If this is the first mon being created, we have to wait until it is created to set
			// values in the config database. Do this only when the existing count is zero so that
			// this is only done once when the cluster is created.
			if existingCount == 0 {
				err := config.SetOrRemoveDefaultConfigs(c.context, c.ClusterInfo, c.spec)
				if err != nil {
					return errors.Wrap(err, "failed to set Rook and/or user-defined Ceph config options after creating the first mon")
				}
			} else if setConfigsNeedsRetry && i == existingCount {
				// Or if we need to retry, only do this when we are on the first iteration of the
				// loop. This could be in the same if statement as above, but separate it to get a
				// different error message.
				err := config.SetOrRemoveDefaultConfigs(c.context, c.ClusterInfo, c.spec)
				if err != nil {
					return errors.Wrap(err, "failed to set Rook and/or user-defined Ceph config options after updating the existing mons")
				}
			}
		}
	} else {
		// Ensure all the expected mon deployments exist, but don't require full quorum to continue
		lastMonIndex := len(mons) - 1
		if err := c.ensureMonsRunning(mons, lastMonIndex, targetCount, false, monsToSkipReconcile); err != nil {
			return err
		}

		if setConfigsNeedsRetry {
			err := config.SetOrRemoveDefaultConfigs(c.context, c.ClusterInfo, c.spec)
			if err != nil {
				return errors.Wrap(err, "failed to set Rook and/or user-defined Ceph config options after forcefully updating the existing mons")
			}
		}
	}

	// apply network settings after mons have been created b/c they are set in the mon k-v store
	if err := controller.ApplyCephNetworkSettings(c.ClusterInfo.Context, c.rookImage, c.context, &c.spec, c.ClusterInfo); err != nil {
		return errors.Wrap(err, "failed to apply ceph network settings")
	}

	if c.spec.IsStretchCluster() {
		if err := c.configureStretchCluster(mons); err != nil {
			return errors.Wrap(err, "failed to configure stretch mons")
		}
	}

	log.NamespacedDebug(c.Namespace, logger, "mon endpoints used are: %s", flattenMonEndpoints(c.ClusterInfo.AllMonitors()))

	// reconcile mon PDB
	if _, err := c.reconcileMonPDB(); err != nil {
		return errors.Wrap(err, "failed to reconcile mon PDB")
	}

	// Check if there are orphaned mon resources that should be cleaned up at the end of a reconcile.
	// There may be orphaned resources if a mon failover was aborted.
	c.removeOrphanMonResources()

	return nil
}

// isFloatingMon returns true if the given mon name is the floating mon defined
// in the CephCluster spec.
func isFloatingMon(c *Cluster, name string) bool {
	return c.spec.Mon.FloatingMon.Name != "" && name == c.spec.Mon.FloatingMon.Name
}

func (c *Cluster) configureStretchCluster(mons []*monConfig) error {
	// Enable the mon connectivity strategy, but only if stretch mode is not already enabled.
	// Ceph Squid rejects any attempt to change the election strategy once stretch mode is
	// enabled, so calling this unconditionally on every reconcile breaks already-stretched
	// clusters after a Reef->Squid upgrade. If we can't determine the current state, skip
	// the change and requeue rather than risk hitting that same rejection.
	monDump, err := cephclient.GetMonDump(c.context, c.ClusterInfo)
	if err != nil {
		return errors.Wrap(err, "failed to get mon dump to determine current stretch mode state")
	}
	if !monDump.StretchMode {
		if err := cephclient.EnableStretchElectionStrategy(c.context, c.ClusterInfo); err != nil {
			return errors.Wrap(err, "failed to enable stretch cluster")
		}
	}

	// Create the default crush rule for stretch clusters, that by default will also apply to all pools
	if err := cephclient.CreateDefaultStretchCrushRule(c.context, c.ClusterInfo, &c.spec, c.getFailureDomainName()); err != nil {
		return errors.Wrap(err, "failed to create default stretch rule")
	}

	return nil
}

func (c *Cluster) getArbiterZone() string {
	if !c.spec.IsStretchCluster() {
		return ""
	}

	for _, zone := range c.spec.Mon.StretchCluster.Zones {
		if zone.Arbiter {
			return zone.Name
		}
	}
	return ""
}

func (c *Cluster) isArbiterZone(zone string) bool {
	if !c.spec.IsStretchCluster() {
		return false
	}
	return c.getArbiterZone() == zone
}

func (c *Cluster) ConfigureArbiter() error {
	if c.arbiterMon == "" {
		return errors.New("arbiter not specified for the stretch cluster")
	}

	monDump, err := cephclient.GetMonDump(c.context, c.ClusterInfo)
	if err != nil {
		log.NamespacedWarning(c.Namespace, logger, "attempting to enable arbiter after failed to detect if already enabled. %v", err)
	} else if monDump.StretchMode {
		if monDump.TiebreakerMon == c.arbiterMon {
			log.NamespacedInfo(c.Namespace, logger, "stretch mode is already enabled with tiebreaker %q", c.arbiterMon)
			return nil
		}
		// Set the new mon tiebreaker
		log.NamespacedInfo(c.Namespace, logger, "updating tiebreaker mon from %q to %q", monDump.TiebreakerMon, c.arbiterMon)
		if err := cephclient.SetNewTiebreaker(c.context, c.ClusterInfo, c.arbiterMon); err != nil {
			return errors.Wrap(err, "failed to set new mon tiebreaker")
		}
		return nil
	}

	// Wait for the CRUSH map to have at least two zones
	// The timeout is relatively short since the operator will requeue the reconcile
	// and try again at a higher level if not yet found
	failureDomain := c.getFailureDomainName()
	log.NamespacedInfo(c.Namespace, logger, "enabling stretch mode... waiting for two failure domains of type %q to be found in the CRUSH map after OSD initialization", failureDomain)
	pollInterval := 5 * time.Second
	totalWaitTime := 2 * time.Minute
	err = wait.PollUntilContextTimeout(c.ClusterInfo.Context, pollInterval, totalWaitTime, true, func(ctx context.Context) (bool, error) {
		return c.readyToConfigureArbiter(true)
	})
	if err != nil {
		return errors.Wrapf(err, "failed to find two failure domains %q in the CRUSH map", failureDomain)
	}

	// Before entering stretch mode, we must create at least one pool based on the default stretch rule
	// Wait for the .mgr pool to be created, which we expect is defined as a CephBlockPool
	// We may be able to remove this code waiting for the pool once this is in the ceph release:
	//  https://github.com/ceph/ceph/pull/61371
	log.NamespacedInfo(c.Namespace, logger, "enabling stretch mode... waiting for the builtin .mgr pool to be created")
	err = wait.PollUntilContextTimeout(c.ClusterInfo.Context, pollInterval, totalWaitTime, true, func(ctx context.Context) (bool, error) {
		return c.builtinMgrPoolExists(), nil
	})
	if err != nil {
		return errors.Wrapf(err, "failed to wait for .mgr pool to be created before setting the stretch tiebreaker")
	}

	// Set the mon tiebreaker
	if err := cephclient.SetMonStretchTiebreaker(c.context, c.ClusterInfo, c.arbiterMon, failureDomain); err != nil {
		return errors.Wrap(err, "failed to set mon tiebreaker")
	}

	return nil
}

func (c *Cluster) builtinMgrPoolExists() bool {
	_, err := cephclient.GetPoolDetails(c.context, c.ClusterInfo, ".mgr")

	// If the call fails, either the pool does not exist or else there is some Ceph error.
	// Either way, we want to wait for confirmation of the pool existing.
	return err == nil
}

func (c *Cluster) readyToConfigureArbiter(checkOSDPods bool) (bool, error) {
	failureDomain := c.getFailureDomainName()

	if checkOSDPods {
		// Wait for the OSD pods to be running
		// can't use osd.AppName due to a circular dependency
		allRunning, err := k8sutil.PodsWithLabelAreAllRunning(c.ClusterInfo.Context, c.context.Clientset, c.Namespace, fmt.Sprintf("%s=rook-ceph-osd", k8sutil.AppAttr))
		if err != nil {
			return false, errors.Wrap(err, "failed to check whether all osds are running before enabling the arbiter")
		}
		if !allRunning {
			log.NamespacedInfo(c.Namespace, logger, "waiting for all OSD pods to be in running state")
			return false, nil
		}
	}

	crushMap, err := cephclient.GetCrushMap(c.context, c.ClusterInfo)
	if err != nil {
		return false, errors.Wrap(err, "failed to get crush map")
	}

	// Check if the crush rule already exists
	zoneCount := 0
	zoneWeight := -1
	for _, bucket := range crushMap.Buckets {
		if bucket.TypeName == failureDomain {
			// skip zones specific to device classes
			if strings.Index(bucket.Name, "~") > 0 {
				log.NamespacedDebug(c.Namespace, logger, "skipping device class bucket %q", bucket.Name)
				continue
			}
			log.NamespacedInfo(c.Namespace, logger, "found %s %q in CRUSH map with weight %d", failureDomain, bucket.Name, bucket.Weight)
			zoneCount++

			if zoneWeight == -1 {
				// found the first matching bucket
				zoneWeight = bucket.Weight
			} else if zoneWeight != bucket.Weight {
				// Ceph relaxed this check in ceph/ceph#66580 to allow up to 10% difference.
				// The relaxed check is in Umbrella (v21+) and was backported to tentacle
				// (ceph/ceph#67790, first appearing in v20.2.2). The squid backport
				// (ceph/ceph#67789) is still pending and will be gated here once it lands.
				if c.ClusterInfo.CephVersion.IsAtLeast(relaxedStretchCrushWeightCheckVersion) && crushWeightsBalanced(zoneWeight, bucket.Weight) {
					log.NamespacedInfo(c.Namespace, logger, "found failure domains with different weights (%d vs %d) but within 10%% tolerance", zoneWeight, bucket.Weight)
				} else {
					log.NamespacedInfo(c.Namespace, logger, "found failure domains that have different weights (%d vs %d)", zoneWeight, bucket.Weight)
					return false, nil
				}
			}
		}
	}
	if zoneCount < 2 {
		// keep waiting to see if more zones will be created
		return false, nil
	}
	if zoneCount > 2 {
		return false, fmt.Errorf("cannot configure stretch cluster with more than 2 failure domains, and found %d of type %q", zoneCount, failureDomain)
	}
	log.NamespacedInfo(c.Namespace, logger, "found two expected failure domains %q for the stretch cluster", failureDomain)
	return true, nil
}

// crushWeightsBalanced returns true if two CRUSH bucket weights are within 10% of each other.
// This matches Ceph's mon_stretch_max_bucket_weight_delta default.
func crushWeightsBalanced(a, b int) bool {
	if a == b {
		return true
	}
	maxWeight := max(b, a)
	if maxWeight == 0 {
		return false
	}
	diff := a - b
	if diff < 0 {
		diff = -diff
	}
	return float64(diff)/float64(maxWeight) <= 0.1
}

// ensureMonsRunning is called in two scenarios:
//  1. To create a new mon and wait for it to join quorum (requireAllInQuorum = true). This method will be called multiple times
//     to add a mon until we have reached the desired number of mons.
//  2. To check that the majority of existing mons are in quorum. It is ok if not all mons are in quorum. (requireAllInQuorum = false)
//     This is needed when the operator is restarted and all mons may not be up or in quorum.
func (c *Cluster) ensureMonsRunning(mons []*monConfig, i, targetCount int, requireAllInQuorum bool, monsToSkipReconcile sets.Set[string]) error {
	if requireAllInQuorum {
		log.NamespacedInfo(c.Namespace, logger, "creating mon %s", mons[i].DaemonName)
	} else {
		log.NamespacedInfo(c.Namespace, logger, "checking for basic quorum with existing mons")
	}

	// Calculate how many mons we expected to exist after this method is completed.
	// If we are adding a new mon, we expect one more than currently exist.
	// If we haven't created all the desired mons already, we will be adding a new one with this iteration
	expectedMonCount := len(c.ClusterInfo.InternalMonitors)
	if expectedMonCount < targetCount {
		expectedMonCount++
	}

	// Init the mon IPs
	if err := c.initMonIPs(mons[0:expectedMonCount]); err != nil {
		return errors.Wrap(err, "failed to init mon services")
	}

	// save the mon config after we have "initiated the IPs"
	if err := c.saveMonConfig(); err != nil {
		return errors.Wrap(err, "failed to save mons")
	}

	// Start the deployment
	if err := c.startDeployments(mons[0:expectedMonCount], requireAllInQuorum, monsToSkipReconcile); err != nil {
		return errors.Wrap(err, "failed to start mon pods")
	}

	return nil
}

// initClusterInfo retrieves the ceph cluster info if it already exists.
// If a new cluster, create new keys.
func (c *Cluster) initClusterInfo(cephVersion cephver.CephVersion, clusterName string) error {
	var err error

	context := c.ClusterInfo.Context
	// get the cluster info from secret
	c.ClusterInfo, c.maxMonID, c.mapping, err = controller.CreateOrLoadClusterInfo(c.context, context, c.Namespace, c.ownerInfo, &cephVersion, &c.spec)
	if err != nil {
		return errors.Wrap(err, "failed to get cluster info")
	}

	err = keyring.ApplyClusterMetadataToSecret(c.ClusterInfo, AppName, c.context, c.spec.Annotations)
	if err != nil {
		return errors.Wrap(err, "failed to apply annotation")
	}

	c.ClusterInfo.CephVersion = cephVersion
	c.ClusterInfo.OwnerInfo = c.ownerInfo
	c.ClusterInfo.Context = context
	c.ClusterInfo.SetName(clusterName)

	// save cluster monitor config
	if err = c.saveMonConfig(); err != nil {
		return errors.Wrap(err, "failed to save mons")
	}

	k := keyring.GetSecretStore(c.context, c.ClusterInfo, c.ownerInfo)
	// store the keyring which all mons share
	secretResourceVersion, err := k.CreateOrUpdate(keyringStoreName, c.genMonSharedKeyring())
	if err != nil {
		return errors.Wrap(err, "failed to save mon keyring secret")
	}
	c.monKeySecretResourceVersion = secretResourceVersion

	// also store the admin keyring for other daemons that might need it during init
	if err := k.Admin().CreateOrUpdate(c.ClusterInfo, c.context, c.spec.Annotations); err != nil {
		return errors.Wrap(err, "failed to save admin keyring secret")
	}

	return nil
}

func (c *Cluster) initMonConfig(size int) (int, []*monConfig, error) {
	// initialize the mon pod info for mons that have been previously created
	mons := c.clusterInfoToMonConfig()

	// initialize mon info if we don't have enough mons (at first startup)
	existingCount := len(c.ClusterInfo.InternalMonitors)
	for i := len(c.ClusterInfo.InternalMonitors); i < size; i++ {
		c.maxMonID++
		zone, err := c.findAvailableZone(mons)
		if err != nil {
			return existingCount, mons, errors.Wrap(err, "zone not available")
		}
		mons = append(mons, c.newMonConfig(c.maxMonID, zone))
	}

	return existingCount, mons, nil
}

func (c *Cluster) clusterInfoToMonConfig() []*monConfig {
	return c.clusterInfoToMonConfigWithExclude("")
}

func (c *Cluster) clusterInfoToMonConfigWithExclude(excludedMon string) []*monConfig {
	mons := []*monConfig{}
	for _, monitor := range c.ClusterInfo.InternalMonitors {
		if monitor.Name == excludedMon {
			// Skip a mon if it is being failed over
			continue
		}
		var zone string
		var nodeName string
		isHostNetwork := false
		monPublicIP := cephutil.GetIPFromEndpoint(monitor.Endpoint)
		schedule := c.mapping.Schedule[monitor.Name]
		if schedule != nil {
			zone = schedule.Zone
			nodeName = schedule.Name
			if schedule.Address == monPublicIP {
				isHostNetwork = true
			}
		}
		log.NamespacedDebug(c.Namespace, logger, "Host network for mon %q is %t", monitor.Name, isHostNetwork)

		mons = append(mons, &monConfig{
			ResourceName:   resourceName(monitor.Name),
			DaemonName:     monitor.Name,
			Port:           cephutil.GetPortFromEndpoint(monitor.Endpoint),
			PublicIP:       monPublicIP,
			Zone:           zone,
			NodeName:       nodeName,
			DataPathMap:    config.NewStatefulDaemonDataPathMap(c.spec.DataDirHostPath, dataDirRelativeHostPath(monitor.Name), config.MonType, monitor.Name, c.Namespace),
			UseHostNetwork: isHostNetwork,
		})
	}
	return mons
}

func (c *Cluster) newMonConfig(monID int, zone string) *monConfig {
	daemonName := k8sutil.IndexToName(monID)
	defaultPort := DefaultMsgr1Port
	if c.spec.RequireMsgr2() {
		defaultPort = DefaultMsgr2Port
	}

	return &monConfig{
		ResourceName:   resourceName(daemonName),
		DaemonName:     daemonName,
		Port:           defaultPort,
		Zone:           zone,
		UseHostNetwork: c.spec.Network.IsHost(),
		DataPathMap: config.NewStatefulDaemonDataPathMap(
			c.spec.DataDirHostPath, dataDirRelativeHostPath(daemonName), config.MonType, daemonName, c.Namespace),
	}
}

func (c *Cluster) findAvailableZone(mons []*monConfig) (string, error) {
	if !c.spec.ZonesRequired() {
		return "", nil
	}

	// Build the count of current mons per zone
	zoneCount := map[string]int{}
	for _, m := range mons {
		if m.Zone == "" {
			return "", errors.Errorf("zone not found on mon %q", m.DaemonName)
		}
		zoneCount[m.Zone]++
	}

	var zones []cephv1.MonZoneSpec
	if c.spec.IsStretchCluster() {
		zones = c.spec.Mon.StretchCluster.Zones
	} else {
		zones = c.spec.Mon.Zones
	}

	// Find a zone in the stretch cluster that still needs an assignment
	for _, zone := range zones {
		count, ok := zoneCount[zone.Name]
		if !ok {
			// The zone isn't currently assigned to any mon, so return it
			return zone.Name, nil
		}
		if c.spec.IsStretchCluster() && c.spec.Mon.Count == 5 && count == 1 && !zone.Arbiter {
			// The zone only has 1 mon assigned, but needs 2 mons since it is not the arbiter
			return zone.Name, nil
		}
	}
	return "", errors.New("A zone is not available to assign a new mon")
}

// resourceName ensures the mon name has the rook-ceph-mon prefix
func resourceName(name string) string {
	if strings.HasPrefix(name, AppName) {
		return name
	}
	return fmt.Sprintf("%s-%s", AppName, name)
}

// scheduleMonitor selects a node for a monitor deployment.
// see startMon() and design/ceph/ceph-mon-pv.md for additional details.
func scheduleMonitor(c *Cluster, mon *monConfig) (*apps.Deployment, error) {
	// build the canary deployment.
	d, err := c.makeDeployment(mon, true)
	if err != nil {
		return nil, err
	}
	d.Name += "-canary"
	d.Spec.Template.ObjectMeta.Name += "-canary"

	// the canary and real monitor deployments will mount the same storage. to
	// avoid issues with the real deployment, the canary should be careful not
	// to modify the storage by instead running an innocuous command.
	d.Spec.Template.Spec.InitContainers = []corev1.Container{}
	monContainer, err := k8sutil.GetContainerByName(d.Spec.Template.Spec.Containers, monContainerName)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to find %q container in mon canary deployment", monContainerName)
	}
	monContainer.Image = c.rookImage
	// As PID 1, sleep will not capture the SIGTERM signal, so use a bash
	// trap to exit cleanly and quickly when the pod is deleted.
	monContainer.Command = []string{
		"/bin/bash",
		"-c",
		`trap 'exit' SIGTERM
         while true; do sleep 1; done`,
	}

	// remove the startup and liveness probes on the canary pod
	monContainer.StartupProbe = nil
	monContainer.LivenessProbe = nil

	// setup affinity settings for pod scheduling
	p := c.getMonPlacement(mon.Zone)
	p.ApplyToPodSpec(&d.Spec.Template.Spec)
	k8sutil.SetNodeAntiAffinityForPod(&d.Spec.Template.Spec, requiredDuringScheduling(&c.spec), k8sutil.LabelHostname(),
		map[string]string{k8sutil.AppAttr: AppName}, nil)

	// setup storage on the canary since scheduling will be affected when
	// monitors are configured to use persistent volumes. the pvcName is set to
	// the non-empty name of the PVC only when the PVC is created as a result of
	// this call to the scheduler.
	if c.monVolumeClaimTemplate(mon) == nil {
		d.Spec.Template.Spec.Volumes = append(d.Spec.Template.Spec.Volumes,
			controller.DaemonVolumesDataHostPath(mon.DataPathMap)...)
	} else {
		// the pvc that is created here won't be deleted: it will be reattached
		// to the real monitor deployment.
		pvc, err := c.makeDeploymentPVC(mon, true)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to make monitor %s pvc", d.Name)
		}

		_, err = c.context.Clientset.CoreV1().PersistentVolumeClaims(c.Namespace).Create(c.ClusterInfo.Context, pvc, metav1.CreateOptions{})
		if err == nil {
			log.NamespacedInfo(c.Namespace, logger, "created canary monitor %s pvc %s", d.Name, pvc.Name)
		} else {
			if kerrors.IsAlreadyExists(err) {
				log.NamespacedDebug(c.Namespace, logger, "creating mon %s pvc %s: already exists.", d.Name, pvc.Name)
			} else {
				return nil, errors.Wrapf(err, "failed to create mon %s pvc %s", d.Name, pvc.Name)
			}
		}

		d.Spec.Template.Spec.Volumes = append(d.Spec.Template.Spec.Volumes,
			controller.DaemonVolumesDataPVC(mon.ResourceName))
		controller.AddVolumeMountSubPath(&d.Spec.Template.Spec, "ceph-daemon-data")
	}

	// spin up the canary deployment. if it exists, delete it first, since if it
	// already exists it may have been scheduled with a different crd config.
	createdDeployment := false
	for range canaryRetries {
		if c.ClusterInfo.Context.Err() != nil {
			return nil, c.ClusterInfo.Context.Err()
		}
		_, err := c.context.Clientset.AppsV1().Deployments(c.Namespace).Create(c.ClusterInfo.Context, d, metav1.CreateOptions{})
		if err == nil {
			createdDeployment = true
			log.NamespacedInfo(c.Namespace, logger, "created canary deployment %s", d.Name)
			break
		} else if kerrors.IsAlreadyExists(err) {
			if err := k8sutil.DeleteDeployment(c.ClusterInfo.Context, c.context.Clientset, c.Namespace, d.Name); err != nil {
				return nil, errors.Wrapf(err, "failed to delete canary deployment %s", d.Name)
			}
			log.NamespacedInfo(c.Namespace, logger, "deleted existing canary deployment %s", d.Name)
			time.Sleep(time.Second * canaryRetryDelaySeconds)
		} else {
			return nil, errors.Wrapf(err, "failed to create canary monitor deployment %s", d.Name)
		}
	}

	// failed after retrying
	if !createdDeployment {
		return nil, errors.Errorf("failed to create canary deployment %s", d.Name)
	}

	// caller should arrange for the deployment to be removed
	return d, nil
}

// getMonPlacement returns the placement for the MON service
func (c *Cluster) getMonPlacement(zone string) cephv1.Placement {
	// If the mon is the arbiter in a stretch cluster and its placement is specified, return it
	// without merging with the "all" placement so it can be handled separately from all other daemons
	if c.isArbiterZone(zone) {
		p := cephv1.GetArbiterPlacement(c.spec.Placement)
		noPlacement := cephv1.Placement{}
		if !reflect.DeepEqual(p, noPlacement) {
			// If the arbiter placement was specified, go ahead and use it.
			return p
		}
	}
	// If not the arbiter, or the arbiter placement is not specified, fall back to the same placement used for other mons
	return cephv1.GetMonPlacement(c.spec.Placement)
}

func realWaitForMonitorScheduling(c *Cluster, d *apps.Deployment) (SchedulingResult, error) {
	// target node decision, and deployment/pvc to cleanup
	result := SchedulingResult{}

	// wait for the scheduler to make a placement decision
	for i := range canaryRetries {
		if c.ClusterInfo.Context.Err() != nil {
			return result, c.ClusterInfo.Context.Err()
		}
		if i > 0 {
			time.Sleep(time.Second * canaryRetryDelaySeconds)
		}

		listOptions := metav1.ListOptions{
			LabelSelector: labels.Set(d.Spec.Selector.MatchLabels).String(),
		}

		pods, err := c.context.Clientset.CoreV1().Pods(c.Namespace).List(c.ClusterInfo.Context, listOptions)
		if err != nil {
			return result, errors.Wrapf(err, "failed to list canary pods %s", d.Name)
		}

		if len(pods.Items) == 0 {
			log.NamespacedInfo(c.Namespace, logger, "waiting for canary pod creation %s", d.Name)
			continue
		}

		pod := pods.Items[0]
		if pod.Spec.NodeName == "" {
			log.NamespacedDebug(c.Namespace, logger, "monitor %s canary pod %s not yet scheduled", d.Name, pod.Name)
			continue
		}

		node, err := c.context.Clientset.CoreV1().Nodes().Get(c.ClusterInfo.Context, pod.Spec.NodeName, metav1.GetOptions{})
		if err != nil {
			return result, errors.Wrapf(err, "failed to get node %s", pod.Spec.NodeName)
		}

		result.Node = node
		log.NamespacedInfo(c.Namespace, logger, "canary monitor deployment %s scheduled to %s", d.Name, node.Name)
		return result, nil
	}

	return result, errors.New("failed to schedule canary pod(s)")
}

func (c *Cluster) initMonIPs(mons []*monConfig) error {
	for _, m := range mons {
		if c.ClusterInfo.Context.Err() != nil {
			return c.ClusterInfo.Context.Err()
		}
		if m.UseHostNetwork {
			log.NamespacedInfo(c.Namespace, logger, "setting mon %q endpoints for hostnetwork mode", m.DaemonName)
			node, ok := c.mapping.Schedule[m.DaemonName]
			if !ok || node == nil {
				return errors.Errorf("failed to find node for mon %q in assignment map", m.DaemonName)
			}
			m.PublicIP = node.Address
		} else {
			monService, err := c.createService(m)
			if err != nil {
				return errors.Wrap(err, "failed to create mon service")
			}
			// update PublicIP with clusterIP or exportedIP only when creating mons for the first time
			if m.PublicIP == "" {
				if c.spec.Network.MultiClusterService.Enabled {
					exportedIP, err := c.exportService(monService, m.DaemonName)
					if err != nil {
						return errors.Wrapf(err, "failed to export service %q", monService.Name)
					}
					log.NamespacedInfo(c.Namespace, logger, "mon %q exported IP is %s", m.DaemonName, exportedIP)
					m.PublicIP = exportedIP
				} else {
					m.PublicIP = monService.Spec.ClusterIP
				}
			}
		}
		c.ClusterInfo.InternalMonitors[m.DaemonName] = cephclient.NewMonInfo(m.DaemonName, m.PublicIP, m.Port)
	}

	return nil
}

// Delete mon canary deployments (and associated PVCs) using deployment labels
// to select this kind of temporary deployment
func (c *Cluster) removeCanaryDeployments(labelSelector string) {
	canaryDeployments, err := k8sutil.GetDeployments(c.ClusterInfo.Context, c.context.Clientset, c.Namespace, labelSelector)
	if err != nil {
		log.NamespacedWarning(c.Namespace, logger, "failed to get the list of monitor canary deployments. %v", err)
		return
	}

	// Delete the canary mons
	for _, canary := range canaryDeployments.Items {
		log.NamespacedInfo(c.Namespace, logger, "cleaning up canary monitor deployment %q", canary.Name)
		if err := k8sutil.DeleteDeployment(c.ClusterInfo.Context, c.context.Clientset, c.Namespace, canary.Name); err != nil {
			log.NamespacedWarning(c.Namespace, logger, "failed to delete canary monitor deployment %q. %v", canary.Name, err)
		}
	}
}

func (c *Cluster) assignMons(mons []*monConfig, monsToSkipReconcile sets.Set[string]) error {
	// when monitors are scheduling below by invoking scheduleMonitor() a canary
	// deployment and optional canary PVC are created. In order for the
	// anti-affinity rules to be effective, we leave the canary pods in place
	// until all of the canaries have been scheduled. Only after the
	// monitor/node assignment process is complete are the canary deployments
	// and pvcs removed here. In case multiClusterService is enabled, skip deletion
	// of the canary mons until the service is exported because nslookup of the
	// exported service fqdn will require the mon pod to be running.

	if !c.spec.Network.MultiClusterService.Enabled {
		defer c.removeCanaryDeployments(monCanaryLabelSelector)
	}

	var monSchedulingWait sync.WaitGroup
	var resultLock sync.Mutex
	failedMonSchedule := false

	// ensure that all monitors have either (1) a node assignment that will be
	// enforced using a node selector, or (2) configuration permits k8s to handle
	// scheduling for the monitor.
	for _, mon := range mons {
		// No need to create canary pod and pvc for floating mon
		if isFloatingMon(c, mon.DaemonName) {
			log.NamespacedDebug(c.Namespace, logger, "skipping scheduling for floating mon %q", mon.DaemonName)
			continue
		}

		if c.ClusterInfo.Context.Err() != nil {
			return c.ClusterInfo.Context.Err()
		}
		// scheduling for this monitor has already been completed. Guard the read
		// with resultLock since previously-spawned goroutines write to the map
		// concurrently below.
		resultLock.Lock()
		_, alreadyScheduled := c.mapping.Schedule[mon.DaemonName]
		resultLock.Unlock()
		if alreadyScheduled {
			log.NamespacedDebug(c.Namespace, logger, "mon %s already scheduled", mon.DaemonName)
			continue
		}
		// skip the mon if it is marked to skip reconcile
		if monsToSkipReconcile.Has(mon.DaemonName) {
			log.NamespacedInfo(c.Namespace, logger, "skipping scheduling for mon %q since marked to skip reconcile", mon.DaemonName)
			continue
		}

		// determine a placement for the monitor. note that this scheduling is
		// performed even when a node selector is not required. this may be
		// non-optimal, but it is convenient to catch some failures early,
		// before a decision is stored in the node mapping.
		deployment, err := scheduleMonitor(c, mon)
		if err != nil {
			return errors.Wrap(err, "failed to schedule monitor")
		}

		// start waiting for the deployment
		monSchedulingWait.Add(1)

		go func(deployment *apps.Deployment, mon *monConfig) {
			// signal that the mon is done scheduling
			defer monSchedulingWait.Done()

			result, err := waitForMonitorScheduling(c, deployment)
			if err != nil {
				log.NamespacedError(c.Namespace, logger, "failed to schedule mon %q. %v", mon.DaemonName, err)
				resultLock.Lock()
				failedMonSchedule = true
				resultLock.Unlock()
				return
			}

			nodeChoice := result.Node
			if nodeChoice == nil {
				log.NamespacedError(c.Namespace, logger, "failed to schedule monitor %q", mon.DaemonName)
				resultLock.Lock()
				failedMonSchedule = true
				resultLock.Unlock()
				return
			}

			// store nil in the node mapping to indicate that an explicit node
			// placement is not being made. otherwise, the node choice will map
			// directly to a node selector on the monitor pod.
			var schedule *controller.MonScheduleInfo
			if c.spec.Network.IsHost() || c.monVolumeClaimTemplate(mon) == nil {
				log.NamespacedInfo(c.Namespace, logger, "mon %s assigned to node %s", mon.DaemonName, nodeChoice.Name)
				schedule, err = getNodeInfoFromNode(*nodeChoice)
				if err != nil {
					log.NamespacedError(c.Namespace, logger, "failed to get node info for node %q. %v", nodeChoice.Name, err)
					resultLock.Lock()
					failedMonSchedule = true
					resultLock.Unlock()
					return
				}
			} else {
				log.NamespacedInfo(c.Namespace, logger, "mon %q placement using native scheduler", mon.DaemonName)
			}
			if c.spec.ZonesRequired() {
				if schedule == nil {
					schedule = &controller.MonScheduleInfo{}
				}
				log.NamespacedInfo(c.Namespace, logger, "mon %q is assigned to zone %q", mon.DaemonName, mon.Zone)
				schedule.Zone = mon.Zone
			}

			// protect against multiple goroutines updating the status at the same time
			resultLock.Lock()
			c.mapping.Schedule[mon.DaemonName] = schedule
			resultLock.Unlock()
		}(deployment, mon)
	}

	monSchedulingWait.Wait()
	if failedMonSchedule {
		return errors.New("failed to schedule mons")
	}

	log.NamespacedDebug(c.Namespace, logger, "mons have been scheduled")
	return nil
}

func (c *Cluster) monVolumeClaimTemplate(mon *monConfig) *corev1.PersistentVolumeClaim {
	if c.spec.ZonesRequired() {
		// If a stretch cluster, a zone can override the template from the default.

		var zones []cephv1.MonZoneSpec
		if c.spec.IsStretchCluster() {
			zones = c.spec.Mon.StretchCluster.Zones
		} else {
			zones = c.spec.Mon.Zones
		}
		for _, zone := range zones {
			if zone.Name == mon.Zone {
				if zone.VolumeClaimTemplate != nil {
					// Found an override for the volume claim template in the zone
					return zone.VolumeClaimTemplate.ToPVC()
				}
				break
			}
		}
	}

	// Return the default template since one wasn't found in the zone or zone was not specified
	return c.spec.Mon.VolumeClaimTemplate.ToPVC()
}

func (c *Cluster) startDeployments(mons []*monConfig, requireAllInQuorum bool, monsToSkipDeployment sets.Set[string]) error {
	if len(mons) == 0 {
		return errors.New("cannot start 0 mons")
	}

	// If all the mon deployments don't exist, allow the mon deployments to all be started without checking for quorum.
	// This will be the case where:
	// 1) New clusters where we are starting one deployment at a time. We only need to check for quorum once when we add a new mon.
	// 2) Clusters being restored where no mon deployments are running. We need to start all the deployments before checking quorum.
	onlyCheckQuorumOnce := false
	deployments, err := c.context.Clientset.AppsV1().Deployments(c.Namespace).List(c.ClusterInfo.Context, metav1.ListOptions{LabelSelector: fmt.Sprintf("app=%s", AppName)})
	if err != nil {
		if kerrors.IsNotFound(err) {
			log.NamespacedInfo(c.Namespace, logger, "0 of %d expected mon deployments exist. creating new deployment(s).", len(mons))
			onlyCheckQuorumOnce = true
		} else {
			log.NamespacedWarning(c.Namespace, logger, "failed to list mon deployments. attempting to continue. %v", err)
		}
	}

	readyReplicas := 0
	// Ensuring the mon deployments should be ready
	for _, deploy := range deployments.Items {
		if deploy.Status.AvailableReplicas > 0 {
			readyReplicas++
		}
	}
	if len(deployments.Items) < len(mons) {
		log.NamespacedInfo(c.Namespace, logger, "%d of %d expected mon deployments exist. creating new deployment(s).", len(deployments.Items), len(mons))
		onlyCheckQuorumOnce = true
	} else if readyReplicas == 0 {
		log.NamespacedInfo(c.Namespace, logger, "%d of %d expected mons are ready. creating or updating deployments without checking quorum in attempt to achieve a healthy mon cluster", readyReplicas, len(mons))
		onlyCheckQuorumOnce = true
	}

	// Ensure each of the mons have been created. If already created, it will be a no-op.
	for i := range mons {
		if monsToSkipDeployment.Has(mons[i].DaemonName) {
			log.NamespacedInfo(c.Namespace, logger, "skipping starting deployment for mon %q since marked to skip reconcile", mons[i].DaemonName)
			continue
		}

		schedule := c.mapping.Schedule[mons[i].DaemonName]
		err := c.startMon(mons[i], schedule)
		if err != nil {
			// If the update was deferred while waiting for the other mons to be in quorum,
			// abort the orchestration instead of continuing, so the reconcile is requeued and
			// the update is retried once all the mons are back in quorum.
			if errors.Is(err, ErrMonQuorumWait) {
				return err
			}
			if c.isUpgrade {
				// if we're upgrading, we don't want to risk the health of the cluster by continuing to upgrade
				// and potentially cause more mons to fail. Therefore, we abort if the mon failed to start after upgrade.
				return errors.Wrapf(err, "failed to upgrade mon %q.", mons[i].DaemonName)
			}
			if isFloatingMon(c, mons[i].DaemonName) {
				// Floating mon failures must not be silently skipped.
				return errors.Wrapf(err, "failed to start floating mon %q", mons[i].DaemonName)
			}
			// We will attempt to start all mons, then check for quorum as needed after this. During an operator restart
			// we need to do everything possible to verify the basic health of a cluster, complete the first orchestration,
			// and start watching for all the CRs. If mons still have quorum we can continue with the orchestration even
			// if they aren't all up.
			log.NamespacedError(c.Namespace, logger, "attempting to continue after failing to start mon %q. %v", mons[i].DaemonName, err)
		}

		// For the initial deployment (first creation) it's expected to not have all the monitors in quorum
		// However, in the event of an update, it's crucial to proceed monitor by monitor
		// At the end of the method we perform one last check where all the monitors must be in quorum
		if !onlyCheckQuorumOnce || (onlyCheckQuorumOnce && i == len(mons)-1) {
			requireAllInQuorum := false
			err = c.waitForMonsToJoin(mons, requireAllInQuorum)
			if err != nil {
				return errors.Wrapf(err, "failed to check mon quorum %s", mons[i].DaemonName)
			}
		}
	}

	log.NamespacedInfo(c.Namespace, logger, "mons created: %d", len(mons))
	// Final verification that **all** mons are in quorum
	// Do not proceed if one monitor is still syncing
	// Only do this when the monitor versions are different so we don't block the orchestration if a mon is down.
	versions, err := cephclient.GetAllCephDaemonVersions(c.context, c.ClusterInfo)
	if err != nil {
		log.NamespacedWarning(c.Namespace, logger, "failed to get ceph daemons versions; this likely means there is no cluster yet. %v", err)
	} else {
		if len(versions.Mon) != 1 {
			requireAllInQuorum = true
		}
	}
	err = c.waitForMonsToJoin(mons, requireAllInQuorum)

	// Check for the rare case of an extra mon deployment that needs to be cleaned up
	c.checkForExtraMonResources(mons, deployments.Items)
	return err
}

func (c *Cluster) checkForExtraMonResources(mons []*monConfig, deployments []apps.Deployment) string {
	// If there are fewer mon deployments than the desired count, no need to remove an extra.
	if len(deployments) <= c.spec.Mon.Count || len(deployments) <= len(mons) {
		log.NamespacedDebug(c.Namespace, logger, "no extra mon deployments to remove")
		return ""
	}
	// If there are fewer mons in the list than expected, either new mons are being created for
	// a new cluster, or a mon failover is in progress and the list of mons only
	// includes the single mon that was just started
	if len(mons) < c.spec.Mon.Count {
		log.NamespacedDebug(c.Namespace, logger, "new cluster or mon failover in progress, not checking for extra mon deployments")
		return ""
	}

	// If there are more deployments than expected mons from the ceph quorum,
	// find the extra mon deployment and clean it up.
	log.NamespacedInfo(c.Namespace, logger, "there is an extra mon deployment that is not needed and not in quorum")
	for _, deploy := range deployments {
		monName := deploy.Labels[controller.DaemonIDLabel]
		found := false
		// Search for the mon in the list of mons expected in quorum
		for _, monDaemon := range mons {
			if monName == monDaemon.DaemonName {
				found = true
				break
			}
		}
		if !found {
			log.NamespacedInfo(c.Namespace, logger, "deleting extra mon deployment %q", deploy.Name)
			c.removeMonResources(monName)
			return monName
		}
	}

	return ""
}

func (c *Cluster) waitForMonsToJoin(mons []*monConfig, requireAllInQuorum bool) error {
	if !c.waitForStart {
		return nil
	}

	starting := []string{}
	for _, m := range mons {
		starting = append(starting, m.DaemonName)
	}

	// wait for the monitors to join quorum
	sleepTime := 5
	err := c.waitForQuorumWithMons(c.context, c.ClusterInfo, starting, sleepTime, requireAllInQuorum)
	if err != nil {
		return errors.Wrap(err, "failed to wait for mon quorum")
	}

	return nil
}

func (c *Cluster) saveMonConfig() error {
	if err := c.persistExpectedMonDaemons(); err != nil {
		return errors.Wrap(err, "failed to persist expected mon daemons")
	}

	// Every time the mon config is updated, must also update the global config so that all daemons
	// have the most updated version if they restart.
	if err := config.GetStore(c.context, c.Namespace, c.ownerInfo).CreateOrUpdate(c.ClusterInfo); err != nil {
		return errors.Wrap(err, "failed to update the global config")
	}

	// write the latest config to the config dir
	if err := WriteConnectionConfig(c.context, c.ClusterInfo); err != nil {
		return errors.Wrap(err, "failed to write connection config for new mons")
	}

	if !controller.CSIOperatorResourcesEnabled() {
		return csi.DeleteCSIOperatorResources(c.context.Client, c.ClusterInfo)
	}

	if len(c.ClusterInfo.AllMonitors()) > 0 {
		err := csi.CreateUpdateCephConnection(c.context.Client, c.ClusterInfo, c.spec)
		if err != nil {
			return errors.Wrap(err, "failed to create/update cephConnection")
		}
		err = csi.CreateDefaultClientProfile(c.context.Client, c.ClusterInfo)
		if err != nil {
			return errors.Wrap(err, "failed to create/update default client profile")
		}
	}

	return nil
}

func (c *Cluster) persistExpectedMonDaemons() error {
	if err := c.persistExpectedMonDaemonsInConfigMap(); err != nil {
		return errors.Wrap(err, "failed to persist expected mons in ConfigMap")
	}

	if err := c.persistExpectedMonDaemonsAsEndpointSlice(); err != nil {
		return errors.Wrap(err, "failed to persist expected mons in EndpointSlice")
	}
	return nil
}

func (c *Cluster) persistExpectedMonDaemonsAsEndpointSlice() error {
	monitors := c.ClusterInfo.AllMonitors()
	if len(monitors) == 0 {
		// Theoretically, we could now go ahead with the normal code path to
		// delete (both IPv4 and IPv6) EndpointSlices, but 0 mons is certainly
		// an error state, so it's better to do nothing destructive right now.
		log.NamespacedDebug(c.Namespace, logger, "no mon addresses found, skipping endpointslice resource reconciliation")
		return nil
	}

	ipv4Addresses := []string{}
	ipv6Addresses := []string{}

	for _, mon := range monitors {
		host, _, err := net.SplitHostPort(mon.Endpoint)
		if err != nil {
			return errors.Wrapf(err, "failed to parse mon addr %q", mon.Endpoint)
		}
		ip := net.ParseIP(host)
		if ip == nil {
			log.NamespacedWarning(c.Namespace, logger, "invalid IP parsed from mon endpoint: %s", mon.Endpoint)
			continue
		}
		if ip.To4() != nil {
			ipv4Addresses = append(ipv4Addresses, host)
		} else {
			ipv6Addresses = append(ipv6Addresses, host)
		}
	}

	if err := c.createEndpointSliceForAddresses(ipv4Addresses, discoveryv1.AddressTypeIPv4); err != nil {
		return err
	}

	if err := c.createEndpointSliceForAddresses(ipv6Addresses, discoveryv1.AddressTypeIPv6); err != nil {
		return err
	}

	return nil
}

func (c *Cluster) createEndpointSliceForAddresses(addresses []string, addressType discoveryv1.AddressType) error {
	client := c.context.Clientset.DiscoveryV1().EndpointSlices(c.Namespace)

	sliceName := endpointSliceNameIPv4
	if addressType == discoveryv1.AddressTypeIPv6 {
		sliceName = endpointSliceNameIPv6
	}

	if len(addresses) == 0 {
		log.NamespacedDebug(c.Namespace, logger, "no %s addresses found, deleting existing %q endpointslice if exists", addressType, sliceName)
		if err := client.Delete(c.ClusterInfo.Context, sliceName, metav1.DeleteOptions{}); err != nil {
			if kerrors.IsNotFound(err) {
				log.NamespacedDebug(c.Namespace, logger, "endpointslice %q not found, nothing to delete", sliceName)
			} else {
				log.NamespacedError(c.Namespace, logger, "failed to delete endpointslice %q: %v", sliceName, err)
			}
		}
		return nil
	}

	endpointSlicePorts := []discoveryv1.EndpointPort{}
	endpointSlicePorts = append(endpointSlicePorts, discoveryv1.EndpointPort{
		Name:     new(DefaultMsgr2PortName),
		Port:     new(DefaultMsgr2Port),
		Protocol: ptr.To(corev1.ProtocolTCP),
	})
	if !c.spec.RequireMsgr2() {
		endpointSlicePorts = append(endpointSlicePorts, discoveryv1.EndpointPort{
			Name:     new(DefaultMsgr1PortName),
			Port:     new(DefaultMsgr1Port),
			Protocol: ptr.To(corev1.ProtocolTCP),
		})
	}

	endpointSlice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sliceName,
			Namespace: c.Namespace,
			Labels: map[string]string{
				"kubernetes.io/service-name": "rook-ceph-active-mons",
			},
		},
		Endpoints: []discoveryv1.Endpoint{
			{
				Addresses: addresses,
			},
		},
		Ports:       endpointSlicePorts,
		AddressType: addressType,
	}

	cephv1.GetClusterMetadataAnnotations(c.spec.Annotations).ApplyToObjectMeta(&endpointSlice.ObjectMeta)

	if err := c.ownerInfo.SetControllerReference(endpointSlice); err != nil {
		return errors.Wrapf(err, "failed to set controller reference on endpointslice %q", sliceName)
	}

	if _, err := client.Create(c.ClusterInfo.Context, endpointSlice, metav1.CreateOptions{}); err != nil {
		if !kerrors.IsAlreadyExists(err) {
			return errors.Wrapf(err, "failed to create %s endpointslice", addressType)
		}

		log.NamespacedDebug(c.Namespace, logger, "updating existing %s endpointslice %s", addressType, sliceName)
		if _, err = client.Update(c.ClusterInfo.Context, endpointSlice, metav1.UpdateOptions{}); err != nil {
			return errors.Wrapf(err, "failed to update %s endpointslice", addressType)
		}
	}

	log.NamespacedInfo(c.Namespace, logger, "created/updated %s endpointslice with addresses: %+v", addressType, addresses)
	return nil
}

func (c *Cluster) persistExpectedMonDaemonsInConfigMap() error {
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:       EndpointConfigMapName,
			Namespace:  c.Namespace,
			Finalizers: []string{DisasterProtectionFinalizerName},
		},
	}
	cephv1.GetClusterMetadataAnnotations(c.spec.Annotations).ApplyToObjectMeta(&configMap.ObjectMeta)

	err := c.ownerInfo.SetControllerReference(configMap)
	if err != nil {
		return errors.Wrapf(err, "failed to set owner reference mon configmap %q", configMap.Name)
	}
	monMapping, err := json.Marshal(c.mapping)
	if err != nil {
		return errors.Wrap(err, "failed to marshal mon mapping")
	}

	csiConfigValue, err := csi.FormatCsiClusterConfig(
		c.Namespace, c.ClusterInfo.AllMonitors())
	if err != nil {
		return errors.Wrap(err, "failed to format csi config")
	}

	maxMonID, err := c.getStoredMaxMonID()
	if err != nil {
		return errors.Wrap(err, "failed to save maxMonID")
	}

	// preserve the mons detected out of quorum
	var monsOutOfQuorum []string
	for monName, mon := range c.ClusterInfo.InternalMonitors {
		if mon.OutOfQuorum {
			monsOutOfQuorum = append(monsOutOfQuorum, monName)
		}
	}
	extMonIDs := make([]string, 0, len(c.ClusterInfo.ExternalMons))
	if c.ClusterInfo.ExternalMons != nil {
		for monID := range c.ClusterInfo.ExternalMons {
			extMonIDs = append(extMonIDs, monID)
		}
	}

	configMap.Data = map[string]string{
		EndpointDataKey:         flattenMonEndpoints(c.ClusterInfo.AllMonitors()),
		EndpointExternalMonsKey: strings.Join(extMonIDs, ","),
		// persist the maxMonID that was previously stored in the configmap. We are likely saving info
		// about scheduling of the mons, but we only want to update the maxMonID once a new mon has
		// actually been started. If the operator is restarted or the reconcile is otherwise restarted,
		// we want to calculate the mon scheduling next time based on the committed maxMonID, rather
		// than only a mon scheduling, which may not have completed.
		controller.MaxMonIDKey:    maxMonID,
		controller.MappingKey:     string(monMapping),
		controller.OutOfQuorumKey: strings.Join(monsOutOfQuorum, ","),
		csi.ConfigKey:             csiConfigValue,
	}

	if _, err := c.context.Clientset.CoreV1().ConfigMaps(c.Namespace).Create(c.ClusterInfo.Context, configMap, metav1.CreateOptions{}); err != nil {
		if !kerrors.IsAlreadyExists(err) {
			return errors.Wrap(err, "failed to create mon endpoint config map")
		}

		log.NamespacedDebug(c.Namespace, logger, "updating config map %s that already exists", configMap.Name)
		if _, err = c.context.Clientset.CoreV1().ConfigMaps(c.Namespace).Update(c.ClusterInfo.Context, configMap, metav1.UpdateOptions{}); err != nil {
			return errors.Wrap(err, "failed to update mon endpoint config map")
		}
	}
	log.NamespacedInfo(c.Namespace, logger, "saved mon endpoints to config map %+v", configMap.Data)
	return nil
}

func (c *Cluster) getStoredMaxMonID() (string, error) {
	configmap, err := c.context.Clientset.CoreV1().ConfigMaps(c.Namespace).Get(c.ClusterInfo.Context, EndpointConfigMapName, metav1.GetOptions{})
	if err != nil && !kerrors.IsNotFound(err) {
		return "", errors.Wrap(err, "could not load maxMonId")
	}
	if err == nil {
		if val, ok := configmap.Data[controller.MaxMonIDKey]; ok {
			return val, nil
		}
	}

	// if the configmap cannot be loaded, assume a new cluster. If the mons have previously
	// been created, the maxMonID will anyway analyze them to ensure the index is correct
	// even if this error occurs.
	log.NamespacedInfo(c.Namespace, logger, "existing maxMonID not found or failed to load. %v", err)
	return "-1", nil
}

func (c *Cluster) commitMaxMonID(monName string) error {
	committedMonID, err := k8sutil.NameToIndex(monName)
	if err != nil {
		return errors.Wrapf(err, "invalid mon name %q", monName)
	}

	return c.commitMaxMonIDRequireIncrementing(committedMonID, true)
}

func (c *Cluster) commitMaxMonIDRequireIncrementing(desiredMaxMonID int, requireIncrementing bool) error {
	configmap, err := c.context.Clientset.CoreV1().ConfigMaps(c.Namespace).Get(c.ClusterInfo.Context, EndpointConfigMapName, metav1.GetOptions{})
	if err != nil {
		return errors.Wrap(err, "failed to find existing mon endpoint config map")
	}

	// set the new max key if greater
	existingMax, err := strconv.Atoi(configmap.Data[controller.MaxMonIDKey])
	if err != nil {
		return errors.Wrap(err, "failed to read existing maxMonId")
	}

	if requireIncrementing && existingMax >= desiredMaxMonID {
		log.NamespacedInfo(c.Namespace, logger, "no need to commit maxMonID %d since it is not greater than existing maxMonID %d", desiredMaxMonID, existingMax)
		return nil
	}

	log.NamespacedInfo(c.Namespace, logger, "updating maxMonID from %d to %d", existingMax, desiredMaxMonID)
	configmap.Data[controller.MaxMonIDKey] = strconv.Itoa(desiredMaxMonID)

	if _, err = c.context.Clientset.CoreV1().ConfigMaps(c.Namespace).Update(c.ClusterInfo.Context, configmap, metav1.UpdateOptions{}); err != nil {
		return errors.Wrap(err, "failed to update mon endpoint config map for the maxMonID")
	}
	return nil
}

var updateDeploymentAndWait = UpdateCephDeploymentAndWait

func (c *Cluster) updateMon(m *monConfig, d *apps.Deployment) error {
	// Expand mon PVC if storage request for mon has increased in cephcluster crd
	if c.monVolumeClaimTemplate(m) != nil {
		desiredPvc, err := c.makeDeploymentPVC(m, false)
		if err != nil {
			return errors.Wrapf(err, "failed to make mon %q pvc", d.Name)
		}

		existingPvc, err := c.context.Clientset.CoreV1().PersistentVolumeClaims(c.Namespace).Get(c.ClusterInfo.Context, m.ResourceName, metav1.GetOptions{})
		if err != nil {
			return errors.Wrapf(err, "failed to fetch pvc for mon %q", m.ResourceName)
		}
		_ = k8sutil.ExpandPVCIfRequired(c.ClusterInfo.Context, c.context.Client, desiredPvc, existingPvc)
	}

	log.NamespacedInfo(c.Namespace, logger, "deployment for mon %s already exists. updating if needed",
		d.Name)

	err := updateDeploymentAndWait(c.context, c.ClusterInfo, d, config.MonType, m.DaemonName, c.spec.SkipUpgradeChecks, false)
	if err != nil {
		return errors.Wrapf(err, "failed to update mon deployment %s", m.ResourceName)
	}

	return nil
}

// startMon creates or updates a monitor deployment.
//
// The node parameter specifies the node to be used as a node selector on the
// monitor pod. It is the result of scheduling a canary pod: see
// scheduleMonitor() for more details on scheduling.
//
// The node parameter is optional. When the parameter is nil it indicates that
// the pod should not use a node selector, and should instead rely on k8s to
// perform scheduling.
//
// The following outlines the different scenarios that exist and how deployments
// should be configured w.r.t. scheduling and the use of a node selector.
//
//  1. if HostNetworking -> always use node selector. we do not want to change
//     the IP address of a monitor as it is wrapped up in the monitor's identity.
//     with host networking we use node selector to ensure a stable IP for each
//     monitor. see scheduleMonitor() comment for more details.
//
// Note: an important assumption is that HostNetworking setting does not
// change once a cluster is created.
//
//  2. if *not* HostNetworking -> stable IP from service; may avoid node selector
//     a) when creating a new deployment
//     - if HostPath -> use node selector for storage/node affinity
//     - if PVC      -> node selector is not required
//
//     b) when updating a deployment
//     - if HostPath -> leave node selector as is
//     - if PVC      -> remove node selector, if present
func (c *Cluster) startMon(m *monConfig, schedule *controller.MonScheduleInfo) error {
	floating := isFloatingMon(c, m.DaemonName)
	log.NamespacedInfo(c.Namespace, logger, "starting mon %q", m.DaemonName)

	// Build the deployment spec. Floating mons use a YAML template that
	// defines their own volumes, placement, and scheduling. Normal mons
	// use the standard spec builder and are configured further below.
	pvcExists := false
	deploymentExists := false
	var d *apps.Deployment
	var err error
	if floating {
		d, err = c.makeFloatingMonDeployment(m)
		if err != nil {
			return errors.Wrapf(err, "failed to build floating mon deployment for %q", m.DaemonName)
		}
	} else {
		d, err = c.makeDeployment(m, false)
		if err != nil {
			return err
		}
	}

	// apply cephx secret resource version to the deployment to ensure it restarts after key is rotated
	if d.Spec.Template.Annotations == nil {
		d.Spec.Template.Annotations = map[string]string{}
	}
	d.Spec.Template.Annotations[keyring.CephxKeyIdentifierAnnotation] = c.monKeySecretResourceVersion

	// Set the deployment hash as an annotation
	err = patch.DefaultAnnotator.SetLastAppliedAnnotation(d)
	if err != nil {
		return errors.Wrapf(err, "failed to set annotation for deployment %q", d.Name)
	}

	existingDeployment, err := c.context.Clientset.AppsV1().Deployments(c.Namespace).Get(c.ClusterInfo.Context, d.Name, metav1.GetOptions{})
	if err == nil {
		deploymentExists = true
		pvcExists = controller.DaemonVolumesContainsPVC(existingDeployment.Spec.Template.Spec.Volumes)
	} else if !kerrors.IsNotFound(err) {
		return errors.Wrapf(err, "failed to get mon deployment %s", d.Name)
	}

	if !floating {
		if err := c.configureDefaultMonStorage(m, d, schedule, existingDeployment, pvcExists, deploymentExists); err != nil {
			return err
		}
		if deploymentExists {
			return nil
		}
	} else if deploymentExists {
		return c.updateMon(m, d)
	}

	log.NamespacedDebug(c.Namespace, logger, "Starting mon: %+v", d.Name)
	_, err = c.context.Clientset.AppsV1().Deployments(c.Namespace).Create(c.ClusterInfo.Context, d, metav1.CreateOptions{})
	if err != nil {
		return errors.Wrapf(err, "failed to create mon deployment %s", d.Name)
	}

	// Commit the maxMonID after a mon deployment has been started (and not just scheduled)
	if err := c.commitMaxMonID(m.DaemonName); err != nil {
		return errors.Wrapf(err, "failed to commit maxMonId after starting mon %q", m.DaemonName)
	}

	// Persist the expected list of mons to the ConfigMap and EndpointSlice resources
	// in case the operator is interrupted before the mon failover is completed.
	// The config on disk won't be updated until the mon failover is completed
	if err := c.persistExpectedMonDaemons(); err != nil {
		return errors.Wrap(err, "failed to persist expected mon daemons")
	}

	return nil
}

// configureDefaultMonStorage sets up persistent storage volumes, placement, and
// scheduling for a default mon deployment.
func (c *Cluster) configureDefaultMonStorage(m *monConfig, d *apps.Deployment, schedule *controller.MonScheduleInfo, existingDeployment *apps.Deployment, pvcExists, deploymentExists bool) error {
	// persistent storage is not altered after the deployment is created. this
	// means we need to be careful when updating the deployment to avoid new
	// changes to the crd to change an existing pod's persistent storage. the
	// deployment spec created above does not specify persistent storage. here
	// we add in PVC or HostPath storage based on an existing deployment OR on
	// the current state of the CRD.
	if pvcExists || (!deploymentExists && c.monVolumeClaimTemplate(m) != nil) {
		pvcName := m.ResourceName
		d.Spec.Template.Spec.Volumes = append(d.Spec.Template.Spec.Volumes, controller.DaemonVolumesDataPVC(pvcName))
		controller.AddVolumeMountSubPath(&d.Spec.Template.Spec, "ceph-daemon-data")
		log.NamespacedDebug(c.Namespace, logger, "adding pvc volume source %s to mon deployment %s", pvcName, d.Name)
	} else {
		d.Spec.Template.Spec.Volumes = append(d.Spec.Template.Spec.Volumes, controller.DaemonVolumesDataHostPath(m.DataPathMap)...)
		log.NamespacedDebug(c.Namespace, logger, "adding host path volume source to mon deployment %s", d.Name)
	}

	// placement settings from the CRD
	var zone string
	if schedule != nil {
		zone = schedule.Zone
	}
	p := c.getMonPlacement(zone)

	p.ApplyToPodSpec(&d.Spec.Template.Spec)
	if deploymentExists {
		// skip update if mon path has changed
		if hasMonPathChanged(existingDeployment, c.spec.Mon.VolumeClaimTemplate.ToPVC()) {
			c.monsToFailover[m.DaemonName] = m
			return nil
		}

		// skip update if mon fail over is required due to change in hostnetwork settings
		if isMonIPUpdateRequiredForHostNetwork(m.DaemonName, m.UseHostNetwork, &c.spec.Network) {
			c.monsToFailover[m.DaemonName] = m
			return nil
		}

		// the existing deployment may have a node selector. if the cluster
		// isn't using host networking and the deployment is using pvc storage,
		// then the node selector can be removed. this may happen after
		// upgrading the cluster with the k8s scheduling support for monitors.
		if m.UseHostNetwork || !pvcExists {
			p.PodAffinity = nil
			p.PodAntiAffinity = nil
			nodeSelector := existingDeployment.Spec.Template.Spec.NodeSelector
			if schedule != nil && schedule.Hostname != "" {
				// update nodeSelector in case if ROOK_CUSTOM_HOSTNAME_LABEL was changed:
				nodeSelector = map[string]string{k8sutil.LabelHostname(): schedule.Hostname}
			}
			k8sutil.SetNodeAntiAffinityForPod(&d.Spec.Template.Spec, requiredDuringScheduling(&c.spec), k8sutil.LabelHostname(),
				map[string]string{k8sutil.AppAttr: AppName}, nodeSelector)
		} else {
			k8sutil.SetNodeAntiAffinityForPod(&d.Spec.Template.Spec, requiredDuringScheduling(&c.spec), k8sutil.LabelHostname(),
				map[string]string{k8sutil.AppAttr: AppName}, nil)
		}
		return c.updateMon(m, d)
	}

	monVolumeClaim := c.monVolumeClaimTemplate(m)
	if monVolumeClaim != nil {
		pvc, err := c.makeDeploymentPVC(m, false)
		if err != nil {
			return errors.Wrapf(err, "failed to make mon %s pvc", d.Name)
		}
		_, err = c.context.Clientset.CoreV1().PersistentVolumeClaims(c.Namespace).Create(c.ClusterInfo.Context, pvc, metav1.CreateOptions{})
		if err != nil {
			if kerrors.IsAlreadyExists(err) {
				log.NamespacedDebug(c.Namespace, logger, "cannot create mon %s pvc %s: already exists.", d.Name, pvc.Name)
			} else {
				return errors.Wrapf(err, "failed to create mon %s pvc %s", d.Name, pvc.Name)
			}
		}
	}

	var nodeSelector map[string]string
	if schedule == nil || (monVolumeClaim != nil && zone != "") {
		// Schedule the mon according to placement settings, and allow it to be portable among nodes if allowed by the PV
		nodeSelector = nil
	} else {
		// Schedule the mon on a specific host if specified, or else allow it to be portable according to the PV
		p.PodAffinity = nil
		p.PodAntiAffinity = nil
		nodeSelector = map[string]string{k8sutil.LabelHostname(): schedule.Hostname}
	}
	k8sutil.SetNodeAntiAffinityForPod(&d.Spec.Template.Spec, requiredDuringScheduling(&c.spec), k8sutil.LabelHostname(),
		map[string]string{k8sutil.AppAttr: AppName}, nodeSelector)

	return nil
}

func isMonIPUpdateRequiredForHostNetwork(mon string, isMonUsingHostNetwork bool, network *cephv1.NetworkSpec) bool {
	isHostNetworkEnabledInSpec := network.IsHost()
	if isHostNetworkEnabledInSpec && !isMonUsingHostNetwork {
		logger.Infof("host network is enabled for the cluster but mon %q is not running on host IP address", mon)
		return true
	} else if !isHostNetworkEnabledInSpec && isMonUsingHostNetwork {
		logger.Infof("host network is disabled for the cluster but mon %q is still running on host IP address", mon)
		return true
	}

	return false
}

func hasMonPathChanged(d *apps.Deployment, claim *corev1.PersistentVolumeClaim) bool {
	if d.Labels["pvc_name"] == "" && claim != nil {
		log.NamespacedInfo(d.Namespace, logger, "skipping update for mon %q where path has changed from hostPath to pvc", d.Name)
		return true
	} else if d.Labels["pvc_name"] != "" && claim == nil {
		log.NamespacedInfo(d.Namespace, logger, "skipping update for mon %q where path has changed from pvc to hostPath", d.Name)
		return true
	}

	return false
}

func (c *Cluster) waitForQuorumWithMons(context *clusterd.Context, clusterInfo *cephclient.ClusterInfo, mons []string, sleepTime int, requireAllInQuorum bool) error {
	log.NamespacedInfo(clusterInfo.Namespace, logger, "waiting for mon quorum with %v", mons)

	// wait for monitors to establish quorum
	retryCount := 0
	retryMax := 60
	for {
		// Return immediately if the context has been canceled
		if clusterInfo.Context.Err() != nil {
			return clusterInfo.Context.Err()
		}

		retryCount++
		if retryCount > retryMax {
			return errors.New("exceeded max retry count waiting for monitors to reach quorum")
		}

		if retryCount > 1 {
			// only sleep after the first time
			<-time.After(time.Duration(sleepTime) * time.Second)
		}

		// wait for the mon pods to be running
		allPodsRunning := true
		var runningMonNames []string
		for _, m := range mons {
			monLabel := AppName
			if isFloatingMon(c, m) {
				monLabel = FloatingMonAppName
			}
			running, err := k8sutil.PodsRunningWithLabel(clusterInfo.Context, context.Clientset, clusterInfo.Namespace, fmt.Sprintf("app=%s,mon=%s", monLabel, m))
			if err != nil {
				log.NamespacedInfo(clusterInfo.Namespace, logger, "failed to query mon pod status, trying again. %v", err)
				continue
			}
			if running > 0 {
				runningMonNames = append(runningMonNames, m)
			} else {
				allPodsRunning = false
				log.NamespacedInfo(clusterInfo.Namespace, logger, "mon %s is not yet running", m)
			}
		}

		log.NamespacedInfo(clusterInfo.Namespace, logger, "mons running: %v", runningMonNames)
		if !allPodsRunning && requireAllInQuorum {
			continue
		}

		// get the quorum_status response that contains info about all monitors in the mon map and
		// their quorum status
		monQuorumStatusResp, err := cephclient.GetMonQuorumStatus(context, clusterInfo)
		if err != nil {
			log.NamespacedDebug(clusterInfo.Namespace, logger, "failed to get quorum_status. %v", err)
			continue
		}

		if !requireAllInQuorum {
			logQuorumMembers(clusterInfo.Namespace, monQuorumStatusResp)
			break
		}

		// check if each of the initial monitors is in quorum
		allInQuorum := true
		for _, name := range mons {
			if !monFoundInQuorum(name, monQuorumStatusResp) {
				// found an initial monitor that is not in quorum, bail out of this retry
				log.NamespacedWarning(clusterInfo.Namespace, logger, "monitor %s is not in quorum list", name)
				allInQuorum = false
				break
			}
		}

		if allInQuorum {
			logQuorumMembers(clusterInfo.Namespace, monQuorumStatusResp)
			break
		}
	}

	return nil
}

func logQuorumMembers(namespace string, monQuorumStatusResp cephclient.MonStatusResponse) {
	var monsInQuorum []string
	for _, m := range monQuorumStatusResp.MonMap.Mons {
		if monFoundInQuorum(m.Name, monQuorumStatusResp) {
			monsInQuorum = append(monsInQuorum, m.Name)
		}
	}
	log.NamespacedInfo(namespace, logger, "Monitors in quorum: %v", monsInQuorum)
}

func monFoundInQuorum(name string, monQuorumStatusResp cephclient.MonStatusResponse) bool {
	// first get the initial monitor's corresponding mon map entry
	var monMapEntry *cephclient.MonMapEntry
	for i := range monQuorumStatusResp.MonMap.Mons {
		if name == monQuorumStatusResp.MonMap.Mons[i].Name {
			monMapEntry = &monQuorumStatusResp.MonMap.Mons[i]
			break
		}
	}

	if monMapEntry == nil {
		// found an initial monitor that is not in the mon map, bail out of this retry
		logger.Warningf("failed to find initial monitor %s in mon map", name)
		return false
	}

	// using the current initial monitor's mon map entry, check to see if it's in the quorum list
	// (a list of monitor rank values)
	return slices.Contains(monQuorumStatusResp.Quorum, monMapEntry.Rank)
}

// errMonsNotInQuorum is the base error for conditions where an operation that could impact the
// health of the monitor quorum must wait because not all the monitors are in quorum. Callers that
// need to react to this condition can test for it with errors.Is().
var errMonsNotInQuorum = errors.New("not all ceph monitors are in quorum")

// allMonsInQuorum returns nil if every monitor in the mon map is in quorum. If a monitor is out
// of quorum, or if the quorum status cannot be retrieved to confirm that the quorum is healthy,
// an error wrapping errMonsNotInQuorum is returned. The monitor named by exceptMon is not
// checked: restarting a monitor that is already out of quorum cannot further reduce the quorum,
// so it is safe to update that monitor's deployment, for example to repair the reason it is out
// of quorum.
func allMonsInQuorum(context *clusterd.Context, clusterInfo *cephclient.ClusterInfo, exceptMon string) error {
	quorumStatus, err := cephclient.GetMonQuorumStatus(context, clusterInfo)
	if err != nil {
		// if the quorum status cannot be queried, the safety of proceeding is unknown
		return errors.Wrap(errMonsNotInQuorum, err.Error())
	}

	var monsOutOfQuorum []string
	for _, mon := range quorumStatus.MonMap.Mons {
		if mon.Name == exceptMon {
			continue
		}
		if !monInQuorum(mon, quorumStatus.Quorum) {
			monsOutOfQuorum = append(monsOutOfQuorum, mon.Name)
		}
	}
	if len(monsOutOfQuorum) > 0 {
		return errors.Wrapf(errMonsNotInQuorum, "mons %v are not in quorum", monsOutOfQuorum)
	}

	return nil
}

func requiredDuringScheduling(spec *cephv1.ClusterSpec) bool {
	return spec.Network.IsHost() || !spec.Mon.AllowMultiplePerNode
}

func (c *Cluster) acquireOrchestrationLock() {
	log.NamespacedDebug(c.Namespace, logger, "Acquiring lock for mon orchestration")
	c.orchestrationMutex.Lock()
	log.NamespacedDebug(c.Namespace, logger, "Acquired lock for mon orchestration")
}

func (c *Cluster) releaseOrchestrationLock() {
	c.orchestrationMutex.Unlock()
	log.NamespacedDebug(c.Namespace, logger, "Released lock for mon orchestration")
}

func (c *Cluster) RotateMonCephxKeys(clusterObj *cephv1.CephCluster) (bool, error) {
	desiredCephVersion := c.ClusterInfo.CephVersion
	// TODO: for rotation WithCephVersionUpdate fix this to have the right runningCephVersion and desiredCephVersion
	runningCephVersion := c.ClusterInfo.CephVersion

	// daemon key type always takes the default from setDefaultCephxKeyType()
	shouldRotateMonKeys, err := keyring.ShouldRotateCephxKeys(
		clusterObj.Spec.Security.CephX.Daemon, runningCephVersion, desiredCephVersion, clusterObj.Status.Cephx.Mon, true, c.ClusterInfo.Namespace)
	if err != nil {
		return false, errors.Wrapf(err, "failed to check if mon daemon keys should be rotated in the namespace %q", c.ClusterInfo.Namespace)
	}

	if !shouldRotateMonKeys {
		log.NamespacedDebug(c.Namespace, logger, "cephx key rotation for mon daemon in the namespace %q is not required", c.ClusterInfo.Namespace)
		return shouldRotateMonKeys, nil
	}

	if !cephclient.Aes256kKeysSupported(c.ClusterInfo.CephVersion) { // mon key rotation requires aes256k support
		log.NamespacedDebug(c.Namespace, logger, "cephx key rotation for mons in namespace %q is indicated, but ceph version %#v does not support mon key rotation", c.Namespace, c.ClusterInfo.CephVersion)
		return false, nil
	}

	// The mon key is shared by all the mon daemons, and rotating it invalidates the key the
	// running mons are using. Only rotate while all the mons are in quorum: if a mon is out of
	// quorum, the rotated key would prevent it from rejoining, and restarting the remaining mons
	// so they pick up the new key could cause the quorum to be lost. Returning an error here
	// requeues the reconcile so the rotation is retried once the quorum is healthy again.
	if err := allMonsInQuorum(c.context, c.ClusterInfo, ""); err != nil {
		return false, errors.Wrapf(err, "not rotating the cephx keys for mon daemons in the namespace %q", c.ClusterInfo.Namespace)
	}

	log.NamespacedInfo(c.Namespace, logger, "cephx keys for mon daemons in the namespace %q will be rotated", c.ClusterInfo.Namespace)

	k := keyring.GetSecretStore(c.context, c.ClusterInfo, c.ClusterInfo.OwnerInfo)
	keyType := cephv1.CephxKeyTypeUndefined // daemon key type always takes the default from setDefaultCephxKeyType()
	newKey, err := k.RotateKey(controller.MonCephxUser, keyType)
	if err != nil {
		return shouldRotateMonKeys, errors.Wrapf(err, "failed to rotate cephx key for mon daemon in the namespace %q", c.ClusterInfo.Namespace)
	}

	c.ClusterInfo.MonitorSecret = newKey

	// update the mon-secret key in the cluster access secret
	err = controller.UpdateClusterAccessSecret(c.context.Clientset, c.ClusterInfo)
	if err != nil {
		return shouldRotateMonKeys, errors.Wrapf(err, "failed to update the rook-ceph-mon secret after rotating the mon cephx keys in the namespace %q", c.ClusterInfo.Namespace)
	}

	// update the keyring which all mons share
	if _, err := k.CreateOrUpdate(keyringStoreName, c.genMonSharedKeyring()); err != nil {
		return shouldRotateMonKeys, errors.Wrapf(err, "failed to save mon keyring secret after rotating the mon cephx keys in the namespace %q", c.ClusterInfo.Namespace)
	}

	log.NamespacedInfo(c.Namespace, logger, "successfully rotated cephx keys for mon daemons in the namespace %q", c.ClusterInfo.Namespace)

	return shouldRotateMonKeys, nil
}

func (c *Cluster) UpdateMonCephxStatus(didRotate bool) error {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cluster := &cephv1.CephCluster{}
		if err := c.context.Client.Get(c.ClusterInfo.Context, c.ClusterInfo.NamespacedName(), cluster); err != nil {
			return errors.Wrapf(err, "failed to get cluster %v to update the mon cephx status.", c.ClusterInfo.NamespacedName())
		}
		keyType := cephv1.CephxKeyTypeUndefined // daemon key type always takes the default from setDefaultCephxKeyType()
		updatedStatus := keyring.UpdatedCephxStatus(didRotate, cluster.Spec.Security.CephX.Daemon, c.ClusterInfo.CephVersion, cluster.Status.Cephx.Mon, keyType)
		cluster.Status.Cephx.Mon = updatedStatus
		log.NamespacedDebug(c.Namespace, logger, "updating mon daemon cephx status to %+v", cluster.Status.Cephx.Mon)
		if err := reporting.UpdateStatus(c.context.Client, cluster); err != nil {
			return errors.Wrapf(err, "failed to update cluster cephx status for mon daemon in the namespace %q", c.ClusterInfo.Namespace)
		}
		log.NamespacedInfo(c.Namespace, logger, "successfully updated the cephx status for mon daemon in the namespace %q", c.ClusterInfo.Namespace)

		return nil
	})
	if err != nil {
		return errors.Wrapf(err, "failed to update cluster cephx status for mon daemon in the namespace %q", c.ClusterInfo.Namespace)
	}

	return nil
}

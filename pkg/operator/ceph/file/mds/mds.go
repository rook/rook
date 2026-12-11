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

// Package mds provides methods for managing a Ceph mds cluster.
package mds

import (
	"context"
	"fmt"
	"strings"
	"syscall"
	"time"

	"github.com/banzaicloud/k8s-objectmatcher/patch"
	"github.com/coreos/pkg/capnslog"
	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	"github.com/rook/rook/pkg/operator/ceph/cluster/mon"
	"github.com/rook/rook/pkg/operator/ceph/config"
	"github.com/rook/rook/pkg/operator/ceph/config/keyring"
	"github.com/rook/rook/pkg/operator/ceph/controller"
	cephver "github.com/rook/rook/pkg/operator/ceph/version"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/rook/rook/pkg/util/exec"
	"github.com/rook/rook/pkg/util/log"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

var logger = capnslog.NewPackageLogger("github.com/rook/rook", "op-mds")

const (
	// AppName is the name of Rook's Ceph mds (File) sub-app
	AppName = "rook-ceph-mds"
	// timeout if mds is not ready for upgrade after some time
	fsWaitForActiveTimeout = 3 * time.Minute
	// minimum amount of memory in MB to run the pod
	cephMdsPodMinimumMemory uint64 = 4096
)

// Cluster represents a Ceph mds cluster.
type Cluster struct {
	clusterInfo           *cephclient.ClusterInfo
	context               *clusterd.Context
	clusterSpec           *cephv1.ClusterSpec
	fs                    cephv1.CephFilesystem
	ownerInfo             *k8sutil.OwnerInfo
	dataDirHostPath       string
	shouldRotateCephxKeys bool
}

type mdsConfig struct {
	ResourceName string
	DaemonID     string
	DataPathMap  *config.DataPathMap // location to store data in container
}

// NewCluster creates a Ceph mds cluster representation.
func NewCluster(
	clusterInfo *cephclient.ClusterInfo,
	context *clusterd.Context,
	clusterSpec *cephv1.ClusterSpec,
	fs cephv1.CephFilesystem,
	ownerInfo *k8sutil.OwnerInfo,
	dataDirHostPath string,
	shouldRotateCephxKeys bool,
) *Cluster {
	return &Cluster{
		clusterInfo:           clusterInfo,
		context:               context,
		clusterSpec:           clusterSpec,
		fs:                    fs,
		ownerInfo:             ownerInfo,
		dataDirHostPath:       dataDirHostPath,
		shouldRotateCephxKeys: shouldRotateCephxKeys,
	}
}

// UpdateDeploymentAndWait can be overridden for unit tests. Do not alter this for runtime operation.
var UpdateDeploymentAndWait = mon.UpdateCephDeploymentAndWait

// Start starts or updates a Ceph mds cluster in Kubernetes.
func (c *Cluster) Start() error {
	nsName := controller.NsName(c.fs.Namespace, c.fs.Name)
	// Validate pod's memory if specified
	err := controller.CheckPodMemory(cephv1.ResourcesKeyMDS, c.fs.Spec.MetadataServer.Resources, cephMdsPodMinimumMemory)
	if err != nil {
		return errors.Wrap(err, "error checking pod memory")
	}

	// If attempt was made to prepare daemons for upgrade, make sure that an attempt is made to
	// bring fs state back to desired when this method returns with any error or success.
	fsPreparedForUpgrade := false

	// upgrading MDS cluster needs to set max_mds to 1 and stop all stand-by MDSes first
	isUpgrade, err := c.isCephUpgrade()
	if err != nil {
		return errors.Wrapf(err, "failed to determine if MDS cluster for filesystem %q needs upgraded", c.fs.Name)
	}
	if isUpgrade {
		fsPreparedForUpgrade = true
		if err := c.upgradeMDS(); err != nil {
			return errors.Wrapf(err, "failed to upgrade MDS cluster for filesystem %q", c.fs.Name)
		}
		log.NamedInfo(controller.NsName(c.fs.Namespace, c.fs.Name), logger, "successfully upgraded MDS cluster for filesystem %q", c.fs.Name)
	}

	defer func() {
		if fsPreparedForUpgrade {
			if err := finishedWithDaemonUpgrade(c.context, c.clusterInfo, c.fs); err != nil {
				log.NamedError(nsName, logger, "for filesystem %q, USER should make sure the Ceph fs max_mds property is set to %d. %v",
					c.fs.Name, c.fs.Spec.MetadataServer.ActiveCount, err)
			}
		}
	}()

	replicas := c.fs.Spec.MetadataServer.ActiveCount
	// Create double the number of metadata servers if active standby is enabled
	if c.fs.Spec.MetadataServer.ActiveStandby {
		replicas = replicas * 2
	}

	mdsToSkipReconcile, err := controller.GetDaemonsToSkipReconcile(c.clusterInfo.Context, c.context, c.clusterInfo.Namespace, config.MdsType, AppName)
	if err != nil {
		return errors.Wrap(err, "failed to check for mds to skip reconcile")
	}

	// keep list of deployments we want so unwanted ones can be deleted later
	desiredDeployments := map[string]bool{} // improvised set
	// Create/update deployments
	for i := 0; i < int(replicas); i++ {
		mdsDaemonName := k8sutil.IndexToName(i)
		// the "mds" label on the deployment holds the full daemon id: <fsname>-<letterID>
		mdsDaemonID := fmt.Sprintf("%s-%s", c.fs.Name, mdsDaemonName)
		if mdsToSkipReconcile.Has(mdsDaemonID) {
			log.NamedWarning(nsName, logger, "skipping reconcile for mds daemon %q with %q label", mdsDaemonID, cephv1.SkipReconcileLabelKey)
			// keep the deployment from being removed as extraneous
			desiredDeployments[fmt.Sprintf("%s-%s", AppName, mdsDaemonID)] = true
			continue
		}

		deployment, err := c.startDeployment(c.clusterInfo.Context, mdsDaemonName)
		if err != nil {
			return errors.Wrapf(err, "failed to start deployment for MDS %q for filesystem %q", mdsDaemonName, c.fs.Name)
		}
		desiredDeployments[deployment] = true
	}

	if err := c.scaleDownDeployments(replicas, c.fs.Spec.MetadataServer.ActiveCount, desiredDeployments, true); err != nil {
		return errors.Wrap(err, "failed to scale down mds deployments")
	}

	return nil
}

func (c *Cluster) startDeployment(ctx context.Context, daemonLetterID string) (string, error) {
	nsName := controller.NsName(c.fs.Namespace, c.fs.Name)
	// Each mds is id'ed by <fsname>-<letterID>
	daemonName := fmt.Sprintf("%s-%s", c.fs.Name, daemonLetterID)
	// resource name is rook-ceph-mds-<fs_name>-<daemon_name>
	resourceName := fmt.Sprintf("%s-%s-%s", AppName, c.fs.Name, daemonLetterID)

	mdsConfig := &mdsConfig{
		ResourceName: resourceName,
		DaemonID:     daemonName,
		DataPathMap:  config.NewStatelessDaemonDataPathMap(config.MdsType, daemonName, c.fs.Namespace, c.dataDirHostPath),
	}

	// create unique key for each mds saved to k8s secret
	secretResourceVersion, err := c.generateKeyring(mdsConfig)
	if err != nil {
		return "", errors.Wrapf(err, "failed to generate keyring for %q", resourceName)
	}

	// Set the mds config flags
	// Previously we were checking if the deployment was present, if not we would set the config flags
	// Which means that we would only set the flag on newly created CephFilesystem CR
	// Unfortunately, on upgrade we would not set the flags which is not ideal for old clusters where we were not setting those flags
	// The KV supports setting those flags even if the MDS is running
	log.NamedInfo(nsName, logger, "setting mds config flags")
	err = c.setDefaultFlagsMonConfigStore(mdsConfig.DaemonID)
	if err != nil {
		// Getting EPERM typically happens when the flag may not be modified at runtime
		// This is fine to ignore
		code, ok := exec.ExitStatus(err)
		if ok && code != int(syscall.EPERM) {
			return "", errors.Wrap(err, "failed to set default rgw config options")
		}
	}

	// start the deployment
	fsNamespacedname := types.NamespacedName{Name: c.fs.Name, Namespace: c.fs.Namespace}
	d, err := c.makeDeployment(mdsConfig, fsNamespacedname)
	if err != nil {
		return "", errors.Wrap(err, "failed to create deployment")
	}

	// apply cephx secret resource version to the deployment to ensure it restarts when keyring updates
	d.Spec.Template.Annotations[keyring.CephxKeyIdentifierAnnotation] = secretResourceVersion

	// Set owner ref to cephFilesystem object
	err = c.ownerInfo.SetControllerReference(d)
	if err != nil {
		return "", errors.Wrapf(err, "failed to set owner reference for ceph filesystem %q secret", d.Name)
	}

	// Set the deployment hash as an annotation
	err = patch.DefaultAnnotator.SetLastAppliedAnnotation(d)
	if err != nil {
		return "", errors.Wrapf(err, "failed to set annotation for deployment %q", d.Name)
	}

	_, createErr := c.context.Clientset.AppsV1().Deployments(c.fs.Namespace).Create(ctx, d, metav1.CreateOptions{})
	if createErr != nil {
		if !kerrors.IsAlreadyExists(createErr) {
			return "", errors.Wrapf(createErr, "failed to create mds deployment %s", mdsConfig.ResourceName)
		}
		log.NamedInfo(nsName, logger, "deployment for mds %q already exists. updating if needed", mdsConfig.ResourceName)
		_, err = c.context.Clientset.AppsV1().Deployments(c.fs.Namespace).Get(ctx, d.Name, metav1.GetOptions{})
		if err != nil {
			return "", errors.Wrapf(err, "failed to get existing mds deployment %q for update", d.Name)
		}
	}

	if createErr != nil && kerrors.IsAlreadyExists(createErr) {
		if err = UpdateDeploymentAndWait(c.context, c.clusterInfo, d, config.MdsType, daemonLetterID, c.clusterSpec.SkipUpgradeChecks, c.clusterSpec.ContinueUpgradeAfterChecksEvenIfNotHealthy); err != nil {
			return "", errors.Wrapf(err, "failed to update mds deployment %q", d.Name)
		}
	}
	return d.GetName(), nil
}

// isCephUpgrade determines if the mds version is inferior to the image
func (c *Cluster) isCephUpgrade() (bool, error) {
	nsName := controller.NsName(c.fs.Namespace, c.fs.Name)
	allVersions, err := cephclient.GetAllCephDaemonVersions(c.context, c.clusterInfo)
	if err != nil {
		return false, err
	}
	for key := range allVersions.Mds {
		currentVersion, err := cephver.ExtractCephVersion(key)
		if err != nil {
			return false, err
		}
		if cephver.IsSuperior(c.clusterInfo.CephVersion, *currentVersion) {
			log.NamedDebug(nsName, logger, "ceph version for MDS %q is %q and target version is %q", key, currentVersion.String(), c.clusterInfo.CephVersion.String())
			return true, err
		}
	}

	return false, nil
}

func (c *Cluster) upgradeMDS() error {
	nsName := controller.NsName(c.fs.Namespace, c.fs.Name)
	log.NamedInfo(nsName, logger, "upgrading MDS cluster for filesystem %q", c.fs.Name)

	// 1. set allow_standby_replay to false
	if err := cephclient.AllowStandbyReplay(c.context, c.clusterInfo, c.fs.GetNameInCeph(), false, 0); err != nil {
		return errors.Wrap(err, "failed to setting allow_standby_replay to false")
	}

	// Standby-replay daemons are stopped automatically.
	if err := cephclient.FailAllStandbyReplayMDS(c.context, c.clusterInfo, c.fs.GetNameInCeph()); err != nil {
		return errors.Wrap(err, "failed to fail mds agent in up:standby-replay state")
	}

	// 2. set max_mds to 1
	log.NamedDebug(nsName, logger, "start setting active mds count to 1")
	if err := cephclient.SetNumMDSRanks(c.context, c.clusterInfo, c.fs.GetNameInCeph(), 1); err != nil {
		return errors.Wrapf(err, "failed setting active mds count to %d", 1)
	}

	// 3. wait for ranks to be 0
	if err := cephclient.WaitForActiveRanks(c.context, c.clusterInfo, c.fs.GetNameInCeph(), 1, false, fsWaitForActiveTimeout); err != nil {
		return errors.Wrap(err, "failed waiting for active ranks to be 1")
	}

	// 4. stop standby daemons
	daemonName, err := cephclient.GetMdsIdByRank(c.context, c.clusterInfo, c.fs.GetNameInCeph(), 0)
	if err != nil {
		return errors.Wrap(err, "failed to get mds id from rank 0")
	}
	daemonNameTokens := strings.Split(daemonName, "-")
	daemonLetterID := daemonNameTokens[len(daemonNameTokens)-1]
	desiredDeployments := map[string]bool{
		fmt.Sprintf("%s-%s-%s", AppName, c.fs.Name, daemonLetterID): true,
	}
	log.NamedDebug(nsName, logger, "stop mds other than %s", daemonName)
	err = c.scaleDownDeployments(1, 1, desiredDeployments, false)
	if err != nil {
		return errors.Wrap(err, "failed to scale down deployments during upgrade")
	}
	log.NamedDebug(nsName, logger, "waiting for all standbys gone")
	if err := cephclient.WaitForNoStandbys(c.context, c.clusterInfo, c.fs.GetNameInCeph(), 3*time.Second, 120*time.Second); err != nil {
		return errors.Wrap(err, "failed to wait for stopping all standbys")
	}

	// 5. upgrade current active deployment and wait for it to come back
	_, err = c.startDeployment(c.clusterInfo.Context, daemonLetterID)
	if err != nil {
		return errors.Wrapf(err, "failed to upgrade mds %q", daemonName)
	}
	log.NamedDebug(nsName, logger, "successfully started daemon %q", daemonName)

	// 6. all other MDS daemons will be updated and restarted by main MDS code path

	// 7. max_mds & allow_standby_replay will be reset in deferred function finishedWithDaemonUpgrade

	return nil
}

func (c *Cluster) scaleDownDeployments(replicas int32, activeCount int32, desiredDeployments map[string]bool, delete bool) error {
	nsName := controller.NsName(c.fs.Namespace, c.fs.Name)
	// Remove extraneous mds deployments if they exist
	deps, err := getMdsDeployments(c.clusterInfo.Context, c.context, c.fs.Namespace, c.fs.Name)
	if err != nil {
		return errors.Wrapf(err,
			"cannot verify the removal of extraneous mds deployments for filesystem %s. "+
				"USER should make sure that only deployments %+v exist which match the filesystem's label selector",
			c.fs.Name,
			desiredDeployments)
	}
	if !(len(deps.Items) > int(replicas)) {
		// It's possible to check if there are fewer deployments than desired here, but that's
		// checked above, and if that condition exists here, it's likely the user's manual actions.
		log.NamedDebug(nsName, logger, "The number of mds deployments (%d) is not greater than the number desired (%d). no extraneous deployments to delete",
			len(deps.Items), replicas)
		return nil
	}
	errCount := 0
	for _, d := range deps.Items {
		if _, ok := desiredDeployments[d.GetName()]; !ok {
			// if the extraneous mdses are the only ones active, Ceph may experience fs downtime
			// if deleting them too quickly; therefore, wait until the number of active mdses is desired
			if err := cephclient.WaitForActiveRanks(c.context, c.clusterInfo, c.fs.GetNameInCeph(), activeCount, true, fsWaitForActiveTimeout); err != nil {
				errCount++
				log.NamedError(nsName, logger,
					"number of active mds ranks is not as desired. it is potentially unsafe to continue with extraneous mds deletion, so stopping. "+
						"USER should delete undesired mds daemons once filesystem %s is healthy. "+
						"desired mds deployments for this filesystem are %+v. %v",
					c.fs.Name,
					desiredDeployments,
					err)
				break // stop trying to delete daemons, but continue reporting any errors below
			}

			localdeployment := d
			if !delete {
				// stop mds daemon only by scaling deployment replicas to 0
				if err := scaleMdsDeployment(c.clusterInfo.Context, c.context, c.fs.Namespace, &localdeployment, 0); err != nil {
					errCount++
					log.NamedError(nsName, logger, "failed to scale mds deployment %q. %v", localdeployment.GetName(), err)
				}
				continue
			}
			if err := deleteMdsDeployment(c.clusterInfo.Context, c.context, c.fs.Namespace, &localdeployment); err != nil {
				errCount++
				log.NamedError(nsName, logger, "failed to delete mds deployment. %v", err)
			}

			daemonName := strings.ReplaceAll(d.GetName(), fmt.Sprintf("%s-", AppName), "")
			err := c.DeleteMdsCephObjects(daemonName)
			if err != nil {
				log.NamedError(nsName, logger, "%v", err)
			}
		}
	}
	if errCount > 0 {
		return errors.Wrapf(err, "%d error(s) during deletion of extraneous mds deployments, see logs above", errCount)
	}
	deletedOrStopped := "deleted"
	if !delete {
		deletedOrStopped = "stopped"
	}
	log.NamedInfo(nsName, logger, "successfully %s unwanted MDS deployments", deletedOrStopped)

	return nil
}

func (c *Cluster) DeleteMdsCephObjects(mdsID string) error {
	nsName := controller.NsName(c.fs.Namespace, c.fs.Name)
	monStore := config.GetMonStore(c.context, c.clusterInfo)
	who := fmt.Sprintf("mds.%s", mdsID)
	err := monStore.DeleteDaemon(who)
	if err != nil {
		return errors.Wrapf(err, "failed to delete mds config for %q in mon configuration database", who)
	}
	log.NamedInfo(nsName, logger, "successfully deleted mds config for %q in mon configuration database", who)

	err = cephclient.AuthDelete(c.context, c.clusterInfo, who)
	if err != nil {
		return err
	}
	log.NamedInfo(nsName, logger, "successfully deleted mds CephX key for %q", who)
	return nil
}

// finishedWithDaemonUpgrade performs all actions necessary to bring the filesystem back to its
// ideal state following an upgrade of its daemon(s).
func finishedWithDaemonUpgrade(context *clusterd.Context, clusterInfo *cephclient.ClusterInfo, fs cephv1.CephFilesystem) error {
	fsName := fs.GetNameInCeph()
	activeMDSCount := fs.Spec.MetadataServer.ActiveCount
	nsName := controller.NsName(fs.Namespace, fs.Name)
	log.NamedDebug(nsName, logger, "restoring filesystem from daemon upgrade")
	log.NamedDebug(nsName, logger, "bringing num active MDS daemons back to %d", activeMDSCount)
	// upgrade guide for mds: https://docs.ceph.com/en/latest/cephfs/upgrading/
	if err := cephclient.SetNumMDSRanks(context, clusterInfo, fsName, activeMDSCount); err != nil {
		return errors.Wrapf(err, "Failed to restore filesystem %s following daemon upgrade", fsName)
	}

	// set allow_standby_replay back
	if err := cephclient.AllowStandbyReplay(context, clusterInfo, fsName, fs.Spec.MetadataServer.ActiveStandby, fs.Spec.MetadataServer.ActiveCount); err != nil {
		return errors.Wrap(err, "failed to set allow_standby_replay to true")
	}

	return nil
}

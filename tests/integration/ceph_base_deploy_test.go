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

package integration

import (
	"fmt"
	"testing"
	"time"

	"github.com/coreos/pkg/capnslog"
	"github.com/rook/rook/tests/framework/clients"
	"github.com/rook/rook/tests/framework/installer"
	"github.com/rook/rook/tests/framework/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	defaultNamespace = "default"
)

var logger = capnslog.NewPackageLogger("github.com/rook/rook", "integrationTest")

// Test to make sure all rook components are installed and Running
func checkIfRookClusterIsInstalled(s *suite.Suite, k8sh *utils.K8sHelper, opNamespace, clusterNamespace string, mons int) {
	logger.Infof("Make sure all Pods in Rook Cluster %s are running", clusterNamespace)
	assert.True(s.T(), k8sh.CheckPodCountAndState("rook-ceph-operator", opNamespace, 1, "Running"),
		"Make sure there is 1 rook-operator present in Running state")
	assert.True(s.T(), k8sh.CheckPodCountAndState("rook-ceph-mgr", clusterNamespace, 1, "Running"),
		"Make sure there is 1 rook-ceph-mgr present in Running state")
	assert.True(s.T(), k8sh.CheckPodCountAndState("rook-ceph-osd", clusterNamespace, 1, "Running"),
		"Make sure there is at lest 1 rook-ceph-osd present in Running state")
	assert.True(s.T(), k8sh.CheckPodCountAndState("rook-ceph-mon", clusterNamespace, mons, "Running"),
		fmt.Sprintf("Make sure there are %d rook-ceph-mon present in Running state", mons))
	assert.True(s.T(), k8sh.CheckPodCountAndState("rook-ceph-crashcollector", clusterNamespace, 1, "Running"),
		"Make sure there is at lest 1 rook-ceph-crash present in Running state")
}

func checkIfRookClusterIsHealthy(s *suite.Suite, testClient *clients.TestClient, clusterNamespace string) {
	logger.Infof("Testing cluster %s health", clusterNamespace)
	var (
		err     error
		healthy bool
	)

	retryCount := 0
	for retryCount < utils.RetryLoop {
		healthy, err = clients.IsClusterHealthy(testClient, clusterNamespace)
		if healthy {
			logger.Infof("cluster %s is healthy", clusterNamespace)
			return
		}

		retryCount++
		logger.Infof("waiting for cluster %s to become healthy. err: %+v", clusterNamespace, err)
		<-time.After(time.Duration(utils.RetryInterval) * time.Second)
	}

	require.Nil(s.T(), err)
}

func checkRookClusterCephxStatus(s *suite.Suite, k8sh *utils.K8sHelper, clusterNamespace, clusterName string) {
	logger.Infof("testing CephCluster %s CephX status", clusterNamespace)
	cluster, err := k8sh.RookClientset.CephV1().CephClusters(clusterNamespace).Get(s.T().Context(), clusterName, v1.GetOptions{})
	require.NoError(s.T(), err)

	assert.ElementsMatch(s.T(), []string{"aes", "aes256k"}, cluster.Status.Cephx.AllowedCiphers)

	// Tests AuthLoadMonKeyringIntoDatabase() that loads mon key for dump-keys use.
	assert.Equal(s.T(), "aes256k", string(cluster.Status.Cephx.Mon.KeyType))

	assert.Equal(s.T(), "aes256k", string(cluster.Status.Cephx.Mgr.KeyType))
}

func checkIfRookClusterHasHealthyIngress(s *suite.Suite, k8sh *utils.K8sHelper, clusterNamespace string) {
	logger.Infof("Testing ingress %s health", clusterNamespace)
	_, err := k8sh.GetResourceStatus("Ingress", clusterNamespace+"-dashboard", clusterNamespace)
	assert.NoError(s.T(), err)
}

func HandlePanics(r any, uninstaller func(), t func() *testing.T) {
	if r != nil {
		logger.Infof("unexpected panic occurred during test %s, --> %v", t().Name(), r)
		t().Fail()
		uninstaller()
		t().FailNow()
	}
}

// StartTestCluster installs Rook with the given settings and returns the installer and the k8s helper
func StartTestCluster(t func() *testing.T, settings *installer.TestCephSettings) (*installer.CephInstaller, *utils.K8sHelper) {
	k8shelper, err := utils.CreateK8sHelper(t)
	require.NoError(t(), err)
	settings.KubernetesVersion = k8shelper.GetK8sServerVersion()

	// Turn on DEBUG logging
	capnslog.SetGlobalLogLevel(capnslog.DEBUG)

	installer := installer.NewCephInstaller(t, k8shelper.Clientset, settings)
	isRookInstalled, err := installer.InstallRook()

	if !isRookInstalled || err != nil {
		logger.Errorf("Rook was not installed successfully: %v", err)
		if !installer.T().Failed() {
			installer.GatherAllRookLogs(t().Name(), settings.Namespace, settings.OperatorNamespace)
		}
		t().Fail()
		installer.UninstallRook()
		t().FailNow()
	}

	return installer, k8shelper
}

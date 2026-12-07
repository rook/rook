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

package file

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	"github.com/rook/rook/pkg/operator/ceph/file/mds"
	"github.com/rook/rook/pkg/operator/ceph/version"
	testopk8s "github.com/rook/rook/pkg/operator/k8sutil/test"
	testop "github.com/rook/rook/pkg/operator/test"
	exectest "github.com/rook/rook/pkg/util/exec/test"
	"github.com/stretchr/testify/assert"
	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestValidateSpec(t *testing.T) {
	context := &clusterd.Context{Executor: &exectest.MockExecutor{}}
	clusterInfo := &cephclient.ClusterInfo{Namespace: "ns"}
	fs := &cephv1.CephFilesystem{}
	clusterSpec := &cephv1.ClusterSpec{}

	// missing name
	assert.NotNil(t, validateFilesystem(context, clusterInfo, clusterSpec, fs, false))
	fs.Name = "myfs"

	// missing namespace
	assert.NotNil(t, validateFilesystem(context, clusterInfo, clusterSpec, fs, false))
	fs.Namespace = "myns"

	// missing data pools
	assert.NotNil(t, validateFilesystem(context, clusterInfo, clusterSpec, fs, false))
	p := cephv1.PoolSpec{Replicated: cephv1.ReplicatedSpec{Size: 1, RequireSafeReplicaSize: false}}
	fs.Spec.DataPools = append(fs.Spec.DataPools, cephv1.NamedPoolSpec{PoolSpec: p})

	// missing metadata pool
	assert.NotNil(t, validateFilesystem(context, clusterInfo, clusterSpec, fs, false))
	fs.Spec.MetadataPool.PoolSpec = p

	// missing mds count
	assert.NotNil(t, validateFilesystem(context, clusterInfo, clusterSpec, fs, false))
	fs.Spec.MetadataServer.ActiveCount = 1

	// valid!
	assert.Nil(t, validateFilesystem(context, clusterInfo, clusterSpec, fs, false))
}

func TestHasDuplicatePoolNames(t *testing.T) {
	// PoolSpec with no duplicates
	fs := &cephv1.CephFilesystem{
		Spec: cephv1.FilesystemSpec{
			DataPools: []cephv1.NamedPoolSpec{
				{Name: "pool1"},
				{Name: "pool2"},
			},
		},
	}

	result := hasDuplicatePoolNames(fs.Spec.DataPools)
	assert.False(t, result)

	// add duplicate pool name in the spec.
	fs.Spec.DataPools = append(fs.Spec.DataPools, cephv1.NamedPoolSpec{Name: "pool1"})
	result = hasDuplicatePoolNames(fs.Spec.DataPools)
	assert.True(t, result)
}

func TestGenerateDataPoolNames(t *testing.T) {
	fs := &Filesystem{Name: "fake", Namespace: "fake"}
	fsSpec := cephv1.FilesystemSpec{
		DataPools: []cephv1.NamedPoolSpec{
			{
				PoolSpec: cephv1.PoolSpec{Replicated: cephv1.ReplicatedSpec{Size: 1, RequireSafeReplicaSize: false}},
			},
			{
				Name:     "somename",
				PoolSpec: cephv1.PoolSpec{Replicated: cephv1.ReplicatedSpec{Size: 1, RequireSafeReplicaSize: false}},
			},
		},
	}

	expectedNames := []string{"fake-data0", "fake-somename"}
	names := generateDataPoolNames(fs, fsSpec)
	assert.Equal(t, expectedNames, names)
}

func TestPreservePoolNames(t *testing.T) {
	fs := &Filesystem{Name: "fake", Namespace: "fake"}
	fsSpec := cephv1.FilesystemSpec{
		DataPools: []cephv1.NamedPoolSpec{
			{
				PoolSpec: cephv1.PoolSpec{Replicated: cephv1.ReplicatedSpec{Size: 1, RequireSafeReplicaSize: false}},
			},
			{
				Name:     "somename",
				PoolSpec: cephv1.PoolSpec{Replicated: cephv1.ReplicatedSpec{Size: 1, RequireSafeReplicaSize: false}},
			},
		},
		PreservePoolNames: true,
	}

	expectedNames := []string{"fake-data0", "somename"}
	names := generateDataPoolNames(fs, fsSpec)
	assert.Equal(t, expectedNames, names)
}

func isBasePoolOperation(fsName, command string, args []string) bool {
	if reflect.DeepEqual(args[0:7], []string{"osd", "pool", "create", fsName + "-metadata", "16", "replicated", fsName + "-metadata"}) {
		return true
	} else if reflect.DeepEqual(args[0:5], []string{"osd", "crush", "rule", "create-replicated", fsName + "-metadata"}) {
		return true
	} else if reflect.DeepEqual(args[0:6], []string{"osd", "pool", "set", fsName + "-metadata", "size", "1"}) {
		return true
	} else if reflect.DeepEqual(args[0:7], []string{"osd", "pool", "create", fsName + "-data0", "32", "replicated", fsName + "-data0"}) {
		return true
	} else if reflect.DeepEqual(args[0:5], []string{"osd", "crush", "rule", "create-replicated", fsName + "-data0"}) {
		return true
	} else if reflect.DeepEqual(args[0:6], []string{"osd", "pool", "set", fsName + "-data0", "size", "1"}) {
		return true
	} else if reflect.DeepEqual(args[0:4], []string{"fs", "add_data_pool", fsName, fsName + "-data0"}) {
		return true
	}
	return false
}

func fsExecutor(t *testing.T, fsName, configDir string, multiFS bool, createDataPoolCount, addDataPoolCount *int) *exectest.MockExecutor {
	mdsmap := cephclient.CephFilesystemDetails{
		ID: 0,
		MDSMap: cephclient.MDSMap{
			FilesystemName: fsName,
			MetadataPool:   2,
			MaxMDS:         1,
			Up: map[string]int{
				"mds_0": 123,
			},
			DataPools: []int{3},
			Info: map[string]cephclient.MDSInfo{
				"gid_123": {
					GID:   123,
					State: "up:active",
					Name:  fmt.Sprintf("%s-%s", fsName, "a"),
				},
				"gid_124": {
					GID:   124,
					State: "up:standby-replay",
					Name:  fmt.Sprintf("%s-%s", fsName, "b"),
				},
			},
		},
	}
	createdFsResponse, _ := json.Marshal(mdsmap)
	firstGet := true

	if multiFS {
		return &exectest.MockExecutor{
			MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
				if slices.Contains(args, "fs") && slices.Contains(args, "get") {
					if firstGet {
						firstGet = false
						return "", errors.New("fs doesn't exist")
					}
					return string(createdFsResponse), nil
				} else if slices.Contains(args, "fs") && slices.Contains(args, "ls") {
					return `[{"name":"myfs","metadata_pool":"myfs-metadata","metadata_pool_id":4,"data_pool_ids":[5],"data_pools":["myfs-data0"]},{"name":"myfs2","metadata_pool":"myfs2-metadata","metadata_pool_id":6,"data_pool_ids":[7],"data_pools":["myfs2-data0"]},{"name":"leseb","metadata_pool":"cephfs.leseb.meta","metadata_pool_id":8,"data_pool_ids":[9],"data_pools":["cephfs.leseb.data"]}]`, nil
				} else if slices.Contains(args, "fs") && slices.Contains(args, "dump") {
					return `{"standbys":[], "filesystems":[]}`, nil
				} else if reflect.DeepEqual(args[0:5], []string{"fs", "subvolumegroup", "create", fsName, defaultCSISubvolumeGroup}) {
					return "", nil
				} else if slices.Contains(args, "osd") && slices.Contains(args, "lspools") {
					return "[]", nil
				} else if slices.Contains(args, "mds") && slices.Contains(args, "fail") {
					return "", nil
				} else if isBasePoolOperation(fsName, command, args) {
					return "", nil
				} else if reflect.DeepEqual(args[0:5], []string{"fs", "new", fsName, fsName + "-metadata", fsName + "-data0"}) {
					return "", nil
				} else if slices.Contains(args, "auth") && slices.Contains(args, "get-or-create-key") {
					return "{\"key\":\"mysecurekey\"}", nil
				} else if slices.Contains(args, "auth") && slices.Contains(args, "del") {
					return "", nil
				} else if slices.Contains(args, "config") && slices.Contains(args, "get") {
					return "{}", nil
				} else if slices.Contains(args, "config") && slices.Contains(args, "mds_cache_memory_limit") {
					return "", nil
				} else if slices.Contains(args, "set") && slices.Contains(args, "max_mds") {
					return "", nil
				} else if slices.Contains(args, "set") && slices.Contains(args, "allow_standby_replay") {
					return "", nil
				} else if slices.Contains(args, "set") && slices.Contains(args, "standby_count_wanted") {
					return "", nil
				} else if slices.Contains(args, "config") && slices.Contains(args, "mds_join_fs") {
					return "", nil
				} else if slices.Contains(args, "flag") && slices.Contains(args, "enable_multiple") {
					return "", nil
				} else if len(args) >= 3 && args[0] == "osd" && args[1] == "crush" && args[2] == "dump" {
					return `{"rules":[]}`, nil
				} else if len(args) >= 4 && args[0] == "osd" && args[1] == "crush" && args[2] == "rule" && args[3] == "rm" {
					return "", nil
				} else if reflect.DeepEqual(args[0:5], []string{"osd", "crush", "rule", "create-replicated", fsName + "-data1"}) {
					return "", nil
				} else if reflect.DeepEqual(args[0:4], []string{"osd", "pool", "create", fsName + "-data1"}) {
					*createDataPoolCount++
					return "", nil
				} else if reflect.DeepEqual(args[0:6], []string{"osd", "pool", "set", fsName + "-data1", "size", "1"}) {
					return "", nil
				} else if reflect.DeepEqual(args[0:4], []string{"fs", "add_data_pool", fsName, fsName + "-data1"}) {
					*addDataPoolCount++
					return "", nil
				} else if reflect.DeepEqual(args[0:5], []string{"osd", "crush", "rule", "create-replicated", fsName + "-named-pool"}) {
					return "", nil
				} else if reflect.DeepEqual(args[0:4], []string{"osd", "pool", "create", fsName + "-named-pool"}) {
					*createDataPoolCount++
					return "", nil
				} else if reflect.DeepEqual(args[0:6], []string{"osd", "pool", "set", fsName + "-named-pool", "size", "1"}) {
					return "", nil
				} else if reflect.DeepEqual(args[0:4], []string{"fs", "add_data_pool", fsName, fsName + "-named-pool"}) {
					*addDataPoolCount++
					return "", nil
				} else if reflect.DeepEqual(args[0:3], []string{"osd", "pool", "get"}) {
					return "", errors.New("test pool does not exist yet")
				} else if slices.Contains(args, "versions") {
					versionStr, _ := json.Marshal(
						map[string]map[string]int{
							"mds": {
								"ceph version 19.0.0-0-g2f728b9 (2f728b952cf293dd7f809ad8a0f5b5d040c43010) squid (stable)": 2,
							},
						})
					return string(versionStr), nil
				}

				assert.Fail(t, fmt.Sprintf("Unexpected command %q %q", command, args))
				return "", nil
			},
		}
	}

	return &exectest.MockExecutor{
		MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
			if slices.Contains(args, "fs") && slices.Contains(args, "get") {
				if firstGet {
					firstGet = false
					return "", errors.New("fs doesn't exist")
				}
				return string(createdFsResponse), nil
			} else if slices.Contains(args, "fs") && slices.Contains(args, "ls") {
				return "[]", nil
			} else if slices.Contains(args, "fs") && slices.Contains(args, "dump") {
				return `{"standbys":[], "filesystems":[]}`, nil
			} else if reflect.DeepEqual(args[0:5], []string{"fs", "subvolumegroup", "create", fsName, defaultCSISubvolumeGroup}) {
				return "", nil
			} else if reflect.DeepEqual(args[0:5], []string{"fs", "subvolumegroup", "info", fsName, defaultCSISubvolumeGroup}) {
				return "", nil
			} else if slices.Contains(args, "osd") && slices.Contains(args, "lspools") {
				return "[]", nil
			} else if slices.Contains(args, "mds") && slices.Contains(args, "fail") {
				return "", nil
			} else if isBasePoolOperation(fsName, command, args) {
				return "", nil
			} else if reflect.DeepEqual(args[0:5], []string{"fs", "new", fsName, fsName + "-metadata", fsName + "-data0"}) {
				return "", nil
			} else if slices.Contains(args, "auth") && slices.Contains(args, "get-or-create-key") {
				return "{\"key\":\"mysecurekey\"}", nil
			} else if slices.Contains(args, "auth") && slices.Contains(args, "del") {
				return "", nil
			} else if slices.Contains(args, "auth") && slices.Contains(args, "rotate") {
				return `[{"key":"myrotatedkey"}]`, nil
			} else if slices.Contains(args, "config") && slices.Contains(args, "mds_cache_memory_limit") {
				return "", nil
			} else if slices.Contains(args, "set") && slices.Contains(args, "max_mds") {
				return "", nil
			} else if slices.Contains(args, "set") && slices.Contains(args, "allow_standby_replay") {
				return "", nil
			} else if slices.Contains(args, "set") && slices.Contains(args, "standby_count_wanted") {
				return "", nil
			} else if slices.Contains(args, "config") && slices.Contains(args, "mds_join_fs") {
				return "", nil
			} else if slices.Contains(args, "flag") && slices.Contains(args, "enable_multiple") {
				return "", nil
			} else if slices.Contains(args, "config") && slices.Contains(args, "get") {
				return "{}", nil
			} else if len(args) >= 3 && args[0] == "osd" && args[1] == "crush" && args[2] == "dump" {
				return `{"rules":[]}`, nil
			} else if len(args) >= 4 && args[0] == "osd" && args[1] == "crush" && args[2] == "rule" && args[3] == "rm" {
				return "", nil
			} else if reflect.DeepEqual(args[0:5], []string{"osd", "crush", "rule", "create-replicated", fsName + "-data1"}) {
				return "", nil
			} else if reflect.DeepEqual(args[0:3], []string{"osd", "pool", "application"}) {
				return "", nil
			} else if reflect.DeepEqual(args[0:4], []string{"osd", "pool", "create", fsName + "-data1"}) {
				*createDataPoolCount++
				return "", nil
			} else if reflect.DeepEqual(args[0:6], []string{"osd", "pool", "set", fsName + "-data1", "size", "1"}) {
				return "", nil
			} else if reflect.DeepEqual(args[0:4], []string{"fs", "add_data_pool", fsName, fsName + "-data1"}) {
				*addDataPoolCount++
				return "", nil
			} else if reflect.DeepEqual(args[0:5], []string{"osd", "crush", "rule", "create-replicated", fsName + "-named-pool"}) {
				return "", nil
			} else if reflect.DeepEqual(args[0:4], []string{"osd", "pool", "create", fsName + "-named-pool"}) {
				*createDataPoolCount++
				return "", nil
			} else if reflect.DeepEqual(args[0:6], []string{"osd", "pool", "set", fsName + "-named-pool", "size", "1"}) {
				return "", nil
			} else if reflect.DeepEqual(args[0:3], []string{"osd", "pool", "get"}) {
				return "", errors.New("test pool does not exist yet")
			} else if reflect.DeepEqual(args[0:4], []string{"fs", "add_data_pool", fsName, fsName + "-named-pool"}) {
				*addDataPoolCount++
				return "", nil
			} else if slices.Contains(args, "versions") {
				versionStr, _ := json.Marshal(
					map[string]map[string]int{
						"mds": {
							"ceph version 19.2.0-0-g2f728b9 (2f728b952cf293dd7f809ad8a0f5b5d040c43010) squid (stable)": 2,
						},
					})
				return string(versionStr), nil
			}
			assert.Fail(t, fmt.Sprintf("Unexpected command %q %q", command, args))
			return "", nil
		},
	}
}

func fsTest(fsName string) cephv1.CephFilesystem {
	return cephv1.CephFilesystem{
		ObjectMeta: metav1.ObjectMeta{Name: fsName, Namespace: "ns"},
		Spec: cephv1.FilesystemSpec{
			MetadataPool: cephv1.NamedPoolSpec{
				PoolSpec: cephv1.PoolSpec{Replicated: cephv1.ReplicatedSpec{Size: 1, RequireSafeReplicaSize: false}},
			},
			DataPools: []cephv1.NamedPoolSpec{
				{
					PoolSpec: cephv1.PoolSpec{Replicated: cephv1.ReplicatedSpec{Size: 1, RequireSafeReplicaSize: false}},
				},
			},
			MetadataServer: cephv1.MetadataServerSpec{
				ActiveCount:   1,
				ActiveStandby: true,
				Resources: v1.ResourceRequirements{
					Limits: v1.ResourceList{
						v1.ResourceMemory: *resource.NewQuantity(4294967296, resource.BinarySI),
					},
					Requests: v1.ResourceList{
						v1.ResourceMemory: *resource.NewQuantity(1337.0, resource.BinarySI),
					},
				},
			},
		},
	}
}

func TestCreateFilesystem(t *testing.T) {
	ctx := t.Context()
	var deploymentsUpdated *[]*apps.Deployment
	mds.UpdateDeploymentAndWait, deploymentsUpdated = testopk8s.UpdateDeploymentAndWaitStub()
	configDir := t.TempDir()
	fsName := "myfs"
	addDataPoolCount := 0
	createDataPoolCount := 0
	executor := fsExecutor(t, fsName, configDir, false, &createDataPoolCount, &addDataPoolCount)
	clientset := testop.New(t, 1)
	context := &clusterd.Context{
		Executor:  executor,
		ConfigDir: configDir,
		Clientset: clientset,
	}
	fs := fsTest(fsName)
	clusterInfo := &cephclient.ClusterInfo{FSID: "myfsid", CephVersion: version.Squid, Context: ctx}
	ownerInfo := cephclient.NewMinimumOwnerInfoWithOwnerRef()

	t.Run("start basic filesystem", func(t *testing.T) {
		// start a basic cluster
		err := createFilesystem(context, clusterInfo, fs, &cephv1.ClusterSpec{}, ownerInfo, "/var/lib/rook/", false)
		assert.Nil(t, err)
		validateStart(ctx, t, context, fs)
		assert.ElementsMatch(t, []string{}, testopk8s.DeploymentNamesUpdated(deploymentsUpdated))
		testopk8s.ClearDeploymentsUpdated(deploymentsUpdated)
	})

	t.Run("start again should no-op", func(t *testing.T) {
		err := createFilesystem(context, clusterInfo, fs, &cephv1.ClusterSpec{}, ownerInfo, "/var/lib/rook/", false)
		assert.Nil(t, err)
		validateStart(ctx, t, context, fs)
		assert.ElementsMatch(t, []string{fmt.Sprintf("rook-ceph-mds-%s-a", fsName), fmt.Sprintf("rook-ceph-mds-%s-b", fsName)}, testopk8s.DeploymentNamesUpdated(deploymentsUpdated))
		testopk8s.ClearDeploymentsUpdated(deploymentsUpdated)
	})

	t.Run("mds with the skip reconcile label is not reconciled", func(t *testing.T) {
		skipped := fmt.Sprintf("rook-ceph-mds-%s-b", fsName)
		d, err := clientset.AppsV1().Deployments(fs.Namespace).Get(ctx, skipped, metav1.GetOptions{})
		assert.NoError(t, err)
		d.Labels[cephv1.SkipReconcileLabelKey] = "true"
		_, err = clientset.AppsV1().Deployments(fs.Namespace).Update(ctx, d, metav1.UpdateOptions{})
		assert.NoError(t, err)

		err = createFilesystem(context, clusterInfo, fs, &cephv1.ClusterSpec{}, ownerInfo, "/var/lib/rook/", false)
		assert.NoError(t, err)
		// only the other mds is updated, and the skipped deployment is not removed
		assert.ElementsMatch(t, []string{fmt.Sprintf("rook-ceph-mds-%s-a", fsName)}, testopk8s.DeploymentNamesUpdated(deploymentsUpdated))
		_, err = clientset.AppsV1().Deployments(fs.Namespace).Get(ctx, skipped, metav1.GetOptions{})
		assert.NoError(t, err)

		delete(d.Labels, cephv1.SkipReconcileLabelKey)
		_, err = clientset.AppsV1().Deployments(fs.Namespace).Update(ctx, d, metav1.UpdateOptions{})
		assert.NoError(t, err)
		testopk8s.ClearDeploymentsUpdated(deploymentsUpdated)
	})

	t.Run("increasing the number of data pools should be successful.", func(t *testing.T) {
		context = &clusterd.Context{
			Executor:  executor,
			ConfigDir: configDir,
			Clientset: clientset,
		}
		// add not named pool, with default naming
		fs.Spec.DataPools = append(fs.Spec.DataPools, cephv1.NamedPoolSpec{
			PoolSpec: cephv1.PoolSpec{Replicated: cephv1.ReplicatedSpec{Size: 1, RequireSafeReplicaSize: false}},
		})
		// add named pool
		fs.Spec.DataPools = append(fs.Spec.DataPools, cephv1.NamedPoolSpec{
			Name:     "named-pool",
			PoolSpec: cephv1.PoolSpec{Replicated: cephv1.ReplicatedSpec{Size: 1, RequireSafeReplicaSize: false}},
		})
		err := createFilesystem(context, clusterInfo, fs, &cephv1.ClusterSpec{}, ownerInfo, "/var/lib/rook/", false)
		assert.Nil(t, err)
		validateStart(ctx, t, context, fs)
		assert.ElementsMatch(t, []string{fmt.Sprintf("rook-ceph-mds-%s-a", fsName), fmt.Sprintf("rook-ceph-mds-%s-b", fsName)}, testopk8s.DeploymentNamesUpdated(deploymentsUpdated))
		assert.Equal(t, 2, createDataPoolCount)
		assert.Equal(t, 2, addDataPoolCount)
		testopk8s.ClearDeploymentsUpdated(deploymentsUpdated)
	})

	t.Run("multi filesystem creation should succeed", func(t *testing.T) {
		clusterInfo.CephVersion = version.Squid
		err := createFilesystem(context, clusterInfo, fs, &cephv1.ClusterSpec{}, ownerInfo, "/var/lib/rook/", false)
		assert.NoError(t, err)
	})
}

func TestUpgradeFilesystem(t *testing.T) {
	ctx := t.Context()
	var deploymentsUpdated *[]*apps.Deployment
	mds.UpdateDeploymentAndWait, deploymentsUpdated = testopk8s.UpdateDeploymentAndWaitStub()
	configDir := t.TempDir()

	fsName := "myfs"
	addDataPoolCount := 0
	createDataPoolCount := 0
	executor := fsExecutor(t, fsName, configDir, false, &createDataPoolCount, &addDataPoolCount)
	clientset := testop.New(t, 1)
	context := &clusterd.Context{
		Executor:  executor,
		ConfigDir: configDir,
		Clientset: clientset,
	}
	fs := fsTest(fsName)
	clusterInfo := &cephclient.ClusterInfo{FSID: "myfsid", CephVersion: version.Squid, Context: ctx}

	// start a basic cluster for upgrade
	ownerInfo := cephclient.NewMinimumOwnerInfoWithOwnerRef()
	err := createFilesystem(context, clusterInfo, fs, &cephv1.ClusterSpec{}, ownerInfo, "/var/lib/rook/", false)
	assert.NoError(t, err)
	validateStart(ctx, t, context, fs)
	assert.ElementsMatch(t, []string{}, testopk8s.DeploymentNamesUpdated(deploymentsUpdated))
	testopk8s.ClearDeploymentsUpdated(deploymentsUpdated)

	// do upgrade
	clusterInfo.CephVersion = version.Squid
	context = &clusterd.Context{
		Executor:  executor,
		ConfigDir: configDir,
		Clientset: clientset,
	}
	err = createFilesystem(context, clusterInfo, fs, &cephv1.ClusterSpec{}, ownerInfo, "/var/lib/rook/", false)
	assert.NoError(t, err)

	// test fail standby daemon failed
	mdsmap := cephclient.CephFilesystemDetails{
		ID: 0,
		MDSMap: cephclient.MDSMap{
			FilesystemName: fsName,
			MetadataPool:   2,
			MaxMDS:         1,
			Up: map[string]int{
				"mds_0": 123,
			},
			DataPools: []int{3},
			Info: map[string]cephclient.MDSInfo{
				"gid_123": {
					GID:   123,
					State: "up:active",
					Name:  fmt.Sprintf("%s-%s", fsName, "a"),
				},
				"gid_124": {
					GID:   124,
					State: "up:standby-replay",
					Name:  fmt.Sprintf("%s-%s", fsName, "b"),
				},
			},
		},
	}
	createdFsResponse, _ := json.Marshal(mdsmap)

	// actual version
	clusterInfo.CephVersion = version.Squid
	// mocked version to cause an error different from the actual version
	mockedVersionStr, _ := json.Marshal(
		map[string]map[string]int{
			"mds": {
				"ceph version 18.2.0-0-g2f728b9 (2f728b952cf293dd7f809ad8a0f5b5d040c43010) reef (stable)": 2,
			},
		})
	executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
		if slices.Contains(args, "fs") {
			if slices.Contains(args, "get") {
				return string(createdFsResponse), nil
			} else if slices.Contains(args, "ls") {
				return "[]", nil
			} else if slices.Contains(args, "dump") {
				return `{"standbys":[], "filesystems":[]}`, nil
			} else if slices.Contains(args, "subvolumegroup") {
				return "[]", nil
			}
		}
		if slices.Contains(args, "osd") {
			if slices.Contains(args, "lspools") {
				return "[]", nil
			}
			if slices.Contains(args, "pool") && slices.Contains(args, "application") {
				if slices.Contains(args, "get") {
					return `{"":{}}`, nil
				}
				return "[]", nil
			}
			if reflect.DeepEqual(args[1:3], []string{"pool", "get"}) {
				return "", errors.New("test pool does not exist yet")
			}
		}
		if slices.Contains(args, "mds") && slices.Contains(args, "fail") {
			return "", errors.New("fail mds failed")
		}
		if isBasePoolOperation(fsName, command, args) {
			return "", nil
		}
		if reflect.DeepEqual(args[0:5], []string{"fs", "new", fsName, fsName + "-metadata", fsName + "-data0"}) {
			return "", nil
		}
		if slices.Contains(args, "auth") {
			if slices.Contains(args, "get-or-create-key") {
				return "{\"key\":\"mysecurekey\"}", nil
			} else if slices.Contains(args, "auth") && slices.Contains(args, "del") {
				return "", nil
			}
		}
		if slices.Contains(args, "config") {
			if slices.Contains(args, "mds_cache_memory_limit") {
				return "", nil
			} else if slices.Contains(args, "mds_join_fs") {
				return "", nil
			} else if slices.Contains(args, "get") {
				return "{}", nil
			}
		}
		if slices.Contains(args, "set") {
			if slices.Contains(args, "max_mds") {
				return "", nil
			} else if slices.Contains(args, "allow_standby_replay") {
				return "", nil
			} else if slices.Contains(args, "standby_count_wanted") {
				return "", nil
			}
		}
		if slices.Contains(args, "versions") {
			return string(mockedVersionStr), nil
		}
		assert.Fail(t, fmt.Sprintf("Unexpected command %q %q", command, args))
		return "", nil
	}
	// do upgrade
	context = &clusterd.Context{
		Executor:  executor,
		ConfigDir: configDir,
		Clientset: clientset,
	}
	err = createFilesystem(context, clusterInfo, fs, &cephv1.ClusterSpec{}, ownerInfo, "/var/lib/rook/", false)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "fail mds failed")
}

func TestCreateNopoolFilesystem(t *testing.T) {
	ctx := t.Context()
	clientset := testop.New(t, 3)
	configDir := t.TempDir()
	executor := &exectest.MockExecutor{
		MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
			if !strings.Contains(command, "ceph-authtool") {
				return "{\"key\":\"mysecurekey\"}", nil
			}
			return "", errors.New("unknown command error")
		},
	}
	context := &clusterd.Context{
		Executor:  executor,
		ConfigDir: configDir,
		Clientset: clientset,
	}
	fs := cephv1.CephFilesystem{
		ObjectMeta: metav1.ObjectMeta{Name: "myfs", Namespace: "ns"},
		Spec: cephv1.FilesystemSpec{
			MetadataServer: cephv1.MetadataServerSpec{
				ActiveCount:   1,
				ActiveStandby: true,
			},
		},
	}
	clusterInfo := &cephclient.ClusterInfo{FSID: "myfsid", Context: ctx}

	// start a basic cluster
	ownerInfo := cephclient.NewMinimumOwnerInfoWithOwnerRef()
	err := createFilesystem(context, clusterInfo, fs, &cephv1.ClusterSpec{}, ownerInfo, "/var/lib/rook/", false)
	assert.Nil(t, err)
	validateStart(ctx, t, context, fs)

	// starting again should be a no-op
	err = createFilesystem(context, clusterInfo, fs, &cephv1.ClusterSpec{}, ownerInfo, "/var/lib/rook/", false)
	assert.Nil(t, err)
	validateStart(ctx, t, context, fs)
}

func validateStart(ctx context.Context, t *testing.T, context *clusterd.Context, fs cephv1.CephFilesystem) {
	r, err := context.Clientset.AppsV1().Deployments(fs.Namespace).Get(ctx, fmt.Sprintf("rook-ceph-mds-%s-a", fs.Name), metav1.GetOptions{})
	assert.Nil(t, err)
	assert.Equal(t, fmt.Sprintf("rook-ceph-mds-%s-a", fs.Name), r.Name)

	r, err = context.Clientset.AppsV1().Deployments(fs.Namespace).Get(ctx, fmt.Sprintf("rook-ceph-mds-%s-b", fs.Name), metav1.GetOptions{})
	assert.Nil(t, err)
	assert.Equal(t, fmt.Sprintf("rook-ceph-mds-%s-b", fs.Name), r.Name)
}

// TestFilesystemNameOverride verifies that spec.name is used wherever Rook refers to the filesystem
// in Ceph, while the Kubernetes resources, the MDS daemon names and the default pool names are
// still derived from the name of the CephFilesystem resource.
func TestFilesystemNameOverride(t *testing.T) {
	ctx := t.Context()
	mds.UpdateDeploymentAndWait, _ = testopk8s.UpdateDeploymentAndWaitStub()
	configDir := t.TempDir()
	crName := "myfs"
	cephName := "my_ceph_fs"

	fsExists := false
	commands := [][]string{}
	run := func(command string, args ...string) (string, error) {
		commands = append(commands, args)
		switch {
		case args[0] == "fs" && args[1] == "get":
			if !fsExists {
				return "", errors.New("fs doesn't exist")
			}
			details := cephclient.CephFilesystemDetails{MDSMap: cephclient.MDSMap{FilesystemName: args[2], MetadataPool: 2, MaxMDS: 1, DataPools: []int{3}}}
			out, _ := json.Marshal(details)
			return string(out), nil
		case args[0] == "fs" && args[1] == "new":
			fsExists = true
			return "", nil
		case args[0] == "fs" && args[1] == "ls":
			return "[]", nil
		case args[0] == "fs" && args[1] == "dump":
			return `{"standbys":[], "filesystems":[]}`, nil
		case args[0] == "osd" && args[1] == "lspools":
			return "[]", nil
		case args[0] == "osd" && args[1] == "crush" && args[2] == "dump":
			return `{"rules":[]}`, nil
		case args[0] == "osd" && args[1] == "pool" && args[2] == "get":
			return "", errors.New("test pool does not exist yet")
		case args[0] == "auth" && args[1] == "get-or-create-key":
			return `{"key":"mysecurekey"}`, nil
		case args[0] == "config" && args[1] == "get":
			return "{}", nil
		case args[0] == "versions":
			return `{"mds":{"ceph version 19.2.0-0-g2f728b9 (2f728b952cf293dd7f809ad8a0f5b5d040c43010) squid (stable)":2}}`, nil
		}
		return "", nil
	}
	executor := &exectest.MockExecutor{
		MockExecuteCommandWithOutput: run,
		MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, args ...string) (string, error) {
			return run(command, args...)
		},
	}
	clientset := testop.New(t, 1)
	context := &clusterd.Context{Executor: executor, ConfigDir: configDir, Clientset: clientset}
	clusterInfo := &cephclient.ClusterInfo{FSID: "myfsid", CephVersion: version.Squid, Context: ctx}
	ownerInfo := cephclient.NewMinimumOwnerInfoWithOwnerRef()

	fs := fsTest(crName)
	fs.Spec.Name = cephName

	// hasCommand reports whether a command starting with the given arguments was run
	hasCommand := func(prefix ...string) bool {
		for _, args := range commands {
			if len(args) >= len(prefix) && reflect.DeepEqual(args[0:len(prefix)], prefix) {
				return true
			}
		}
		return false
	}
	// assertNoFSCommandForCRName fails if any "ceph fs" command addressed a filesystem named
	// after the resource instead of the name in Ceph
	assertNoFSCommandForCRName := func(t *testing.T) {
		for _, args := range commands {
			if args[0] == "fs" && len(args) > 2 {
				assert.NotEqual(t, crName, args[2], "command %v must not use the resource name as the filesystem name", args)
			}
		}
	}

	t.Run("create", func(t *testing.T) {
		err := createFilesystem(context, clusterInfo, fs, &cephv1.ClusterSpec{}, ownerInfo, "/var/lib/rook/", false)
		assert.NoError(t, err)

		// the filesystem is created with the name from the spec on pools named after the resource
		assert.True(t, hasCommand("fs", "new", cephName, crName+"-metadata", crName+"-data0"))
		assert.True(t, hasCommand("fs", "set", cephName, "allow_standby_replay"))
		assert.True(t, hasCommand("fs", "subvolumegroup", "create", cephName, defaultCSISubvolumeGroup))
		assertNoFSCommandForCRName(t)

		// the mds daemons are named after the resource and join the filesystem by its name in Ceph
		assert.True(t, hasCommand("config", "set", "mds."+crName+"-a", "mds_join_fs", cephName))
		assert.True(t, hasCommand("config", "set", "mds."+crName+"-b", "mds_join_fs", cephName))

		// the deployments are named and labeled after the resource
		validateStart(ctx, t, context, fs)
		d, err := clientset.AppsV1().Deployments(fs.Namespace).Get(ctx, "rook-ceph-mds-"+crName+"-a", metav1.GetOptions{})
		assert.NoError(t, err)
		assert.Equal(t, crName, d.Labels["rook_file_system"])
		assert.Equal(t, crName+"-a", d.Labels["mds"])
		// the liveness probe looks for the mds in the filesystem by its name in Ceph
		probe := strings.Join(d.Spec.Template.Spec.Containers[0].LivenessProbe.Exec.Command, " ")
		assert.Contains(t, probe, fmt.Sprintf("FILESYSTEM_NAME=%q", cephName))
	})

	t.Run("update existing filesystem", func(t *testing.T) {
		commands = [][]string{}
		fs.Spec.MetadataServer.ActiveCount = 2
		err := createFilesystem(context, clusterInfo, fs, &cephv1.ClusterSpec{}, ownerInfo, "/var/lib/rook/", false)
		assert.NoError(t, err)

		assert.False(t, hasCommand("fs", "new"))
		assert.True(t, hasCommand("fs", "get", cephName))
		assert.True(t, hasCommand("fs", "set", cephName, "max_mds", "2"))
		assert.True(t, hasCommand("fs", "add_data_pool", cephName, crName+"-data0"))
		assertNoFSCommandForCRName(t)
	})

	t.Run("delete", func(t *testing.T) {
		commands = [][]string{}
		err := deleteFilesystem(context, clusterInfo, fs, &cephv1.ClusterSpec{}, ownerInfo, "/var/lib/rook/")
		assert.NoError(t, err)

		assert.True(t, hasCommand("fs", "fail", cephName))
		assert.True(t, hasCommand("fs", "rm", cephName))
		assert.True(t, hasCommand("auth", "del", "mds."+crName+"-a"))
		assertNoFSCommandForCRName(t)
	})

	t.Run("delete preserves the filesystem", func(t *testing.T) {
		commands = [][]string{}
		fs.Spec.PreserveFilesystemOnDelete = true
		err := deleteFilesystem(context, clusterInfo, fs, &cephv1.ClusterSpec{}, ownerInfo, "/var/lib/rook/")
		assert.NoError(t, err)

		assert.False(t, hasCommand("fs", "rm"))
		assertNoFSCommandForCRName(t)
	})
}

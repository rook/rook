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

// Package pool to manage a rook pool.
package pool

import (
	"context"
	"testing"

	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	exectest "github.com/rook/rook/pkg/util/exec/test"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestValidatePool(t *testing.T) {
	context := &clusterd.Context{Executor: &exectest.MockExecutor{}}
	clusterInfo := &cephclient.ClusterInfo{Namespace: "myns"}
	clusterSpec := &cephv1.ClusterSpec{}

	t.Run("not specifying replication or EC settings is invalid", func(t *testing.T) {
		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Name: "mypool", Namespace: clusterInfo.Namespace}}
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "either of erasurecoded or replicated fields should be set")
	})

	t.Run("must specify name", func(t *testing.T) {
		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Namespace: clusterInfo.Namespace}}
		p.Spec.Replicated.Size = 3
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.Error(t, err)
	})

	t.Run("must specify namespace", func(t *testing.T) {
		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Name: "mypool"}}
		p.Spec.Replicated.Size = 3
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.Error(t, err)
	})

	t.Run("must not specify both replication and EC settings", func(t *testing.T) {
		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Name: "mypool", Namespace: clusterInfo.Namespace}}
		p.Spec.Replicated.Size = 1
		p.Spec.Replicated.RequireSafeReplicaSize = false
		p.Spec.ErasureCoded.CodingChunks = 2
		p.Spec.ErasureCoded.DataChunks = 3
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.Error(t, err)
	})

	t.Run("succeed with replication settings", func(t *testing.T) {
		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Name: "mypool", Namespace: clusterInfo.Namespace}}
		p.Spec.Replicated.Size = 1
		p.Spec.Replicated.RequireSafeReplicaSize = false
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.NoError(t, err)
	})

	t.Run("size is 1 and RequireSafeReplicaSize is true", func(t *testing.T) {
		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Name: "mypool", Namespace: clusterInfo.Namespace}}
		p.Spec.Replicated.Size = 1
		p.Spec.Replicated.RequireSafeReplicaSize = true
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.Error(t, err)
	})

	t.Run("succeed with ec settings", func(t *testing.T) {
		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Name: "mypool", Namespace: clusterInfo.Namespace}}
		p.Spec.ErasureCoded.CodingChunks = 1
		p.Spec.ErasureCoded.DataChunks = 2
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.NoError(t, err)
	})

	t.Run("fail Parameters['compression_mode'] is unknown", func(t *testing.T) {
		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Name: "mypool", Namespace: clusterInfo.Namespace}}
		p.Spec.Replicated.Size = 1
		p.Spec.Replicated.RequireSafeReplicaSize = false
		p.Spec.Parameters = map[string]string{"compression_mode": "foo"}
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.Error(t, err)
		assert.EqualError(t, err, "failed to validate pool spec unknown compression mode \"foo\"")
		assert.Equal(t, "foo", p.Spec.Parameters["compression_mode"])
	})

	t.Run("success Parameters['compression_mode'] is known", func(t *testing.T) {
		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Name: "mypool", Namespace: clusterInfo.Namespace}}
		p.Spec.Replicated.Size = 1
		p.Spec.Replicated.RequireSafeReplicaSize = false
		p.Spec.Parameters = map[string]string{"compression_mode": "aggressive"}
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.NoError(t, err)
	})

	t.Run("fail since replica size is lower than ReplicasPerFailureDomain", func(t *testing.T) {
		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Name: "mypool", Namespace: clusterInfo.Namespace}}
		p.Spec.Replicated.Size = 1
		p.Spec.Replicated.ReplicasPerFailureDomain = 2
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.Error(t, err)
	})

	t.Run("fail since replica size is equal than ReplicasPerFailureDomain", func(t *testing.T) {
		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Name: "mypool", Namespace: clusterInfo.Namespace}}
		p.Spec.Replicated.Size = 2
		p.Spec.Replicated.ReplicasPerFailureDomain = 2
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.Error(t, err)
	})

	t.Run("fail since ReplicasPerFailureDomain is not a power of 2", func(t *testing.T) {
		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Name: "mypool", Namespace: clusterInfo.Namespace}}
		p.Spec.Replicated.Size = 4
		p.Spec.Replicated.ReplicasPerFailureDomain = 3
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.Error(t, err)
	})

	t.Run("fail since ReplicasPerFailureDomain is not a power of 2", func(t *testing.T) {
		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Name: "mypool", Namespace: clusterInfo.Namespace}}
		p.Spec.Replicated.Size = 4
		p.Spec.Replicated.ReplicasPerFailureDomain = 5
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.Error(t, err)
	})

	t.Run("failure the sub domain does not exist", func(t *testing.T) {
		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Name: "mypool", Namespace: clusterInfo.Namespace}}
		p.Spec.Replicated.SubFailureDomain = "dummy"
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.Error(t, err)
	})

	t.Run("succeed with ec pool and valid compression mode", func(t *testing.T) {
		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Name: "mypool", Namespace: clusterInfo.Namespace}}
		p.Spec.ErasureCoded.CodingChunks = 1
		p.Spec.ErasureCoded.DataChunks = 2
		p.Spec.CompressionMode = "passive"
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.NoError(t, err)
	})

	t.Run("fail unrecognized mirroring mode", func(t *testing.T) {
		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Name: "mypool", Namespace: clusterInfo.Namespace}}
		p.Spec.Replicated.Size = 3
		p.Spec.Mirroring.Enabled = true
		p.Spec.Mirroring.Mode = "foo"
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.Error(t, err)
		assert.EqualError(t, err, "unrecognized mirroring mode \"foo\". only 'image and 'pool' are supported")
	})

	t.Run("success known mirroring mode", func(t *testing.T) {
		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Name: "mypool", Namespace: clusterInfo.Namespace}}
		p.Spec.Replicated.Size = 3
		p.Spec.Mirroring.Enabled = true
		p.Spec.Mirroring.Mode = "pool"
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.NoError(t, err)
	})

	t.Run("fail mirroring mode no interval specified", func(t *testing.T) {
		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Name: "mypool", Namespace: clusterInfo.Namespace}}
		p.Spec.Replicated.Size = 3
		p.Spec.Mirroring.Enabled = true
		p.Spec.Mirroring.Mode = "pool"
		p.Spec.Mirroring.SnapshotSchedules = []cephv1.SnapshotScheduleSpec{{StartTime: "14:00:00-05:00"}}
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.Error(t, err)
		assert.EqualError(t, err, "schedule interval cannot be empty if start time is specified")
	})

	t.Run("fail mirroring mode we have a snap interval", func(t *testing.T) {
		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Name: "mypool", Namespace: clusterInfo.Namespace}}
		p.Spec.Replicated.Size = 3
		p.Spec.Mirroring.Enabled = true
		p.Spec.Mirroring.Mode = "pool"
		p.Spec.Mirroring.SnapshotSchedules = []cephv1.SnapshotScheduleSpec{{Interval: "24h"}}
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.NoError(t, err)
	})

	t.Run("failure and subfailure domains", func(t *testing.T) {
		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Name: "mypool", Namespace: clusterInfo.Namespace}}
		p.Spec.Replicated.Size = 3
		p.Spec.FailureDomain = "host"
		p.Spec.Replicated.SubFailureDomain = "host"
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.Error(t, err)
		assert.EqualError(t, err, "failure and subfailure domain cannot be identical")
	})

	t.Run("fail when deviceClass not set and cache says cluster has device classes", func(t *testing.T) {
		clusterDeviceClassCache.Delete("myns")
		clusterDeviceClassCache.Store("myns", true)

		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Name: "mypool", Namespace: "myns"}}
		p.Spec.Replicated.Size = 3
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "pool must specify a deviceClass")
	})

	t.Run("succeed when deviceClass not set and cache says cluster has no device classes", func(t *testing.T) {
		clusterDeviceClassCache.Delete("myns")
		clusterDeviceClassCache.Store("myns", false)

		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Name: "mypool", Namespace: "myns"}}
		p.Spec.Replicated.Size = 3
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.NoError(t, err)
	})

	t.Run("succeed when deviceClass is set and cache says cluster has device classes", func(t *testing.T) {
		clusterDeviceClassCache.Delete("myns")
		clusterDeviceClassCache.Store("myns", true)

		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Name: "mypool", Namespace: "myns"}}
		p.Spec.Replicated.Size = 3
		p.Spec.DeviceClass = "ssd"
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.NoError(t, err)
	})

	t.Run("succeed when cache is empty (namespace not populated yet)", func(t *testing.T) {
		clusterDeviceClassCache.Delete("myns")

		p := cephv1.CephBlockPool{ObjectMeta: metav1.ObjectMeta{Name: "mypool", Namespace: "myns"}}
		p.Spec.Replicated.Size = 3
		err := validatePool(context, clusterInfo, clusterSpec, &p)
		assert.NoError(t, err)
	})
}

func TestScanClusterDeviceClasses(t *testing.T) {
	t.Run("returns true when CephBlockPool has deviceClass", func(t *testing.T) {
		clusterDeviceClassCache.Delete("test-ns-1")
		blockPool := cephv1.CephBlockPool{}
		blockPool.Spec.DeviceClass = "ssd"
		blockPools := []cephv1.CephBlockPool{blockPool}

		hasDeviceClass := ScanClusterDeviceClasses("test-ns-1", blockPools, nil, nil, nil)
		assert.True(t, hasDeviceClass)

		cached, exists := clusterDeviceClassCache.Load("test-ns-1")
		assert.True(t, exists)
		assert.True(t, cached.(bool))
	})

	t.Run("returns true when CephFilesystem datapool has deviceClass", func(t *testing.T) {
		clusterDeviceClassCache.Delete("test-ns-2")
		dataPool := cephv1.NamedPoolSpec{}
		dataPool.DeviceClass = "ssd"
		fs := cephv1.CephFilesystem{}
		fs.Spec.DataPools = []cephv1.NamedPoolSpec{dataPool}
		fileSystems := []cephv1.CephFilesystem{fs}

		hasDeviceClass := ScanClusterDeviceClasses("test-ns-2", nil, fileSystems, nil, nil)
		assert.True(t, hasDeviceClass)

		cached, exists := clusterDeviceClassCache.Load("test-ns-2")
		assert.True(t, exists)
		assert.True(t, cached.(bool))
	})

	t.Run("returns true when CephObjectStore datapool has deviceClass", func(t *testing.T) {
		clusterDeviceClassCache.Delete("test-ns-3")
		store := cephv1.CephObjectStore{}
		store.Spec.DataPool.DeviceClass = "ssd"
		objectStores := []cephv1.CephObjectStore{store}

		hasDeviceClass := ScanClusterDeviceClasses("test-ns-3", nil, nil, objectStores, nil)
		assert.True(t, hasDeviceClass)

		cached, exists := clusterDeviceClassCache.Load("test-ns-3")
		assert.True(t, exists)
		assert.True(t, cached.(bool))
	})

	t.Run("returns false when no pools have deviceClass", func(t *testing.T) {
		clusterDeviceClassCache.Delete("test-ns-4")
		blockPool := cephv1.CephBlockPool{}
		blockPool.Spec.DeviceClass = ""
		blockPools := []cephv1.CephBlockPool{blockPool}

		hasDeviceClass := ScanClusterDeviceClasses("test-ns-4", blockPools, nil, nil, nil)
		assert.False(t, hasDeviceClass)

		cached, exists := clusterDeviceClassCache.Load("test-ns-4")
		assert.True(t, exists)
		assert.False(t, cached.(bool))
	})

	t.Run("returns true when multiple pool types have deviceClass", func(t *testing.T) {
		clusterDeviceClassCache.Delete("test-ns-5")
		blockPool := cephv1.CephBlockPool{}
		blockPool.Spec.DeviceClass = ""
		blockPools := []cephv1.CephBlockPool{blockPool}

		dataPool := cephv1.NamedPoolSpec{}
		dataPool.DeviceClass = "ssd"
		fs := cephv1.CephFilesystem{}
		fs.Spec.DataPools = []cephv1.NamedPoolSpec{dataPool}
		fileSystems := []cephv1.CephFilesystem{fs}

		hasDeviceClass := ScanClusterDeviceClasses("test-ns-5", blockPools, fileSystems, nil, nil)
		assert.True(t, hasDeviceClass)
	})

	t.Run("early exit when first CephBlockPool has deviceClass", func(t *testing.T) {
		clusterDeviceClassCache.Delete("test-ns-6")
		blockPool1 := cephv1.CephBlockPool{}
		blockPool1.Spec.DeviceClass = "ssd"
		blockPool2 := cephv1.CephBlockPool{}
		blockPool2.Spec.DeviceClass = "hdd"
		blockPools := []cephv1.CephBlockPool{blockPool1, blockPool2}

		hasDeviceClass := ScanClusterDeviceClasses("test-ns-6", blockPools, nil, nil, nil)
		assert.True(t, hasDeviceClass)
	})

	t.Run("returns true when metadataPool has deviceClass", func(t *testing.T) {
		clusterDeviceClassCache.Delete("test-ns-7")
		store := cephv1.CephObjectStore{}
		store.Spec.MetadataPool.DeviceClass = "ssd"
		objectStores := []cephv1.CephObjectStore{store}

		hasDeviceClass := ScanClusterDeviceClasses("test-ns-7", nil, nil, objectStores, nil)
		assert.True(t, hasDeviceClass)

		cached, exists := clusterDeviceClassCache.Load("test-ns-7")
		assert.True(t, exists)
		assert.True(t, cached.(bool))
	})

	t.Run("returns true when CephObjectZone has deviceClass", func(t *testing.T) {
		clusterDeviceClassCache.Delete("test-ns-8")
		zone := cephv1.CephObjectZone{}
		zone.Spec.DataPool.DeviceClass = "ssd"
		objectZones := []cephv1.CephObjectZone{zone}

		hasDeviceClass := ScanClusterDeviceClasses("test-ns-8", nil, nil, nil, objectZones)
		assert.True(t, hasDeviceClass)

		cached, exists := clusterDeviceClassCache.Load("test-ns-8")
		assert.True(t, exists)
		assert.True(t, cached.(bool))
	})
}

func TestValidateCrushProperties(t *testing.T) {
	executor := &exectest.MockExecutor{}
	context := &clusterd.Context{Executor: executor}
	clusterInfo := cephclient.AdminTestClusterInfo("mycluster")
	executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
		logger.Infof("Command: %s %v", command, args)
		if args[1] == "crush" && args[2] == "dump" {
			return `{"types":[{"type_id": 0,"name": "osd"}],"buckets":[{"id": -1,"name":"default"},{"id": -2,"name":"good"}, {"id": -3,"name":"host"}]}`, nil
		}
		return "", errors.Errorf("unexpected ceph command %q", args)
	}

	// succeed with a failure domain that exists
	p := &cephv1.CephBlockPool{
		ObjectMeta: metav1.ObjectMeta{Name: "mypool", Namespace: clusterInfo.Namespace},
		Spec: cephv1.NamedBlockPoolSpec{
			PoolSpec: cephv1.PoolSpec{
				Replicated: cephv1.ReplicatedSpec{Size: 1, RequireSafeReplicaSize: false},
			},
		},
	}
	clusterSpec := &cephv1.ClusterSpec{}

	err := validatePool(context, clusterInfo, clusterSpec, p)
	assert.Nil(t, err)

	// fail with a failure domain that doesn't exist
	p.Spec.FailureDomain = "doesntexist"
	err = validatePool(context, clusterInfo, clusterSpec, p)
	assert.NotNil(t, err)

	// fail with a crush root that doesn't exist
	p.Spec.FailureDomain = "osd"
	p.Spec.CrushRoot = "bad"
	err = validatePool(context, clusterInfo, clusterSpec, p)
	assert.NotNil(t, err)

	// fail with a crush root that does exist
	p.Spec.CrushRoot = "good"
	err = validatePool(context, clusterInfo, clusterSpec, p)
	assert.Nil(t, err)

	// Success replica size is 4 and replicasPerFailureDomain is 2
	p.Spec.Replicated.Size = 4
	p.Spec.Replicated.ReplicasPerFailureDomain = 2
	err = validatePool(context, clusterInfo, clusterSpec, p)
	assert.NoError(t, err)
}

func TestValidateDeviceClasses(t *testing.T) {
	testcases := []struct {
		name                       string
		primaryDeviceClassOutput   string
		secondaryDeviceClassOutput string
		hybridStorageSpec          *cephv1.HybridStorageSpec
		isValidSpec                bool
	}{
		{
			name:                       "valid hybridStorageSpec",
			primaryDeviceClassOutput:   "[0, 1, 2]",
			secondaryDeviceClassOutput: "[3, 4, 5]",
			hybridStorageSpec: &cephv1.HybridStorageSpec{
				PrimaryDeviceClass:   "ssd",
				SecondaryDeviceClass: "hdd",
			},
			isValidSpec: true,
		},
		{
			name:                       "invalid hybridStorageSpec.PrimaryDeviceClass",
			primaryDeviceClassOutput:   "[]",
			secondaryDeviceClassOutput: "[3, 4, 5]",
			hybridStorageSpec: &cephv1.HybridStorageSpec{
				PrimaryDeviceClass:   "ssd",
				SecondaryDeviceClass: "hdd",
			},
			isValidSpec: false,
		},
		{
			name:                       "invalid hybridStorageSpec.SecondaryDeviceClass",
			primaryDeviceClassOutput:   "[0, 1, 2]",
			secondaryDeviceClassOutput: "[]",
			hybridStorageSpec: &cephv1.HybridStorageSpec{
				PrimaryDeviceClass:   "ssd",
				SecondaryDeviceClass: "hdd",
			},
			isValidSpec: false,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			clusterInfo := cephclient.AdminTestClusterInfo("mycluster")
			executor := &exectest.MockExecutor{}
			context := &clusterd.Context{Executor: executor}
			executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
				logger.Infof("ExecuteCommandWithOutputFile: %s %v", command, args)
				if args[1] == "crush" && args[2] == "class" && args[3] == "ls-osd" && args[4] == "ssd" {
					// Mock executor for `ceph osd crush class ls-osd ssd`
					return tc.primaryDeviceClassOutput, nil
				} else if args[1] == "crush" && args[2] == "class" && args[3] == "ls-osd" && args[4] == "hdd" {
					// Mock executor for `ceph osd crush class ls-osd hdd`
					return tc.secondaryDeviceClassOutput, nil
				}
				return "", nil
			}

			p := &cephv1.PoolSpec{
				Replicated: cephv1.ReplicatedSpec{
					HybridStorage: tc.hybridStorageSpec,
				},
			}

			err := validateDeviceClasses(context, clusterInfo, p)
			if tc.isValidSpec {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func TestClusterUsesDeviceClasses(t *testing.T) {
	assert.NoError(t, cephv1.AddToScheme(scheme.Scheme))

	t.Run("successfully lists all pool types and populates cache", func(t *testing.T) {
		clusterDeviceClassCache.Delete("test-ns")
		blockPool := cephv1.CephBlockPool{}
		blockPool.Spec.DeviceClass = "ssd"
		blockPoolList := &cephv1.CephBlockPoolList{Items: []cephv1.CephBlockPool{blockPool}}

		fakeClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithLists(blockPoolList).Build()
		clusterInfo := cephclient.AdminTestClusterInfo("mycluster")
		clusterInfo.Namespace = "test-ns"

		_, err := ClusterUsesDeviceClasses(context.Background(), fakeClient, clusterInfo)
		assert.NoError(t, err)

		// Verify cache was populated by scanning
		_, exists := clusterDeviceClassCache.Load("test-ns")
		assert.True(t, exists, "cache should be populated after listing")
	})

	t.Run("returns no error when Lists succeed with empty results", func(t *testing.T) {
		clusterDeviceClassCache.Delete("test-ns-empty")
		blockPoolList := &cephv1.CephBlockPoolList{Items: []cephv1.CephBlockPool{}}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithLists(blockPoolList).Build()
		clusterInfo := cephclient.AdminTestClusterInfo("mycluster")
		clusterInfo.Namespace = "test-ns-empty"

		_, err := ClusterUsesDeviceClasses(context.Background(), fakeClient, clusterInfo)
		assert.NoError(t, err)
	})

	t.Run("caches result for namespace when no device classes used", func(t *testing.T) {
		clusterDeviceClassCache.Delete("test-ns-cache")
		blockPoolList := &cephv1.CephBlockPoolList{Items: []cephv1.CephBlockPool{}}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithLists(blockPoolList).Build()
		clusterInfo := cephclient.AdminTestClusterInfo("mycluster")
		clusterInfo.Namespace = "test-ns-cache"

		_, err := ClusterUsesDeviceClasses(context.Background(), fakeClient, clusterInfo)
		assert.NoError(t, err)

		cached, exists := clusterDeviceClassCache.Load("test-ns-cache")
		assert.True(t, exists)
		assert.False(t, cached.(bool))
	})
}

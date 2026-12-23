/* Copyright 2016 The Rook Authors. All rights reserved.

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

package object

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	"github.com/rook/rook/pkg/daemon/ceph/client"
	cephver "github.com/rook/rook/pkg/operator/ceph/version"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/rook/rook/pkg/util/exec"
	exectest "github.com/rook/rook/pkg/util/exec/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	kexec "k8s.io/utils/exec"
)

const (
	//nolint:gosec // only test values, not a real secret
	dashboardAdminCreateJSON = `{
    "user_id": "dashboard-admin",
    "display_name": "dashboard-admin",
    "email": "",
    "suspended": 0,
    "max_buckets": 1000,
    "subusers": [],
    "keys": [
        {
            "user": "dashboard-admin",
            "access_key": "VFKF8SSU9L3L2UR03Z8C",
            "secret_key": "5U4e2MkXHgXstfWkxGZOI6AXDfVUkDDHM7Dwc3mY"
        }
    ],
    "swift_keys": [],
    "caps": [],
    "op_mask": "read, write, delete",
    "system": "true",
    "temp_url_keys": [],
    "type": "rgw",
    "mfa_ids": [],
	"user_quota": {
		"enabled": false,
		"check_on_raw": false,
		"max_size": -1,
		"max_size_kb": 0,
		"max_objects": -1
	}
}`
	objectZoneJson = `{
		"id": "c1a20ed9-6370-4abd-b78c-bdf0da2a8dbb",
		"name": "store-a",
		"domain_root": "rgw-meta-pool:store-a.meta.root",
		"control_pool": "rgw-meta-pool:store-a.control",
		"gc_pool": "rgw-meta-pool:store-a.log.gc",
		"lc_pool": "rgw-meta-pool:store-a.log.lc",
		"log_pool": "rgw-meta-pool:store-a.log",
		"intent_log_pool": "rgw-meta-pool:store-a.log.intent",
		"usage_log_pool": "rgw-meta-pool:store-a.log.usage",
		"roles_pool": "rgw-meta-pool:store-a.meta.roles",
		"reshard_pool": "rgw-meta-pool:store-a.log.reshard",
		"user_keys_pool": "rgw-meta-pool:store-a.meta.users.keys",
		"user_email_pool": "rgw-meta-pool:store-a.meta.users.email",
		"user_swift_pool": "rgw-meta-pool:store-a.meta.users.swift",
		"user_uid_pool": "rgw-meta-pool:store-a.meta.users.uid",
		"otp_pool": "rgw-meta-pool:store-a.otp",
		"system_key": {
			"access_key": "",
			"secret_key": ""
		},
		"placement_pools": [
			{
				"key": "default-placement",
				"val": {
					"index_pool": "rgw-meta-pool:store-a.buckets.index",
					"storage_classes": {
						"STANDARD": {
							"data_pool": "rgw-data-pool:store-a.buckets.data"
						}
					},
					"data_extra_pool": "rgw-meta-pool:store-a.buckets.non-ec",
					"index_type": 0,
					"inline_data": true
				}
			}
		],
		"realm_id": "e7f176c6-d207-459c-aa04-c3334300ddc6",
		"notif_pool": "rgw-meta-pool:store-a.log.notif"
	}`
	objectZoneSharedPoolsJsonTempl = `{
  "id": "c1a20ed9-6370-4abd-b78c-bdf0da2a8dbb",
  "name": "store-a",
  "domain_root": "%[1]s:store-a.meta.root",
  "control_pool": "%[1]s:store-a.control",
  "gc_pool": "%[1]s:store-a.log.gc",
  "lc_pool": "%[1]s:store-a.log.lc",
  "log_pool": "%[1]s:store-a.log",
  "intent_log_pool": "%[1]s:store-a.log.intent",
  "usage_log_pool": "%[1]s:store-a.log.usage",
  "roles_pool": "%[1]s:store-a.meta.roles",
  "reshard_pool": "%[1]s:store-a.log.reshard",
  "user_keys_pool": "%[1]s:store-a.meta.users.keys",
  "user_email_pool": "%[1]s:store-a.meta.users.email",
  "user_swift_pool": "%[1]s:store-a.meta.users.swift",
  "user_uid_pool": "%[1]s:store-a.meta.users.uid",
  "otp_pool": "%[1]s:store-a.otp",
  "system_key": {
    "access_key": "",
    "secret_key": ""
  },
  "placement_pools": [
    {
      "key": "default-placement",
      "val": {
        "data_extra_pool": "%[1]s:store-a.buckets.non-ec",
        "index_pool": "%[1]s:store-a.buckets.index",
        "index_type": 0,
        "inline_data": true,
        "storage_classes": {
          "STANDARD": {
            "data_pool": "%[2]s:store-a.buckets.data"
          }
        }
      }
    }
  ],
  "realm_id": "e7f176c6-d207-459c-aa04-c3334300ddc6",
  "notif_pool": "%[1]s:store-a.log.notif"
}`

	objectZonegroupJson = `{
    "id": "610c9e3d-19e7-40b0-9f88-03319c4bc65a",
    "name": "store-a",
    "api_name": "test",
    "is_master": true,
    "endpoints": [
        "https://rook-ceph-rgw-test.rook-ceph.svc:443"
    ],
    "hostnames": [],
    "hostnames_s3website": [],
    "master_zone": "f539c2c0-e1ed-4c42-9294-41742352eeae",
    "zones": [
        {
            "id": "f539c2c0-e1ed-4c42-9294-41742352eeae",
            "name": "test",
            "endpoints": [
                "https://rook-ceph-rgw-test.rook-ceph.svc:443"
            ]
        }
    ],
    "placement_targets": [
        {
            "name": "default-placement",
            "tags": [],
            "storage_classes": [
                "STANDARD"
            ]
        }
    ],
    "default_placement": "default-placement",
    "realm_id": "29e28253-be54-4581-90dd-206020d2fcdd",
    "sync_policy": {
        "groups": []
    },
    "enabled_features": [
        "resharding"
    ]
}`

	//#nosec G101 -- The credentials are just for the unit tests
	access_key = "VFKF8SSU9L3L2UR03Z8C"
	//#nosec G101 -- The credentials are just for the unit tests
	secret_key = "5U4e2MkXHgXstfWkxGZOI6AXDfVUkDDHM7Dwc3mY"

	// What `ceph dashboard get-rgw-api-{access,secret}-key` prints once the dashboard has
	// configured credentials itself: a Python dict repr mapping each realm to a key of the
	// dashboard's own user, rather than a single key.
	//#nosec G101 -- The credentials are just for the unit tests
	accessKeyRealmMap = `{'store-a': 'VFKF8SSU9L3L2UR03Z8C'}`
	//#nosec G101 -- The credentials are just for the unit tests
	secretKeyRealmMap = `{'store-a': '5U4e2MkXHgXstfWkxGZOI6AXDfVUkDDHM7Dwc3mY'}`

	// A dashboard-admin user left behind by an operator that stored the realm map as its keys.
	//#nosec G101 -- The credentials are just for the unit tests
	dashboardAdminRealmMapJSON = `{
    "user_id": "dashboard-admin",
    "display_name": "dashboard-admin",
    "email": "",
    "keys": [
        {
            "user": "dashboard-admin",
            "access_key": "{'store-a': 'VFKF8SSU9L3L2UR03Z8C'}",
            "secret_key": "{'store-a': '5U4e2MkXHgXstfWkxGZOI6AXDfVUkDDHM7Dwc3mY'}"
        }
    ],
    "system": "true",
    "type": "rgw"
}`
)

func TestReconcileRealm(t *testing.T) {
	executorFunc := func(command string, args ...string) (string, error) {
		idResponse := `{"id":"test-id"}`
		logger.Infof("Execute: %s %v", command, args)
		return idResponse, nil
	}
	executorFuncTimeout := func(timeout time.Duration, command string, args ...string) (string, error) {
		testResponse := `{"id": "test-id"}`
		logger.Infof("Execute: %s %v", command, args)
		return testResponse, nil
	}
	executor := &exectest.MockExecutor{
		MockExecuteCommandWithOutput:         executorFunc,
		MockExecuteCommandWithCombinedOutput: executorFunc,
		MockExecuteCommandWithTimeout:        executorFuncTimeout,
	}

	storeName := "myobject"
	context := &clusterd.Context{Executor: executor}
	objContext := NewContext(context, &client.ClusterInfo{Namespace: "mycluster"}, storeName)
	// create the first realm, marked as default
	store := cephv1.CephObjectStore{}
	err := configureObjectStore(objContext, &store, nil)
	assert.Nil(t, err)

	// create the second realm, not marked as default
	err = configureObjectStore(objContext, &store, nil)
	assert.Nil(t, err)
}

func TestConfigureObjectStoreWithCustomEndpoints(t *testing.T) {
	// zonegroup get returns master zonegroup with master zone
	zoneGroupJSON := `{
		"id": "fg8ff110-d3fd-49b4-b24f-f6cd3dddfedf",
		"name": "zonegroup-a",
		"api_name": "zonegroup-a",
		"is_master": true,
		"endpoints": ["https://custom.endpoint:443"],
		"master_zone": "6cb39d2c-3005-49da-9be3-c1a92a97d28a",
		"zones": [
			{
				"id": "6cb39d2c-3005-49da-9be3-c1a92a97d28a",
				"name": "zone-a",
				"endpoints": ["https://custom.endpoint:443"]
			}
		],
		"realm_id": "237e6250-5f7d-4b85-9359-8cb2b1848507"
	}`
	// zone get returns zone whose ID matches master_zone above (so it is master)
	zoneJSON := `{"id": "6cb39d2c-3005-49da-9be3-c1a92a97d28a", "name": "zone-a"}`

	calledUserInfo := false
	calledUserCreate := false

	ns := "rook-ceph"
	realmName := "realm-a"

	ctx := t.Context()
	secret := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      realmName + "-keys",
		},
		//nolint:gosec // only test values
		Data: map[string][]byte{
			"access-key": []byte("testAccessKey"),
			"secret-key": []byte("testSecretKey"),
		},
	}
	clientset := k8sfake.NewClientset(secret)

	executor := &exectest.MockExecutor{
		MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, args ...string) (string, error) {
			logger.Infof("TestConfigureObjectStoreWithCustomEndpoints: %s %v", command, args)
			switch args[0] {
			case "zonegroup":
				if args[1] == "get" {
					return zoneGroupJSON, nil
				}
			case "zone":
				if args[1] == "get" {
					return zoneJSON, nil
				}
			case "user":
				if args[1] == "info" {
					calledUserInfo = true
					// EINVAL signals user not found → triggers user create
					return "", exectest.MockExecCommandReturns(t, "", "", int(syscall.EINVAL))
				}
				if args[1] == "create" {
					calledUserCreate = true
					return `{"user_id": "realm-a-system-user"}`, nil
				}
			}
			return "", nil
		},
	}

	clusterCtx := &clusterd.Context{Executor: executor, Clientset: clientset}
	clusterInfo := &client.ClusterInfo{Namespace: ns, Context: ctx}
	objContext := NewContext(clusterCtx, clusterInfo, "my-store")
	objContext.Realm = realmName
	objContext.ZoneGroup = "zonegroup-a"
	objContext.Zone = "zone-a"

	store := &cephv1.CephObjectStore{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "my-store"},
		Spec: cephv1.ObjectStoreSpec{
			Zone: cephv1.ZoneSpec{Name: "zone-a"},
		},
	}
	zone := &cephv1.CephObjectZone{
		Spec: cephv1.ObjectZoneSpec{
			CustomEndpoints: []string{"https://custom.endpoint:443"},
		},
	}

	err := configureObjectStore(objContext, store, zone)
	assert.NoError(t, err)
	assert.True(t, calledUserInfo, "expected user info to be called for system user")
	assert.True(t, calledUserCreate, "expected user create to be called for system user")
}

func TestConfigureStoreWithSharedPools(t *testing.T) {
	sharedMetaPoolAlreadySet, sharedDataPoolAlreadySet := "", ""
	zoneGetCalled := false
	zoneSetCalled := false
	zoneGroupGetCalled := false
	zoneGroupSetCalled := false
	placementModifyCalled := false
	mockExecutorFuncOutput := func(command string, args ...string) (string, error) {
		logger.Infof("Command: %s %v", command, args)
		if args[0] == "osd" && args[1] == "lspools" {
			return `[{"poolnum":14,"poolname":"test-meta"},{"poolnum":15,"poolname":"test-data"},{"poolnum":16,"poolname":"fast-meta"},{"poolnum":17,"poolname":"fast-data"}]`, nil
		}
		return "", errors.Errorf("unexpected ceph command %q", args)
	}

	executorFuncTimeout := func(timeout time.Duration, command string, args ...string) (string, error) {
		logger.Infof("CommandTimeout: %s %v", command, args)
		if args[0] == "zone" {
			if args[1] == "get" {
				zoneGetCalled = true
				if sharedDataPoolAlreadySet == "" && sharedMetaPoolAlreadySet == "" {
					replaceDataPool := "rgw-data-pool:store-a.buckets.data"
					return strings.ReplaceAll(objectZoneJson, replaceDataPool, "datapool:store-a.buckets.data"), nil
				}
				return fmt.Sprintf(objectZoneSharedPoolsJsonTempl, sharedMetaPoolAlreadySet, sharedDataPoolAlreadySet), nil
			} else if args[1] == "set" {
				zoneSetCalled = true
				for _, arg := range args {
					if !strings.HasPrefix(arg, "--infile=") {
						continue
					}
					file := strings.TrimPrefix(arg, "--infile=")
					inBytes, err := os.ReadFile(file)
					if err != nil {
						panic(err)
					}
					return string(inBytes), nil
				}
				return objectZoneJson, nil
			} else if args[1] == "placement" && args[2] == "modify" {
				placementModifyCalled = true
				return objectZoneJson, nil
			}
		} else if args[0] == "zonegroup" {
			if args[1] == "get" {
				zoneGroupGetCalled = true
				return objectZonegroupJson, nil
			} else if args[1] == "set" {
				zoneGroupSetCalled = true
				for _, arg := range args {
					if !strings.HasPrefix(arg, "--infile=") {
						continue
					}
					file := strings.TrimPrefix(arg, "--infile=")
					inBytes, err := os.ReadFile(file)
					if err != nil {
						panic(err)
					}
					return string(inBytes), nil
				}
				return objectZonegroupJson, nil
			}
		}
		return "", errors.Errorf("unexpected ceph command %q", args)
	}
	executor := &exectest.MockExecutor{
		MockExecuteCommandWithOutput:         mockExecutorFuncOutput,
		MockExecuteCommandWithCombinedOutput: mockExecutorFuncOutput,
		MockExecuteCommandWithTimeout:        executorFuncTimeout,
	}
	context := &Context{
		Context:     &clusterd.Context{Executor: executor},
		Name:        "myobj",
		Realm:       "myobj",
		ZoneGroup:   "myobj",
		Zone:        "myobj",
		clusterInfo: client.AdminTestClusterInfo("mycluster"),
	}

	t.Run("no shared pools", func(t *testing.T) {
		// No shared pools specified, so skip the config
		sharedPools := cephv1.ObjectSharedPoolsSpec{}
		err := ConfigureSharedPoolsForZone(context, sharedPools)
		assert.NoError(t, err)
		assert.False(t, zoneGetCalled)
		assert.False(t, zoneSetCalled)
		assert.False(t, placementModifyCalled)
		assert.False(t, zoneGroupGetCalled)
		assert.False(t, zoneGroupSetCalled)
	})
	t.Run("configure the zone", func(t *testing.T) {
		sharedPools := cephv1.ObjectSharedPoolsSpec{
			MetadataPoolName: "test-meta",
			DataPoolName:     "test-data",
		}
		err := ConfigureSharedPoolsForZone(context, sharedPools)
		assert.NoError(t, err)
		assert.True(t, zoneGetCalled)
		assert.True(t, zoneSetCalled)
		assert.False(t, placementModifyCalled) // mock returns applied namespaces, no workaround needed
		assert.True(t, zoneGroupGetCalled)
		assert.False(t, zoneGroupSetCalled) // zone group is set only if extra pool placements specified
	})
	t.Run("configure with new default placement", func(t *testing.T) {
		sharedPools := cephv1.ObjectSharedPoolsSpec{
			PoolPlacements: []cephv1.PoolPlacementSpec{
				{
					Name:             "default",
					Default:          true,
					MetadataPoolName: "test-meta",
					DataPoolName:     "test-data",
				},
			},
		}
		err := ConfigureSharedPoolsForZone(context, sharedPools)
		assert.NoError(t, err)
		assert.True(t, zoneGetCalled)
		assert.True(t, zoneSetCalled)
		assert.False(t, placementModifyCalled) // mock returns applied namespaces, no workaround needed
		assert.True(t, zoneGroupGetCalled)
		assert.True(t, zoneGroupSetCalled)
	})
	t.Run("data pool already set", func(t *testing.T) {
		// reset
		zoneGroupSetCalled = false
		// Simulate that the data pool has already been set and the zone update can be skipped
		sharedPools := cephv1.ObjectSharedPoolsSpec{
			MetadataPoolName: "test-meta",
			DataPoolName:     "test-data",
		}
		sharedMetaPoolAlreadySet, sharedDataPoolAlreadySet = "test-meta", "test-data"
		zoneGetCalled = false
		zoneSetCalled = false
		placementModifyCalled = false
		err := ConfigureSharedPoolsForZone(context, sharedPools)
		assert.True(t, zoneGetCalled)
		assert.False(t, zoneSetCalled)
		assert.False(t, placementModifyCalled) // mock returns applied namespaces, no workaround needed
		assert.NoError(t, err)
		assert.True(t, zoneGroupGetCalled)
		assert.False(t, zoneGroupSetCalled)
	})
	t.Run("configure with extra placement", func(t *testing.T) {
		sharedPools := cephv1.ObjectSharedPoolsSpec{
			PoolPlacements: []cephv1.PoolPlacementSpec{
				{
					Name:             "default",
					Default:          true,
					MetadataPoolName: "test-meta",
					DataPoolName:     "test-data",
				},
				{
					Name:             "fast",
					MetadataPoolName: "fast-meta",
					DataPoolName:     "fast-data",
				},
			},
		}
		err := ConfigureSharedPoolsForZone(context, sharedPools)
		assert.NoError(t, err)
		assert.True(t, zoneGetCalled)
		assert.True(t, zoneSetCalled)
		assert.False(t, placementModifyCalled) // mock returns applied namespaces, no workaround needed
		assert.True(t, zoneGroupGetCalled)
		assert.True(t, zoneGroupSetCalled)
	})
}

func TestConfigureSharedPoolsForZoneReloadsGatewaysOnlyWhenDedupPoolIsReset(t *testing.T) {
	sharedPools := cephv1.ObjectSharedPoolsSpec{MetadataPoolName: "test-meta", DataPoolName: "test-data"}

	tests := []struct {
		name string
		// pools the zone's system and placement pools are on before the reconcile
		zoneMetaPool, zoneDataPool string
		dedupPool                  string
		// the forced commit fails, and then so does the zone set that restores dedup_pool
		failCommit, failRestore bool
		wantDedupPool           string
		wantZoneSet             bool
		wantCommit              bool
		wantErr                 string
	}{
		{
			name:         "dedup_pool in the shared metadata pool is reset and the gateways reload",
			zoneMetaPool: "test-meta", zoneDataPool: "test-data",
			dedupPool:     "test-meta:store-a.dedup",
			wantDedupPool: "store-a.rgw.dedup",
			wantZoneSet:   true,
			wantCommit:    true,
		},
		{
			name:         "failed reload restores dedup_pool so the next reconcile retries",
			zoneMetaPool: "test-meta", zoneDataPool: "test-data",
			dedupPool:     "test-meta:store-a.dedup",
			failCommit:    true,
			wantDedupPool: "store-a.rgw.dedup",
			wantZoneSet:   true,
			wantCommit:    true,
			wantErr:       "restored it so the next reconcile retries; do not run dedup on zone store-a until a reconcile succeeds",
		},
		{
			name:         "failed reload and failed restore: the gateways must be restarted",
			zoneMetaPool: "test-meta", zoneDataPool: "test-data",
			dedupPool:     "test-meta:store-a.dedup",
			failCommit:    true,
			failRestore:   true,
			wantDedupPool: "store-a.rgw.dedup",
			wantZoneSet:   true,
			wantCommit:    true,
			wantErr:       "restart the gateways before running dedup",
		},
		{
			name:         "dedup_pool already on its own pool: nothing to reload",
			zoneMetaPool: "test-meta", zoneDataPool: "test-data",
			dedupPool:     "store-a.rgw.dedup",
			wantDedupPool: "store-a.rgw.dedup",
			wantZoneSet:   false,
			wantCommit:    false,
		},
		{
			name:         "dedup_pool overridden to a pool of its own: nothing to reload",
			zoneMetaPool: "test-meta", zoneDataPool: "test-data",
			dedupPool:     "my-dedup",
			wantDedupPool: "my-dedup",
			wantZoneSet:   false,
			wantCommit:    false,
		},
		{
			name:         "zone change that leaves dedup_pool alone does not force a reload",
			zoneMetaPool: "old-meta", zoneDataPool: "old-data",
			dedupPool:     "store-a.rgw.dedup",
			wantDedupPool: "store-a.rgw.dedup",
			wantZoneSet:   true,
			wantCommit:    false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			zone := map[string]any{}
			require.NoError(t, json.Unmarshal([]byte(fmt.Sprintf(objectZoneSharedPoolsJsonTempl, tt.zoneMetaPool, tt.zoneDataPool)), &zone))
			zone[zoneDedupPoolField] = tt.dedupPool
			zoneJSON, err := json.Marshal(zone)
			require.NoError(t, err)

			var calls []string
			var setZones []map[string]any
			readInfile := func(args []string) string {
				for _, arg := range args {
					if file, ok := strings.CutPrefix(arg, "--infile="); ok {
						inBytes, err := os.ReadFile(file)
						require.NoError(t, err)
						return string(inBytes)
					}
				}
				require.Fail(t, "no --infile argument", "%v", args)
				return ""
			}
			executor := &exectest.MockExecutor{
				MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
					if args[0] == "osd" && args[1] == "lspools" {
						return `[{"poolnum":14,"poolname":"test-meta"},{"poolnum":15,"poolname":"test-data"}]`, nil
					}
					return "", errors.Errorf("unexpected ceph command %q", args)
				},
				MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, args ...string) (string, error) {
					switch {
					case args[0] == "zone" && args[1] == "get":
						return string(zoneJSON), nil
					case args[0] == "zone" && args[1] == "set":
						calls = append(calls, "zone set")
						in := readInfile(args)
						var setZone map[string]any
						require.NoError(t, json.Unmarshal([]byte(in), &setZone))
						setZones = append(setZones, setZone)
						if tt.failRestore && len(setZones) > 1 {
							return "", &kexec.CodeExitError{Err: errors.New("fake zone set failure"), Code: int(syscall.EPERM)}
						}
						return in, nil
					case args[0] == "zonegroup" && args[1] == "get":
						return objectZonegroupJson, nil
					case args[0] == "zonegroup" && args[1] == "set":
						calls = append(calls, "zonegroup set")
						return readInfile(args), nil
					case args[0] == "period" && args[1] == "update" && args[2] == "--commit":
						calls = append(calls, "period commit")
						if tt.failCommit {
							// a commit on a stale period epoch fails with EINVAL
							return "", &kexec.CodeExitError{Err: errors.New("fake period commit failure"), Code: int(syscall.EINVAL)}
						}
						return "", nil
					}
					return "", errors.Errorf("unexpected ceph command %q", args)
				},
			}
			objContext := &Context{
				Context:     &clusterd.Context{Executor: executor},
				Name:        "store-a",
				Realm:       "store-a",
				ZoneGroup:   "store-a",
				Zone:        "store-a",
				clusterInfo: client.AdminTestClusterInfo("mycluster"),
			}

			err = ConfigureSharedPoolsForZone(objContext, sharedPools)

			assert.Equal(t, tt.wantZoneSet, slices.Contains(calls, "zone set"))
			if tt.wantZoneSet {
				require.NotEmpty(t, setZones)
				assert.Equal(t, tt.wantDedupPool, setZones[0][zoneDedupPoolField])
			}
			if !tt.wantCommit {
				require.NoError(t, err)
				assert.NotContains(t, calls, "period commit")
				return
			}
			// exactly one commit, after everything it reloads was written
			commits := slices.DeleteFunc(slices.Clone(calls), func(c string) bool { return c != "period commit" })
			assert.Len(t, commits, 1)
			commitAt := slices.Index(calls, "period commit")
			if tt.wantErr == "" {
				require.NoError(t, err)
				assert.Equal(t, len(calls)-1, commitAt)
				return
			}

			require.ErrorContains(t, err, tt.wantErr)
			assert.ErrorContains(t, err, "fake period commit failure")
			if tt.failRestore {
				assert.ErrorContains(t, err, "fake zone set failure")
			}
			// the failed commit is followed by a zone set that writes the original dedup_pool back
			require.Equal(t, []string{"zone set"}, calls[commitAt+1:])
			assert.Equal(t, tt.dedupPool, setZones[len(setZones)-1][zoneDedupPoolField])
		})
	}
}

func TestDeleteStore(t *testing.T) {
	deleteStore(t, "myobj", `"mystore","myobj"`, false)
	deleteStore(t, "myobj", `"myobj"`, true)
}

func deleteStore(t *testing.T, name string, existingStores string, expectedDeleteRootPool bool) {
	realmDeleted := false
	zoneDeleted := false
	zoneGroupDeleted := false
	poolsDeleted := 0
	rulesDeleted := 0
	executor := &exectest.MockExecutor{}
	deletedRootPool := false
	deletedErasureCodeProfile := false
	mockExecutorFuncOutput := func(command string, args ...string) (string, error) {
		if args[0] == "osd" {
			if args[1] == "pool" {
				if args[2] == "get" {
					return `{"pool_id":1}`, nil
				}
				if args[2] == "delete" {
					poolsDeleted++
					if args[3] == rootPool {
						deletedRootPool = true
					}
					return "", nil
				}
			}
			if args[1] == "crush" {
				assert.Equal(t, "rule", args[2])
				assert.Equal(t, "rm", args[3])
				rulesDeleted++
				return "", nil
			}
			if args[1] == "erasure-code-profile" {
				if args[2] == "ls" {
					return `["default","myobj.rgw.buckets.data_ecprofile"]`, nil
				}
				if args[2] == "rm" {
					if args[3] == "myobj.rgw.buckets.data_ecprofile" {
						deletedErasureCodeProfile = true
					} else {
						assert.Fail(t, fmt.Sprintf("the erasure code profile to be deleted should be myobj.rgw.buckets.data_ecprofile. Actual: %s ", args[3]))
					}
					return "", nil
				}
			}
		}
		if args[0] == "realm" {
			if args[1] == "rm" {
				realmDeleted = true
				return "", nil
			}
			if args[1] == "list" {
				return fmt.Sprintf(`{"realms":[%s]}`, existingStores), nil
			}
		}
		if args[0] == "zonegroup" {
			assert.Equal(t, "delete", args[1])
			zoneGroupDeleted = true
			return "", nil
		}
		if args[0] == "zone" {
			assert.Equal(t, "delete", args[1])
			zoneDeleted = true
			return "", nil
		}

		if args[0] == "pool" {
			if args[1] == "stats" {
				emptyPool := "{\"images\":{\"count\":0,\"provisioned_bytes\":0,\"snap_count\":0},\"trash\":{\"count\":1,\"provisioned_bytes\":2048,\"snap_count\":0}}"
				return emptyPool, nil
			}
		}
		return "", errors.Errorf("unexpected ceph command %q", args)
	}

	executorFuncWithTimeout := func(timeout time.Duration, command string, args ...string) (string, error) {
		return mockExecutorFuncOutput(command, args...)
	}
	executorFunc := func(command string, args ...string) (string, error) {
		return mockExecutorFuncOutput(command, args...)
	}

	executor.MockExecuteCommandWithTimeout = executorFuncWithTimeout
	executor.MockExecuteCommandWithOutput = executorFunc
	executor.MockExecuteCommandWithCombinedOutput = executorFunc
	context := &Context{Context: &clusterd.Context{Executor: executor}, Name: "myobj", clusterInfo: client.AdminTestClusterInfo("mycluster")}

	// Delete an object store without deleting the pools
	spec := cephv1.ObjectStoreSpec{}
	err := deleteRealmAndPools(context, spec)
	assert.Nil(t, err)
	expectedPoolsDeleted := 0
	assert.Equal(t, expectedPoolsDeleted, poolsDeleted)
	assert.Equal(t, expectedPoolsDeleted, rulesDeleted)
	assert.True(t, realmDeleted)
	assert.True(t, zoneGroupDeleted)
	assert.True(t, zoneDeleted)
	assert.Equal(t, false, deletedErasureCodeProfile)

	// Delete an object store with the pools
	spec = cephv1.ObjectStoreSpec{
		MetadataPool: cephv1.PoolSpec{Replicated: cephv1.ReplicatedSpec{Size: 1}},
		DataPool:     cephv1.PoolSpec{Replicated: cephv1.ReplicatedSpec{Size: 1}},
	}
	err = deleteRealmAndPools(context, spec)
	assert.Nil(t, err)
	expectedPoolsDeleted = 7
	if expectedDeleteRootPool {
		expectedPoolsDeleted++
	}
	assert.Equal(t, expectedPoolsDeleted, poolsDeleted)
	assert.Equal(t, expectedDeleteRootPool, deletedRootPool)
	assert.Equal(t, true, deletedErasureCodeProfile)
}

func TestGetObjectBucketProvisioner(t *testing.T) {
	testNamespace := "test-namespace"
	t.Setenv(k8sutil.PodNamespaceEnvVar, testNamespace)

	t.Run("watch ceph cluster namespace", func(t *testing.T) {
		os.Setenv("ROOK_OBC_WATCH_OPERATOR_NAMESPACE", "true")
		defer os.Unsetenv("ROOK_OBC_WATCH_OPERATOR_NAMESPACE")
		bktprovisioner, err := GetObjectBucketProvisioner(testNamespace)
		assert.Equal(t, fmt.Sprintf("%s.%s", testNamespace, bucketProvisionerName), bktprovisioner)
		assert.NoError(t, err)
	})

	t.Run("watch all namespaces", func(t *testing.T) {
		os.Setenv("ROOK_OBC_WATCH_OPERATOR_NAMESPACE", "false")
		defer os.Unsetenv("ROOK_OBC_WATCH_OPERATOR_NAMESPACE")
		bktprovisioner, err := GetObjectBucketProvisioner(testNamespace)
		assert.Equal(t, bucketProvisionerName, bktprovisioner)
		assert.NoError(t, err)
	})

	t.Run("prefix object provisioner", func(t *testing.T) {
		os.Setenv("ROOK_OBC_PROVISIONER_NAME_PREFIX", "my-prefix")
		defer os.Unsetenv("ROOK_OBC_PROVISIONER_NAME_PREFIX")
		bktprovisioner, err := GetObjectBucketProvisioner(testNamespace)
		assert.Equal(t, "my-prefix."+bucketProvisionerName, bktprovisioner)
		assert.NoError(t, err)
	})

	t.Run("watch ceph cluster namespace and prefix object provisioner", func(t *testing.T) {
		os.Setenv("ROOK_OBC_WATCH_OPERATOR_NAMESPACE", "true")
		os.Setenv("ROOK_OBC_PROVISIONER_NAME_PREFIX", "my-prefix")
		defer os.Unsetenv("ROOK_OBC_WATCH_OPERATOR_NAMESPACE")
		defer os.Unsetenv("ROOK_OBC_PROVISIONER_NAME_PREFIX")
		bktprovisioner, err := GetObjectBucketProvisioner(testNamespace)
		assert.Equal(t, "my-prefix."+bucketProvisionerName, bktprovisioner)
		assert.NoError(t, err)
	})

	t.Run("invalid prefix value for object provisioner", func(t *testing.T) {
		os.Setenv("ROOK_OBC_PROVISIONER_NAME_PREFIX", "my-prefix.")
		defer os.Unsetenv("ROOK_OBC_PROVISIONER_NAME_PREFIX")
		_, err := GetObjectBucketProvisioner(testNamespace)
		assert.Error(t, err)
	})
}

func TestCheckDashboardUser(t *testing.T) {
	storeName := "myobject"
	executor := &exectest.MockExecutor{
		MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
			return "", nil
		},
		MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, args ...string) (string, error) {
			if args[0] == "user" {
				if args[1] == "info" {
					return "no user info saved", nil
				}
			}
			return "", nil
		},
	}
	objContext := NewContext(&clusterd.Context{Executor: executor}, &client.ClusterInfo{
		Namespace:   "mycluster",
		CephVersion: cephver.CephVersion{Major: 15, Minor: 2, Extra: 9},
		Context:     t.Context(),
	},
		storeName)

	// Scenario 1: No user exists yet
	user, credentialsPublished, err := getDashboardUser(objContext)
	assert.NoError(t, err)
	assert.NotNil(t, user)
	assert.False(t, credentialsPublished)
	assert.Nil(t, user.AccessKey)
	assert.Nil(t, user.SecretKey)
	checkdashboard, err := checkDashboardUser(objContext, user)
	assert.NoError(t, err)
	assert.False(t, checkdashboard)

	// Scenario 2: User exists and the current dashboard credentials are the same
	objContext.Context.Executor = &exectest.MockExecutor{
		MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
			if args[0] == "dashboard" {
				switch args[1] {
				case "get-rgw-api-access-key":
					return access_key, nil
				case "get-rgw-api-secret-key":
					return secret_key, nil
				}
			}
			return "", nil
		},
		MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, args ...string) (string, error) {
			if args[0] == "user" {
				if args[1] == "info" {
					return dashboardAdminCreateJSON, nil
				}
			}
			return "", nil
		},
	}

	user, credentialsPublished, err = getDashboardUser(objContext)
	assert.NoError(t, err)
	assert.NotNil(t, user)
	assert.True(t, credentialsPublished)
	assert.NotNil(t, user.AccessKey)
	assert.NotNil(t, user.SecretKey)

	checkdashboard, err = checkDashboardUser(objContext, user)
	assert.NoError(t, err)
	assert.True(t, checkdashboard)

	// Scenario 3: User exists but dashboard credentials differ from radosgw-admin user info credentials
	objContext.Context.Executor = &exectest.MockExecutor{
		MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
			if args[0] == "dashboard" {
				switch args[1] {
				case "get-rgw-api-access-key":
					return "incorrect", nil
				case "get-rgw-api-secret-key":
					return "incorrect", nil
				}
			}
			return "", nil
		},
		MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, args ...string) (string, error) {
			if args[0] == "user" {
				if args[1] == "info" {
					return dashboardAdminCreateJSON, nil
				}
			}
			return "", nil
		},
	}

	user, credentialsPublished, err = getDashboardUser(objContext)
	assert.NoError(t, err)
	assert.NotNil(t, user)
	assert.True(t, credentialsPublished)
	assert.NotNil(t, user.AccessKey)
	assert.NotNil(t, user.SecretKey)

	checkdashboard, err = checkDashboardUser(objContext, user)
	assert.NoError(t, err)
	assert.False(t, checkdashboard)
}

func TestDashboard(t *testing.T) {
	storeName := "myobject"
	executor := &exectest.MockExecutor{
		MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
			return "", nil
		},
		MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, args ...string) (string, error) {
			if args[0] == "user" {
				switch args[1] {
				case "info":
					return "no user info saved", nil
				case "create":
					return dashboardAdminCreateJSON, nil
				}
			}
			return "", nil
		},
	}
	objContext := NewContext(&clusterd.Context{Executor: executor}, &client.ClusterInfo{
		Namespace:   "mycluster",
		CephVersion: cephver.CephVersion{Major: 15, Minor: 2, Extra: 9},
		Context:     t.Context(),
	},
		storeName)

	user, _, err := getDashboardUser(objContext)
	assert.NoError(t, err)
	assert.NotNil(t, user)
	checkdashboard, err := checkDashboardUser(objContext, user)
	assert.NoError(t, err)
	assert.False(t, checkdashboard)
	err = enableRGWDashboard(objContext)
	assert.NoError(t, err)

	executor = &exectest.MockExecutor{
		MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
			return "", nil
		},
		MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, args ...string) (string, error) {
			if args[0] == "user" && args[1] == "info" {
				return dashboardAdminCreateJSON, nil
			}
			return "", nil
		},
	}
	objContext.Context.Executor = executor

	user, _, err = getDashboardUser(objContext)
	assert.NoError(t, err)
	assert.NotNil(t, user)
	checkdashboard, err = checkDashboardUser(objContext, user)
	assert.NoError(t, err)
	assert.True(t, checkdashboard)
	disableRGWDashboard(objContext)

	objContext = NewContext(&clusterd.Context{Executor: executor}, &client.ClusterInfo{
		Namespace:   "mycluster",
		CephVersion: cephver.CephVersion{Major: 15, Minor: 2, Extra: 10},
		Context:     t.Context(),
	},
		storeName)
	err = enableRGWDashboard(objContext)
	assert.NoError(t, err)
	checkdashboard, err = checkDashboardUser(objContext, user)
	assert.NoError(t, err)
	assert.True(t, checkdashboard)
	disableRGWDashboard(objContext)
}

func Test_isUsableDashboardCredential(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  bool
	}{
		{"access key", access_key, true},
		{"secret key", secret_key, true},
		{"empty", "", false},
		{"realm map", accessKeyRealmMap, false},
		{"realm map secret", secretKeyRealmMap, false},
		{"realm map as json", `{"store-a": "VFKF8SSU9L3L2UR03Z8C"}`, false},
		{"multi realm map", `{'store-a': 'VFKF8SSU9L3L2UR03Z8C', 'store-b': 'ZBOXZZR6C3QKOTX1IY4W'}`, false},
		{"empty map", "{}", false},
		{"whitespace only", "   ", false},
		{"embedded whitespace", "VFKF8SSU9L3L 2UR03Z8C", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isUsableDashboardCredential(tt.value))
		})
	}
}

// The dashboard replaces RGW_API_ACCESS_KEY with a per-realm map of its own credentials as soon
// as it configures them itself. Reading that map back must not be mistaken for a key, otherwise
// the dashboard user of every object store reconciled afterwards is created with the map as its
// access and secret key and RGW answers 403 InvalidAccessKeyId. See rook/rook#17553.
func TestGetDashboardUserWithRealmMap(t *testing.T) {
	executor := &exectest.MockExecutor{
		MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
			if args[0] == "dashboard" {
				switch args[1] {
				case "get-rgw-api-access-key":
					return accessKeyRealmMap, nil
				case "get-rgw-api-secret-key":
					return secretKeyRealmMap, nil
				}
			}
			return "", nil
		},
	}
	objContext := newDashboardTestContext(t, executor)

	user, credentialsPublished, err := getDashboardUser(objContext)
	assert.NoError(t, err)
	assert.False(t, credentialsPublished)
	assert.Nil(t, user.AccessKey)
	assert.Nil(t, user.SecretKey)
}

// A dashboard user already holding the realm map has to be recreated, otherwise the object
// stores broken by earlier operators would stay broken across every future reconcile.
func TestCheckDashboardUserWithRealmMapKeys(t *testing.T) {
	executor := &exectest.MockExecutor{
		MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
			return "", nil
		},
		MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, args ...string) (string, error) {
			if args[0] == "user" && args[1] == "info" {
				return dashboardAdminRealmMapJSON, nil
			}
			return "", nil
		},
	}
	objContext := newDashboardTestContext(t, executor)

	user, credentialsPublished, err := getDashboardUser(objContext)
	assert.NoError(t, err)
	assert.False(t, credentialsPublished)

	checkdashboard, err := checkDashboardUser(objContext, user)
	assert.NoError(t, err)
	assert.False(t, checkdashboard)
}

// End to end cover for rook/rook#17553: with the realm map published and no dashboard user in
// this store's realm yet, the user must be created with keys RGW generates and the dashboard
// must be given one of those keys rather than the map it started with.
func TestEnableRGWDashboardWithRealmMap(t *testing.T) {
	var mu sync.Mutex
	var createArgs []string
	var publishedAccessKey string

	executor := &exectest.MockExecutor{
		MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			if args[0] == "dashboard" {
				switch args[1] {
				case "get-rgw-api-access-key":
					return accessKeyRealmMap, nil
				case "get-rgw-api-secret-key":
					return secretKeyRealmMap, nil
				case "set-rgw-api-access-key":
					publishedAccessKey = readInputFileArg(args)
				}
			}
			return "", nil
		},
		MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, args ...string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			if args[0] == "user" {
				switch args[1] {
				case "info":
					return "no user info saved", nil
				case "create":
					createArgs = append([]string(nil), args...)
					return dashboardAdminCreateJSON, nil
				}
			}
			return "", nil
		},
	}
	objContext := newDashboardTestContext(t, executor)

	err := enableRGWDashboard(objContext)
	assert.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()

	// RGW generates the pair, so no key is handed to `radosgw-admin user create` at all.
	assert.NotContains(t, createArgs, "--access-key")
	assert.NotContains(t, createArgs, "--secret")
	assert.NotContains(t, createArgs, accessKeyRealmMap)
	assert.NotContains(t, createArgs, secretKeyRealmMap)

	// The dashboard ends up with the generated key instead of the map it published.
	assert.Equal(t, access_key, publishedAccessKey)
}

// An existing dashboard user is reused rather than rolled when the dashboard has no usable pair
// of its own, since recreating it would invalidate every other object store sharing that pair.
func TestEnableRGWDashboardRepublishesExistingUser(t *testing.T) {
	var mu sync.Mutex
	userCreated := false
	var publishedAccessKey string

	executor := &exectest.MockExecutor{
		MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			if args[0] == "dashboard" && args[1] == "set-rgw-api-access-key" {
				publishedAccessKey = readInputFileArg(args)
			}
			// Every `dashboard get-*` returns empty, as it does after a reset.
			return "", nil
		},
		MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, args ...string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			if args[0] == "user" {
				switch args[1] {
				case "info":
					return dashboardAdminCreateJSON, nil
				case "create":
					userCreated = true
					return dashboardAdminCreateJSON, nil
				}
			}
			return "", nil
		},
	}
	objContext := newDashboardTestContext(t, executor)

	err := enableRGWDashboard(objContext)
	assert.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	assert.False(t, userCreated)
	assert.Equal(t, access_key, publishedAccessKey)
}

// A dashboard user that already holds the realm map is deleted and created again, since
// `radosgw-admin user create` fails with EEXIST for a user that exists.
func TestEnableRGWDashboardRecreatesUserHoldingRealmMap(t *testing.T) {
	var mu sync.Mutex
	var userCommands []string
	var publishedAccessKey string
	userExists := true

	executor := &exectest.MockExecutor{
		MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			if args[0] == "dashboard" {
				switch args[1] {
				case "get-rgw-api-access-key":
					return accessKeyRealmMap, nil
				case "get-rgw-api-secret-key":
					return secretKeyRealmMap, nil
				case "set-rgw-api-access-key":
					publishedAccessKey = readInputFileArg(args)
				}
			}
			return "", nil
		},
		MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, args ...string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			if args[0] == "user" {
				userCommands = append(userCommands, args[1])
				switch args[1] {
				case "info":
					return dashboardAdminRealmMapJSON, nil
				case "create":
					if userExists {
						return "", &kexec.CodeExitError{Err: errors.New("user exists"), Code: int(syscall.EEXIST)}
					}
					return dashboardAdminCreateJSON, nil
				case "rm":
					userExists = false
				}
			}
			return "", nil
		},
	}
	objContext := newDashboardTestContext(t, executor)

	err := enableRGWDashboard(objContext)
	assert.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"info", "create", "rm", "create"}, userCommands)
	assert.Equal(t, access_key, publishedAccessKey)
}

func newDashboardTestContext(t *testing.T, executor *exectest.MockExecutor) *Context {
	return NewContext(&clusterd.Context{Executor: executor}, &client.ClusterInfo{
		Namespace:   "mycluster",
		CephVersion: cephver.CephVersion{Major: 15, Minor: 2, Extra: 9},
		Context:     t.Context(),
	},
		"myobject")
}

// readInputFileArg returns the contents of the file passed to a ceph command via `-i`.
func readInputFileArg(args []string) string {
	for i, arg := range args {
		if arg == "-i" && i+1 < len(args) {
			content, err := os.ReadFile(args[i+1])
			if err != nil {
				return ""
			}
			return string(content)
		}
	}
	return ""
}

// import TestMockExecHelperProcess
func TestMockExecHelperProcess(t *testing.T) {
	exectest.TestMockExecHelperProcess(t)
}

func Test_createMultisite(t *testing.T) {
	// control the return values from calling get/create/update on resources
	type commandReturns struct {
		realmExists             bool
		zoneGroupExists         bool
		zoneExists              bool
		failCreateRealm         bool
		failCreateZoneGroup     bool
		failCreateZone          bool
		failCommitConfigChanges bool
	}

	// control whether we should expect certain 'get' calls
	type expectCommands struct {
		getRealm            bool
		createRealm         bool
		getZoneGroup        bool
		createZoneGroup     bool
		getZone             bool
		createZone          bool
		commitConfigChanges bool
	}

	// vars used for testing if calls were made
	var (
		calledGetRealm            = false
		calledGetZoneGroup        = false
		calledGetZone             = false
		calledCreateRealm         = false
		calledCreateZoneGroup     = false
		calledCreateZone          = false
		calledCommitConfigChanges = false
	)

	commitConfigChangesOrig := commitConfigChanges
	defer func() { commitConfigChanges = commitConfigChangesOrig }()

	enoentIfNotExist := func(resourceExists bool) (string, error) {
		if !resourceExists {
			return "", exectest.MockExecCommandReturns(t, "", "", int(syscall.ENOENT))
		}
		return "{}", nil // get wants json, and {} is the most basic json
	}

	errorIfFail := func(shouldFail bool) (string, error) {
		if shouldFail {
			return "", exectest.MockExecCommandReturns(t, "", "basic error", 1)
		}
		return "", nil
	}

	setupTest := func(env commandReturns) *exectest.MockExecutor {
		// reset output testing vars
		calledGetRealm = false
		calledCreateRealm = false
		calledGetZoneGroup = false
		calledCreateZoneGroup = false
		calledGetZone = false
		calledCreateZone = false
		calledCommitConfigChanges = false

		commitConfigChanges = func(c *Context) error {
			calledCommitConfigChanges = true
			if env.failCommitConfigChanges {
				return errors.New("fake error from CommitConfigChanges")
			}
			return nil
		}

		return &exectest.MockExecutor{
			MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, arg ...string) (string, error) {
				if command == "radosgw-admin" {
					switch arg[0] {
					case "realm":
						switch arg[1] {
						case "get":
							calledGetRealm = true
							return enoentIfNotExist(env.realmExists)
						case "create":
							calledCreateRealm = true
							return errorIfFail(env.failCreateRealm)
						}
					case "zonegroup":
						switch arg[1] {
						case "get":
							calledGetZoneGroup = true
							return enoentIfNotExist(env.zoneGroupExists)
						case "create":
							calledCreateZoneGroup = true
							return errorIfFail(env.failCreateZoneGroup)
						}
					case "zone":
						switch arg[1] {
						case "get":
							calledGetZone = true
							return enoentIfNotExist(env.zoneExists)
						case "create":
							calledCreateZone = true
							return errorIfFail(env.failCreateZone)
						}
					}
				}
				t.Fatalf("unhandled command: %s %v", command, arg)
				panic("unhandled command")
			},
		}
	}

	expectNoErr := false // want no error
	expectErr := true    // want an error

	tests := []struct {
		name           string
		commandReturns commandReturns
		expectCommands expectCommands
		wantErr        bool
	}{
		{
			"create realm, zonegroup, and zone; commit config",
			commandReturns{
				// nothing exists, and all should succeed
			},
			expectCommands{
				getRealm:            true,
				createRealm:         true,
				getZoneGroup:        true,
				createZoneGroup:     true,
				getZone:             true,
				createZone:          true,
				commitConfigChanges: true,
			},
			expectNoErr,
		},
		{
			"fail creating realm",
			commandReturns{
				failCreateRealm: true,
			},
			expectCommands{
				getRealm:    true,
				createRealm: true,
				// when we fail to create realm, we should not continue
			},
			expectErr,
		},
		{
			"fail creating zonegroup",
			commandReturns{
				failCreateZoneGroup: true,
			},
			expectCommands{
				getRealm:        true,
				createRealm:     true,
				getZoneGroup:    true,
				createZoneGroup: true,
				// when we fail to create zonegroup, we should not continue
			},
			expectErr,
		},
		{
			"fail creating zone",
			commandReturns{
				failCreateZone: true,
			},
			expectCommands{
				getRealm:        true,
				createRealm:     true,
				getZoneGroup:    true,
				createZoneGroup: true,
				getZone:         true,
				createZone:      true,
				// when we fail to create zone, we should not continue
			},
			expectErr,
		},
		{
			"fail commit config",
			commandReturns{
				failCommitConfigChanges: true,
			},
			expectCommands{
				getRealm:            true,
				createRealm:         true,
				getZoneGroup:        true,
				createZoneGroup:     true,
				getZone:             true,
				createZone:          true,
				commitConfigChanges: true,
			},
			expectErr,
		},
		{
			"realm exists; create zonegroup and zone; commit config",
			commandReturns{
				realmExists: true,
			},
			expectCommands{
				getRealm:            true,
				createRealm:         false,
				getZoneGroup:        true,
				createZoneGroup:     true,
				getZone:             true,
				createZone:          true,
				commitConfigChanges: true,
			},
			expectNoErr,
		},
		{
			"realm and zonegroup exist; create zone; commit config",
			commandReturns{
				realmExists:     true,
				zoneGroupExists: true,
			},
			expectCommands{
				getRealm:            true,
				createRealm:         false,
				getZoneGroup:        true,
				createZoneGroup:     false,
				getZone:             true,
				createZone:          true,
				commitConfigChanges: true,
			},
			expectNoErr,
		},
		{
			"realm, zonegroup, and zone exist; commit config",
			commandReturns{
				realmExists:     true,
				zoneGroupExists: true,
				zoneExists:      true,
			},
			expectCommands{
				getRealm:            true,
				createRealm:         false,
				getZoneGroup:        true,
				createZoneGroup:     false,
				getZone:             true,
				createZone:          false,
				commitConfigChanges: true,
			},
			expectNoErr,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			executor := setupTest(tt.commandReturns)
			ctx := &clusterd.Context{
				Executor: executor,
			}
			objContext := NewContext(ctx, &client.ClusterInfo{Namespace: "my-cluster"}, "my-store")

			// assumption: endpointArg is sufficiently tested by integration tests
			store := &cephv1.CephObjectStore{}
			err := createNonMultisiteStore(objContext, "", store)
			assert.Equal(t, tt.expectCommands.getRealm, calledGetRealm)
			assert.Equal(t, tt.expectCommands.createRealm, calledCreateRealm)
			assert.Equal(t, tt.expectCommands.getZoneGroup, calledGetZoneGroup)
			assert.Equal(t, tt.expectCommands.createZoneGroup, calledCreateZoneGroup)
			assert.Equal(t, tt.expectCommands.getZone, calledGetZone)
			assert.Equal(t, tt.expectCommands.createZone, calledCreateZone)
			assert.Equal(t, tt.expectCommands.commitConfigChanges, calledCommitConfigChanges)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func getExecutor() []exec.Executor {
	executor := []exec.Executor{
		&exectest.MockExecutor{
			MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, args ...string) (string, error) {
				if args[0] == "realm" {
					return `{
	"id": "237e6250-5f7d-4b85-9359-8cb2b1848507",
	"name": "realm-a",
	"current_period": "df665ecb-1762-47a9-9c66-f938d251c02a",
	"epoch": 2
}`, nil
				}
				return "", nil
			},
		},
		&exectest.MockExecutor{
			MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, args ...string) (string, error) {
				if args[0] == "realm" {
					return `{}`, errors.Errorf("Error from server (NotFound): pods  not found")
				}
				return "", nil
			},
		},
		&exectest.MockExecutor{
			MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, args ...string) (string, error) {
				if args[0] == "realm" {
					return `{}`, &kexec.CodeExitError{Err: errors.New("some error"), Code: 4}
				}
				return "", nil
			},
		},
		&exectest.MockExecutor{
			MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, args ...string) (string, error) {
				if args[0] == "realm" {
					return `{}`, &kexec.CodeExitError{Err: errors.New("some other error"), Code: 2}
				}
				return "", nil
			},
		},
	}
	return executor
}

func getreturnErrString() []string {
	returnErr := []string{
		"",
		"'radosgw-admin [\"realm\" \"-1\" \"{}. \" \"\"] get' failed with code %!q(MISSING), for reason %!q(MISSING), error: (%!v(MISSING)): Error from server (NotFound): pods  not found",
		"'radosgw-admin \"realm\" get' failed with code \"4\", for reason \"{}. \": some error",
		"failed to create ceph [\"realm\" \"--rgw-realm=\" \"{}. \"] %!q(MISSING), for reason %!q(MISSING): some other error",
	}
	return returnErr
}

func Test_createMultisiteConfigurations(t *testing.T) {
	executor := getExecutor()
	returnErrString := getreturnErrString()
	store := &cephv1.CephObjectStore{}
	for i := range 4 {
		ctx := &clusterd.Context{
			Executor: executor[i],
		}
		objContext := NewContext(ctx, &client.ClusterInfo{Namespace: "my-cluster"}, "my-store")
		realmArg := fmt.Sprintf("--rgw-realm=%s", objContext.Realm)

		err := createMultisiteConfigurations(objContext, store, "realm", realmArg, "create")
		if i == 0 {
			assert.NoError(t, err)
		} else {
			assert.Contains(t, err.Error(), returnErrString[i])
		}
	}
}

func TestGetRealmKeySecret(t *testing.T) {
	ns := "my-ns"
	realmName := "my-realm"
	ctx := t.Context()

	t.Run("secret exists", func(t *testing.T) {
		secret := &v1.Secret{
			TypeMeta: metav1.TypeMeta{
				Kind:       "Secret",
				APIVersion: v1.SchemeGroupVersion.String(),
			},
			ObjectMeta: metav1.ObjectMeta{
				Namespace: ns,
				Name:      realmName + "-keys",
			},
			// should not care about data presence just to get the secret
		}

		c := &clusterd.Context{
			Clientset: k8sfake.NewClientset(secret),
		}

		secret, err := GetRealmKeySecret(ctx, c, types.NamespacedName{Namespace: ns, Name: realmName})
		assert.NoError(t, err)
		assert.NotNil(t, secret)
	})

	t.Run("secret doesn't exist", func(t *testing.T) {
		c := &clusterd.Context{
			Clientset: k8sfake.NewClientset(),
		}

		secret, err := GetRealmKeySecret(ctx, c, types.NamespacedName{Namespace: ns, Name: realmName})
		assert.Error(t, err)
		assert.Nil(t, secret)
	})
}

func TestGetRealmKeyArgsFromSecret(t *testing.T) {
	ns := "my-ns"
	realmName := "my-realm"
	realmNsName := types.NamespacedName{Namespace: ns, Name: realmName}

	baseSecret := &v1.Secret{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Secret",
			APIVersion: v1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      realmName + "-keys",
		},
		Data: map[string][]byte{},
	}

	t.Run("all secret data exists", func(t *testing.T) {
		s := baseSecret.DeepCopy()
		s.Data["access-key"] = []byte("my-access-key")
		s.Data["secret-key"] = []byte("my-secret-key")

		access, secret, err := GetRealmKeyArgsFromSecret(s, realmNsName)
		assert.NoError(t, err)
		assert.Equal(t, "--access-key=my-access-key", access)
		assert.Equal(t, "--secret-key=my-secret-key", secret)
	})

	t.Run("access-key missing", func(t *testing.T) {
		s := baseSecret.DeepCopy()
		// missing s.Data["access-key"]
		s.Data["secret-key"] = []byte("my-secret-key")

		access, secret, err := GetRealmKeyArgsFromSecret(s, realmNsName)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode CephObjectRealm \"my-ns/my-realm\" access key from secret")
		assert.Equal(t, "", access)
		assert.Equal(t, "", secret)
	})

	t.Run("secret-key missing", func(t *testing.T) {
		s := baseSecret.DeepCopy()
		s.Data["access-key"] = []byte("my-access-key")
		// missing s.Data["secret-key"]

		access, secret, err := GetRealmKeyArgsFromSecret(s, realmNsName)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode CephObjectRealm \"my-ns/my-realm\" secret key from secret")
		assert.Equal(t, "", access)
		assert.Equal(t, "", secret)
	})
}

func TestGetRealmKeyArgs(t *testing.T) {
	ns := "my-ns"
	realmName := "my-realm"
	ctx := t.Context()

	baseSecret := &v1.Secret{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Secret",
			APIVersion: v1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      realmName + "-keys",
		},
		Data: map[string][]byte{},
	}

	// No need to test every case since this is a combination of GetRealmKeySecret and
	// GetRealmKeyArgsFromSecret and those are both thoroughly unit tested. Just check the success
	// case and cases where either sub-function fails.

	t.Run("secret exists with all data", func(t *testing.T) {
		s := baseSecret.DeepCopy()
		s.Data["access-key"] = []byte("my-access-key")
		s.Data["secret-key"] = []byte("my-secret-key")

		c := &clusterd.Context{
			Clientset: k8sfake.NewClientset(s),
		}

		access, secret, err := GetRealmKeyArgs(ctx, c, realmName, ns)
		assert.NoError(t, err)
		assert.Equal(t, "--access-key=my-access-key", access)
		assert.Equal(t, "--secret-key=my-secret-key", secret)
	})

	t.Run("secret doesn't exist", func(t *testing.T) {
		c := &clusterd.Context{
			Clientset: k8sfake.NewClientset(),
		}

		access, secret, err := GetRealmKeyArgs(ctx, c, realmName, ns)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "failed to get CephObjectRealm \"my-ns/my-realm\" keys secret")
		assert.Equal(t, "", access)
		assert.Equal(t, "", secret)
	})

	t.Run("secret exists but is missing data", func(t *testing.T) {
		s := baseSecret.DeepCopy()
		// missing all data

		c := &clusterd.Context{
			Clientset: k8sfake.NewClientset(s),
		}

		access, secret, err := GetRealmKeyArgs(ctx, c, realmName, ns)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode CephObjectRealm \"my-ns/my-realm\"")
		assert.Equal(t, "", access)
		assert.Equal(t, "", secret)
	})
}

func TestUpdateZoneEndpointList(t *testing.T) {
	type args struct {
		zones            []zoneType
		zoneEndpointList []string
		zoneName         string
	}
	tests := []struct {
		name    string
		args    args
		want    bool
		wantErr bool
	}{
		{
			"all the fields are empty",
			args{zones: []zoneType{}, zoneEndpointList: []string{}, zoneName: ""},
			false, true,
		},
		{
			"zoneName is empty",
			args{
				zones:            []zoneType{{Name: "zone-1", Endpoints: []string{"http://rgw-endpoint"}}},
				zoneEndpointList: []string{"http://rgw-endpoint"},
				zoneName:         "",
			},
			false, true,
		},
		{
			"new endpoint list is same existing containing single zone",
			args{
				zones:            []zoneType{{Name: "zone-1", Endpoints: []string{"http://rgw-endpoint-1"}}},
				zoneEndpointList: []string{"http://rgw-endpoint-1"},
				zoneName:         "zone-1",
			},
			false, false,
		},
		{
			"new endpoint list to existing list is empty containing single zone",
			args{
				zones:            []zoneType{{Name: "zone-1", Endpoints: []string{}}},
				zoneEndpointList: []string{"http://rgw-endpoint-1"},
				zoneName:         "zone-1",
			},
			true, false,
		},
		{
			"deleting endpoints from existing list containing single zone",
			args{
				zones:            []zoneType{{Name: "zone-1", Endpoints: []string{"http://rgw-endpoint-1"}}},
				zoneEndpointList: []string{},
				zoneName:         "zone-1",
			},
			true, false,
		},
		{
			"zone not listed in zonegroup containing single zone",
			args{
				zones:            []zoneType{{Name: "zone-1", Endpoints: []string{"http://rgw-endpoint-1"}}},
				zoneEndpointList: []string{"http://rgw-endpoint-2"},
				zoneName:         "zone-2",
			},
			false, false,
		},
		{
			"new endpoint list is different from existing list containing single zone",
			args{
				zones:            []zoneType{{Name: "zone-1", Endpoints: []string{"http://rgw-endpoint-1"}}},
				zoneEndpointList: []string{"http://rgw-endpoint-2"},
				zoneName:         "zone-1",
			},
			true, false,
		},
		{
			"new endpoint list  has multiple entries is different from existing listed containing single zone",
			args{
				zones:            []zoneType{{Name: "zone-1", Endpoints: []string{"http://rgw-endpoint-1"}}},
				zoneEndpointList: []string{"http://rgw-endpoint-1", "http://rgw-endpoint-2"},
				zoneName:         "zone-1",
			},
			true, false,
		},
		{
			"new endpoint list removed one endpoint from existing list containing single zone",
			args{
				zones:            []zoneType{{Name: "zone-1", Endpoints: []string{"http://rgw-endpoint-1", "http://rgw-endpoint-2"}}},
				zoneEndpointList: []string{"http://rgw-endpoint-1"},
				zoneName:         "zone-1",
			},
			true, false,
		},
		{
			"new endpoint list is different from existing listed containing single zone",
			args{
				zones:            []zoneType{{Name: "zone-1", Endpoints: []string{"http://rgw-endpoint-1", "http://rgw-endpoint-2"}}},
				zoneEndpointList: []string{"http://rgw-endpoint-3"},
				zoneName:         "zone-1",
			},
			true, false,
		},
		{
			"new endpoint list is different from existing list but contains one similar endpoint containing single zone",
			args{
				zones:            []zoneType{{Name: "zone-1", Endpoints: []string{"http://rgw-endpoint-1", "http://rgw-endpoint-2"}}},
				zoneEndpointList: []string{"http://rgw-endpoint-2", "http://rgw-endpoint-3"},
				zoneName:         "zone-1",
			},
			true, false,
		},
		{
			"new endpoint list contains multiple different endpoints from existing list containing single zone",
			args{
				zones:            []zoneType{{Name: "zone-1", Endpoints: []string{"http://rgw-endpoint-1", "http://rgw-endpoint-2"}}},
				zoneEndpointList: []string{"http://rgw-endpoint-3", "http://rgw-endpoint-4"},
				zoneName:         "zone-1",
			},
			true, false,
		},
		{
			"deleting endpoint list containing multiple zone",
			args{
				zones: []zoneType{
					{Name: "zone-1", Endpoints: []string{"http://rgw-endpoint-12"}},
					{Name: "zone-2", Endpoints: []string{"http://rgw-endpoint-21"}},
				},
				zoneEndpointList: []string{},
				zoneName:         "zone-2",
			},
			true, false,
		},
		{
			"adding new endpoint list to empty containing multiple zone",
			args{
				zones: []zoneType{
					{Name: "zone-1", Endpoints: []string{"http://rgw-endpoint-11"}},
					{Name: "zone-2", Endpoints: []string{}},
				},
				zoneEndpointList: []string{"http://rgw-endpoint-21", "http://rgw-endpoint-22"},
				zoneName:         "zone-2",
			},
			true, false,
		},
		{
			"zone not listed containing multiple zone",
			args{
				zones: []zoneType{
					{Name: "zone-1", Endpoints: []string{"http://rgw-endpoint-11", "http://rgw-endpoint-22"}},
					{Name: "zone-2", Endpoints: []string{"http://rgw-endpoint-21"}},
				},
				zoneEndpointList: []string{"http://rgw-endpoint-11"},
				zoneName:         "zone-3",
			},
			false, false,
		},
		{
			"new endpoint list have one new entry than existing list containing multiple zone",
			args{
				zones: []zoneType{
					{Name: "zone-1", Endpoints: []string{"http://rgw-endpoint-11", "http://rgw-endpoint-12"}},
					{Name: "zone-2", Endpoints: []string{"http://rgw-endpoint-21"}},
				},
				zoneEndpointList: []string{"http://rgw-endpoint-11", "http://rgw-endpoint-12", "http://rgw-endpoint-13"},
				zoneName:         "zone-1",
			},
			true, false,
		},
		{
			"new endpoint list same as existing list containing multiple zone",
			args{
				zones: []zoneType{
					{Name: "zone-1", Endpoints: []string{"http://rgw-endpoint-11", "http://rgw-endpoint-12"}},
					{Name: "zone-2", Endpoints: []string{"http://rgw-endpoint-21"}},
				},
				zoneEndpointList: []string{"http://rgw-endpoint-12", "http://rgw-endpoint-11"},
				zoneName:         "zone-1",
			},
			false, false,
		},
		{
			"new endpoint list is different from existing list containing multiple zone",
			args{
				zones: []zoneType{
					{Name: "zone-1", Endpoints: []string{"http://rgw-endpoint-11", "http://rgw-endpoint-12"}},
					{Name: "zone-2", Endpoints: []string{"http://rgw-endpoint-21", "http://rgw-endpoint-22"}},
				},
				zoneEndpointList: []string{"http://rgw-endpoint-3", "http://rgw-endpoint-4"},
				zoneName:         "zone-2",
			},
			true, false,
		},
		{
			"new endpoint list have duplicate entries, containing multiple zone",
			args{
				zones: []zoneType{
					{Name: "zone-1", Endpoints: []string{"http://rgw-endpoint-11", "http://rgw-endpoint-12"}},
					{Name: "zone-2", Endpoints: []string{"http://rgw-endpoint-21", "http://rgw-endpoint-22"}},
				},
				zoneEndpointList: []string{"http://rgw-endpoint-21", "http://rgw-endpoint-21"},
				zoneName:         "zone-2",
			},
			true, false,
		},
		{
			"existing endpoint list have duplicate entries, containing multiple zone",
			args{
				zones: []zoneType{
					{Name: "zone-1", Endpoints: []string{"http://rgw-endpoint-11", "http://rgw-endpoint-12"}},
					{Name: "zone-2", Endpoints: []string{"http://rgw-endpoint-21", "http://rgw-endpoint-21"}},
				},
				zoneEndpointList: []string{"http://rgw-endpoint-3", "http://rgw-endpoint-4"},
				zoneName:         "zone-2",
			},
			true, false,
		},
		{
			"both list have duplicate entries, containing multiple zone",
			args{
				zones: []zoneType{
					{Name: "zone-1", Endpoints: []string{"http://rgw-endpoint-11", "http://rgw-endpoint-12"}},
					{Name: "zone-2", Endpoints: []string{"http://rgw-endpoint-21", "http://rgw-endpoint-21"}},
				},
				zoneEndpointList: []string{"http://rgw-endpoint-22", "http://rgw-endpoint-22"},
				zoneName:         "zone-2",
			},
			true, false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ShouldUpdateZoneEndpointList(tt.args.zones, tt.args.zoneEndpointList, tt.args.zoneName)
			if (err != nil) != tt.wantErr {
				t.Errorf("maxSizeToInt64() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("UpdateZoneEndpointList() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestListsAreEqual(t *testing.T) {
	type args struct {
		listA []string
		listB []string
	}
	tests := []struct {
		name string
		args args
		want bool
	}{
		{
			"lists are empty",
			args{listA: []string{}, listB: []string{}},
			true,
		},
		{
			"first list is empty",
			args{listA: []string{"a"}, listB: []string{}},
			false,
		},
		{
			"second list is empty",
			args{listA: []string{}, listB: []string{"a"}},
			false,
		},
		{
			"lists are equal with single entry",
			args{listA: []string{"a"}, listB: []string{"a"}},
			true,
		},
		{
			"lists are equal with multiple entries",
			args{listA: []string{"a", "b"}, listB: []string{"a", "b"}},
			true,
		},
		{
			"lists have different entries with same length",
			args{listA: []string{"a", "b"}, listB: []string{"c", "d"}},
			false,
		},
		{
			"lists have similar entries with different length",
			args{listA: []string{"a", "b"}, listB: []string{"a"}},
			false,
		},
		{
			"lists have some similar entries with same length",
			args{listA: []string{"a", "b"}, listB: []string{"c", "a"}},
			false,
		},
		{
			"lists have similar entries with same length but order different",
			args{listA: []string{"a", "b"}, listB: []string{"b", "a"}},
			true,
		},
		{
			"lists have similar entries but contains duplicate",
			args{listA: []string{"a", "b", "b"}, listB: []string{"b", "a", "b"}},
			true,
		},
		{
			"lists have similar entries but contains duplicate in first",
			args{listA: []string{"a", "b", "b"}, listB: []string{"a", "b"}},
			false,
		},
		{
			"lists have all similar entries but length is different",
			args{listA: []string{"b", "b", "b"}, listB: []string{"b", "b"}},
			false,
		},
		{
			"lists have different entries but contains duplicate in first",
			args{listA: []string{"a", "b", "b"}, listB: []string{"c", "d"}},
			false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := listsAreEqual(tt.args.listA, tt.args.listB); got != tt.want {
				t.Errorf("UpdateZoneEndpointList() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestValidateObjectStorePoolsConfig(t *testing.T) {
	type args struct {
		metadataPool cephv1.PoolSpec
		dataPool     cephv1.PoolSpec
		sharedPools  cephv1.ObjectSharedPoolsSpec
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
	}{
		{
			name: "valid: nothing is set",
			args: args{
				metadataPool: cephv1.PoolSpec{},
				dataPool:     cephv1.PoolSpec{},
				sharedPools:  cephv1.ObjectSharedPoolsSpec{},
			},
			wantErr: false,
		},
		{
			name: "valid: only metadata pool set",
			args: args{
				metadataPool: cephv1.PoolSpec{
					FailureDomain: "host",
					Replicated:    cephv1.ReplicatedSpec{Size: 3},
				},
				dataPool:    cephv1.PoolSpec{},
				sharedPools: cephv1.ObjectSharedPoolsSpec{},
			},
			wantErr: false,
		},
		{
			name: "valid: only data pool set",
			args: args{
				metadataPool: cephv1.PoolSpec{},
				dataPool: cephv1.PoolSpec{
					FailureDomain: "host",
					Replicated:    cephv1.ReplicatedSpec{Size: 3},
				},
				sharedPools: cephv1.ObjectSharedPoolsSpec{},
			},
			wantErr: false,
		},
		{
			name: "valid: only metadata and data pools set",
			args: args{
				metadataPool: cephv1.PoolSpec{
					FailureDomain: "host",
					Replicated:    cephv1.ReplicatedSpec{Size: 3},
				},
				dataPool: cephv1.PoolSpec{
					FailureDomain: "host",
					Replicated:    cephv1.ReplicatedSpec{Size: 3},
				},
				sharedPools: cephv1.ObjectSharedPoolsSpec{},
			},
			wantErr: false,
		},
		{
			name: "valid: only shared metadata pool set",
			args: args{
				metadataPool: cephv1.PoolSpec{},
				dataPool:     cephv1.PoolSpec{},
				sharedPools: cephv1.ObjectSharedPoolsSpec{
					MetadataPoolName: "test",
					DataPoolName:     "",
				},
			},
			wantErr: false,
		},
		{
			name: "valid: only shared data pool set",
			args: args{
				metadataPool: cephv1.PoolSpec{},
				dataPool:     cephv1.PoolSpec{},
				sharedPools: cephv1.ObjectSharedPoolsSpec{
					MetadataPoolName: "",
					DataPoolName:     "test",
				},
			},
			wantErr: false,
		},
		{
			name: "valid: only shared data and metaData pools set",
			args: args{
				metadataPool: cephv1.PoolSpec{},
				dataPool:     cephv1.PoolSpec{},
				sharedPools: cephv1.ObjectSharedPoolsSpec{
					MetadataPoolName: "test",
					DataPoolName:     "test",
				},
			},
			wantErr: false,
		},
		{
			name: "valid: shared meta and non-shared data",
			args: args{
				metadataPool: cephv1.PoolSpec{},
				dataPool: cephv1.PoolSpec{
					FailureDomain: "host",
					Replicated:    cephv1.ReplicatedSpec{Size: 3},
				},
				sharedPools: cephv1.ObjectSharedPoolsSpec{
					MetadataPoolName: "test",
					DataPoolName:     "",
				},
			},
			wantErr: false,
		},
		{
			name: "valid: shared data and non-shared meta",
			args: args{
				metadataPool: cephv1.PoolSpec{
					FailureDomain: "host",
					Replicated:    cephv1.ReplicatedSpec{Size: 3},
				},
				dataPool: cephv1.PoolSpec{},
				sharedPools: cephv1.ObjectSharedPoolsSpec{
					MetadataPoolName: "",
					DataPoolName:     "test",
				},
			},
			wantErr: false,
		},
		{
			name: "invalid: shared and non-shared meta set",
			args: args{
				metadataPool: cephv1.PoolSpec{
					FailureDomain: "host",
					Replicated:    cephv1.ReplicatedSpec{Size: 3},
				},
				dataPool: cephv1.PoolSpec{},
				sharedPools: cephv1.ObjectSharedPoolsSpec{
					MetadataPoolName: "test",
					DataPoolName:     "",
				},
			},
			wantErr: true,
		},
		{
			name: "invalid: shared and non-shared data set",
			args: args{
				metadataPool: cephv1.PoolSpec{},
				dataPool: cephv1.PoolSpec{
					FailureDomain: "host",
					Replicated:    cephv1.ReplicatedSpec{Size: 3},
				},
				sharedPools: cephv1.ObjectSharedPoolsSpec{
					MetadataPoolName: "",
					DataPoolName:     "test",
				},
			},
			wantErr: true,
		},
		{
			name: "invalid: placements invalid",
			args: args{
				sharedPools: cephv1.ObjectSharedPoolsSpec{
					PoolPlacements: []cephv1.PoolPlacementSpec{
						{
							Name:              "same_name",
							MetadataPoolName:  "",
							DataPoolName:      "",
							DataNonECPoolName: "",
							StorageClasses:    []cephv1.PlacementStorageClassSpec{},
						},
						{
							Name:              "same_name",
							MetadataPoolName:  "",
							DataPoolName:      "",
							DataNonECPoolName: "",
							StorageClasses:    []cephv1.PlacementStorageClassSpec{},
						},
					},
				},
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidateObjectStorePoolsConfig(tt.args.metadataPool, tt.args.dataPool, tt.args.sharedPools); (err != nil) != tt.wantErr {
				t.Errorf("ValidateObjectStorePoolsConfig() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func Test_sharedPoolsExist(t *testing.T) {
	type args struct {
		existsInCluster []string
		sharedPools     cephv1.ObjectSharedPoolsSpec
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
	}{
		{
			name: "all pool exists",
			args: args{
				existsInCluster: []string{
					"meta",
					"data",
					"placement-meta",
					"placement-data",
					"placement-data-non-ec",
					"placement-sc-data",
				},
				sharedPools: cephv1.ObjectSharedPoolsSpec{
					MetadataPoolName: "meta",
					DataPoolName:     "data",
					PoolPlacements: []cephv1.PoolPlacementSpec{
						{
							Name:              "placement",
							MetadataPoolName:  "placement-meta",
							DataPoolName:      "placement-data",
							DataNonECPoolName: "placement-data-non-ec",
							StorageClasses: []cephv1.PlacementStorageClassSpec{
								{
									Name:         "sc",
									DataPoolName: "placement-sc-data",
								},
							},
						},
					},
				},
			},
			wantErr: false,
		},
		{
			name: "meta pool not exists",
			args: args{
				existsInCluster: []string{
					// "meta",
					"data",
					"placement-meta",
					"placement-data",
					"placement-data-non-ec",
					"placement-sc-data",
				},
				sharedPools: cephv1.ObjectSharedPoolsSpec{
					MetadataPoolName: "meta",
					DataPoolName:     "data",
					PoolPlacements: []cephv1.PoolPlacementSpec{
						{
							Name:              "placement",
							MetadataPoolName:  "placement-meta",
							DataPoolName:      "placement-data",
							DataNonECPoolName: "placement-data-non-ec",
							StorageClasses: []cephv1.PlacementStorageClassSpec{
								{
									Name:         "sc",
									DataPoolName: "placement-sc-data",
								},
							},
						},
					},
				},
			},
			wantErr: true,
		},
		{
			name: "data pool not exists",
			args: args{
				existsInCluster: []string{
					"meta",
					// "data",
					"placement-meta",
					"placement-data",
					"placement-data-non-ec",
					"placement-sc-data",
				},
				sharedPools: cephv1.ObjectSharedPoolsSpec{
					MetadataPoolName: "meta",
					DataPoolName:     "data",
					PoolPlacements: []cephv1.PoolPlacementSpec{
						{
							Name:              "placement",
							MetadataPoolName:  "placement-meta",
							DataPoolName:      "placement-data",
							DataNonECPoolName: "placement-data-non-ec",
							StorageClasses: []cephv1.PlacementStorageClassSpec{
								{
									Name:         "sc",
									DataPoolName: "placement-sc-data",
								},
							},
						},
					},
				},
			},
			wantErr: true,
		},
		{
			name: "placement meta pool not exists",
			args: args{
				existsInCluster: []string{
					"meta",
					"data",
					// "placement-meta",
					"placement-data",
					"placement-data-non-ec",
					"placement-sc-data",
				},
				sharedPools: cephv1.ObjectSharedPoolsSpec{
					MetadataPoolName: "meta",
					DataPoolName:     "data",
					PoolPlacements: []cephv1.PoolPlacementSpec{
						{
							Name:              "placement",
							MetadataPoolName:  "placement-meta",
							DataPoolName:      "placement-data",
							DataNonECPoolName: "placement-data-non-ec",
							StorageClasses: []cephv1.PlacementStorageClassSpec{
								{
									Name:         "sc",
									DataPoolName: "placement-sc-data",
								},
							},
						},
					},
				},
			},
			wantErr: true,
		},
		{
			name: "placement data pool not exists",
			args: args{
				existsInCluster: []string{
					"meta",
					"data",
					"placement-meta",
					// "placement-data",
					"placement-data-non-ec",
					"placement-sc-data",
				},
				sharedPools: cephv1.ObjectSharedPoolsSpec{
					MetadataPoolName: "meta",
					DataPoolName:     "data",
					PoolPlacements: []cephv1.PoolPlacementSpec{
						{
							Name:              "placement",
							MetadataPoolName:  "placement-meta",
							DataPoolName:      "placement-data",
							DataNonECPoolName: "placement-data-non-ec",
							StorageClasses: []cephv1.PlacementStorageClassSpec{
								{
									Name:         "sc",
									DataPoolName: "placement-sc-data",
								},
							},
						},
					},
				},
			},
			wantErr: true,
		},
		{
			name: "placement data non ec pool not exists",
			args: args{
				existsInCluster: []string{
					"meta",
					"data",
					"placement-meta",
					"placement-data",
					// "placement-data-non-ec",
					"placement-sc-data",
				},
				sharedPools: cephv1.ObjectSharedPoolsSpec{
					MetadataPoolName: "meta",
					DataPoolName:     "data",
					PoolPlacements: []cephv1.PoolPlacementSpec{
						{
							Name:              "placement",
							MetadataPoolName:  "placement-meta",
							DataPoolName:      "placement-data",
							DataNonECPoolName: "placement-data-non-ec",
							StorageClasses: []cephv1.PlacementStorageClassSpec{
								{
									Name:         "sc",
									DataPoolName: "placement-sc-data",
								},
							},
						},
					},
				},
			},
			wantErr: true,
		},
		{
			name: "placement storage class pool not exists",
			args: args{
				existsInCluster: []string{
					"meta",
					"data",
					"placement-meta",
					"placement-data",
					"placement-data-non-ec",
					// "placement-sc-data",
				},
				sharedPools: cephv1.ObjectSharedPoolsSpec{
					MetadataPoolName: "meta",
					DataPoolName:     "data",
					PoolPlacements: []cephv1.PoolPlacementSpec{
						{
							Name:              "placement",
							MetadataPoolName:  "placement-meta",
							DataPoolName:      "placement-data",
							DataNonECPoolName: "placement-data-non-ec",
							StorageClasses: []cephv1.PlacementStorageClassSpec{
								{
									Name:         "sc",
									DataPoolName: "placement-sc-data",
								},
							},
						},
					},
				},
			},
			wantErr: true,
		},
		{
			name: "empty pool names ignored",
			args: args{
				existsInCluster: []string{},
				sharedPools: cephv1.ObjectSharedPoolsSpec{
					MetadataPoolName: "",
					DataPoolName:     "",
					PoolPlacements: []cephv1.PoolPlacementSpec{
						{
							Name:              "placement",
							MetadataPoolName:  "",
							DataPoolName:      "",
							DataNonECPoolName: "",
							StorageClasses: []cephv1.PlacementStorageClassSpec{
								{
									Name:         "sc",
									DataPoolName: "",
								},
							},
						},
					},
				},
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := sharedPoolsExist(sets.New(tt.args.existsInCluster...), tt.args.sharedPools); (err != nil) != tt.wantErr {
				t.Errorf("sharedPoolsExist() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

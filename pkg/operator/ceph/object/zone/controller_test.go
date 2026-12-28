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

// Package zone to manage a rook object zone.
package zone

import (
	"bytes"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/coreos/pkg/capnslog"
	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	rookclient "github.com/rook/rook/pkg/client/clientset/versioned/fake"
	"github.com/rook/rook/pkg/operator/ceph/object"
	"github.com/rook/rook/pkg/operator/test"

	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	"github.com/rook/rook/pkg/operator/k8sutil"
	exectest "github.com/rook/rook/pkg/util/exec/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	zoneGroupGetJSON = `{
		"id": "fd8ff110-d3fd-49b4-b24f-f6cd3dddfedf",
		"name": "zonegroup-a",
		"api_name": "zonegroup-a",
		"is_master": true,
		"endpoints": [
			":80"
		],
		"hostnames": [],
		"hostnames_s3website": [],
		"master_zone": "6cb39d2c-3005-49da-9be3-c1a92a97d28a",
		"zones": [
			{
				"id": "6cb39d2c-3005-49da-9be3-c1a92a97d28a",
				"name": "zone-group",
				"endpoints": [
					":80"
				],
				"log_meta": "false",
				"log_data": "false",
				"bucket_index_max_shards": 0,
				"read_only": "false",
				"tier_type": "",
				"sync_from_all": "true",
				"sync_from": [],
				"redirect_zone": ""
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
		"realm_id": "237e6250-5f7d-4b85-9359-8cb2b1848507"
	}`
	zoneGetOutput  = `{"id": "test-id"}`
	zoneCreateJSON = `{
    		"id": "b1abbebb-e8ae-4c3b-880e-b009728bad53",
    		"name": "zone-a",
    		"domain_root": "zone-a.rgw.meta:root",
    		"control_pool": "zone-a.rgw.control",
    		"gc_pool": "zone-a.rgw.log:gc",
    		"lc_pool": "zone-a.rgw.log:lc",
    		"log_pool": "zone-a.rgw.log",
    		"intent_log_pool": "zone-a.rgw.log:intent",
    		"usage_log_pool": "zone-a.rgw.log:usage",
    		"roles_pool": "zone-a.rgw.meta:roles",
    		"reshard_pool": "zone-a.rgw.log:reshard",
    		"user_keys_pool": "zone-a.rgw.meta:users.keys",
    		"user_email_pool": "zone-a.rgw.meta:users.email",
    		"user_swift_pool": "zone-a.rgw.meta:users.swift",
    		"user_uid_pool": "zone-a.rgw.meta:users.uid",
    		"otp_pool": "zone-a.rgw.otp",
    		"system_key": {
        		"access_key": "",
        		"secret_key": ""
    		},
    		"placement_pools": [
        	    {
            		"key": "default-placement",
            		"val": {
                		"index_pool": "zone-a.rgw.buckets.index",
                		"storage_classes": {
                    		"STANDARD": {
                        		"data_pool": "zone-a.rgw.buckets.data"
                    		    }
                		},
                		"data_extra_pool": "zone-a.rgw.buckets.non-ec",
                		"index_type": 0
            		}
        	    }
    		],
    		"realm_id": "91b799b2-857d-4c96-8ade-5ceff7c8597e"
	}`
)

func TestCephObjectZoneController(t *testing.T) {
	ctx := t.Context()
	capnslog.SetGlobalLogLevel(capnslog.DEBUG)
	name := "zone-a"
	zonegroup := "zonegroup-a"
	namespace := "rook-ceph"

	createPoolsCalled := false
	createObjectStorePoolsFunc = func(context *object.Context, cluster *cephv1.ClusterSpec, metadataPool, dataPool cephv1.PoolSpec) error {
		createPoolsCalled = true
		return nil
	}
	defer func() {
		createObjectStorePoolsFunc = object.CreateObjectStorePools
	}()

	commitChangesCalled := false
	commitConfigChangesFunc = func(c *object.Context) error {
		commitChangesCalled = true
		return nil
	}
	defer func() {
		commitConfigChangesFunc = object.CommitConfigChanges
	}()

	//
	// TEST 1 SETUP
	//
	// FAILURE: because no CephCluster
	//
	// A Pool resource with metadata and spec.
	metadataPool := cephv1.PoolSpec{}
	dataPool := cephv1.PoolSpec{}
	objectZone := &cephv1.CephObjectZone{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  namespace,
			Generation: 0,
			Finalizers: []string{"cephobjectzone.ceph.rook.io"},
		},
		TypeMeta: metav1.TypeMeta{
			Kind: "CephObjectZone",
		},
		Spec: cephv1.ObjectZoneSpec{
			ZoneGroup:    zonegroup,
			MetadataPool: metadataPool,
			DataPool:     dataPool,
		},
	}

	// Objects to track in the fake client.
	object := []runtime.Object{
		objectZone,
	}

	executor := &exectest.MockExecutor{
		MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
			if args[0] == "status" {
				return `{"fsid":"c47cac40-9bee-4d52-823b-ccd803ba5bfe","health":{"checks":{},"status":"HEALTH_ERR"},"pgmap":{"num_pgs":100,"pgs_by_state":[{"state_name":"active+clean","count":100}]}}`, nil
			}
			return "", nil
		},
	}

	clientset := test.New(t, 3)
	c := &clusterd.Context{
		Executor:      executor,
		RookClientset: rookclient.NewSimpleClientset(),
		Clientset:     clientset,
	}

	// Register operator types with the runtime scheme.
	s := scheme.Scheme
	s.AddKnownTypes(cephv1.SchemeGroupVersion, &cephv1.CephObjectZone{}, &cephv1.CephObjectZoneList{})

	// Create a fake client to mock API calls.
	cl := fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(object...).Build()

	// Create a ReconcileObjectZone object with the scheme and fake client.
	clusterInfo := cephclient.AdminTestClusterInfo("rook")

	r := &ReconcileObjectZone{client: cl, scheme: s, context: c, clusterInfo: clusterInfo, recorder: events.NewFakeRecorder(50)}

	// Mock request to simulate Reconcile() being called on an event for a
	// watched resource .
	req := reconcile.Request{
		NamespacedName: types.NamespacedName{
			Name:      name,
			Namespace: namespace,
		},
	}

	res, err := r.Reconcile(ctx, req)
	assert.NoError(t, err)
	assert.True(t, res.Requeue)

	//
	// TEST 2:
	//
	// FAILURE: we have a cluster but it's not ready
	//
	cephCluster := &cephv1.CephCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      namespace,
			Namespace: namespace,
		},
		Status: cephv1.ClusterStatus{
			Phase: "",
			CephStatus: &cephv1.CephStatus{
				Health: "",
			},
		},
	}

	object = []runtime.Object{
		objectZone,
		cephCluster,
	}

	s.AddKnownTypes(cephv1.SchemeGroupVersion, &cephv1.CephObjectZone{}, &cephv1.CephObjectZoneList{}, &cephv1.CephCluster{}, &cephv1.CephClusterList{})
	cl = fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(object...).Build()

	// Create a ReconcileObjectZone object with the scheme and fake client.
	r = &ReconcileObjectZone{client: cl, scheme: r.scheme, context: r.context, recorder: events.NewFakeRecorder(50)}
	res, err = r.Reconcile(ctx, req)
	assert.NoError(t, err)
	assert.True(t, res.Requeue)

	//
	// TEST 3:
	//
	// Failure: The CephCluster is ready but no ObjectZoneGroup has been created
	//

	// Mock clusterInfo
	secrets := map[string][]byte{
		"fsid":         []byte(name),
		"mon-secret":   []byte("monsecret"),
		"admin-secret": []byte("adminsecret"),
	}
	secret := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "rook-ceph-mon",
			Namespace: namespace,
		},
		Data: secrets,
		Type: k8sutil.RookType,
	}
	_, err = r.context.Clientset.CoreV1().Secrets(namespace).Create(ctx, secret, metav1.CreateOptions{})
	assert.NoError(t, err)

	// Add ready status to the CephCluster
	cephCluster.Status.Phase = k8sutil.ReadyStatus
	cephCluster.Status.CephStatus.Health = "HEALTH_OK"

	// Create a fake client to mock API calls.
	cl = fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(object...).Build()

	executor = &exectest.MockExecutor{
		MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
			if args[0] == "status" {
				return `{"fsid":"c47cac40-9bee-4d52-823b-ccd803ba5bfe","health":{"checks":{},"status":"HEALTH_OK"},"pgmap":{"num_pgs":100,"pgs_by_state":[{"state_name":"active+clean","count":100}]}}`, nil
			}
			return "", nil
		},
		MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, args ...string) (string, error) {
			if args[0] == "zonegroup" && args[1] == "get" {
				return zoneGroupGetJSON, nil
			}
			return "", nil
		},
	}
	r.context.Executor = executor

	r = &ReconcileObjectZone{client: cl, scheme: r.scheme, context: r.context, recorder: events.NewFakeRecorder(50)}

	res, err = r.Reconcile(ctx, req)
	assert.NoError(t, err)
	assert.True(t, res.Requeue)

	//
	// TEST 4:
	//
	// Success: The CephCluster is ready and ObjectZone has been created
	//

	objectZoneGroup := &cephv1.CephObjectZoneGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      zonegroup,
			Namespace: namespace,
		},
		TypeMeta: metav1.TypeMeta{
			Kind: "CephObjectZoneGroup",
		},
		Spec: cephv1.ObjectZoneGroupSpec{},
	}

	// Objects to track in the fake client.
	object = []runtime.Object{
		objectZone,
		objectZoneGroup,
		cephCluster,
	}

	executor = &exectest.MockExecutor{
		MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
			if args[0] == "status" {
				return `{"fsid":"c47cac40-9bee-4d52-823b-ccd803ba5bfe","health":{"checks":{},"status":"HEALTH_ERR"},"pgmap":{"num_pgs":100,"pgs_by_state":[{"state_name":"active+clean","count":100}]}}`, nil
			}
			return "", nil
		},
		MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, args ...string) (string, error) {
			if args[0] == "zonegroup" && args[1] == "get" {
				return zoneGroupGetJSON, nil
			}
			if args[0] == "zone" && args[1] == "get" {
				return zoneGetOutput, nil
			}
			if args[0] == "zone" && args[1] == "create" {
				return zoneCreateJSON, nil
			}
			return "", nil
		},
	}

	clientset = test.New(t, 3)
	c = &clusterd.Context{
		Executor:      executor,
		RookClientset: rookclient.NewSimpleClientset(),
		Clientset:     clientset,
	}

	_, err = c.Clientset.CoreV1().Secrets(namespace).Create(ctx, secret, metav1.CreateOptions{})
	assert.NoError(t, err)

	s.AddKnownTypes(cephv1.SchemeGroupVersion, &cephv1.CephObjectZoneGroup{}, &cephv1.CephObjectZoneGroupList{}, &cephv1.CephCluster{}, &cephv1.CephClusterList{}, &cephv1.CephObjectZone{}, &cephv1.CephObjectZoneList{}, &cephv1.CephBlockPoolList{}, &cephv1.CephFilesystemList{}, &cephv1.CephObjectStoreList{})

	cl = fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(object...).Build()

	r = &ReconcileObjectZone{client: cl, scheme: s, context: c, opManagerContext: ctx, clusterInfo: clusterInfo, recorder: events.NewFakeRecorder(50)}

	err = r.client.Get(t.Context(), types.NamespacedName{Name: zonegroup, Namespace: namespace}, objectZoneGroup)
	assert.NoError(t, err, objectZoneGroup)

	req = reconcile.Request{
		NamespacedName: types.NamespacedName{
			Name:      name,
			Namespace: namespace,
		},
	}

	assert.False(t, createPoolsCalled)
	assert.False(t, commitChangesCalled)
	res, err = r.Reconcile(ctx, req)
	assert.NoError(t, err)
	assert.False(t, res.Requeue)
	err = r.client.Get(t.Context(), req.NamespacedName, objectZone)
	assert.NoError(t, err)
	assert.True(t, createPoolsCalled)
	assert.True(t, commitChangesCalled)
}

// TestCreateZoneKeyArgs covers the call site: `zone create` is given the realm's keys where it
// always had them, here by a radosgw-admin that does not read key files.
func TestCreateZoneKeyArgs(t *testing.T) {
	const (
		accessKey = "FAKEZONEACCESSKEY001"
		//nolint:gosec // a placeholder, not a credential
		secretKey = "fakeZoneSecretKey0000000000000000000000001"
		namespace = "rook-ceph"
		realm     = "realm-a"
	)
	secret := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: realm + "-keys", Namespace: namespace},
		Data:       map[string][]byte{"access-key": []byte(accessKey), "secret-key": []byte(secretKey)},
	}

	var createArgs []string
	executor := &exectest.MockExecutor{
		MockExecuteCommandWithTimeout: func(_ time.Duration, _ string, args ...string) (string, error) {
			switch {
			case args[0] == "--help":
				return "usage: radosgw-admin <cmd> [options...]\n", nil
			case args[0] == "zonegroup":
				return zoneGroupGetJSON, nil
			case args[1] == "get":
				return "", errors.New("zone not found")
			}
			createArgs = args
			return zoneCreateJSON, nil
		},
	}
	r := &ReconcileObjectZone{
		context:          &clusterd.Context{Executor: executor, Clientset: k8sfake.NewClientset(secret)},
		clusterInfo:      cephclient.AdminTestClusterInfo(namespace),
		opManagerContext: t.Context(),
	}
	zone := &cephv1.CephObjectZone{
		ObjectMeta: metav1.ObjectMeta{Name: "zone-a", Namespace: namespace},
		Spec:       cephv1.ObjectZoneSpec{ZoneGroup: "zonegroup-a"},
	}
	objContext := object.NewContext(r.context, r.clusterInfo, zone.Name)
	objContext.Realm = realm

	err := r.createZoneIfNotExists(objContext, zone)
	require.NoError(t, err)

	want := []string{"zone", "create", "--rgw-realm=" + realm, "--rgw-zonegroup=zonegroup-a", "--rgw-zone=zone-a", "--access-key=" + accessKey, "--secret-key=" + secretKey}
	_, want = cephclient.FinalizeCephCommandArgs("radosgw-admin", r.clusterInfo, want, r.context.ConfigDir)
	assert.Equal(t, want, createArgs)
}

// captureLogsAtLevel redirects the capnslog sink into a buffer at the given level for the
// duration of the test, restoring the package default afterwards so later tests still log to
// stderr and never at TRACE.
func captureLogsAtLevel(t *testing.T, level capnslog.LogLevel) *bytes.Buffer {
	t.Helper()

	logBuf := bytes.NewBuffer([]byte{})
	capnslog.SetFormatter(capnslog.NewLogFormatter(logBuf, "", 0))
	capnslog.SetGlobalLogLevel(level)
	t.Cleanup(func() {
		capnslog.SetFormatter(capnslog.NewDefaultFormatter(os.Stderr))
		capnslog.SetGlobalLogLevel(capnslog.INFO)
	})

	return logBuf
}

func TestDeleteZonePoolsOmitsZoneJSONFromError(t *testing.T) {
	// 'zone get' answers with the realm system user's live S3 credentials, and this error
	// reaches the CephObjectZone status and a Kubernetes event through reporting, so the
	// payload is dropped rather than filtered: a document that failed to parse cannot be
	// filtered at all.
	const (
		accessKey = "EXAMPLEZONEACCESSKEY"
		secretKey = "EXAMPLEZONESYSTEMSECRETKEY00000000000001"
	)
	// malformed, so decodePoolPrefixfromZone fails on it; still brace delimited, so it gets
	// past the json extraction 'zone get' does before returning
	zoneGetOutput := `{"domain_root": "zone-a.rgw.meta:root", "system_key": {"access_key": "` + accessKey + `", "secret_key": "` + secretKey + `"},}`

	executor := &exectest.MockExecutor{
		MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, args ...string) (string, error) {
			return zoneGetOutput, nil
		},
	}

	r := &ReconcileObjectZone{
		context:     &clusterd.Context{Executor: executor},
		clusterInfo: cephclient.AdminTestClusterInfo("rook"),
	}
	objectZone := &cephv1.CephObjectZone{
		ObjectMeta: metav1.ObjectMeta{Name: "zone-a", Namespace: "rook-ceph"},
		Spec:       cephv1.ObjectZoneSpec{ZoneGroup: "zonegroup-a"},
	}
	objContext := object.NewContext(r.context, r.clusterInfo, objectZone.Name)
	objContext.Realm = "realm-a"
	objContext.ZoneGroup = objectZone.Spec.ZoneGroup
	objContext.Zone = objectZone.Name

	t.Run("not in the error nor the debug log", func(t *testing.T) {
		logBuf := captureLogsAtLevel(t, capnslog.DEBUG)

		err := r.deleteZonePools(objContext, objectZone, "realm-a")

		require.Error(t, err)
		assert.NotContains(t, err.Error(), accessKey)
		assert.NotContains(t, err.Error(), secretKey)
		// the response size is the only context a json syntax error leaves
		assert.Contains(t, err.Error(), fmt.Sprintf("(%d bytes)", len(zoneGetOutput)))
		assert.NotContains(t, logBuf.String(), accessKey)
		assert.NotContains(t, logBuf.String(), secretKey)
	})

	t.Run("raw response only at trace", func(t *testing.T) {
		// TRACE is unlocked only by ROOK_LOG_LEVEL=TRACE_INSECURE and is the level rook allows
		// to carry credentials
		logBuf := captureLogsAtLevel(t, capnslog.TRACE)

		err := r.deleteZonePools(objContext, objectZone, "realm-a")

		require.Error(t, err)
		assert.Contains(t, logBuf.String(), zoneGetOutput)
	})
}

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

// Package objectuser to manage a rook object store.
package objectuser

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ceph/go-ceph/rgw/admin"
	"github.com/coreos/pkg/capnslog"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	rookclient "github.com/rook/rook/pkg/client/clientset/versioned/fake"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/rook/rook/pkg/operator/test"

	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	cephobject "github.com/rook/rook/pkg/operator/ceph/object"
	cephver "github.com/rook/rook/pkg/operator/ceph/version"
	exectest "github.com/rook/rook/pkg/util/exec/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	//nolint:gosec // only test values, not a real secret
	userCreateJSON = `{
	"user_id": "my-user",
	"display_name": "my-user",
	"email": "",
	"suspended": 0,
	"max_buckets": 1000,
	"subusers": [],
	"keys": [
		{
			"user": "my-user",
			"access_key": "EOE7FYCNOBZJ5VFV909G",
			"secret_key": "qmIqpWm8HxCzmynCrD6U6vKWi4hnDBndOnmxXNsV"
		}
	],
	"swift_keys": [],
	"caps": [
		{
			"type": "users",
			"perm": "*"
		}
	],
	"op_mask": "read, write, delete",
	"default_placement": "",
	"default_storage_class": "",
	"placement_tags": [],
	"bucket_quota": {
		"enabled": false,
		"check_on_raw": false,
		"max_size": -1,
		"max_size_kb": 0,
		"max_objects": -1
	},
	"user_quota": {
		"enabled": false,
		"check_on_raw": false,
		"max_size": -1,
		"max_size_kb": 0,
		"max_objects": -1
	},
	"temp_url_keys": [],
	"type": "rgw",
	"mfa_ids": []
}`
	userCapsJSON        = `[{"type":"users","perm":"read"}]`
	cephMonVersionsJSON = `{"mon":{"ceph version 19.2.0 (3a54b2b6d167d4a2a19e003a705696) squid (stable)":1}}`
)

var (
	name             = "my-user"
	namespace        = "rook-ceph"
	store            = "my-store"
	maxbucket        = 200
	maxsizestr       = "10G"
	maxobject  int64 = 10000
)

func TestCephObjectStoreUserController(t *testing.T) {
	ctx := t.Context()
	// Set DEBUG logging
	capnslog.SetGlobalLogLevel(capnslog.DEBUG)
	cephObjectStore := &cephv1.CephObjectStore{}
	objectUser := &cephv1.CephObjectStoreUser{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  namespace,
			Finalizers: []string{"cephobjectstoreuser.ceph.rook.io"},
		},
		Spec: cephv1.ObjectStoreUserSpec{
			Store: store,
		},
		TypeMeta: metav1.TypeMeta{
			Kind: "CephObjectStoreUser",
		},
	}
	cephCluster := &cephv1.CephCluster{}

	// Objects to track in the fake client.
	object := []runtime.Object{
		objectUser,
		cephCluster,
	}

	executor := &exectest.MockExecutor{
		MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
			if args[0] == "versions" {
				return cephMonVersionsJSON, nil
			}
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
	s.AddKnownTypes(cephv1.SchemeGroupVersion, &cephv1.CephObjectStoreUser{}, &cephv1.CephObjectStoreUserList{}, &cephv1.CephCluster{}, &cephv1.CephClusterList{})

	// Create a fake client to mock API calls.
	cl := newFakeClientBuilder(s).WithRuntimeObjects(object...).Build()
	// Create a ReconcileObjectStoreUser object with the scheme and fake client.
	r := &ReconcileObjectStoreUser{client: cl, scheme: s, context: c, opManagerContext: ctx, recorder: events.NewFakeRecorder(50)}

	// Mock request to simulate Reconcile() being called on an event for a
	// watched resource .
	req := reconcile.Request{
		NamespacedName: types.NamespacedName{
			Name:      name,
			Namespace: namespace,
		},
	}

	t.Run("failure because no CephCluster", func(t *testing.T) {
		res, err := r.Reconcile(ctx, req)
		assert.NoError(t, err)
		assert.True(t, res.Requeue)
	})

	t.Run("failure CephCluster not ready", func(t *testing.T) {
		cephCluster = &cephv1.CephCluster{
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

		object = append(object, cephCluster)
		// Create a fake client to mock API calls.
		cl = newFakeClientBuilder(s).WithRuntimeObjects(object...).Build()
		// Create a ReconcileObjectStoreUser object with the scheme and fake client.
		r = &ReconcileObjectStoreUser{client: cl, scheme: s, context: c, opManagerContext: ctx, recorder: events.NewFakeRecorder(50)}
		res, err := r.Reconcile(ctx, req)
		assert.NoError(t, err)
		assert.True(t, res.Requeue)
	})

	t.Run("failure CephCluster is ready but NO rgw object", func(t *testing.T) {
		// Mock clusterInfo
		secrets := map[string][]byte{
			"fsid":         []byte(name),
			"mon-secret":   []byte("monsecret"),
			"admin-secret": []byte("adminsecret"),
		}
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "rook-ceph-mon",
				Namespace: namespace,
			},
			Data: secrets,
			Type: k8sutil.RookType,
		}
		_, err := c.Clientset.CoreV1().Secrets(namespace).Create(ctx, secret, metav1.CreateOptions{})
		assert.NoError(t, err)

		// Add ready status to the CephCluster
		cephCluster.Status.Phase = k8sutil.ReadyStatus
		cephCluster.Status.CephStatus.Health = "HEALTH_OK"

		// Create a fake client to mock API calls.
		cl = newFakeClientBuilder(s).WithRuntimeObjects(object...).Build()

		executor = &exectest.MockExecutor{
			MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
				if args[0] == "versions" {
					return cephMonVersionsJSON, nil
				}
				if args[0] == "status" {
					return `{"fsid":"c47cac40-9bee-4d52-823b-ccd803ba5bfe","health":{"checks":{},"status":"HEALTH_OK"},"pgmap":{"num_pgs":100,"pgs_by_state":[{"state_name":"active+clean","count":100}]}}`, nil
				}
				return "", nil
			},
			MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, args ...string) (string, error) {
				if args[0] == "user" {
					return userCreateJSON, nil
				}
				return "", nil
			},
		}
		c.Executor = executor

		// Create a ReconcileObjectStoreUser object with the scheme and fake client.
		r = &ReconcileObjectStoreUser{client: cl, scheme: s, context: c, opManagerContext: ctx, recorder: events.NewFakeRecorder(50)}

		res, err := r.Reconcile(ctx, req)
		assert.NoError(t, err)
		assert.True(t, res.Requeue)
	})

	t.Run("failure Rgw object exists but NO pod are running", func(t *testing.T) {
		cephObjectStore = &cephv1.CephObjectStore{
			ObjectMeta: metav1.ObjectMeta{
				Name:      store,
				Namespace: namespace,
			},
			TypeMeta: metav1.TypeMeta{
				Kind: "CephObjectStore",
			},
			Spec: cephv1.ObjectStoreSpec{
				Gateway: cephv1.GatewaySpec{
					Port: 80,
				},
			},
			Status: &cephv1.ObjectStoreStatus{
				Info: map[string]string{"endpoint": "http://rook-ceph-rgw-my-store.rook-ceph:80"},
			},
		}
		s.AddKnownTypes(cephv1.SchemeGroupVersion, &cephv1.CephObjectStore{})
		s.AddKnownTypes(cephv1.SchemeGroupVersion, &cephv1.CephObjectStoreList{})
		object = append(object, cephObjectStore)

		// Create a fake client to mock API calls.
		cl = newFakeClientBuilder(s).WithRuntimeObjects(object...).Build()
		// Create a ReconcileObjectStoreUser object with the scheme and fake client.
		r = &ReconcileObjectStoreUser{client: cl, scheme: s, context: c, opManagerContext: ctx, recorder: events.NewFakeRecorder(50)}

		err := r.client.Get(t.Context(), types.NamespacedName{Name: store, Namespace: namespace}, cephObjectStore)
		assert.NoError(t, err, cephObjectStore)
		res, err := r.Reconcile(ctx, req)
		assert.NoError(t, err)
		assert.True(t, res.Requeue)
	})

	t.Run("success Rgw object exists and pods are running", func(t *testing.T) {
		rgwPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name:      "rook-ceph-rgw-my-store-a-5fd6fb4489-xv65v",
			Namespace: namespace,
			Labels:    map[string]string{k8sutil.AppAttr: appName, "rgw": "my-store"},
		}}

		// Get the updated object.
		// Create RGW pod
		err := r.client.Create(t.Context(), rgwPod)
		assert.NoError(t, err)

		// Mock client
		newMultisiteAdminOpsCtxFunc = func(objContext *cephobject.Context, spec *cephv1.ObjectStoreSpec) (*cephobject.AdminOpsContext, error) {
			mockClient := &cephobject.MockClient{
				MockDo: func(req *http.Request) (*http.Response, error) {
					if (req.URL.RawQuery == "display-name=my-user&format=json&max-buckets=1000&op-mask=read%2C%20write%2C%20delete&uid=my-user" && req.Method == http.MethodPost && req.URL.Path == "rook-ceph-rgw-my-store.mycluster.svc/admin/user") ||
						(req.URL.RawQuery == "enabled=false&format=json&max-objects=-1&max-size=-1&quota=&quota-type=user&uid=my-user" && req.Method == http.MethodPut && req.URL.Path == "rook-ceph-rgw-my-store.mycluster.svc/admin/user") ||
						(req.URL.RawQuery == "format=json&uid=my-user" && req.Method == http.MethodGet && req.URL.Path == "rook-ceph-rgw-my-store.mycluster.svc/admin/user") {
						return &http.Response{
							StatusCode: 200,
							Body:       io.NopCloser(bytes.NewReader([]byte(userCreateJSON))),
						}, nil
					}
					if req.Method == http.MethodDelete && req.URL.RawQuery == "caps=&format=json&uid=my-user&user-caps=users%3D%2A%3B" {
						return &http.Response{
							StatusCode: 200,
							Body:       io.NopCloser(bytes.NewReader([]byte(`[]`))),
						}, nil
					}
					return nil, fmt.Errorf("unexpected request: %q. method %q. path %q", req.URL.RawQuery, req.Method, req.URL.Path)
				},
			}

			context, err := cephobject.NewMultisiteContext(r.context, r.clusterInfo, cephObjectStore)
			assert.NoError(t, err)
			adminClient, err := admin.New("rook-ceph-rgw-my-store.mycluster.svc", "53S6B9S809NUP19IJ2K3", "1bXPegzsGClvoGAiJdHQD1uOW2sQBLAZM9j9VtXR", mockClient)
			assert.NoError(t, err)

			return &cephobject.AdminOpsContext{
				Context:               *context,
				AdminOpsUserAccessKey: "53S6B9S809NUP19IJ2K3",
				// #nosec G101 -- fake test credential
				AdminOpsUserSecretKey: "1bXPegzsGClvoGAiJdHQD1uOW2sQBLAZM9j9VtXR", // notsecret
				AdminOpsClient:        adminClient,
			}, nil
		}

		// Run reconcile
		res, err := r.Reconcile(ctx, req)
		assert.NoError(t, err)
		assert.False(t, res.Requeue)
		err = r.client.Get(t.Context(), req.NamespacedName, objectUser)
		assert.NoError(t, err)
		assert.Equal(t, "Ready", objectUser.Status.Phase, objectUser)
	})

	t.Run("invalid secretTemplate fails before any RGW user change", func(t *testing.T) {
		invalidUser := objectUser.DeepCopy()
		invalidUser.Spec.SecretTemplate.Labels = map[string]cephv1.LabelValue{"team": "payments team"}
		require.NoError(t, r.client.Update(ctx, invalidUser))

		previous := newMultisiteAdminOpsCtxFunc
		t.Cleanup(func() { newMultisiteAdminOpsCtxFunc = previous })
		var mutatingRequests []string
		newMultisiteAdminOpsCtxFunc = func(objContext *cephobject.Context, spec *cephv1.ObjectStoreSpec) (*cephobject.AdminOpsContext, error) {
			mockClient := &cephobject.MockClient{
				MockDo: func(req *http.Request) (*http.Response, error) {
					if req.Method != http.MethodGet {
						mutatingRequests = append(mutatingRequests, req.Method+" "+req.URL.String())
					}
					return &http.Response{
						StatusCode: 200,
						Body:       io.NopCloser(bytes.NewReader([]byte(userCreateJSON))),
					}, nil
				},
			}
			context, err := cephobject.NewMultisiteContext(r.context, r.clusterInfo, cephObjectStore)
			require.NoError(t, err)
			adminClient, err := admin.New("rook-ceph-rgw-my-store.mycluster.svc", "53S6B9S809NUP19IJ2K3", "1bXPegzsGClvoGAiJdHQD1uOW2sQBLAZM9j9VtXR", mockClient)
			require.NoError(t, err)
			return &cephobject.AdminOpsContext{
				Context:               *context,
				AdminOpsUserAccessKey: "53S6B9S809NUP19IJ2K3",
				// #nosec G101 -- fake test credential
				AdminOpsUserSecretKey: "1bXPegzsGClvoGAiJdHQD1uOW2sQBLAZM9j9VtXR", // notsecret
				AdminOpsClient:        adminClient,
			}, nil
		}
		recorder := events.NewFakeRecorder(10)
		r.recorder = recorder

		_, err := r.Reconcile(ctx, req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `spec.secretTemplate.labels: Invalid value: "payments team"`)
		assert.Empty(t, mutatingRequests)

		require.NoError(t, r.client.Get(ctx, req.NamespacedName, invalidUser))
		assert.Equal(t, k8sutil.ReconcileFailedStatus, invalidUser.Status.Phase)
		var failureEvent string
		for len(recorder.Events) > 0 {
			if e := <-recorder.Events; strings.Contains(e, string(cephv1.ReconcileFailed)) {
				failureEvent = e
			}
		}
		assert.Contains(t, failureEvent, `spec.secretTemplate.labels: Invalid value: "payments team"`)
	})

	t.Run("cluster and object store in different namespace", func(t *testing.T) {
		cephCluster = &cephv1.CephCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      namespace,
				Namespace: namespace,
			},
			Status: cephv1.ClusterStatus{
				Phase: k8sutil.ReadyStatus,
				CephStatus: &cephv1.CephStatus{
					Health: "HEALTH_OK",
				},
			},
		}
		cephObjectStore.Spec.AllowUsersInNamespaces = []string{"*"}

		// Create a fake client to mock API calls.
		objectUser.Spec.ClusterNamespace = namespace
		objectUser.Namespace = "foo"
		req.Namespace = "foo"
		object = []runtime.Object{cephObjectStore, objectUser, cephCluster}
		cl = newFakeClientBuilder(s).WithRuntimeObjects(object...).Build()

		rgwPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name:      "rook-ceph-rgw-my-store-a-5fd6fb4489-xv65v",
			Namespace: namespace,
			Labels:    map[string]string{k8sutil.AppAttr: appName, "rgw": "my-store"},
		}}

		// Create a user in a different namespace, and where the cephcluster does exist
		r = &ReconcileObjectStoreUser{client: cl, scheme: s, context: c, opManagerContext: ctx, recorder: events.NewFakeRecorder(50)}
		err := r.client.Create(t.Context(), rgwPod)
		assert.NoError(t, err)
		res, err := r.Reconcile(ctx, req)
		assert.NoError(t, err)
		assert.False(t, res.Requeue)

		// Disallow creating a user in a different namespace
		cephObjectStore.Spec.AllowUsersInNamespaces = []string{}
		cl = newFakeClientBuilder(s).WithRuntimeObjects(object...).Build()
		r = &ReconcileObjectStoreUser{client: cl, scheme: s, context: c, opManagerContext: ctx, recorder: events.NewFakeRecorder(50)}
		res, err = r.Reconcile(ctx, req)
		assert.NoError(t, err)
		assert.True(t, res.Requeue)

		objectUser.Spec.ClusterNamespace = ""
		object = []runtime.Object{objectUser, cephCluster}
		cl = newFakeClientBuilder(s).WithRuntimeObjects(object...).Build()

		// Create a user in a different namespace, but where the cephcluster doesn't exist
		r = &ReconcileObjectStoreUser{client: cl, scheme: s, context: c, opManagerContext: ctx, recorder: events.NewFakeRecorder(50)}
		res, err = r.Reconcile(ctx, req)
		assert.NoError(t, err)
		assert.True(t, res.Requeue)

		req.Namespace = namespace
		objectUser.Namespace = namespace
	})

	t.Run("users allowed in other namespace", func(t *testing.T) {
		assert.False(t, userInNamespaceAllowed("foo", []string{}))
		assert.False(t, userInNamespaceAllowed("foo", []string{"bar"}))
		assert.False(t, userInNamespaceAllowed("foo", []string{"bar", "baz"}))
		assert.True(t, userInNamespaceAllowed("foo", []string{"*"}))
		assert.True(t, userInNamespaceAllowed("foo", []string{"bar", "*"}))
		assert.True(t, userInNamespaceAllowed("foo", []string{"foo"}))
		assert.True(t, userInNamespaceAllowed("foo", []string{"bar", "foo"}))
	})
}

func TestBuildUpdateStatusInfo(t *testing.T) {
	cephObjectStoreUser := &cephv1.CephObjectStoreUser{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Spec: cephv1.ObjectStoreUserSpec{
			Store: store,
		},
	}

	t.Run("no live user", func(t *testing.T) {
		statusInfo := generateStatusInfo(cephObjectStoreUser, nil)
		assert.NotEmpty(t, statusInfo["secretName"])
		assert.Equal(t, "rook-ceph-object-user-my-store-my-user", statusInfo["secretName"])
		assert.NotContains(t, statusInfo, "defaultPlacement")
		assert.NotContains(t, statusInfo, "defaultStorageClass")
	})

	t.Run("live user without a placement", func(t *testing.T) {
		statusInfo := generateStatusInfo(cephObjectStoreUser, &admin.User{})
		assert.NotContains(t, statusInfo, "defaultPlacement")
		assert.NotContains(t, statusInfo, "defaultStorageClass")
	})

	t.Run("live user with a placement only", func(t *testing.T) {
		statusInfo := generateStatusInfo(cephObjectStoreUser, &admin.User{DefaultPlacement: "hot-tier"})
		assert.Equal(t, "hot-tier", statusInfo["defaultPlacement"])
		assert.Equal(t, "STANDARD", statusInfo["defaultStorageClass"])
	})

	t.Run("live user reporting the default storage class explicitly", func(t *testing.T) {
		statusInfo := generateStatusInfo(cephObjectStoreUser, &admin.User{
			DefaultPlacement:    "hot-tier",
			DefaultStorageClass: "STANDARD",
		})
		assert.Equal(t, "hot-tier", statusInfo["defaultPlacement"])
		assert.Equal(t, "STANDARD", statusInfo["defaultStorageClass"])
	})

	t.Run("live user with a placement and storage class", func(t *testing.T) {
		statusInfo := generateStatusInfo(cephObjectStoreUser, &admin.User{
			DefaultPlacement:    "hot-tier",
			DefaultStorageClass: "STANDARD_IA",
		})
		assert.Equal(t, "hot-tier", statusInfo["defaultPlacement"])
		assert.Equal(t, "STANDARD_IA", statusInfo["defaultStorageClass"])
	})

	t.Run("live user with an embedded storage class", func(t *testing.T) {
		statusInfo := generateStatusInfo(cephObjectStoreUser, &admin.User{DefaultPlacement: "hot-tier/STANDARD_IA"})
		assert.Equal(t, "hot-tier", statusInfo["defaultPlacement"])
		assert.Equal(t, "STANDARD_IA", statusInfo["defaultStorageClass"])
	})
}

func TestCreateOrUpdateCephUser(t *testing.T) {
	// Set DEBUG logging
	capnslog.SetGlobalLogLevel(capnslog.DEBUG)

	objectUser := &cephv1.CephObjectStoreUser{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "",
			Namespace: namespace,
		},
		Spec: cephv1.ObjectStoreUserSpec{
			Store: store,
		},
		TypeMeta: metav1.TypeMeta{
			Kind: "CephObjectStoreUser",
		},
	}
	mockClient := &cephobject.MockClient{
		MockDo: func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "rook-ceph-rgw-my-store.mycluster.svc/admin/user" {
				return nil, fmt.Errorf("unexpected url path %q", req.URL.Path)
			}

			if req.Method == http.MethodGet {
				if req.URL.RawQuery == "format=json&uid=my-user" {
					return &http.Response{
						StatusCode: 200,
						Body:       io.NopCloser(bytes.NewReader([]byte(userCreateJSON))),
					}, nil
				}
			}

			if req.Method == http.MethodPost {
				if req.URL.RawQuery == "display-name=my-user&format=json&max-buckets=1000&uid=my-user" ||
					req.URL.RawQuery == "display-name=my-user&format=json&max-buckets=200&op-mask=read%2C%20write%2C%20delete&uid=my-user" ||
					req.URL.RawQuery == "display-name=my-user&format=json&max-buckets=1000&uid=my-user&user-caps=users%3Dread%3Bbuckets%3Dread%3B" ||
					req.URL.RawQuery == "display-name=my-user&format=json&max-buckets=200&uid=my-user&user-caps=users%3Dread%3Bbuckets%3Dread%3B" {
					return &http.Response{
						StatusCode: 200,
						Body:       io.NopCloser(bytes.NewReader([]byte(userCreateJSON))),
					}, nil
				}
			}

			if req.Method == http.MethodDelete {
				if req.URL.RawQuery == "caps=&format=json&uid=my-user&user-caps=users%3Dread%3Bbuckets%3Dread%3B" {
					return &http.Response{
						StatusCode: 200,
						Body:       io.NopCloser(bytes.NewReader([]byte(`[]`))),
					}, nil
				}
				if req.URL.RawQuery == "caps=&format=json&uid=my-user&user-caps=users%3D%2A%3B" {
					return &http.Response{
						StatusCode: 200,
						Body:       io.NopCloser(bytes.NewReader([]byte(`[]`))),
					}, nil
				}
			}
			if req.Method == http.MethodPut {
				switch req.URL.RawQuery {
				case "enabled=false&format=json&max-objects=-1&max-size=-1&quota=&quota-type=user&uid=my-user",
					"enabled=true&format=json&max-objects=10000&max-size=-1&quota=&quota-type=user&uid=my-user",
					"enabled=true&format=json&max-objects=-1&max-size=10000000000&quota=&quota-type=user&uid=my-user",
					"enabled=true&format=json&max-objects=10000&max-size=10000000000&quota=&quota-type=user&uid=my-user":
					return &http.Response{
						StatusCode: 200,
						Body:       io.NopCloser(bytes.NewReader([]byte(userCreateJSON))),
					}, nil
				case "caps=&format=json&uid=my-user&user-caps=users%3Dread%3Bbuckets%3Dwrite%3Broles%3D%2A%3Binfo%3Dread%2C%20write%3B":
					return &http.Response{
						StatusCode: 200,
						Body:       io.NopCloser(bytes.NewReader([]byte(userCapsJSON))),
					}, nil
				}
			}

			return nil, fmt.Errorf("unexpected request: %q. method %q. path %q", req.URL.RawQuery, req.Method, req.URL.Path)
		},
	}
	adminClient, err := admin.New("rook-ceph-rgw-my-store.mycluster.svc", "53S6B9S809NUP19IJ2K3", "1bXPegzsGClvoGAiJdHQD1uOW2sQBLAZM9j9VtXR", mockClient)
	assert.NoError(t, err)
	r := &ReconcileObjectStoreUser{
		objContext: &cephobject.AdminOpsContext{
			AdminOpsClient: adminClient,
		},
		clusterInfo:      &cephclient.ClusterInfo{CephVersion: cephver.Minimum},
		opManagerContext: t.Context(),
	}
	maxsize, err := resource.ParseQuantity(maxsizestr)
	assert.NoError(t, err)

	t.Run("user with empty name", func(t *testing.T) {
		userConfig := &admin.User{}
		_, err = r.createOrUpdateCephUser(objectUser, userConfig)
		assert.Error(t, err)
	})

	t.Run("user without any Quotas or Capabilities", func(t *testing.T) {
		objectUser.Name = name
		userConfig, err := generateUserConfig(objectUser, cephver.Minimum)
		require.NoError(t, err)
		_, err = r.createOrUpdateCephUser(objectUser, userConfig)
		assert.NoError(t, err)
	})

	t.Run("setting MaxBuckets for the user", func(t *testing.T) {
		objectUser.Spec.Quotas = &cephv1.ObjectUserQuotaSpec{MaxBuckets: &maxbucket}
		userConfig, err := generateUserConfig(objectUser, cephver.Minimum)
		require.NoError(t, err)
		_, err = r.createOrUpdateCephUser(objectUser, userConfig)
		assert.NoError(t, err)
	})

	t.Run("setting Capabilities for the user", func(t *testing.T) {
		objectUser.Spec.Quotas = nil
		objectUser.Spec.Capabilities = &cephv1.ObjectUserCapSpec{
			User:   "read",
			Bucket: "write",
			Roles:  "*",
			Info:   "read, write",
		}
		userConfig, err := generateUserConfig(objectUser, cephver.Minimum)
		require.NoError(t, err)
		_, err = r.createOrUpdateCephUser(objectUser, userConfig)
		assert.NoError(t, err)
	})

	// Testing UserQuotaSpec : MaxObjects and MaxSize
	t.Run("setting MaxObjects for the user", func(t *testing.T) {
		objectUser.Spec.Capabilities = nil
		objectUser.Spec.Quotas = &cephv1.ObjectUserQuotaSpec{MaxObjects: &maxobject}
		userConfig, err := generateUserConfig(objectUser, cephver.Minimum)
		require.NoError(t, err)
		_, err = r.createOrUpdateCephUser(objectUser, userConfig)
		assert.NoError(t, err)
	})
	t.Run("setting MaxSize for the user", func(t *testing.T) {
		objectUser.Spec.Quotas = &cephv1.ObjectUserQuotaSpec{MaxSize: &maxsize}
		userConfig, err := generateUserConfig(objectUser, cephver.Minimum)
		require.NoError(t, err)
		_, err = r.createOrUpdateCephUser(objectUser, userConfig)
		assert.NoError(t, err)
	})
	t.Run("resetting MaxSize and MaxObjects for the user", func(t *testing.T) {
		objectUser.Spec.Quotas = nil
		userConfig, err := generateUserConfig(objectUser, cephver.Minimum)
		require.NoError(t, err)
		_, err = r.createOrUpdateCephUser(objectUser, userConfig)
		assert.NoError(t, err)
	})
	t.Run("setting both MaxSize and MaxObjects for the user", func(t *testing.T) {
		objectUser.Spec.Quotas = &cephv1.ObjectUserQuotaSpec{MaxObjects: &maxobject, MaxSize: &maxsize}
		userConfig, err := generateUserConfig(objectUser, cephver.Minimum)
		require.NoError(t, err)
		_, err = r.createOrUpdateCephUser(objectUser, userConfig)
		assert.NoError(t, err)
	})
	t.Run("resetting MaxSize and MaxObjects again for the user", func(t *testing.T) {
		objectUser.Spec.Quotas = nil
		userConfig, err := generateUserConfig(objectUser, cephver.Minimum)
		require.NoError(t, err)
		_, err = r.createOrUpdateCephUser(objectUser, userConfig)
		assert.NoError(t, err)
	})

	t.Run("setting both Quotas and Capabilities for the user", func(t *testing.T) {
		objectUser.Spec.Capabilities = &cephv1.ObjectUserCapSpec{
			User:   "read",
			Bucket: "write",
			Roles:  "*",
			Info:   "read, write",
		}
		objectUser.Spec.Quotas = &cephv1.ObjectUserQuotaSpec{MaxBuckets: &maxbucket, MaxObjects: &maxobject, MaxSize: &maxsize}
		userConfig, err := generateUserConfig(objectUser, cephver.Minimum)
		require.NoError(t, err)
		_, err = r.createOrUpdateCephUser(objectUser, userConfig)
		assert.NoError(t, err)
	})
}

func TestGenerateUserConfigCephVersionChecks(t *testing.T) {
	objectUser := &cephv1.CephObjectStoreUser{
		ObjectMeta: metav1.ObjectMeta{Name: "my-user", Namespace: namespace},
		Spec: cephv1.ObjectStoreUserSpec{
			Store: store,
		},
	}

	t.Run("user-info-without-keys skipped on Ceph older than v19.2.0", func(t *testing.T) {
		objectUser.Spec.Capabilities = &cephv1.ObjectUserCapSpec{
			UserInfoWithoutKeys: "read",
		}
		userConfig, err := generateUserConfig(objectUser, cephver.CephVersion{Major: 19, Minor: 1, Extra: 0})
		assert.NoError(t, err)
		assert.NotContains(t, userConfig.UserCaps, "user-info-without-keys=read;")
	})

	t.Run("user-info-without-keys allowed on Ceph v19.2.0", func(t *testing.T) {
		objectUser.Spec.Capabilities = &cephv1.ObjectUserCapSpec{
			UserInfoWithoutKeys: "write",
		}
		userConfig, err := generateUserConfig(objectUser, cephver.Minimum)
		assert.NoError(t, err)
		assert.Contains(t, userConfig.UserCaps, "user-info-without-keys=write;")
	})

	t.Run("accounts skipped on Ceph older than v19.2.3", func(t *testing.T) {
		objectUser.Spec.Capabilities = &cephv1.ObjectUserCapSpec{
			Accounts: "*",
		}
		userConfig, err := generateUserConfig(objectUser, cephver.CephVersion{Major: 19, Minor: 2, Extra: 2})
		assert.NoError(t, err)
		assert.NotContains(t, userConfig.UserCaps, "accounts=*;")
	})

	t.Run("accounts allowed on Ceph v19.2.3", func(t *testing.T) {
		objectUser.Spec.Capabilities = &cephv1.ObjectUserCapSpec{
			Accounts: "*",
		}
		userConfig, err := generateUserConfig(objectUser, accountsMinCephVersion)
		assert.NoError(t, err)
		assert.Contains(t, userConfig.UserCaps, "accounts=*;")
	})
}

func TestGenerateUserConfigDefaultPlacement(t *testing.T) {
	var (
		squid    = cephver.CephVersion{Major: 19, Minor: 2, Extra: 3}
		tentacle = cephver.CephVersion{Major: 20, Minor: 2, Extra: 0}
		umbrella = cephver.CephVersion{Major: 21, Minor: 0, Extra: 0}
	)

	tests := []struct {
		name             string
		cephVersion      cephver.CephVersion
		placement        string
		storageClass     string
		wantPlacement    string
		wantStorageClass string
	}{
		{"squid, unset", squid, "", "", "", ""},
		{"squid, placement only", squid, "hot-tier", "", "hot-tier", ""},
		{"squid, placement and storage class", squid, "hot-tier", "STANDARD_IA", "hot-tier/STANDARD_IA", ""},
		{"tentacle, unset", tentacle, "", "", "", ""},
		{"tentacle, placement only", tentacle, "hot-tier", "", "hot-tier", ""},
		{"tentacle, placement and storage class", tentacle, "hot-tier", "STANDARD_IA", "hot-tier", "STANDARD_IA"},
		{"tentacle boundary, placement and storage class", cephver.Tentacle, "hot-tier", "STANDARD_IA", "hot-tier", "STANDARD_IA"},
		{"umbrella, placement and storage class", umbrella, "hot-tier", "STANDARD_IA", "hot-tier", "STANDARD_IA"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objectUser := &cephv1.CephObjectStoreUser{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
				Spec: cephv1.ObjectStoreUserSpec{
					Store:               store,
					DefaultPlacement:    tt.placement,
					DefaultStorageClass: tt.storageClass,
				},
			}

			userConfig, err := generateUserConfig(objectUser, tt.cephVersion)
			require.NoError(t, err)
			assert.Equal(t, tt.wantPlacement, userConfig.DefaultPlacement)
			assert.Equal(t, tt.wantStorageClass, userConfig.DefaultStorageClass)
		})
	}
}

func TestPreserveLiveStorageClass(t *testing.T) {
	var (
		squid    = cephver.CephVersion{Major: 19, Minor: 2, Extra: 3}
		tentacle = cephver.CephVersion{Major: 20, Minor: 2, Extra: 0}
	)

	tests := []struct {
		name             string
		cephVersion      cephver.CephVersion
		target           admin.User
		live             admin.User
		wantPlacement    string
		wantStorageClass string
	}{
		{
			name:        "squid, unmanaged storage class is carried into an unrelated modify",
			cephVersion: squid,
			target: admin.User{
				DisplayName:      "new name",
				DefaultPlacement: "hot-tier",
			},
			live: admin.User{
				DisplayName:         "old name",
				DefaultPlacement:    "hot-tier",
				DefaultStorageClass: "STANDARD_IA",
			},
			wantPlacement:    "hot-tier/STANDARD_IA",
			wantStorageClass: "",
		},
		{
			name:        "tentacle, unmanaged storage class is carried into an unrelated modify",
			cephVersion: tentacle,
			target: admin.User{
				DisplayName:      "new name",
				DefaultPlacement: "hot-tier",
			},
			live: admin.User{
				DisplayName:         "old name",
				DefaultPlacement:    "hot-tier",
				DefaultStorageClass: "STANDARD_IA",
			},
			wantPlacement:    "hot-tier",
			wantStorageClass: "STANDARD_IA",
		},
		{
			name:        "squid, live storage class embedded in the placement is carried",
			cephVersion: squid,
			target: admin.User{
				DefaultPlacement: "hot-tier",
			},
			live: admin.User{
				DefaultPlacement: "hot-tier/STANDARD_IA",
			},
			wantPlacement:    "hot-tier/STANDARD_IA",
			wantStorageClass: "",
		},
		{
			name:        "a changed placement does not carry the storage class",
			cephVersion: tentacle,
			target: admin.User{
				DefaultPlacement: "cold-tier",
			},
			live: admin.User{
				DefaultPlacement:    "hot-tier",
				DefaultStorageClass: "STANDARD_IA",
			},
			wantPlacement:    "cold-tier",
			wantStorageClass: "",
		},
		{
			name:        "a managed storage class is left alone",
			cephVersion: tentacle,
			target: admin.User{
				DefaultPlacement:    "hot-tier",
				DefaultStorageClass: "GLACIER",
			},
			live: admin.User{
				DefaultPlacement:    "hot-tier",
				DefaultStorageClass: "STANDARD_IA",
			},
			wantPlacement:    "hot-tier",
			wantStorageClass: "GLACIER",
		},
		{
			name:        "an unmanaged placement is left alone",
			cephVersion: tentacle,
			target:      admin.User{},
			live: admin.User{
				DefaultPlacement:    "hot-tier",
				DefaultStorageClass: "STANDARD_IA",
			},
			wantPlacement:    "",
			wantStorageClass: "",
		},
		{
			name:        "an unset live storage class leaves the target unchanged",
			cephVersion: squid,
			target: admin.User{
				DefaultPlacement: "hot-tier",
			},
			live: admin.User{
				DefaultPlacement: "hot-tier",
			},
			wantPlacement:    "hot-tier",
			wantStorageClass: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			preserveLiveStorageClass(&tt.target, &tt.live, tt.cephVersion)

			assert.Equal(t, tt.wantPlacement, tt.target.DefaultPlacement)
			assert.Equal(t, tt.wantStorageClass, tt.target.DefaultStorageClass)
		})
	}
}

func TestCreateOrUpdateCephUserNoKeys(t *testing.T) {
	// Set DEBUG logging
	capnslog.SetGlobalLogLevel(capnslog.DEBUG)

	objectUser := &cephv1.CephObjectStoreUser{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: cephv1.ObjectStoreUserSpec{
			Store: store,
		},
		TypeMeta: metav1.TypeMeta{
			Kind: "CephObjectStoreUser",
		},
	}

	// A live RGW user the API returned with no access keys. The user spec also
	// carries no explicit keys, so createOrUpdateCephUser falls back to the live
	// user's keys and must surface an error since there are none.
	//nolint:gosec // only test values, not a real secret
	userNoKeysJSON := `{
	"user_id": "my-user",
	"display_name": "my-user",
	"max_buckets": 1000,
	"keys": [],
	"swift_keys": [],
	"caps": [],
	"op_mask": "read, write, delete",
	"bucket_quota": {"enabled": false, "max_size": -1, "max_objects": -1},
	"user_quota": {"enabled": false, "max_size": -1, "max_objects": -1},
	"type": "rgw"
}`

	mockClient := &cephobject.MockClient{
		MockDo: func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "rook-ceph-rgw-my-store.mycluster.svc/admin/user" {
				return nil, fmt.Errorf("unexpected url path %q", req.URL.Path)
			}

			if req.Method == http.MethodGet && req.URL.RawQuery == "format=json&uid=my-user" {
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewReader([]byte(userNoKeysJSON))),
				}, nil
			}

			if req.Method == http.MethodPut && req.URL.RawQuery == "enabled=false&format=json&max-objects=-1&max-size=-1&quota=&quota-type=user&uid=my-user" {
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewReader([]byte(userNoKeysJSON))),
				}, nil
			}

			return nil, fmt.Errorf("unexpected request: %q. method %q. path %q", req.URL.RawQuery, req.Method, req.URL.Path)
		},
	}
	adminClient, err := admin.New("rook-ceph-rgw-my-store.mycluster.svc", "53S6B9S809NUP19IJ2K3", "1bXPegzsGClvoGAiJdHQD1uOW2sQBLAZM9j9VtXR", mockClient)
	assert.NoError(t, err)
	r := &ReconcileObjectStoreUser{
		objContext: &cephobject.AdminOpsContext{
			AdminOpsClient: adminClient,
		},
		clusterInfo:      &cephclient.ClusterInfo{CephVersion: cephver.Minimum},
		opManagerContext: t.Context(),
	}

	userConfig, err := generateUserConfig(objectUser, cephver.Minimum)
	require.NoError(t, err)
	_, err = r.createOrUpdateCephUser(objectUser, userConfig)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no keys set for user")
}

func TestValidateUser(t *testing.T) {
	r := &ReconcileObjectStoreUser{}

	t.Run("standalone user with spaces in displayName is valid", func(t *testing.T) {
		u := &cephv1.CephObjectStoreUser{
			ObjectMeta: metav1.ObjectMeta{Name: "user1", Namespace: namespace},
			Spec: cephv1.ObjectStoreUserSpec{
				Store:       store,
				DisplayName: "My User With Spaces",
			},
		}
		assert.NoError(t, r.validateUser(u))
	})

	t.Run("account user with IAM-compatible displayName is valid", func(t *testing.T) {
		u := &cephv1.CephObjectStoreUser{
			ObjectMeta: metav1.ObjectMeta{Name: "user1", Namespace: namespace},
			Spec: cephv1.ObjectStoreUserSpec{
				Store:       store,
				DisplayName: "my-user_01",
				AccountRef:  cephv1.ObjectStoreUserAccountRef{Name: "my-account"},
			},
		}
		assert.NoError(t, r.validateUser(u))
	})

	t.Run("account user with spaces in displayName is invalid", func(t *testing.T) {
		u := &cephv1.CephObjectStoreUser{
			ObjectMeta: metav1.ObjectMeta{Name: "user1", Namespace: namespace},
			Spec: cephv1.ObjectStoreUserSpec{
				Store:       store,
				DisplayName: "My User",
				AccountRef:  cephv1.ObjectStoreUserAccountRef{Name: "my-account"},
			},
		}
		err := r.validateUser(u)
		assert.Error(t, err)
	})

	t.Run("account user with empty displayName falls back to Name", func(t *testing.T) {
		u := &cephv1.CephObjectStoreUser{
			ObjectMeta: metav1.ObjectMeta{Name: "valid-name", Namespace: namespace},
			Spec: cephv1.ObjectStoreUserSpec{
				Store:      store,
				AccountRef: cephv1.ObjectStoreUserAccountRef{Name: "my-account"},
			},
		}
		assert.NoError(t, r.validateUser(u))
	})

	t.Run("account user with IAM special chars in displayName is valid", func(t *testing.T) {
		u := &cephv1.CephObjectStoreUser{
			ObjectMeta: metav1.ObjectMeta{Name: "user1", Namespace: namespace},
			Spec: cephv1.ObjectStoreUserSpec{
				Store:       store,
				DisplayName: "user+=,.@-test",
				AccountRef:  cephv1.ObjectStoreUserAccountRef{Name: "my-account"},
			},
		}
		assert.NoError(t, r.validateUser(u))
	})
}

func TestValidateSecretTemplate(t *testing.T) {
	userWith := func(tmpl cephv1.SecretTemplate) *cephv1.CephObjectStoreUser {
		return &cephv1.CephObjectStoreUser{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec:       cephv1.ObjectStoreUserSpec{Store: store, SecretTemplate: tmpl},
		}
	}

	valid := []struct {
		name string
		tmpl cephv1.SecretTemplate
	}{
		{"empty", cephv1.SecretTemplate{}},
		{"labels and annotations", cephv1.SecretTemplate{
			Labels: map[string]cephv1.LabelValue{"team": "payments", "example.com/tier": "gold", "empty": ""},
			Annotations: map[string]cephv1.AnnotationValue{
				"reflector.v1.k8s.emberstack.com/reflection-allowed": "true",
				"free-form": "any value / with spaces",
			},
		}},
		{"annotation key with an uppercase prefix", cephv1.SecretTemplate{
			Annotations: map[string]cephv1.AnnotationValue{"Example.COM/Replicate": "true"},
		}},
		{"keys that only look like rook.io", cephv1.SecretTemplate{
			Labels:      map[string]cephv1.LabelValue{"notrook.io/x": "y", "rook.io.example.com/x": "y"},
			Annotations: map[string]cephv1.AnnotationValue{"notrook.io/x": "y"},
		}},
	}
	for _, tt := range valid {
		t.Run("accepts "+tt.name, func(t *testing.T) {
			assert.NoError(t, validateSecretTemplate(userWith(tt.tmpl)))
		})
	}

	invalid := []struct {
		name    string
		tmpl    cephv1.SecretTemplate
		wantErr string
	}{
		{"invalid label key", cephv1.SecretTemplate{Labels: map[string]cephv1.LabelValue{"bad key": "v"}}, "spec.secretTemplate.labels"},
		{"invalid label value", cephv1.SecretTemplate{Labels: map[string]cephv1.LabelValue{"team": "payments team"}}, "spec.secretTemplate.labels"},
		{"label value too long", cephv1.SecretTemplate{Labels: map[string]cephv1.LabelValue{"team": cephv1.LabelValue(strings.Repeat("a", 64))}}, "spec.secretTemplate.labels"},
		{"reserved label app", cephv1.SecretTemplate{Labels: map[string]cephv1.LabelValue{"app": "x"}}, "spec.secretTemplate.labels[app]"},
		{"reserved label user", cephv1.SecretTemplate{Labels: map[string]cephv1.LabelValue{"user": "x"}}, "spec.secretTemplate.labels[user]"},
		{"reserved label rook_cluster", cephv1.SecretTemplate{Labels: map[string]cephv1.LabelValue{"rook_cluster": "x"}}, "spec.secretTemplate.labels[rook_cluster]"},
		{"reserved label rook_object_store", cephv1.SecretTemplate{Labels: map[string]cephv1.LabelValue{"rook_object_store": "x"}}, "spec.secretTemplate.labels[rook_object_store]"},
		{"reserved label do_not_reconcile", cephv1.SecretTemplate{Labels: map[string]cephv1.LabelValue{"do_not_reconcile": "true"}}, "spec.secretTemplate.labels[do_not_reconcile]"},
		{"reserved label rook.io prefix", cephv1.SecretTemplate{Labels: map[string]cephv1.LabelValue{"rook.io/x": "y"}}, "spec.secretTemplate.labels[rook.io/x]"},
		{"reserved label *.rook.io prefix", cephv1.SecretTemplate{Labels: map[string]cephv1.LabelValue{"ceph.rook.io/x": "y"}}, "spec.secretTemplate.labels[ceph.rook.io/x]"},
		{"invalid annotation key", cephv1.SecretTemplate{Annotations: map[string]cephv1.AnnotationValue{"bad key": "v"}}, "spec.secretTemplate.annotations"},
		{"annotations too large", cephv1.SecretTemplate{Annotations: map[string]cephv1.AnnotationValue{"big": cephv1.AnnotationValue(strings.Repeat("a", 256*1024))}}, "spec.secretTemplate.annotations"},
		{"reserved annotation cephx-keyring", cephv1.SecretTemplate{Annotations: map[string]cephv1.AnnotationValue{"cephx-keyring": "x"}}, "spec.secretTemplate.annotations[cephx-keyring]"},
		{"reserved annotation csi.rook.io", cephv1.SecretTemplate{Annotations: map[string]cephv1.AnnotationValue{"csi.rook.io/RBDProvisionerSecret": "true"}}, "spec.secretTemplate.annotations[csi.rook.io/RBDProvisionerSecret]"},
	}
	for _, tt := range invalid {
		t.Run("rejects "+tt.name, func(t *testing.T) {
			err := validateSecretTemplate(userWith(tt.tmpl))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestCephUserSecretTemplate(t *testing.T) {
	ctx := t.Context()
	s := runtime.NewScheme()
	require.NoError(t, cephv1.AddToScheme(s))
	require.NoError(t, corev1.AddToScheme(s))

	user := &cephv1.CephObjectStoreUser{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: "user-uid"},
		Spec:       cephv1.ObjectStoreUserSpec{Store: store},
	}
	userConfig := &admin.User{Keys: []admin.UserKeySpec{{AccessKey: "access", SecretKey: "secret"}}}
	r := &ReconcileObjectStoreUser{
		client:           fake.NewClientBuilder().WithScheme(s).Build(),
		scheme:           s,
		objContext:       &cephobject.AdminOpsContext{Context: cephobject.Context{Endpoint: "http://rook-ceph-rgw-my-store:80"}},
		opManagerContext: ctx,
	}
	rookLabels := map[string]string{
		"app":               appName,
		"user":              name,
		"rook_cluster":      namespace,
		"rook_object_store": store,
	}
	getSecret := func(t *testing.T) *corev1.Secret {
		secret := &corev1.Secret{}
		require.NoError(t, r.client.Get(ctx, types.NamespacedName{Name: generateCephUserSecretName(user), Namespace: namespace}, secret))
		return secret
	}

	t.Run("no template keeps only Rook's labels", func(t *testing.T) {
		_, err := r.reconcileCephUserSecret(user, userConfig, "")
		require.NoError(t, err)
		secret := getSecret(t)
		assert.Equal(t, rookLabels, secret.Labels)
		assert.Empty(t, secret.Annotations)
	})

	t.Run("template labels and annotations are added", func(t *testing.T) {
		user.Spec.SecretTemplate = cephv1.SecretTemplate{
			Labels:      map[string]cephv1.LabelValue{"team": "payments", "tier": "gold"},
			Annotations: map[string]cephv1.AnnotationValue{"reflector.v1.k8s.emberstack.com/reflection-allowed": "true"},
		}
		_, err := r.reconcileCephUserSecret(user, userConfig, "")
		require.NoError(t, err)
		secret := getSecret(t)
		for k, v := range rookLabels {
			assert.Equal(t, v, secret.Labels[k], k)
		}
		assert.Equal(t, "payments", secret.Labels["team"])
		assert.Equal(t, "gold", secret.Labels["tier"])
		assert.Equal(t, map[string]string{"reflector.v1.k8s.emberstack.com/reflection-allowed": "true"}, secret.Annotations)
	})

	t.Run("entries removed from the template are removed from the Secret", func(t *testing.T) {
		user.Spec.SecretTemplate = cephv1.SecretTemplate{
			Labels: map[string]cephv1.LabelValue{"team": "payments"},
		}
		_, err := r.reconcileCephUserSecret(user, userConfig, "")
		require.NoError(t, err)
		secret := getSecret(t)
		assert.NotContains(t, secret.Labels, "tier")
		assert.Equal(t, "payments", secret.Labels["team"])
		assert.Empty(t, secret.Annotations)
	})

	t.Run("a reserved key in the template never overrides Rook's label", func(t *testing.T) {
		user.Spec.SecretTemplate = cephv1.SecretTemplate{
			Labels: map[string]cephv1.LabelValue{"app": "other", "rook_object_store": "other"},
		}
		secret := r.generateCephUserSecret(user, userConfig, "")
		assert.Equal(t, rookLabels, secret.Labels)
	})
}

func TestResolveAccountRef(t *testing.T) {
	ctx := t.Context()
	s := scheme.Scheme
	s.AddKnownTypes(cephv1.SchemeGroupVersion,
		&cephv1.CephObjectStoreUser{},
		&cephv1.CephObjectStoreAccount{},
		&cephv1.CephObjectStoreAccountList{},
	)

	t.Run("account not found returns error", func(t *testing.T) {
		u := &cephv1.CephObjectStoreUser{
			ObjectMeta: metav1.ObjectMeta{Name: "user1", Namespace: namespace},
			Spec: cephv1.ObjectStoreUserSpec{
				Store:      store,
				AccountRef: cephv1.ObjectStoreUserAccountRef{Name: "missing-account"},
			},
		}
		cl := fake.NewClientBuilder().WithScheme(s).Build()
		r := &ReconcileObjectStoreUser{client: cl, opManagerContext: ctx}

		accountID, result, err := r.resolveAccountRef(u)
		assert.Error(t, err)
		assert.Empty(t, accountID)
		assert.True(t, result.Requeue)
	})

	t.Run("store mismatch returns error", func(t *testing.T) {
		account := &cephv1.CephObjectStoreAccount{
			ObjectMeta: metav1.ObjectMeta{Name: "my-account", Namespace: namespace},
			Spec: cephv1.ObjectStoreAccountSpec{
				Store: "different-store",
			},
			Status: &cephv1.ObjectStoreAccountStatus{
				Phase:     k8sutil.ReadyStatus,
				AccountID: "RGW12345678901234567",
			},
		}
		u := &cephv1.CephObjectStoreUser{
			ObjectMeta: metav1.ObjectMeta{Name: "user1", Namespace: namespace},
			Spec: cephv1.ObjectStoreUserSpec{
				Store:      store,
				AccountRef: cephv1.ObjectStoreUserAccountRef{Name: "my-account"},
			},
		}
		cl := fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(account).Build()
		r := &ReconcileObjectStoreUser{client: cl, opManagerContext: ctx}

		_, _, err := r.resolveAccountRef(u)
		assert.Error(t, err)
	})

	t.Run("account not ready returns error", func(t *testing.T) {
		account := &cephv1.CephObjectStoreAccount{
			ObjectMeta: metav1.ObjectMeta{Name: "my-account", Namespace: namespace},
			Spec: cephv1.ObjectStoreAccountSpec{
				Store: store,
			},
			Status: &cephv1.ObjectStoreAccountStatus{
				Phase: "",
			},
		}
		u := &cephv1.CephObjectStoreUser{
			ObjectMeta: metav1.ObjectMeta{Name: "user1", Namespace: namespace},
			Spec: cephv1.ObjectStoreUserSpec{
				Store:      store,
				AccountRef: cephv1.ObjectStoreUserAccountRef{Name: "my-account"},
			},
		}
		cl := fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(account).Build()
		r := &ReconcileObjectStoreUser{client: cl, opManagerContext: ctx}

		accountID, result, err := r.resolveAccountRef(u)
		assert.Error(t, err)
		assert.Empty(t, accountID)
		assert.True(t, result.Requeue)
	})

	t.Run("account ready returns account ID", func(t *testing.T) {
		expectedID := "RGW12345678901234567"
		account := &cephv1.CephObjectStoreAccount{
			ObjectMeta: metav1.ObjectMeta{Name: "my-account", Namespace: namespace},
			Spec: cephv1.ObjectStoreAccountSpec{
				Store: store,
			},
			Status: &cephv1.ObjectStoreAccountStatus{
				Phase:     k8sutil.ReadyStatus,
				AccountID: expectedID,
			},
		}
		u := &cephv1.CephObjectStoreUser{
			ObjectMeta: metav1.ObjectMeta{Name: "user1", Namespace: namespace},
			Spec: cephv1.ObjectStoreUserSpec{
				Store:      store,
				AccountRef: cephv1.ObjectStoreUserAccountRef{Name: "my-account"},
			},
		}
		cl := fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(account).Build()
		r := &ReconcileObjectStoreUser{client: cl, opManagerContext: ctx}

		accountID, result, err := r.resolveAccountRef(u)
		assert.NoError(t, err)
		assert.Equal(t, expectedID, accountID)
		assert.False(t, result.Requeue)
	})

	t.Run("account ready but no account ID returns error", func(t *testing.T) {
		account := &cephv1.CephObjectStoreAccount{
			ObjectMeta: metav1.ObjectMeta{Name: "my-account", Namespace: namespace},
			Spec: cephv1.ObjectStoreAccountSpec{
				Store: store,
			},
			Status: &cephv1.ObjectStoreAccountStatus{
				Phase:     k8sutil.ReadyStatus,
				AccountID: "",
			},
		}
		u := &cephv1.CephObjectStoreUser{
			ObjectMeta: metav1.ObjectMeta{Name: "user1", Namespace: namespace},
			Spec: cephv1.ObjectStoreUserSpec{
				Store:      store,
				AccountRef: cephv1.ObjectStoreUserAccountRef{Name: "my-account"},
			},
		}
		cl := fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(account).Build()
		r := &ReconcileObjectStoreUser{client: cl, opManagerContext: ctx}

		accountID, result, err := r.resolveAccountRef(u)
		assert.Error(t, err)
		assert.Empty(t, accountID)
		assert.True(t, result.Requeue)
	})
}

func TestIsUserSync(t *testing.T) {
	t.Run("DisplayName same", func(t *testing.T) {
		a := admin.User{
			DisplayName: "Alice",
		}
		b := admin.User{
			DisplayName: "Alice",
		}

		assert.True(t, isUserSync(&a, &b))
	})

	t.Run("DisplayName different", func(t *testing.T) {
		a := admin.User{
			DisplayName: "Apollo",
		}
		b := admin.User{
			DisplayName: "Zeus",
		}

		assert.False(t, isUserSync(&a, &b))
	})

	t.Run("MaxBuckets same", func(t *testing.T) {
		a := admin.User{
			MaxBuckets: &[]int{500}[0],
		}
		b := admin.User{
			MaxBuckets: &[]int{500}[0],
		}

		assert.True(t, isUserSync(&a, &b))
	})

	t.Run("MaxBuckets different", func(t *testing.T) {
		a := admin.User{
			MaxBuckets: &[]int{400}[0],
		}
		b := admin.User{
			MaxBuckets: &[]int{600}[0],
		}

		assert.False(t, isUserSync(&a, &b))
	})

	t.Run("OpMask same", func(t *testing.T) {
		a := admin.User{
			OpMask: "read, write, delete",
		}
		b := admin.User{
			OpMask: "read, write, delete",
		}

		assert.True(t, isUserSync(&a, &b))
	})

	t.Run("OpMask different", func(t *testing.T) {
		a := admin.User{
			OpMask: "read, write, delete",
		}
		b := admin.User{
			OpMask: "read",
		}

		assert.False(t, isUserSync(&a, &b))
	})

	t.Run("DefaultPlacement unmanaged by the target", func(t *testing.T) {
		a := admin.User{}
		b := admin.User{
			DefaultPlacement:    "hot-tier",
			DefaultStorageClass: "STANDARD_IA",
		}

		assert.True(t, isUserSync(&a, &b))
	})

	t.Run("DefaultPlacement same", func(t *testing.T) {
		a := admin.User{
			DefaultPlacement: "hot-tier",
		}
		b := admin.User{
			DefaultPlacement: "hot-tier",
		}

		assert.True(t, isUserSync(&a, &b))
	})

	t.Run("DefaultPlacement different", func(t *testing.T) {
		a := admin.User{
			DefaultPlacement: "hot-tier",
		}
		b := admin.User{
			DefaultPlacement: "cold-tier",
		}

		assert.False(t, isUserSync(&a, &b))
	})

	t.Run("DefaultStorageClass unmanaged by the target", func(t *testing.T) {
		a := admin.User{
			DefaultPlacement: "hot-tier",
		}
		b := admin.User{
			DefaultPlacement:    "hot-tier",
			DefaultStorageClass: "STANDARD_IA",
		}

		assert.True(t, isUserSync(&a, &b))
	})

	t.Run("DefaultStorageClass STANDARD matches an unset live storage class", func(t *testing.T) {
		a := admin.User{
			DefaultPlacement:    "hot-tier",
			DefaultStorageClass: "STANDARD",
		}
		b := admin.User{
			DefaultPlacement: "hot-tier",
		}

		assert.True(t, isUserSync(&a, &b))
	})

	t.Run("DefaultStorageClass embedded in the target matches the split live form", func(t *testing.T) {
		a := admin.User{
			DefaultPlacement: "hot-tier/STANDARD_IA",
		}
		b := admin.User{
			DefaultPlacement:    "hot-tier",
			DefaultStorageClass: "STANDARD_IA",
		}

		assert.True(t, isUserSync(&a, &b))
	})

	t.Run("DefaultStorageClass embedded in the target differs from the split live form", func(t *testing.T) {
		a := admin.User{
			DefaultPlacement: "hot-tier/STANDARD_IA",
		}
		b := admin.User{
			DefaultPlacement:    "hot-tier",
			DefaultStorageClass: "GLACIER",
		}

		assert.False(t, isUserSync(&a, &b))
	})
}

func TestUpdateKeyStatusDoesNotLogSecretData(t *testing.T) {
	// corev1.Secret carries a generated String() method that prints its whole Data
	// map, and fmt calls it at any nesting depth, so formatting a collection of
	// Secrets writes every referenced credential to the log.
	logBuf := bytes.NewBuffer([]byte{})
	capnslog.SetFormatter(capnslog.NewLogFormatter(logBuf, "", 0))
	// restore the sink so later tests in this package still log to stderr
	t.Cleanup(func() { capnslog.SetFormatter(capnslog.NewDefaultFormatter(os.Stderr)) })
	capnslog.SetGlobalLogLevel(capnslog.DEBUG)

	objectUser := &cephv1.CephObjectStoreUser{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		TypeMeta:   metav1.TypeMeta{Kind: "CephObjectStoreUser"},
	}

	s := scheme.Scheme
	s.AddKnownTypes(cephv1.SchemeGroupVersion, &cephv1.CephObjectStoreUser{})
	cl := fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(objectUser).Build()
	r := &ReconcileObjectStoreUser{client: cl, scheme: s, opManagerContext: context.TODO()}

	//nolint:gosec // only a test value, not a real secret
	const secretValue = "EXAMPLESECRETKEYVALUE00000000000000000001"
	referencedSecrets := map[types.UID]*corev1.Secret{
		"uid-1": {
			ObjectMeta: metav1.ObjectMeta{
				Name:            "my-user-keys",
				Namespace:       namespace,
				UID:             "uid-1",
				ResourceVersion: "1",
			},
			Data: map[string][]byte{"SecretKey": []byte(secretValue)},
		},
	}

	r.updateKeyStatus(types.NamespacedName{Name: name, Namespace: namespace}, &referencedSecrets)

	logOutput := logBuf.String()
	// Secret.Data is map[string][]byte, which the generated String() renders as
	// decimal byte values rather than text, so check for that form too
	assert.NotContains(t, logOutput, secretValue)
	assert.NotContains(t, logOutput, fmt.Sprintf("%v", []byte(secretValue)))
	// the secret reference is what the line exists to report, and is still logged
	assert.Contains(t, logOutput, "my-user-keys")
}

func TestCreateOrUpdateCephUserDoesNotLogKeySecret(t *testing.T) {
	// admin.UserKeySpec has plain exported AccessKey and SecretKey fields and no
	// String() method, so formatting a slice of them prints both halves.
	logBuf := bytes.NewBuffer([]byte{})
	capnslog.SetFormatter(capnslog.NewLogFormatter(logBuf, "", 0))
	// restore the sink so later tests in this package still log to stderr
	t.Cleanup(func() { capnslog.SetFormatter(capnslog.NewDefaultFormatter(os.Stderr)) })
	capnslog.SetGlobalLogLevel(capnslog.DEBUG)

	objectUser := &cephv1.CephObjectStoreUser{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       cephv1.ObjectStoreUserSpec{Store: store},
		TypeMeta:   metav1.TypeMeta{Kind: "CephObjectStoreUser"},
	}

	// A live RGW user the API returned with one key, so createOrUpdateCephUser
	// falls back to the live user's keys and formats them.
	//nolint:gosec // only test values, not a real secret
	const liveSecretKey = "EXAMPLELIVESECRETKEY0000000000000000000001"
	userWithKeysJSON := `{
	"user_id": "my-user",
	"display_name": "my-user",
	"max_buckets": 1000,
	"keys": [{"user": "my-user", "access_key": "EXAMPLELIVEACCESSKEY01", "secret_key": "` + liveSecretKey + `"}],
	"swift_keys": [],
	"caps": [],
	"op_mask": "read, write, delete",
	"bucket_quota": {"enabled": false, "max_size": -1, "max_objects": -1},
	"user_quota": {"enabled": false, "max_size": -1, "max_objects": -1},
	"type": "rgw"
}`

	mockClient := &cephobject.MockClient{
		MockDo: func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(bytes.NewReader([]byte(userWithKeysJSON))),
			}, nil
		},
	}
	adminClient, err := admin.New("rook-ceph-rgw-my-store.mycluster.svc", "53S6B9S809NUP19IJ2K3", "1bXPegzsGClvoGAiJdHQD1uOW2sQBLAZM9j9VtXR", mockClient)
	assert.NoError(t, err)
	r := &ReconcileObjectStoreUser{
		objContext:       &cephobject.AdminOpsContext{AdminOpsClient: adminClient},
		opManagerContext: context.TODO(),
		clusterInfo:      &cephclient.ClusterInfo{CephVersion: cephver.Minimum},
	}

	userConfig, err := generateUserConfig(objectUser, cephver.Minimum)
	require.NoError(t, err)
	_, err = r.createOrUpdateCephUser(objectUser, userConfig)
	require.NoError(t, err)

	logOutput := logBuf.String()
	assert.NotContains(t, logOutput, liveSecretKey)
	// the reconcile is still traceable by user name
	assert.Contains(t, logOutput, "my-user")
}

// newFakeClientBuilder returns a fake client builder carrying the indexes that
// the reconciler lists CephObjectStoreUsers by.
func newFakeClientBuilder(s *runtime.Scheme) *fake.ClientBuilder {
	return fake.NewClientBuilder().WithScheme(s).
		WithIndex(&cephv1.CephObjectStoreUser{}, rgwUserField, indexRGWUser).
		WithIndex(&cephv1.CephObjectStoreUser{}, objectStoreField, indexObjectStore)
}

// fakeRGW serves the admin ops API of every object store from one set of RGW
// users, keyed "<store>/<uid>", and records each request it receives.
type fakeRGW struct {
	users    map[string]bool
	requests []string
	creates  []string
}

// take returns the requests received since it was last called.
func (f *fakeRGW) take() []string {
	requests := f.requests
	f.requests = nil
	return requests
}

func (f *fakeRGW) serve(store string, req *http.Request) *http.Response {
	f.requests = append(f.requests, store+" "+req.Method+" "+req.URL.RawQuery)
	query := req.URL.Query()
	user := store + "/" + query.Get("uid")
	status, body := http.StatusOK, userCreateJSON
	switch {
	case query.Has("quota"), query.Has("caps"), query.Has("key"):
		body = `[]`
	case req.Method == http.MethodPut:
		f.users[user] = true
		f.creates = append(f.creates, user)
	case !f.users[user]:
		status, body = http.StatusNotFound, `{"Code":"NoSuchUser"}`
	case req.Method == http.MethodDelete:
		delete(f.users, user)
		body = ``
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

// rivalsEnv is a cluster namespace with a ready CephCluster and the object
// stores store-a and store-b, both running and both accepting users from the
// team-a and team-b namespaces, with their admin ops API served by rgw.
type rivalsEnv struct {
	r        *ReconcileObjectStoreUser
	rgw      *fakeRGW
	recorder *events.FakeRecorder
}

func newRivalsEnv(t *testing.T, users ...*cephv1.CephObjectStoreUser) *rivalsEnv {
	t.Helper()
	ctx := t.Context()
	s := runtime.NewScheme()
	require.NoError(t, cephv1.AddToScheme(s))
	require.NoError(t, corev1.AddToScheme(s))

	objects := []client.Object{&cephv1.CephCluster{
		ObjectMeta: metav1.ObjectMeta{Name: namespace, Namespace: namespace},
		Status: cephv1.ClusterStatus{
			Phase:      k8sutil.ReadyStatus,
			CephStatus: &cephv1.CephStatus{Health: "HEALTH_OK"},
		},
	}}
	for _, storeName := range []string{"store-a", "store-b"} {
		objects = append(objects,
			&cephv1.CephObjectStore{
				ObjectMeta: metav1.ObjectMeta{Name: storeName, Namespace: namespace},
				Spec: cephv1.ObjectStoreSpec{
					Gateway:                cephv1.GatewaySpec{Port: 80},
					AllowUsersInNamespaces: []string{"team-a", "team-b"},
				},
			},
			&corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name:      "rook-ceph-rgw-" + storeName,
				Namespace: namespace,
				Labels:    map[string]string{k8sutil.AppAttr: appName, "rgw": storeName},
			}},
		)
	}
	for _, u := range users {
		objects = append(objects, u)
	}

	clientset := test.New(t, 1)
	_, err := clientset.CoreV1().Secrets(namespace).Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph-mon", Namespace: namespace},
		Data: map[string][]byte{
			"fsid":         []byte(name),
			"mon-secret":   []byte("monsecret"),
			"admin-secret": []byte("adminsecret"),
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	executor := &exectest.MockExecutor{
		MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
			if args[0] == "versions" {
				return cephMonVersionsJSON, nil
			}
			return "", nil
		},
	}

	rgw := &fakeRGW{users: map[string]bool{}}
	previous := newMultisiteAdminOpsCtxFunc
	t.Cleanup(func() { newMultisiteAdminOpsCtxFunc = previous })
	newMultisiteAdminOpsCtxFunc = func(objContext *cephobject.Context, _ *cephv1.ObjectStoreSpec) (*cephobject.AdminOpsContext, error) {
		httpClient := &cephobject.MockClient{
			MockDo: func(req *http.Request) (*http.Response, error) {
				return rgw.serve(objContext.Name, req), nil
			},
		}
		adminClient, err := admin.New(objContext.Endpoint, "53S6B9S809NUP19IJ2K3", "1bXPegzsGClvoGAiJdHQD1uOW2sQBLAZM9j9VtXR", httpClient)
		if err != nil {
			return nil, err
		}
		return &cephobject.AdminOpsContext{Context: *objContext, AdminOpsClient: adminClient}, nil
	}

	recorder := events.NewFakeRecorder(100)
	return &rivalsEnv{
		r: &ReconcileObjectStoreUser{
			client:           newFakeClientBuilder(s).WithObjects(objects...).Build(),
			scheme:           s,
			context:          &clusterd.Context{Executor: executor, Clientset: clientset, RookClientset: rookclient.NewSimpleClientset()},
			opManagerContext: ctx,
			recorder:         recorder,
		},
		rgw:      rgw,
		recorder: recorder,
	}
}

func (e *rivalsEnv) reconcile(t *testing.T, u *cephv1.CephObjectStoreUser) (reconcile.Result, error) {
	t.Helper()
	return e.r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(u)})
}

func (e *rivalsEnv) get(t *testing.T, u *cephv1.CephObjectStoreUser) *cephv1.CephObjectStoreUser {
	t.Helper()
	live := &cephv1.CephObjectStoreUser{}
	require.NoError(t, e.r.client.Get(t.Context(), client.ObjectKeyFromObject(u), live))
	return live
}

func (e *rivalsEnv) gone(t *testing.T, u *cephv1.CephObjectStoreUser) bool {
	t.Helper()
	err := e.r.client.Get(t.Context(), client.ObjectKeyFromObject(u), &cephv1.CephObjectStoreUser{})
	if kerrors.IsNotFound(err) {
		return true
	}
	require.NoError(t, err)
	return false
}

// secretVersion returns the resourceVersion of the Secret holding u's keys, or
// "" when there is none.
func (e *rivalsEnv) secretVersion(t *testing.T, u *cephv1.CephObjectStoreUser) string {
	t.Helper()
	secret := &corev1.Secret{}
	err := e.r.client.Get(t.Context(), types.NamespacedName{Namespace: u.Namespace, Name: generateCephUserSecretName(u)}, secret)
	if kerrors.IsNotFound(err) {
		return ""
	}
	require.NoError(t, err)
	return secret.ResourceVersion
}

// setAllowed sets the allowUsersInNamespaces of storeName and returns the store
// as it was before and after.
func (e *rivalsEnv) setAllowed(t *testing.T, storeName string, namespaces ...string) (before, after *cephv1.CephObjectStore) {
	t.Helper()
	before = &cephv1.CephObjectStore{}
	require.NoError(t, e.r.client.Get(t.Context(), types.NamespacedName{Namespace: namespace, Name: storeName}, before))
	after = before.DeepCopy()
	after.Spec.AllowUsersInNamespaces = namespaces
	require.NoError(t, e.r.client.Update(t.Context(), after))
	return before, after
}

// warnings returns the Warning events recorded since it was last called.
func (e *rivalsEnv) warnings() []string {
	var warnings []string
	for len(e.recorder.Events) > 0 {
		if ev := <-e.recorder.Events; strings.HasPrefix(ev, corev1.EventTypeWarning) {
			warnings = append(warnings, ev)
		}
	}
	return warnings
}

// assertOwner reconciles u and asserts that it manages its RGW user.
func (e *rivalsEnv) assertOwner(t *testing.T, u *cephv1.CephObjectStoreUser) {
	t.Helper()
	e.rgw.take()
	_, err := e.reconcile(t, u)
	require.NoError(t, err)
	assert.NotEmpty(t, e.rgw.take(), "the owner calls the admin ops API")
	assert.True(t, e.rgw.users[u.Spec.Store+"/"+name], "the RGW user exists")
	assert.NotEmpty(t, e.secretVersion(t, u), "the owner's Secret is written")
	live := e.get(t, u)
	assert.Equal(t, k8sutil.ReadyStatus, live.Status.Phase)
	assert.NotContains(t, live.Status.Info, nameInUseByInfoKey)
}

// assertNonOwner reconciles u and asserts that it leaves the RGW user and its
// own Secret alone and reports owner, as "<namespace>/<name>", in their place.
func (e *rivalsEnv) assertNonOwner(t *testing.T, u *cephv1.CephObjectStoreUser, owner string) {
	t.Helper()
	e.rgw.take()
	e.warnings()
	secretBefore := e.secretVersion(t, u)

	_, err := e.reconcile(t, u)
	require.Error(t, err)
	assert.ErrorIs(t, err, reconcile.TerminalError(nil), "a non-owner is not retried")

	assert.Empty(t, e.rgw.take(), "a non-owner makes no admin ops request")
	assert.Equal(t, secretBefore, e.secretVersion(t, u), "a non-owner's Secret is neither written nor removed")
	live := e.get(t, u)
	assert.Equal(t, k8sutil.ReconcileFailedStatus, live.Status.Phase)
	assert.Equal(t, owner, live.Status.Info[nameInUseByInfoKey])
	inUse := fmt.Sprintf("name %q is in use by CephObjectStoreUser %q for CephObjectStore %q", name, owner, namespace+"/"+u.Spec.Store)
	warnings := e.warnings()
	if assert.Len(t, warnings, 1) {
		assert.Contains(t, warnings[0], inUse)
	}
}

func TestRGWUserOwnership(t *testing.T) {
	t0 := metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	t1 := metav1.NewTime(t0.Add(time.Hour))
	// rival returns a CephObjectStoreUser named name, in ns, for storeName in
	// the cluster namespace
	rival := func(ns, storeName string, created metav1.Time) *cephv1.CephObjectStoreUser {
		u := &cephv1.CephObjectStoreUser{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, CreationTimestamp: created},
			Spec:       cephv1.ObjectStoreUserSpec{Store: storeName},
		}
		if ns != namespace {
			u.Spec.ClusterNamespace = namespace
		}
		return u
	}

	t.Run("the older of two rivals owns the RGW user", func(t *testing.T) {
		elder, junior := rival("team-a", "store-a", t0), rival("team-b", "store-a", t1)
		env := newRivalsEnv(t, elder, junior)

		env.assertNonOwner(t, junior, "team-a/my-user")
		env.assertOwner(t, elder)
		env.assertNonOwner(t, junior, "team-a/my-user")
		assert.Empty(t, env.secretVersion(t, junior))
	})

	t.Run("a rival in the cluster namespace wins although it is younger", func(t *testing.T) {
		elder, home := rival("team-a", "store-a", t0), rival(namespace, "store-a", t1)
		env := newRivalsEnv(t, elder, home)

		env.assertNonOwner(t, elder, "rook-ceph/my-user")
		env.assertOwner(t, home)
	})

	t.Run("an owner outranked by a new rival keeps its Secret but stops managing the RGW user", func(t *testing.T) {
		elder := rival("team-a", "store-a", t0)
		env := newRivalsEnv(t, elder)
		env.assertOwner(t, elder)

		home := rival(namespace, "store-a", t1)
		require.NoError(t, env.r.client.Create(t.Context(), home))
		assert.True(t, rgwUserChanged.Create(event.TypedCreateEvent[*cephv1.CephObjectStoreUser]{Object: home}))
		assert.Equal(t, []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(elder)}}, env.r.rivalRequests(t.Context(), home))

		env.assertNonOwner(t, elder, "rook-ceph/my-user")
		assert.NotEmpty(t, env.secretVersion(t, elder))
		assert.Equal(t, generateCephUserSecretName(elder), env.get(t, elder).Status.Info["secretName"],
			"the status still names the Secret, which still exists")
		env.assertOwner(t, home)
	})

	t.Run("a rival in a namespace the store does not allow neither owns nor blocks", func(t *testing.T) {
		outsider, member := rival("team-z", "store-a", t0), rival("team-b", "store-a", t1)
		env := newRivalsEnv(t, outsider, member)

		env.warnings()
		res, err := env.reconcile(t, outsider)
		assert.NoError(t, err)
		assert.Positive(t, res.RequeueAfter, "fails and retries as it did before rivals were considered")
		assert.Empty(t, env.rgw.take())
		live := env.get(t, outsider)
		assert.Equal(t, k8sutil.ReconcileFailedStatus, live.Status.Phase)
		assert.Empty(t, live.Status.Info)
		warnings := env.warnings()
		if assert.Len(t, warnings, 1) {
			assert.Contains(t, warnings[0], `does not allow creating users namespace "team-z"`)
		}

		env.assertOwner(t, member)
	})

	t.Run("deleting a non-owner leaves the RGW user in place", func(t *testing.T) {
		elder, junior := rival("team-a", "store-a", t0), rival("team-b", "store-a", t1)
		env := newRivalsEnv(t, elder, junior)
		env.assertOwner(t, elder)
		env.assertNonOwner(t, junior, "team-a/my-user")

		require.NoError(t, env.r.client.Delete(t.Context(), junior))
		_, err := env.reconcile(t, junior)
		require.NoError(t, err)
		assert.Empty(t, env.rgw.take(), "no admin ops request, so no user removal")
		assert.True(t, env.rgw.users["store-a/my-user"])
		assert.True(t, env.gone(t, junior), "the finalizer is removed")

		env.assertOwner(t, elder)
	})

	t.Run("deleting the owner removes the RGW user and hands the name over", func(t *testing.T) {
		elder, junior := rival("team-a", "store-a", t0), rival("team-b", "store-a", t1)
		env := newRivalsEnv(t, elder, junior)
		env.assertOwner(t, elder)
		env.assertNonOwner(t, junior, "team-a/my-user")

		require.NoError(t, env.r.client.Delete(t.Context(), elder))
		// the owner keeps the name until its own deletion has finished
		env.assertNonOwner(t, junior, "team-a/my-user")

		_, err := env.reconcile(t, elder)
		require.NoError(t, err)
		assert.Contains(t, env.rgw.take(), "store-a DELETE format=json&uid=my-user")
		assert.False(t, env.rgw.users["store-a/my-user"])
		require.True(t, env.gone(t, elder))

		assert.True(t, rgwUserChanged.Delete(event.TypedDeleteEvent[*cephv1.CephObjectStoreUser]{Object: elder}))
		assert.Equal(t, []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(junior)}}, env.r.rivalRequests(t.Context(), elder))
		env.assertOwner(t, junior)
	})

	t.Run("an owner that moves to another object store hands the name over", func(t *testing.T) {
		elder, junior := rival("team-a", "store-a", t0), rival("team-b", "store-a", t1)
		env := newRivalsEnv(t, elder, junior)
		env.assertOwner(t, elder)
		env.assertNonOwner(t, junior, "team-a/my-user")

		before := env.get(t, elder)
		moved := before.DeepCopy()
		moved.Spec.Store = "store-b"
		require.NoError(t, env.r.client.Update(t.Context(), moved))
		assert.True(t, rgwUserChanged.Update(event.TypedUpdateEvent[*cephv1.CephObjectStoreUser]{ObjectOld: before, ObjectNew: moved}))
		assert.Equal(t, []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(junior)}}, env.r.rivalRequests(t.Context(), before))

		env.assertOwner(t, junior)
		env.assertOwner(t, moved)
	})

	t.Run("a later failure clears the owner that a non-owner reported", func(t *testing.T) {
		elder, junior := rival("team-a", "store-a", t0), rival("team-b", "store-a", t1)
		env := newRivalsEnv(t, elder, junior)
		env.assertOwner(t, elder)
		env.assertNonOwner(t, junior, "team-a/my-user")

		require.NoError(t, env.r.client.Delete(t.Context(), elder))
		_, err := env.reconcile(t, elder)
		require.NoError(t, err)
		require.True(t, env.gone(t, elder))

		// with its gateway gone, the store fails the junior's reconcile before
		// ownership is considered
		gateway := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph-rgw-store-a", Namespace: namespace}}
		require.NoError(t, env.r.client.Delete(t.Context(), gateway))
		res, err := env.reconcile(t, junior)
		require.NoError(t, err)
		assert.Positive(t, res.RequeueAfter)
		live := env.get(t, junior)
		assert.Equal(t, k8sutil.ReconcileFailedStatus, live.Status.Phase)
		assert.NotContains(t, live.Status.Info, nameInUseByInfoKey)
	})

	t.Run("removing the owner's namespace from the store hands the name over", func(t *testing.T) {
		elder, junior := rival("team-a", "store-a", t0), rival("team-b", "store-a", t1)
		env := newRivalsEnv(t, elder, junior)
		env.assertOwner(t, elder)
		env.assertNonOwner(t, junior, "team-a/my-user")

		before, after := env.setAllowed(t, "store-a", "team-b")
		assert.True(t, allowedNamespacesChanged.Update(event.TypedUpdateEvent[*cephv1.CephObjectStore]{ObjectOld: before, ObjectNew: after}))
		assert.Contains(t, env.r.objectStoreUserRequests(t.Context(), after), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(junior)})

		env.assertOwner(t, junior)
		res, err := env.reconcile(t, elder)
		assert.NoError(t, err)
		assert.Positive(t, res.RequeueAfter)
		assert.Equal(t, k8sutil.ReconcileFailedStatus, env.get(t, elder).Status.Phase)
	})

	t.Run("adding a namespace to the store hands the name to an older rival there", func(t *testing.T) {
		elder, junior := rival("team-a", "store-a", t0), rival("team-b", "store-a", t1)
		env := newRivalsEnv(t, elder, junior)
		env.setAllowed(t, "store-a", "team-b")
		res, err := env.reconcile(t, elder)
		assert.NoError(t, err)
		assert.Positive(t, res.RequeueAfter)
		env.assertOwner(t, junior)

		before, after := env.setAllowed(t, "store-a", "team-a", "team-b")
		assert.True(t, allowedNamespacesChanged.Update(event.TypedUpdateEvent[*cephv1.CephObjectStore]{ObjectOld: before, ObjectNew: after}))
		assert.Contains(t, env.r.objectStoreUserRequests(t.Context(), after), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(junior)})

		env.assertOwner(t, elder)
		env.assertNonOwner(t, junior, "team-a/my-user")
	})

	t.Run("the same name in two object stores is two RGW users", func(t *testing.T) {
		a, b := rival("team-a", "store-a", t0), rival("team-b", "store-b", t1)
		env := newRivalsEnv(t, a, b)

		env.assertOwner(t, b)
		env.assertOwner(t, a)
		assert.Equal(t, []string{"store-b/my-user", "store-a/my-user"}, env.rgw.creates)
	})

	t.Run("a single resource adopts an RGW user that already exists", func(t *testing.T) {
		u := rival(namespace, "store-a", t0)
		env := newRivalsEnv(t, u)
		env.rgw.users["store-a/my-user"] = true

		env.assertOwner(t, u)
		assert.Empty(t, env.rgw.creates)
	})

	t.Run("rivals of equal age go to the namespace that sorts first whichever reconciles first", func(t *testing.T) {
		b, a := rival("team-b", "store-a", t0), rival("team-a", "store-a", t0)
		env := newRivalsEnv(t, b, a)

		env.assertNonOwner(t, b, "team-a/my-user")
		env.assertOwner(t, a)
		env.assertNonOwner(t, b, "team-a/my-user")
	})
}

func TestOutranks(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Second)
	user := func(ns string, created time.Time) *cephv1.CephObjectStoreUser {
		return &cephv1.CephObjectStoreUser{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, CreationTimestamp: metav1.NewTime(created)},
			Spec:       cephv1.ObjectStoreUserSpec{Store: store, ClusterNamespace: namespace},
		}
	}

	tests := []struct {
		name          string
		winner, loser *cephv1.CephObjectStoreUser
	}{
		{"the cluster namespace beats an older rival", user(namespace, t1), user("team-a", t0)},
		{"the older rival wins outside the cluster namespace", user("team-b", t0), user("team-a", t1)},
		{"equal ages go to the namespace that sorts first", user("team-a", t0), user("team-b", t0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.True(t, outranks(tt.winner, tt.loser))
			assert.False(t, outranks(tt.loser, tt.winner))
		})
	}
}

func TestRivalWatch(t *testing.T) {
	s := runtime.NewScheme()
	require.NoError(t, cephv1.AddToScheme(s))
	user := func(ns, storeName, userName string) *cephv1.CephObjectStoreUser {
		return &cephv1.CephObjectStoreUser{
			ObjectMeta: metav1.ObjectMeta{Name: userName, Namespace: ns},
			Spec:       cephv1.ObjectStoreUserSpec{Store: storeName, ClusterNamespace: namespace},
		}
	}
	owner := user("team-a", "store-a", name)
	rival := user("team-b", "store-a", name)
	home := user(namespace, "store-a", name)
	home.Spec.ClusterNamespace = ""
	otherStore := user("team-c", "store-b", name)
	otherName := user("team-d", "store-a", "other-user")
	otherCluster := user("team-e", "store-a", name)
	otherCluster.Spec.ClusterNamespace = "other-cluster"
	r := &ReconcileObjectStoreUser{
		client: newFakeClientBuilder(s).WithObjects(owner, rival, home, otherStore, otherName, otherCluster).Build(),
	}

	t.Run("requests every rival but the resource itself", func(t *testing.T) {
		assert.ElementsMatch(t, []reconcile.Request{
			{NamespacedName: client.ObjectKeyFromObject(rival)},
			{NamespacedName: client.ObjectKeyFromObject(home)},
		}, r.rivalRequests(t.Context(), owner))
		assert.Empty(t, r.rivalRequests(t.Context(), otherStore))
	})

	t.Run("passes creations and deletions", func(t *testing.T) {
		assert.True(t, rgwUserChanged.Create(event.TypedCreateEvent[*cephv1.CephObjectStoreUser]{Object: owner}))
		assert.True(t, rgwUserChanged.Delete(event.TypedDeleteEvent[*cephv1.CephObjectStoreUser]{Object: owner}))
	})

	t.Run("passes an update only when it changes the RGW user named", func(t *testing.T) {
		changed := func(mutate func(*cephv1.CephObjectStoreUser)) bool {
			updated := owner.DeepCopy()
			mutate(updated)
			return rgwUserChanged.Update(event.TypedUpdateEvent[*cephv1.CephObjectStoreUser]{ObjectOld: owner, ObjectNew: updated})
		}
		assert.False(t, changed(func(u *cephv1.CephObjectStoreUser) {
			u.Status = &cephv1.ObjectStoreUserStatus{Phase: k8sutil.ReconcileFailedStatus}
		}))
		assert.False(t, changed(func(u *cephv1.CephObjectStoreUser) { u.Spec.DisplayName = "renamed" }))
		assert.False(t, changed(func(u *cephv1.CephObjectStoreUser) { u.DeletionTimestamp = &metav1.Time{Time: time.Now()} }))
		assert.True(t, changed(func(u *cephv1.CephObjectStoreUser) { u.Spec.Store = "store-b" }))
		assert.True(t, changed(func(u *cephv1.CephObjectStoreUser) { u.Spec.ClusterNamespace = "other-cluster" }))
	})

	t.Run("drops generic events", func(t *testing.T) {
		assert.False(t, rgwUserChanged.Generic(event.TypedGenericEvent[*cephv1.CephObjectStoreUser]{Object: owner}))
	})
}

func TestObjectStoreWatch(t *testing.T) {
	s := runtime.NewScheme()
	require.NoError(t, cephv1.AddToScheme(s))
	user := func(ns, clusterNamespace, storeName, userName string) *cephv1.CephObjectStoreUser {
		return &cephv1.CephObjectStoreUser{
			ObjectMeta: metav1.ObjectMeta{Name: userName, Namespace: ns},
			Spec:       cephv1.ObjectStoreUserSpec{Store: storeName, ClusterNamespace: clusterNamespace},
		}
	}
	elsewhere := user("team-a", namespace, "store-a", name)
	home := user(namespace, "", "store-a", name)
	otherName := user("team-b", namespace, "store-a", "other-user")
	otherStore := user("team-c", namespace, "store-b", name)
	otherCluster := user("team-d", "other-cluster", "store-a", name)
	r := &ReconcileObjectStoreUser{
		client: newFakeClientBuilder(s).WithObjects(elsewhere, home, otherName, otherStore, otherCluster).Build(),
	}
	store := &cephv1.CephObjectStore{
		ObjectMeta: metav1.ObjectMeta{Name: "store-a", Namespace: namespace},
		Spec:       cephv1.ObjectStoreSpec{AllowUsersInNamespaces: []string{"team-a"}},
	}

	t.Run("requests every user of the store", func(t *testing.T) {
		assert.ElementsMatch(t, []reconcile.Request{
			{NamespacedName: client.ObjectKeyFromObject(elsewhere)},
			{NamespacedName: client.ObjectKeyFromObject(home)},
			{NamespacedName: client.ObjectKeyFromObject(otherName)},
		}, r.objectStoreUserRequests(t.Context(), store))
	})

	t.Run("passes creations and deletions", func(t *testing.T) {
		assert.True(t, allowedNamespacesChanged.Create(event.TypedCreateEvent[*cephv1.CephObjectStore]{Object: store}))
		assert.True(t, allowedNamespacesChanged.Delete(event.TypedDeleteEvent[*cephv1.CephObjectStore]{Object: store}))
	})

	t.Run("passes an update only when allowUsersInNamespaces changes", func(t *testing.T) {
		changed := func(mutate func(*cephv1.CephObjectStore)) bool {
			updated := store.DeepCopy()
			mutate(updated)
			return allowedNamespacesChanged.Update(event.TypedUpdateEvent[*cephv1.CephObjectStore]{ObjectOld: store, ObjectNew: updated})
		}
		assert.True(t, changed(func(s *cephv1.CephObjectStore) {
			s.Spec.AllowUsersInNamespaces = append(s.Spec.AllowUsersInNamespaces, "team-b")
		}))
		assert.True(t, changed(func(s *cephv1.CephObjectStore) { s.Spec.AllowUsersInNamespaces = nil }))
		assert.False(t, changed(func(s *cephv1.CephObjectStore) { s.Spec.Gateway.Port = 8080 }))
		assert.False(t, changed(func(s *cephv1.CephObjectStore) {
			s.Status = &cephv1.ObjectStoreStatus{Phase: k8sutil.ReadyStatus}
		}))
	})

	t.Run("drops generic events", func(t *testing.T) {
		assert.False(t, allowedNamespacesChanged.Generic(event.TypedGenericEvent[*cephv1.CephObjectStore]{Object: store}))
	})
}

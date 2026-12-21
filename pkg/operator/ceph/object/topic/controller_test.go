/*
Copyright 2021 The Rook Authors. All rights reserved.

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

// Package topic to manage rook bucket topics.
package topic

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coreos/pkg/capnslog"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	rookclient "github.com/rook/rook/pkg/client/clientset/versioned/fake"
	"github.com/rook/rook/pkg/operator/test"

	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	"github.com/rook/rook/pkg/operator/k8sutil"
	exectest "github.com/rook/rook/pkg/util/exec/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var (
	name      = "topic-a"
	namespace = "rook-ceph"
	store     = "test-store"
	//nolint:gosec // only test values, not a real secret
	userCreateJSON = `{
		"user_id": "rgw-admin-ops-user",
		"display_name": "RGW Admin Ops User",
		"email": "",
		"suspended": 0,
		"max_buckets": 0,
		"subusers": [],
		"keys": [
			{
				"user": "rgw-admin-ops-user",
				"access_key": "EOE7FYCNOBZJ5VFV909G",
				"secret_key": "qmIqpWm8HxCzmynCrD6U6vKWi4hnDBndOnmxXNsV"
			}
		]
	}`
)

func TestCephBucketTopicController(t *testing.T) {
	ctx := t.Context()
	capnslog.SetGlobalLogLevel(capnslog.DEBUG)
	os.Setenv("ROOK_LOG_LEVEL", "DEBUG")

	bucketTopic := &cephv1.CephBucketTopic{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  namespace,
			Finalizers: []string{"cephbuckettopic.ceph.rook.io"},
		},
		TypeMeta: metav1.TypeMeta{
			Kind: "CephBucketTopic",
		},
		Spec: cephv1.BucketTopicSpec{
			ObjectStoreName:      store,
			ObjectStoreNamespace: namespace,
			Endpoint: cephv1.TopicEndpointSpec{
				HTTP: &cephv1.HTTPEndpointSpec{
					URI: "http://localhost",
				},
			},
		},
	}
	clusterInfo := cephclient.AdminClusterInfo(ctx, namespace, "rook")
	clusterSpec := cephv1.ClusterSpec{}
	req := reconcile.Request{
		NamespacedName: types.NamespacedName{
			Name:      name,
			Namespace: namespace,
		},
	}

	t.Run("do nothing since there is no CephCluster", func(t *testing.T) {
		// Objects to track in the fake client.
		objects := []runtime.Object{
			bucketTopic,
		}

		c := &clusterd.Context{
			Executor:      &exectest.MockExecutor{},
			RookClientset: rookclient.NewSimpleClientset(),
			Clientset:     test.New(t, 3),
		}

		s := scheme.Scheme
		s.AddKnownTypes(cephv1.SchemeGroupVersion, &cephv1.CephBucketTopic{}, &cephv1.CephBucketTopicList{})

		cl := newFakeClientBuilder(s).WithRuntimeObjects(objects...).Build()

		r := &ReconcileBucketTopic{client: cl, context: c, clusterInfo: clusterInfo, clusterSpec: &clusterSpec, opManagerContext: ctx}

		res, err := r.Reconcile(ctx, req)
		assert.NoError(t, err)
		assert.True(t, res.Requeue)
	})

	t.Run("CephCluster is not ready", func(t *testing.T) {
		// Objects to track in the fake client.
		objects := []runtime.Object{
			bucketTopic,
			&cephv1.CephCluster{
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
			},
		}

		c := &clusterd.Context{
			Executor:      &exectest.MockExecutor{},
			RookClientset: rookclient.NewSimpleClientset(),
			Clientset:     test.New(t, 3),
		}

		s := scheme.Scheme
		s.AddKnownTypes(cephv1.SchemeGroupVersion, &cephv1.CephBucketTopic{}, &cephv1.CephBucketTopicList{}, &cephv1.CephCluster{}, &cephv1.CephClusterList{})
		cl := newFakeClientBuilder(s).WithRuntimeObjects(objects...).Build()

		r := &ReconcileBucketTopic{client: cl, context: c, clusterInfo: clusterInfo, clusterSpec: &clusterSpec, opManagerContext: ctx}
		res, err := r.Reconcile(ctx, req)
		assert.NoError(t, err)
		assert.True(t, res.Requeue)
	})

	t.Run("creating a topic", func(t *testing.T) {
		// Objects to track in the fake client.
		objects := []runtime.Object{
			bucketTopic,
			&cephv1.CephCluster{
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
			},
		}

		executor := &exectest.MockExecutor{
			MockExecuteCommandWithTimeout: func(timeout time.Duration, command string, args ...string) (string, error) {
				if args[0] == "user" && args[1] == "create" {
					return userCreateJSON, nil
				}
				return "", nil
			},
		}

		c := &clusterd.Context{
			Executor:      executor,
			RookClientset: rookclient.NewSimpleClientset(),
			Clientset:     test.New(t, 3),
		}

		secrets := map[string][]byte{
			"fsid":         []byte("name"),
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

		s := scheme.Scheme
		s.AddKnownTypes(cephv1.SchemeGroupVersion, &cephv1.CephBucketTopic{}, &cephv1.CephBucketTopicList{}, &cephv1.CephCluster{}, &cephv1.CephClusterList{})

		cl := newFakeClientBuilder(s).WithRuntimeObjects(objects...).Build()

		cephObjectStore := &cephv1.CephObjectStore{
			ObjectMeta: metav1.ObjectMeta{
				Name:      store,
				Namespace: namespace,
			},
			TypeMeta: metav1.TypeMeta{
				Kind: "CephObjectStore",
			},
			Spec: cephv1.ObjectStoreSpec{
				Gateway: cephv1.GatewaySpec{
					Port: int32(80),
				},
			},
		}

		_, err = c.RookClientset.CephV1().CephObjectStores(namespace).Create(ctx, cephObjectStore, metav1.CreateOptions{})
		assert.NoError(t, err)
		r := &ReconcileBucketTopic{client: cl, context: c, clusterInfo: clusterInfo, clusterSpec: &clusterSpec, opManagerContext: ctx}

		err = r.client.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, bucketTopic)
		assert.NoError(t, err, bucketTopic)

		// mock the provisioner
		expectedARN := "arn:aws:sns:" + store + "::" + bucketTopic.Name
		createTopicFunc = func(p provisioner, topic *cephv1.CephBucketTopic) (*string, *map[types.UID]*corev1.Secret, error) {
			return &expectedARN, nil, nil
		}
		defer func() { createTopicFunc = createTopic }()
		res, err := r.Reconcile(ctx, req)
		assert.NoError(t, err)
		assert.False(t, res.Requeue)
		err = r.client.Get(ctx, req.NamespacedName, bucketTopic)
		assert.NoError(t, err)
		assert.NotNil(t, bucketTopic.Status.ARN)
		assert.Equal(t, *bucketTopic.Status.ARN, expectedARN)
	})
}

func TestUpdateStatusDoesNotLogSecretData(t *testing.T) {
	// corev1.Secret carries a generated String() method that prints its whole Data
	// map, and fmt calls it at any nesting depth, so formatting a collection of
	// Secrets writes every referenced credential to the log.
	logBuf := bytes.NewBuffer([]byte{})
	capnslog.SetFormatter(capnslog.NewLogFormatter(logBuf, "", 0))
	// restore the sink so later tests in this package still log to stderr
	t.Cleanup(func() { capnslog.SetFormatter(capnslog.NewDefaultFormatter(os.Stderr)) })
	capnslog.SetGlobalLogLevel(capnslog.DEBUG)

	bucketTopic := &cephv1.CephBucketTopic{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		TypeMeta:   metav1.TypeMeta{Kind: "CephBucketTopic"},
	}

	s := scheme.Scheme
	s.AddKnownTypes(cephv1.SchemeGroupVersion, &cephv1.CephBucketTopic{})
	cl := fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(bucketTopic).Build()
	r := &ReconcileBucketTopic{client: cl, opManagerContext: context.TODO()}

	//nolint:gosec // only a test value, not a real secret
	const passwordValue = "EXAMPLEKAFKAPASSWORD0000000000000000000001"
	referencedSecrets := map[types.UID]*corev1.Secret{
		"uid-1": {
			ObjectMeta: metav1.ObjectMeta{
				Name:            "kafka-credentials",
				Namespace:       namespace,
				UID:             "uid-1",
				ResourceVersion: "1",
			},
			Data: map[string][]byte{"password": []byte(passwordValue)},
		},
	}

	r.updateStatus(k8sutil.ObservedGenerationNotAvailable, types.NamespacedName{Name: name, Namespace: namespace}, k8sutil.ReadyStatus, nil, &referencedSecrets)

	logOutput := logBuf.String()
	// Secret.Data is map[string][]byte, which the generated String() renders as
	// decimal byte values rather than text, so check for that form too
	assert.NotContains(t, logOutput, passwordValue)
	assert.NotContains(t, logOutput, fmt.Sprintf("%v", []byte(passwordValue)))
	// the secret reference is what the line exists to report, and is still logged
	assert.Contains(t, logOutput, "kafka-credentials")
}

// newFakeClientBuilder returns a fake client builder carrying the index that
// the reconciler lists CephBucketTopics by.
func newFakeClientBuilder(s *runtime.Scheme) *fake.ClientBuilder {
	return fake.NewClientBuilder().WithScheme(s).WithIndex(&cephv1.CephBucketTopic{}, rgwTopicField, indexRGWTopic)
}

// fakeRGW stands in for createTopicFunc and deleteTopicFunc. It holds the RGW
// topics of every object store, keyed by fakeRGWKey, each with the namespace
// of the CephBucketTopic whose settings it was last given, and records each
// call it receives.
type fakeRGW struct {
	topics map[string]string
	calls  []string
}

// fakeRGWKey identifies the RGW topic named by topic as
// "<object store namespace>/<object store>/<topic>".
func fakeRGWKey(topic *cephv1.CephBucketTopic) string {
	return topic.Spec.ObjectStoreNamespace + "/" + topic.Spec.ObjectStoreName + "/" + topic.Name
}

// take returns the calls received since it was last called.
func (f *fakeRGW) take() []string {
	calls := f.calls
	f.calls = nil
	return calls
}

// rivalsEnv is a cluster namespace with a ready CephCluster, whose object
// stores' topics are provisioned in rgw.
type rivalsEnv struct {
	r        *ReconcileBucketTopic
	rgw      *fakeRGW
	recorder *events.FakeRecorder
}

func newRivalsEnv(t *testing.T, topics ...*cephv1.CephBucketTopic) *rivalsEnv {
	t.Helper()
	ctx := t.Context()
	s := runtime.NewScheme()
	require.NoError(t, cephv1.AddToScheme(s))

	objects := []client.Object{&cephv1.CephCluster{
		ObjectMeta: metav1.ObjectMeta{Name: namespace, Namespace: namespace},
		Status: cephv1.ClusterStatus{
			Phase:      k8sutil.ReadyStatus,
			CephStatus: &cephv1.CephStatus{Health: "HEALTH_OK"},
		},
	}}
	for _, topic := range topics {
		objects = append(objects, topic)
	}

	clientset := test.New(t, 1)
	_, err := clientset.CoreV1().Secrets(namespace).Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph-mon", Namespace: namespace},
		Data: map[string][]byte{
			"fsid":         []byte("name"),
			"mon-secret":   []byte("monsecret"),
			"admin-secret": []byte("adminsecret"),
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	rgw := &fakeRGW{topics: map[string]string{}}
	t.Cleanup(func() {
		createTopicFunc = createTopic
		deleteTopicFunc = deleteTopic
	})
	createTopicFunc = func(_ provisioner, topic *cephv1.CephBucketTopic) (*string, *map[types.UID]*corev1.Secret, error) {
		rgw.calls = append(rgw.calls, "create "+fakeRGWKey(topic))
		rgw.topics[fakeRGWKey(topic)] = topic.Namespace
		arn := "arn:aws:sns:" + topic.Spec.ObjectStoreName + "::" + topic.Name
		return &arn, &map[types.UID]*corev1.Secret{}, nil
	}
	deleteTopicFunc = func(_ provisioner, topic *cephv1.CephBucketTopic) error {
		rgw.calls = append(rgw.calls, "delete "+fakeRGWKey(topic))
		delete(rgw.topics, fakeRGWKey(topic))
		return nil
	}

	recorder := events.NewFakeRecorder(100)
	return &rivalsEnv{
		r: &ReconcileBucketTopic{
			client:           newFakeClientBuilder(s).WithObjects(objects...).Build(),
			context:          &clusterd.Context{Executor: &exectest.MockExecutor{}, Clientset: clientset, RookClientset: rookclient.NewSimpleClientset()},
			opManagerContext: ctx,
			recorder:         recorder,
		},
		rgw:      rgw,
		recorder: recorder,
	}
}

func (e *rivalsEnv) reconcile(t *testing.T, topic *cephv1.CephBucketTopic) (reconcile.Result, error) {
	t.Helper()
	return e.r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(topic)})
}

func (e *rivalsEnv) get(t *testing.T, topic *cephv1.CephBucketTopic) *cephv1.CephBucketTopic {
	t.Helper()
	live := &cephv1.CephBucketTopic{}
	require.NoError(t, e.r.client.Get(t.Context(), client.ObjectKeyFromObject(topic), live))
	return live
}

func (e *rivalsEnv) gone(t *testing.T, topic *cephv1.CephBucketTopic) bool {
	t.Helper()
	err := e.r.client.Get(t.Context(), client.ObjectKeyFromObject(topic), &cephv1.CephBucketTopic{})
	if kerrors.IsNotFound(err) {
		return true
	}
	require.NoError(t, err)
	return false
}

// setClusterNotReady makes the CephCluster report that it is not ready to be
// reconciled against.
func (e *rivalsEnv) setClusterNotReady(t *testing.T) {
	t.Helper()
	cluster := &cephv1.CephCluster{}
	require.NoError(t, e.r.client.Get(t.Context(), types.NamespacedName{Namespace: namespace, Name: namespace}, cluster))
	cluster.Status = cephv1.ClusterStatus{CephStatus: &cephv1.CephStatus{}}
	require.NoError(t, e.r.client.Update(t.Context(), cluster))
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

// usable reports whether a CephBucketNotification can use topic, by the check
// that the notification controllers make.
func (e *rivalsEnv) usable(t *testing.T, topic *cephv1.CephBucketTopic) bool {
	t.Helper()
	_, err := GetProvisioned(e.r.client, t.Context(), client.ObjectKeyFromObject(topic))
	return err == nil
}

// assertOwner reconciles topic and asserts that it manages its RGW topic.
func (e *rivalsEnv) assertOwner(t *testing.T, topic *cephv1.CephBucketTopic) {
	t.Helper()
	e.rgw.take()
	e.warnings()

	_, err := e.reconcile(t, topic)
	require.NoError(t, err)

	assert.Equal(t, []string{"create " + fakeRGWKey(topic)}, e.rgw.take(), "the owner provisions the RGW topic")
	assert.Equal(t, topic.Namespace, e.rgw.topics[fakeRGWKey(topic)], "the RGW topic carries the owner's settings")
	assert.Empty(t, e.warnings())
	live := e.get(t, topic)
	require.NotNil(t, live.Status)
	assert.Equal(t, k8sutil.ReadyStatus, live.Status.Phase)
	assert.True(t, e.usable(t, topic), "a CephBucketNotification can use the owner")
}

// assertNonOwner reconciles topic and asserts that it leaves the RGW topic
// alone, cannot be used, and reports owner, as "<namespace>/<name>", in its
// place.
func (e *rivalsEnv) assertNonOwner(t *testing.T, topic *cephv1.CephBucketTopic, owner string) {
	t.Helper()
	e.rgw.take()
	e.warnings()

	_, err := e.reconcile(t, topic)
	require.Error(t, err)
	assert.ErrorIs(t, err, reconcile.TerminalError(nil), "a non-owner is not retried")
	inUse := fmt.Sprintf("topic %q in CephObjectStore %q is already managed by CephBucketTopic %q", name, namespace+"/"+topic.Spec.ObjectStoreName, owner)
	assert.ErrorContains(t, err, inUse)

	assert.Empty(t, e.rgw.take(), "a non-owner makes no call to RGW")
	live := e.get(t, topic)
	require.NotNil(t, live.Status)
	assert.Equal(t, k8sutil.ReconcileFailedStatus, live.Status.Phase)
	assert.Nil(t, live.Status.ARN)
	assert.Empty(t, live.Status.Secrets, "the RGW topic is not configured from a non-owner's Secrets")
	assert.False(t, e.usable(t, topic), "a CephBucketNotification cannot use a non-owner")
	warnings := e.warnings()
	if assert.Len(t, warnings, 1) {
		assert.Contains(t, warnings[0], inUse)
	}
}

func TestRGWTopicOwnership(t *testing.T) {
	t0 := metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	t1 := metav1.NewTime(t0.Add(time.Hour))
	// rival returns a CephBucketTopic named name, in ns, for storeName in the
	// cluster namespace
	rival := func(ns, storeName string, created metav1.Time) *cephv1.CephBucketTopic {
		return &cephv1.CephBucketTopic{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, CreationTimestamp: created},
			Spec: cephv1.BucketTopicSpec{
				ObjectStoreName:      storeName,
				ObjectStoreNamespace: namespace,
				Endpoint:             cephv1.TopicEndpointSpec{HTTP: &cephv1.HTTPEndpointSpec{URI: "http://" + ns + ".example"}},
			},
		}
	}
	// provisioned marks topic Ready with an ARN and a referenced Secret, as an
	// earlier operator left it
	provisioned := func(topic *cephv1.CephBucketTopic) *cephv1.CephBucketTopic {
		arn := "arn:aws:sns:" + topic.Spec.ObjectStoreName + "::" + topic.Name
		topic.Status = &cephv1.BucketTopicStatus{
			Phase:   k8sutil.ReadyStatus,
			ARN:     &arn,
			Secrets: []cephv1.SecretReference{{SecretReference: corev1.SecretReference{Name: "kafka", Namespace: topic.Namespace}}},
		}
		return topic
	}

	t.Run("the older of two rivals owns the RGW topic", func(t *testing.T) {
		elder, junior := rival("team-a", "store-a", t0), rival("team-b", "store-a", t1)
		env := newRivalsEnv(t, elder, junior)

		env.assertNonOwner(t, junior, "team-a/topic-a")
		env.assertOwner(t, elder)
		env.assertNonOwner(t, junior, "team-a/topic-a")
	})

	t.Run("a non-owner that was ready before loses its ARN", func(t *testing.T) {
		elder, junior := provisioned(rival("team-a", "store-a", t0)), provisioned(rival("team-b", "store-a", t1))
		env := newRivalsEnv(t, elder, junior)
		require.True(t, env.usable(t, junior))

		env.assertNonOwner(t, junior, "team-a/topic-a")
		env.assertOwner(t, elder)
	})

	t.Run("a non-owner loses its ARN while the CephCluster is not ready", func(t *testing.T) {
		elder, junior := provisioned(rival("team-a", "store-a", t0)), provisioned(rival("team-b", "store-a", t1))
		env := newRivalsEnv(t, elder, junior)
		env.setClusterNotReady(t)
		require.True(t, env.usable(t, junior))

		env.assertNonOwner(t, junior, "team-a/topic-a")
	})

	t.Run("a non-owner deleted while the CephCluster is not ready loses its finalizer", func(t *testing.T) {
		elder, junior := rival("team-a", "store-a", t0), rival("team-b", "store-a", t1)
		env := newRivalsEnv(t, elder, junior)
		env.assertNonOwner(t, junior, "team-a/topic-a")
		env.setClusterNotReady(t)

		require.NoError(t, env.r.client.Delete(t.Context(), junior))
		_, err := env.reconcile(t, junior)
		require.NoError(t, err)
		assert.Empty(t, env.rgw.take(), "no call to RGW, so no topic removal")
		assert.True(t, env.gone(t, junior), "the finalizer is removed")
	})

	t.Run("a rival in the object store's namespace wins although it is younger", func(t *testing.T) {
		elder := rival("team-a", "store-a", t0)
		env := newRivalsEnv(t, elder)
		env.assertOwner(t, elder)

		home := rival(namespace, "store-a", t1)
		require.NoError(t, env.r.client.Create(t.Context(), home))
		assert.True(t, rgwTopicChanged.Create(event.TypedCreateEvent[*cephv1.CephBucketTopic]{Object: home}))
		assert.Equal(t, []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(elder)}}, env.r.rivalRequests(t.Context(), home))

		env.assertNonOwner(t, elder, "rook-ceph/topic-a")
		env.assertOwner(t, home)
	})

	t.Run("deleting a non-owner leaves the RGW topic in place", func(t *testing.T) {
		elder, junior := rival("team-a", "store-a", t0), rival("team-b", "store-a", t1)
		env := newRivalsEnv(t, elder, junior)
		env.assertOwner(t, elder)
		env.assertNonOwner(t, junior, "team-a/topic-a")

		require.NoError(t, env.r.client.Delete(t.Context(), junior))
		_, err := env.reconcile(t, junior)
		require.NoError(t, err)
		assert.Empty(t, env.rgw.take(), "no call to RGW, so no topic removal")
		assert.Equal(t, "team-a", env.rgw.topics["rook-ceph/store-a/topic-a"])
		assert.True(t, env.gone(t, junior), "the finalizer is removed")

		env.assertOwner(t, elder)
	})

	t.Run("deleting the owner removes the RGW topic and hands the name over", func(t *testing.T) {
		elder, junior := rival("team-a", "store-a", t0), rival("team-b", "store-a", t1)
		env := newRivalsEnv(t, elder, junior)
		env.assertOwner(t, elder)
		env.assertNonOwner(t, junior, "team-a/topic-a")

		require.NoError(t, env.r.client.Delete(t.Context(), elder))
		// the owner keeps the name until its own deletion has finished
		env.assertNonOwner(t, junior, "team-a/topic-a")

		_, err := env.reconcile(t, elder)
		require.NoError(t, err)
		assert.Equal(t, []string{"delete rook-ceph/store-a/topic-a"}, env.rgw.take())
		assert.NotContains(t, env.rgw.topics, "rook-ceph/store-a/topic-a")
		require.True(t, env.gone(t, elder))

		assert.True(t, rgwTopicChanged.Delete(event.TypedDeleteEvent[*cephv1.CephBucketTopic]{Object: elder}))
		assert.Equal(t, []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(junior)}}, env.r.rivalRequests(t.Context(), elder))
		env.assertOwner(t, junior)
	})

	t.Run("an owner being deleted leaves the RGW topic to a rival that outranks it", func(t *testing.T) {
		elder := rival("team-a", "store-a", t0)
		env := newRivalsEnv(t, elder)
		env.assertOwner(t, elder)

		require.NoError(t, env.r.client.Delete(t.Context(), elder))
		home := rival(namespace, "store-a", t1)
		require.NoError(t, env.r.client.Create(t.Context(), home))

		_, err := env.reconcile(t, elder)
		require.NoError(t, err)
		assert.Empty(t, env.rgw.take(), "no call to RGW, so no topic removal")
		assert.True(t, env.gone(t, elder))
		env.assertOwner(t, home)
	})

	t.Run("an owner that moves to another object store hands the name over", func(t *testing.T) {
		elder, junior := rival("team-a", "store-a", t0), rival("team-b", "store-a", t1)
		env := newRivalsEnv(t, elder, junior)
		env.assertOwner(t, elder)
		env.assertNonOwner(t, junior, "team-a/topic-a")

		before := env.get(t, elder)
		moved := before.DeepCopy()
		moved.Spec.ObjectStoreName = "store-b"
		require.NoError(t, env.r.client.Update(t.Context(), moved))
		assert.True(t, rgwTopicChanged.Update(event.TypedUpdateEvent[*cephv1.CephBucketTopic]{ObjectOld: before, ObjectNew: moved}))
		assert.Equal(t, []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(junior)}}, env.r.rivalRequests(t.Context(), before))

		env.assertOwner(t, junior)
		env.assertOwner(t, moved)
	})

	t.Run("the same name in two object stores is two RGW topics", func(t *testing.T) {
		a, b := rival("team-a", "store-a", t0), rival("team-b", "store-b", t1)
		env := newRivalsEnv(t, a, b)

		env.assertOwner(t, b)
		env.assertOwner(t, a)
		assert.Equal(t, map[string]string{"rook-ceph/store-a/topic-a": "team-a", "rook-ceph/store-b/topic-a": "team-b"}, env.rgw.topics)
	})

	t.Run("a single resource is reconciled and deleted as before", func(t *testing.T) {
		single := rival("team-a", "store-a", t0)
		env := newRivalsEnv(t, single)

		env.assertOwner(t, single)
		env.assertOwner(t, single)

		require.NoError(t, env.r.client.Delete(t.Context(), single))
		_, err := env.reconcile(t, single)
		require.NoError(t, err)
		assert.Equal(t, []string{"delete rook-ceph/store-a/topic-a"}, env.rgw.take())
		assert.True(t, env.gone(t, single))
	})

	t.Run("rivals of equal age go to the namespace that sorts first whichever reconciles first", func(t *testing.T) {
		b, a := rival("team-b", "store-a", t0), rival("team-a", "store-a", t0)
		env := newRivalsEnv(t, b, a)

		env.assertNonOwner(t, b, "team-a/topic-a")
		env.assertOwner(t, a)
		env.assertNonOwner(t, b, "team-a/topic-a")
	})

	t.Run("a non-owner whose ARN could not be removed is retried", func(t *testing.T) {
		elder, junior := rival("team-a", "store-a", t0), provisioned(rival("team-b", "store-a", t1))
		env := newRivalsEnv(t, elder, junior)
		fakeClient := env.r.client
		env.r.client = interceptor.NewClient(fakeClient.(client.WithWatch), interceptor.Funcs{
			SubResourceUpdate: func(_ context.Context, _ client.Client, _ string, obj client.Object, _ ...client.SubResourceUpdateOption) error {
				return kerrors.NewConflict(schema.GroupResource{Group: cephv1.CustomResourceGroup, Resource: "cephbuckettopics"}, obj.GetName(), errors.New("stale"))
			},
		})

		_, err := env.reconcile(t, junior)
		require.Error(t, err)
		assert.NotErrorIs(t, err, reconcile.TerminalError(nil), "retried until the ARN is gone")
		assert.Empty(t, env.rgw.take())
		assert.True(t, env.usable(t, junior), "the status write failed")

		env.r.client = fakeClient
		env.assertNonOwner(t, junior, "team-a/topic-a")
	})
}

func TestOutranks(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Second)
	topic := func(ns string, created time.Time) *cephv1.CephBucketTopic {
		return &cephv1.CephBucketTopic{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, CreationTimestamp: metav1.NewTime(created)},
			Spec:       cephv1.BucketTopicSpec{ObjectStoreName: store, ObjectStoreNamespace: namespace},
		}
	}

	tests := []struct {
		name          string
		winner, loser *cephv1.CephBucketTopic
	}{
		{"the object store's namespace beats an older rival", topic(namespace, t1), topic("team-a", t0)},
		{"the older rival wins outside the object store's namespace", topic("team-b", t0), topic("team-a", t1)},
		{"equal ages go to the namespace that sorts first", topic("team-a", t0), topic("team-b", t0)},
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
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	topic := func(ns, storeNamespace, storeName, topicName string, age time.Duration) *cephv1.CephBucketTopic {
		return &cephv1.CephBucketTopic{
			ObjectMeta: metav1.ObjectMeta{Name: topicName, Namespace: ns, CreationTimestamp: metav1.NewTime(t0.Add(-age))},
			Spec:       cephv1.BucketTopicSpec{ObjectStoreName: storeName, ObjectStoreNamespace: storeNamespace},
		}
	}
	// the rivals at store-a, in rank order
	home := topic(namespace, namespace, "store-a", name, 0)
	elder := topic("team-a", namespace, "store-a", name, 3*time.Hour)
	middle := topic("team-b", namespace, "store-a", name, 2*time.Hour)
	junior := topic("team-c", namespace, "store-a", name, time.Hour)
	// veteran outranks elder, and moves from store-b to store-a
	veteran := topic("team-z", namespace, "store-b", name, 4*time.Hour)
	veteranMoved := veteran.DeepCopy()
	veteranMoved.Spec.ObjectStoreName = "store-a"
	otherStore := topic("team-d", namespace, "store-b", name, time.Hour)
	otherName := topic("team-e", namespace, "store-a", "other-topic", time.Hour)
	otherStoreNamespace := topic("team-f", "other-cluster", "store-a", name, time.Hour)
	requestsFor := func(topics ...*cephv1.CephBucketTopic) []reconcile.Request {
		var requests []reconcile.Request
		for _, topic := range topics {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(topic)})
		}
		return requests
	}

	tests := []struct {
		name string
		// cache is what the cache holds when the event is mapped: an object
		// that appeared is in it, and one that went away is not
		cache  []*cephv1.CephBucketTopic
		object *cephv1.CephBucketTopic
		want   []reconcile.Request
	}{
		{"a rival appearing below the owner requests nobody", []*cephv1.CephBucketTopic{elder, junior}, junior, nil},
		{"a rival going away below the owner requests nobody", []*cephv1.CephBucketTopic{elder}, junior, nil},
		{"a higher-ranked rival appearing requests exactly the current owner", []*cephv1.CephBucketTopic{elder, home}, home, requestsFor(elder)},
		{"an owner going away requests exactly the next in rank", []*cephv1.CephBucketTopic{middle}, elder, requestsFor(middle)},
		{"an owner going away requests every rival it outranks", []*cephv1.CephBucketTopic{middle, junior}, elder, requestsFor(middle, junior)},
		{
			name:   "a rival appearing together with a higher one still requests the owner it displaced",
			cache:  []*cephv1.CephBucketTopic{home, elder, middle},
			object: elder,
			want:   requestsFor(middle),
		},
		{"a rival moving in requests the owner at its new object store", []*cephv1.CephBucketTopic{elder, veteranMoved}, veteranMoved, requestsFor(elder)},
		{"a rival moving out requests the rival it outranked at its old object store", []*cephv1.CephBucketTopic{otherStore, veteranMoved}, veteran, requestsFor(otherStore)},
		{
			name:   "other object stores, cluster namespaces and names are not rivals",
			cache:  []*cephv1.CephBucketTopic{home, elder, otherStore, otherName, otherStoreNamespace},
			object: home,
			want:   requestsFor(elder),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := make([]client.Object, 0, len(tt.cache))
			for _, topic := range tt.cache {
				objects = append(objects, topic.DeepCopy())
			}
			r := &ReconcileBucketTopic{client: newFakeClientBuilder(s).WithObjects(objects...).Build()}
			assert.ElementsMatch(t, tt.want, r.rivalRequests(t.Context(), tt.object))
		})
	}

	t.Run("passes creations and deletions", func(t *testing.T) {
		assert.True(t, rgwTopicChanged.Create(event.TypedCreateEvent[*cephv1.CephBucketTopic]{Object: elder}))
		assert.True(t, rgwTopicChanged.Delete(event.TypedDeleteEvent[*cephv1.CephBucketTopic]{Object: elder}))
	})

	t.Run("passes an update only when it changes the RGW topic named", func(t *testing.T) {
		changed := func(mutate func(*cephv1.CephBucketTopic)) bool {
			updated := elder.DeepCopy()
			mutate(updated)
			return rgwTopicChanged.Update(event.TypedUpdateEvent[*cephv1.CephBucketTopic]{ObjectOld: elder, ObjectNew: updated})
		}
		assert.False(t, changed(func(bt *cephv1.CephBucketTopic) {
			bt.Status = &cephv1.BucketTopicStatus{Phase: k8sutil.ReconcileFailedStatus}
		}))
		assert.False(t, changed(func(bt *cephv1.CephBucketTopic) { bt.Spec.OpaqueData = "changed" }))
		assert.False(t, changed(func(bt *cephv1.CephBucketTopic) { bt.DeletionTimestamp = &metav1.Time{Time: time.Now()} }))
		assert.True(t, changed(func(bt *cephv1.CephBucketTopic) { bt.Spec.ObjectStoreName = "store-b" }))
		assert.True(t, changed(func(bt *cephv1.CephBucketTopic) { bt.Spec.ObjectStoreNamespace = "other-cluster" }))
	})

	t.Run("drops generic events", func(t *testing.T) {
		assert.False(t, rgwTopicChanged.Generic(event.TypedGenericEvent[*cephv1.CephBucketTopic]{Object: elder}))
	})
}

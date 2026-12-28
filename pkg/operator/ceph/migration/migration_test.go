/*
Copyright 2026 The Rook Authors. All rights reserved.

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

package migration

import (
	"context"
	"testing"

	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	rookfake "github.com/rook/rook/pkg/client/clientset/versioned/fake"
	"github.com/rook/rook/pkg/clusterd"
	"github.com/rook/rook/pkg/operator/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const testNamespace = "rook-ceph"

type fakeMigration struct {
	notDone bool
	err     error
	ran     []string
	onRun   func()
}

func (f *fakeMigration) migration(id string) Migration {
	return Migration{
		ID: id,
		Run: func(_ context.Context, _ *clusterd.Context, cluster *cephv1.CephCluster) (bool, error) {
			f.ran = append(f.ran, cluster.Namespace)
			if f.onRun != nil {
				f.onRun()
			}
			return !f.notDone, f.err
		},
	}
}

func newTestRunner(t *testing.T, migrations []Migration, objects ...runtime.Object) *Runner {
	t.Helper()
	cluster := &cephv1.CephCluster{ObjectMeta: metav1.ObjectMeta{Name: "my-cluster", Namespace: testNamespace, UID: "cluster-uid"}}
	c := &clusterd.Context{
		Clientset:     test.New(t, 1),
		RookClientset: rookfake.NewSimpleClientset(cluster),
	}
	for _, o := range objects {
		_, err := c.Clientset.CoreV1().ConfigMaps(testNamespace).Create(t.Context(), o.(*v1.ConfigMap), metav1.CreateOptions{})
		require.NoError(t, err)
	}
	return &Runner{context: c, namespace: "", migrations: migrations, version: "v1.22.1"}
}

func records(t *testing.T, r *Runner) map[string]string {
	t.Helper()
	cm, err := r.context.Clientset.CoreV1().ConfigMaps(testNamespace).Get(t.Context(), recordsConfigMapName, metav1.GetOptions{})
	if kerrors.IsNotFound(err) {
		return nil
	}
	require.NoError(t, err)
	return cm.Data
}

func recordsConfigMap(data map[string]string) *v1.ConfigMap {
	return &v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: recordsConfigMapName, Namespace: testNamespace}, Data: data}
}

func TestRunnerRunsAndRecordsDoneMigrations(t *testing.T) {
	a, b := &fakeMigration{}, &fakeMigration{}
	r := newTestRunner(t, []Migration{a.migration("a"), b.migration("b")})

	assert.False(t, r.runOnce(t.Context()), "nothing is pending")
	assert.Equal(t, []string{testNamespace}, a.ran)
	assert.Equal(t, []string{testNamespace}, b.ran)
	assert.Equal(t, map[string]string{"a": "v1.22.1", "b": "v1.22.1"}, records(t, r))

	t.Run("the ConfigMap is owned by the CephCluster", func(t *testing.T) {
		cm, err := r.context.Clientset.CoreV1().ConfigMaps(testNamespace).Get(t.Context(), recordsConfigMapName, metav1.GetOptions{})
		require.NoError(t, err)
		require.Len(t, cm.OwnerReferences, 1)
		ref := cm.OwnerReferences[0]
		assert.Equal(t, "CephCluster", ref.Kind)
		assert.Equal(t, cephv1.SchemeGroupVersion.String(), ref.APIVersion)
		assert.Equal(t, "my-cluster", ref.Name)
		assert.Equal(t, "cluster-uid", string(ref.UID))
		assert.True(t, *ref.Controller)
	})

	t.Run("recorded migrations are skipped", func(t *testing.T) {
		a.ran, b.ran = nil, nil
		assert.False(t, r.runOnce(t.Context()))
		assert.Empty(t, a.ran)
		assert.Empty(t, b.ran)
	})
}

func TestRunnerRecordsEachCluster(t *testing.T) {
	f := &fakeMigration{}
	r := newTestRunner(t, []Migration{f.migration("m")})
	other := &cephv1.CephCluster{ObjectMeta: metav1.ObjectMeta{Name: "other-cluster", Namespace: "other-ns", UID: "other-uid"}}
	_, err := r.context.RookClientset.CephV1().CephClusters(other.Namespace).Create(t.Context(), other, metav1.CreateOptions{})
	require.NoError(t, err)

	assert.False(t, r.runOnce(t.Context()))
	assert.ElementsMatch(t, []string{testNamespace, "other-ns"}, f.ran)
	assert.Equal(t, map[string]string{"m": "v1.22.1"}, records(t, r))
	cm, err := r.context.Clientset.CoreV1().ConfigMaps("other-ns").Get(t.Context(), recordsConfigMapName, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"m": "v1.22.1"}, cm.Data)
	require.Len(t, cm.OwnerReferences, 1)
	assert.Equal(t, "other-cluster", cm.OwnerReferences[0].Name)
}

func TestRunnerLeavesMigrationsThatAreNotDonePending(t *testing.T) {
	f, other := &fakeMigration{notDone: true}, &fakeMigration{}
	r := newTestRunner(t, []Migration{f.migration("m"), other.migration("other")})

	assert.True(t, r.runOnce(t.Context()), "m is pending")
	assert.Equal(t, map[string]string{"other": "v1.22.1"}, records(t, r))

	f.notDone = false
	f.ran, other.ran = nil, nil
	assert.False(t, r.runOnce(t.Context()))
	assert.Equal(t, []string{testNamespace}, f.ran)
	assert.Empty(t, other.ran)
	assert.Equal(t, map[string]string{"m": "v1.22.1", "other": "v1.22.1"}, records(t, r))
}

func TestRunnerErrorsDoNotBlockOtherMigrations(t *testing.T) {
	failing := &fakeMigration{notDone: true, err: errors.New("cannot run")}
	failingDone := &fakeMigration{err: errors.New("cannot run")}
	other := &fakeMigration{}
	r := newTestRunner(t, []Migration{failing.migration("failing"), failingDone.migration("failing-done"), other.migration("other")})

	assert.True(t, r.runOnce(t.Context()))
	assert.Equal(t, []string{testNamespace}, other.ran)
	assert.Equal(t, map[string]string{"other": "v1.22.1"}, records(t, r))

	failing.notDone, failing.err, failingDone.err = false, nil, nil
	assert.False(t, r.runOnce(t.Context()))
	assert.Equal(t, []string{testNamespace, testNamespace}, failing.ran)
	assert.Equal(t, map[string]string{"failing": "v1.22.1", "failing-done": "v1.22.1", "other": "v1.22.1"}, records(t, r))
}

func TestRunnerRecordsOnlyAfterRunIsDone(t *testing.T) {
	f := &fakeMigration{}
	r := newTestRunner(t, []Migration{f.migration("m")})
	f.onRun = func() {
		assert.NotContains(t, records(t, r), "m", "recorded before Run returned")
	}

	f.err = errors.New("cannot run")
	assert.True(t, r.runOnce(t.Context()))
	assert.Empty(t, records(t, r))

	f.err = nil
	assert.False(t, r.runOnce(t.Context()))
	assert.Equal(t, []string{testNamespace, testNamespace}, f.ran)
	assert.Equal(t, map[string]string{"m": "v1.22.1"}, records(t, r))
}

func TestRunnerRetriesWhenTheRecordCannotBeSaved(t *testing.T) {
	f := &fakeMigration{}
	r := newTestRunner(t, []Migration{f.migration("m")})
	clientset := r.context.Clientset.(*fake.Clientset)
	saveFails := true
	clientset.PrependReactor("create", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return saveFails, nil, errors.New("api unavailable")
	})

	assert.True(t, r.runOnce(t.Context()))
	assert.Empty(t, records(t, r))

	saveFails = false
	assert.False(t, r.runOnce(t.Context()))
	assert.Equal(t, []string{testNamespace, testNamespace}, f.ran)
	assert.Equal(t, map[string]string{"m": "v1.22.1"}, records(t, r))
}

func TestRunnerDropsRecordsOfNewerRookVersions(t *testing.T) {
	older, same, newer, unparsable := &fakeMigration{}, &fakeMigration{}, &fakeMigration{}, &fakeMigration{}
	migrations := []Migration{older.migration("older"), same.migration("same"), newer.migration("newer"), unparsable.migration("unparsable")}
	r := newTestRunner(t, migrations, recordsConfigMap(map[string]string{
		"older":      "v1.22.0",
		"same":       "v1.22.1",
		"newer":      "v1.23.0",
		"unparsable": "unknown",
	}))

	assert.False(t, r.runOnce(t.Context()))
	assert.Empty(t, older.ran)
	assert.Empty(t, same.ran)
	assert.Len(t, newer.ran, 1)
	assert.Len(t, unparsable.ran, 1)
	assert.Equal(t, map[string]string{
		"older":      "v1.22.0",
		"same":       "v1.22.1",
		"newer":      "v1.22.1",
		"unparsable": "v1.22.1",
	}, records(t, r))

	t.Run("records are kept when the running version is unparsable", func(t *testing.T) {
		f := &fakeMigration{}
		r := newTestRunner(t, []Migration{f.migration("newer")}, recordsConfigMap(map[string]string{"newer": "v1.23.0"}))
		r.version = "ga3f080b7c"
		assert.False(t, r.runOnce(t.Context()))
		assert.Empty(t, f.ran)
	})

	t.Run("a migration is recorded when the running version is unparsable and there are no records", func(t *testing.T) {
		f := &fakeMigration{}
		r := newTestRunner(t, []Migration{f.migration("m")}, recordsConfigMap(nil))
		r.version = "ga3f080b7c"
		assert.False(t, r.runOnce(t.Context()))
		assert.Len(t, f.ran, 1)
		assert.Equal(t, map[string]string{"m": "ga3f080b7c"}, records(t, r))
	})
}

func TestRunnerWithoutClusters(t *testing.T) {
	f := &fakeMigration{}
	r := newTestRunner(t, []Migration{f.migration("m")})
	require.NoError(t, r.context.RookClientset.CephV1().CephClusters(testNamespace).Delete(t.Context(), "my-cluster", metav1.DeleteOptions{}))

	assert.False(t, r.runOnce(t.Context()))
	assert.Empty(t, f.ran)
	assert.Nil(t, records(t, r), "no ConfigMap is created")
}
